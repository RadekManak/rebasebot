package policy

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

type memBlobs struct {
	data map[string][]byte
}

func newMemBlobs() *memBlobs {
	return &memBlobs{data: map[string][]byte{}}
}

func (m *memBlobs) add(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	oid := hex.EncodeToString(h.Sum(nil))
	m.data[oid] = append([]byte(nil), b...)
	return oid
}

func (m *memBlobs) ReadBlob(oid string) ([]byte, error) {
	b, ok := m.data[oid]
	if !ok {
		return nil, fmt.Errorf("missing blob %s", oid)
	}
	return append([]byte(nil), b...), nil
}

func (m *memBlobs) WriteBlob(b []byte) (string, error) {
	return m.add(b), nil
}

func TestMergeAllSerialOrderAndErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := git.Repo{Dir: dir}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := g.Run(nil, args); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	script := filepath.Join(dir, "merge.sh")
	body := `#!/bin/sh
case "$4" in
  fail) exit 127 ;;
  conflict) echo "still conflicted"; exit 1 ;;
  *) cat "$2" "$3" > "$2.out" && mv "$2.out" "$2" ;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"add", "merge.sh"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"commit", "-q", "-m", "driver"}); err != nil {
		t.Fatal(err)
	}
	dest, err := g.Commit("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	chain, err := Resolve(g, dest, "merge.sh")
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{Line: 1, As: RuleDriver, Driver: "./merge.sh %O %A %B %P"}
	pol := Policy{Rules: []Rule{rule}, Scripts: []Script{{Path: "merge.sh", Chain: chain}}}
	drv := NewDrivers(g, dest, pol, 30*time.Second)
	defer drv.Close()

	blobs := newMemBlobs()
	base := blobs.add([]byte("base\n"))
	ours := blobs.add([]byte("ours\n"))
	theirs := blobs.add([]byte("theirs\n"))

	got, err := drv.MergeAll(blobs, []Job{
		{Rule: rule, Path: "ok.txt", Base: base, Ours: ours, Theirs: theirs},
		{Rule: rule, Path: "conflict", Base: base, Ours: ours, Theirs: theirs},
	})
	if err != nil {
		t.Fatalf("MergeAll: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if !got[0].Clean || got[0].OID == "" || string(got[0].Content) != "ours\ntheirs\n" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Clean || got[1].ExitCode != 1 || got[1].OID != "" {
		t.Fatalf("got[1] = %+v", got[1])
	}

	_, err = drv.MergeAll(blobs, []Job{
		{Rule: rule, Path: "ok.txt", Base: base, Ours: ours, Theirs: theirs},
		{Rule: rule, Path: "fail", Base: base, Ours: ours, Theirs: theirs},
	})
	var de *DriverError
	if !errors.As(err, &de) || de.Path != "fail" {
		t.Fatalf("err = %v, want DriverError on fail", err)
	}
}
