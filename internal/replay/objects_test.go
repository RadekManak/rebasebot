package replay

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
)

func TestObjectsBlobs(t *testing.T) {
	g, tree, _ := stack(t, files{"f": "x"})
	o := &objects{g: g}
	for _, want := range [][]byte{{}, []byte("a\r\nb\x00"), []byte("\n"), bytes.Repeat([]byte("long line\n"), 1<<16)} {
		oid, err := o.WriteBlob(want)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := o.ReadBlob(oid); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%d bytes came back as %d: %v", len(want), len(got), err)
		}
		if ok, err := o.HasBlob(oid); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	missing := strings.Repeat("1", 40)
	for _, oid := range []string{missing, tree} {
		if _, err := o.ReadBlob(oid); err == nil {
			t.Fatalf("read %s as a blob", oid)
		}
		if ok, err := o.HasBlob(oid); ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if err := o.close(); err != nil {
		t.Fatal(err)
	}
}

// updateTree writes the tree that git update-index and write-tree write.
func TestUpdateTreeMatchesGit(t *testing.T) {
	g, tree, _ := stack(t, files{"a": "a", "a.b": "ab", "d/x": "x", "d/e/y": "y", "d/e/z": "z", "one/two/three": "3", "z\n\"q\"": "q"})
	run := func(in string, args ...string) string {
		t.Helper()
		out, err := g.Run([]byte(in), args)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	// Old histories have modes that Git no longer writes.
	b := run("new", "hash-object", "-w", "--stdin")
	old := run("100664 blob "+b+"\tgroup\n100644 blob "+b+"\tplain\n160000 commit "+strings.Repeat("2", 40)+"\tsub\n040000 tree "+tree+"\tdir\n", "mktree")
	o := &objects{g: g}
	defer o.close()
	add := func(path string) string { return "100644 " + b + "\t" + path + "\x00" }
	for _, tc := range []struct{ name, tree, info string }{
		{"change", tree, add("a") + add("d/e/y")},
		{"executable, symlink and submodule", tree, "100755 " + b + "\ta\x00120000 " + b + "\tl\x00160000 " + strings.Repeat("3", 40) + "\ts\x00"},
		{"new directories", tree, add("n/m/o") + add("d/n/o")},
		{"names that sort around a slash", tree, add("a-") + add("a0") + add("a.b") + add("d.") + add("d0")},
		{"odd names", tree, add("z\n\"q\"") + add(" sp ace\t") + add("ünï")},
		{"remove", tree, remove("d/x", tree)},
		{"remove a last file", tree, remove("one/two/three", tree)},
		{"remove what is not there", tree, remove("no/such", tree) + remove("a/b", tree) + remove("nope", tree)},
		{"remove a directory's path", tree, remove("d", tree) + remove("d/e", tree)},
		{"file for a directory", tree, add("d")},
		{"directory for a file", tree, add("a/b/c")},
		{"remove, then add below", tree, remove("a", tree) + add("a/b")},
		{"add below, then remove", tree, add("q/r") + remove("q/r", tree)},
		{"the last entry of a path counts", tree, add("a") + "100755 " + b + "\ta\x00"},
		{"empty", tree, ""},
		{"old modes", old, add("new")},
		{"old modes below", old, add("dir/d/new")},
		{"below a submodule", old, add("sub/x")},
	} {
		index := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
		var want string
		for _, step := range []struct {
			in   string
			args []string
		}{{"", []string{"read-tree", tc.tree}}, {tc.info, []string{"update-index", "-z", "--index-info"}}, {"", []string{"write-tree"}}} {
			out, err := g.RunEnv(index, []byte(step.in), step.args)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			want = strings.TrimSpace(string(out))
		}
		got, err := o.updateTree(tc.tree, []byte(tc.info))
		if err != nil || got != want {
			t.Errorf("%s: got %s %v, want %s\n%s", tc.name, got, err, want, run("", "ls-tree", "-r", want))
		}
	}
	// A tree with an object the repository lacks is refused, and the
	// next one is written.
	if _, err := o.updateTree(tree, []byte("100644 "+strings.Repeat("4", 40)+"\ta\x00")); err == nil {
		t.Error("wrote a tree with a missing blob")
	}
	if _, err := o.updateTree(tree, []byte(add("a"))); err != nil {
		t.Error(err)
	}
	if _, err := o.updateTree(tree, []byte(add("d/.git/x"))); err == nil {
		t.Error("wrote a tree with .git in it")
	}
	sha256 := git.Repo{Dir: t.TempDir()}
	if _, err := sha256.Run(nil, []string{"init", "-q", "--bare", "--object-format=sha256"}); err != nil {
		t.Fatal(err)
	}
	empty, err := sha256.Run([]byte{}, []string{"mktree"})
	if err != nil {
		t.Fatal(err)
	}
	o2 := &objects{g: sha256}
	defer o2.close()
	oid, err := o2.WriteBlob([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := o2.updateTree(strings.TrimSpace(string(empty)), []byte("100644 "+oid+"\td/f\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if last, err := o2.updateTree(first, []byte(remove("d/f", first))); err != nil || last != strings.TrimSpace(string(empty)) {
		t.Fatalf("got %s %v", last, err)
	}
}

func TestObjectsListShortTreeRev(t *testing.T) {
	g, tree, _ := stack(t, files{"a.txt": "one\n", "sub/b.txt": "two\n"})
	o := &objects{g: g}
	defer o.close()
	full, err := o.list(tree)
	if err != nil {
		t.Fatal(err)
	}
	short, err := o.list(tree[:12])
	if err != nil {
		t.Fatalf("list short rev %s: %v", tree[:12], err)
	}
	if len(short) != len(full) {
		t.Fatalf("short rev returned %d entries, want %d", len(short), len(full))
	}
	for i := range full {
		if short[i] != full[i] {
			t.Fatalf("entry %d mismatch: got %+v, want %+v", i, short[i], full[i])
		}
	}
}
