package engine_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// childRefuse makes a child's directory read-only right before it writes a
// session file, as "<file>:<directory>".
const childRefuse = "REBASEBOT_TEST_REFUSE"

func refuseWrites() func(string) {
	file, dir, _ := strings.Cut(os.Getenv(childRefuse), ":")
	return func(path string) {
		if file == "" || filepath.Base(path) != file {
			return
		}
		if err := os.Chmod(dir, 0o555); err != nil {
			panic(err)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sha256Hex(s string) string { return fmt.Sprintf("%x\n", sha256.Sum256([]byte(s))) }

// resolved is a fork whose saved session records the resolution of its
// conflict.
func resolved(t *testing.T) (string, *report.Report) {
	t.Helper()
	dir := crashFork(t)
	must(t, dir, "sync")
	resolveFive(t, must(t, dir, "next"))
	return dir, must(t, dir, "continue")
}

func TestDamagedSessionIsRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// damage changes the record or its checksum.
		damage func(t *testing.T, record, sum string)
		want   string
	}{
		{"truncated record", func(t *testing.T, record, _ string) {
			b := readFile(t, record)
			writeFile(t, record, b[:len(b)/2])
		}, "does not match its checksum"},
		{"empty record", func(t *testing.T, record, _ string) { writeFile(t, record, "") }, "does not match its checksum"},
		{"missing record", func(t *testing.T, record, _ string) {
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
		}, "has lost its record report.json"},
		{"truncated checksum", func(t *testing.T, _, sum string) {
			writeFile(t, sum, readFile(t, sum)[:40])
		}, "does not match its checksum"},
		{"empty checksum", func(t *testing.T, _, sum string) { writeFile(t, sum, "") }, "does not match its checksum"},
		{"missing checksum", func(t *testing.T, _, sum string) {
			if err := os.Remove(sum); err != nil {
				t.Fatal(err)
			}
		}, "has no checksum, so nothing shows that it is whole"},
		{"unknown format", func(t *testing.T, record, sum string) {
			b := strings.Replace(readFile(t, record), `"version": 1,`, `"version": 99, "results": "in a shape this build does not know",`, 1)
			writeFile(t, record, b)
			writeFile(t, sum, sha256Hex(b))
		}, "has version 99; this build reads versions 1 and 2"},
		{"not JSON", func(t *testing.T, record, sum string) {
			writeFile(t, record, "garbage\n")
			writeFile(t, sum, sha256Hex("garbage\n"))
		}, "is damaged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, r := resolved(t)
			record := filepath.Join(r.Session.Dir, "report.json")
			c.damage(t, record, record+".sha256")
			held := func() string {
				files, err := exec.Command("sh", "-c", `cd "$1" && for f in report.json*; do echo "$f"; cksum "$f"; done; ls -A`, "sh", r.Session.Dir).CombinedOutput()
				if err != nil {
					t.Fatalf("%v: %s", err, files)
				}
				return string(files) + run(t, dir, nil, "for-each-ref", "refs/rebasebot")
			}
			was := held()
			for _, args := range [][]string{{"sync"}, {"verify"}, {"next"}, {"accept", "intent-preserved"}} {
				_, err := command(dir, args...)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("%q: %v\nwant %q", args, err, c.want)
				}
			}
			if _, err := engine.LoadReport(dir, ""); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("report: %v\nwant %q", err, c.want)
			}
			if now := held(); now != was {
				t.Errorf("the damaged session changed from\n%s\nto\n%s", was, now)
			}

			_, err := command(dir, "sync")
			_, move, ok := strings.Cut(err.Error(), "move it aside first: ")
			if !ok {
				t.Fatalf("sync gives no way on: %v", err)
			}
			move, _, _ = strings.Cut(move, "\n")
			if out, err := exec.Command("sh", "-c", move).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v %s", move, err, out)
			}
			saved := r.Decisions[0].Saved
			again := must(t, dir, "sync")
			if len(again.Decisions) != 0 || again.Results[0].Outcome != report.Pending {
				t.Errorf("a new session holds decisions nobody made: %+v", again.Decisions)
			}
			resolution := run(t, dir, nil, "show", saved+":a.txt")
			write(t, must(t, dir, "next"), map[int]string{5: "another resolution"})
			must(t, dir, "continue")
			if now := run(t, dir, nil, "show", saved+":a.txt"); now != resolution {
				t.Errorf("the new session replaced the resolution at %s", saved)
			}
		})
	}
}

func TestFailedWriteKeepsTheSession(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	for _, c := range []struct {
		name, file, dir, want string
		saved                 bool
	}{
		{"checksum", "report.json.sha256", "", "could not be saved and stays as it was", false},
		{"record", "report.json", "", "could not be saved and stays as it was", false},
		{"refs", "report.json", ".git/refs/rebasebot/sessions", "is saved, but moving its refs failed; the next command that changes sessions moves them", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := crashFork(t)
			was := must(t, dir, "sync")
			resolveFive(t, must(t, dir, "next"))
			user := mine(t, dir)
			refuse := c.dir
			if refuse == "" {
				refuse = was.Session.Dir
			} else {
				refuse = filepath.Join(dir, refuse)
			}
			t.Cleanup(func() { os.Chmod(refuse, 0o755) })
			p := start(t, dir, []string{childRefuse + "=" + c.file + ":" + refuse}, "continue")
			var ee *exec.ExitError
			if err := p.Wait(); !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(p.out.String(), c.want) {
				t.Fatalf("%v: %s\nwant %q", err, p.out, c.want)
			}
			t.Logf("%s", p.out)
			got, err := engine.LoadReport(dir, "")
			if err != nil || (len(got.Decisions) == 1) != c.saved || (got.Repair == nil) != c.saved {
				t.Fatalf("the session after a failed write: %v %+v", err, got)
			}
			if !keeps(t, dir, "upstream five\nfork five") {
				t.Error("the edit is gone")
			}
			if err := os.Chmod(refuse, 0o755); err != nil {
				t.Fatal(err)
			}
			must(t, dir, "verify")
			if !c.saved {
				must(t, dir, "continue")
			}
			if v := must(t, dir, "verify"); len(v.Decisions) != 1 || v.Results[0].Outcome != report.Proposed {
				t.Errorf("after the retry: %d decisions, %s", len(v.Decisions), v.Results[0].Outcome)
			}
			if left, _ := filepath.Glob(filepath.Join(was.Session.Dir, ".*.tmp")); len(left) > 0 || inProgress(t, dir) != "" {
				t.Errorf("left %v %s", left, inProgress(t, dir))
			}
			if now := mine(t, dir); now != user {
				t.Errorf("the user's checkout changed from\n%s\nto\n%s", user, now)
			}
		})
	}
}
