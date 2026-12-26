package replay

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// gitTreeChanges is treeChanges as git diff-tree answers it.
func gitTreeChanges(t *testing.T, g git.Repo, a, b string) []change {
	t.Helper()
	out, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", a, b})
	if err != nil {
		t.Fatal(err)
	}
	var cs []change
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		f := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		cs = append(cs, change{path: fields[i+1], status: f[4], oldMode: f[0], newMode: f[1], newOID: f[3]})
	}
	return cs
}

// sameTreeChanges fails unless Git agrees on the changes from a to b.
func sameTreeChanges(t *testing.T, o *objects, a, b string) []change {
	t.Helper()
	got, err := o.treeChanges(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if want := gitTreeChanges(t, o.g, a, b); !reflect.DeepEqual(got, want) {
		t.Errorf("%s to %s:\ngot  %+v\nwant %+v", a, b, got, want)
	}
	return got
}

func TestTreeChangesMatchGit(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	empty := w.write("", nil)
	base := w.write("", files{"a": "a\n", "d/1": "1\n", "d/s/t/2": "2\n", "d.x": "x\n", "d0": "0\n", "l": "l:a", "sub": "s:1", "sp ace/\"q\"\n": "q\n", "ünï/ö": "o\n"})
	for _, tc := range []struct {
		name string
		edit files
		want int
	}{
		{"nothing", nil, 0},
		{"modify, add and delete", files{"a": "b\n", "b": "b\n", "d0": "-"}, 3},
		{"nested directories", files{"d/s/t/2": "3\n", "d/s/u/v/w": "w\n", "d/1": "-"}, 3},
		{"delete a directory", files{"d/s/t/2": "-", "d/1": "-"}, 2},
		{"executable", files{"a": "x:a\n"}, 1},
		{"symlink for a file, file for a symlink", files{"a": "l:d0", "l": "l\n"}, 2},
		{"submodule moves", files{"sub": "s:2"}, 1},
		{"submodule goes, another comes", files{"sub": "-", "sub2": "s:2"}, 2},
		{"file for a submodule", files{"sub": "f\n"}, 1},
		{"directory for a submodule", files{"sub/f": "f\n"}, 2},
		{"file for a directory, around names that sort between", files{"d/1": "-", "d/s/t/2": "-", "d": "d\n", "d.x": "y\n", "d0": "1\n"}, 5},
		{"directory for a file", files{"a/b/c": "c\n"}, 2},
		{"odd names", files{"sp ace/\"q\"\n": "r\n", "ünï/ö": "-", "\xff\xfe": "raw\n", "tab\t": "t\n"}, 4},
	} {
		to := w.write(base, tc.edit)
		if got := len(sameTreeChanges(t, w.o, base, to)); got != tc.want {
			t.Errorf("%s: %d changes, want %d", tc.name, got, tc.want)
		}
		sameTreeChanges(t, w.o, to, base)
		sameTreeChanges(t, w.o, empty, to)
		sameTreeChanges(t, w.o, to, empty)
	}

	// Old histories have modes that Git reads as others.
	b := blobOID([]byte("a\n"), 40)
	mktree := func(mode string) string {
		out, err := w.o.g.Run([]byte(mode+" blob "+b+"\tf\n"), []string{"mktree"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if got := sameTreeChanges(t, w.o, mktree("100664"), mktree("100644")); len(got) != 0 {
		t.Errorf("a mode Git ignores is a change: %+v", got)
	}
	sameTreeChanges(t, w.o, mktree("100664"), mktree("100755"))

	if _, err := w.o.treeChanges(base, strings.Repeat("1", 40)); err == nil {
		t.Error("compared a missing tree")
	}
}

// relabel gives what one file after another gives, however its lanes
// share the files.
func TestRelabelMatchesOneByOne(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	was, up, fork := files{"gone": "1\n", "bin": "\x001", "sub": "s:1"}, files{"gone": "-", "bin": "\x002", "sub": "s:2"}, files{"gone": "2\n", "bin": "\x003", "sub": "s:3"}
	for i := range 40 {
		p, mode := fmt.Sprintf("d%d/ü %d", i%3, i), ""
		if i%7 == 0 {
			mode = "x:"
		}
		tail := strings.Repeat("same\n", i*50)
		was[p], up[p], fork[p] = mode+"base\n"+tail, mode+"up\n"+tail, mode+fmt.Sprintf("fork %d\n", i)+tail
	}
	base := w.write("", was)
	ours, theirs := w.write(base, up), w.write(base, fork)
	m, err := newPicker(w.o.g, w.o)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	res, err := m.Try(base, ours, theirs)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) < 42 {
		t.Fatalf("only %d conflicts", len(res.Conflicts))
	}
	l := Labels{Ours: "upstream", Base: "base", Theirs: "carry"}
	want := res.Tree
	for _, c := range res.Conflicts {
		if want, err = relabel(w.o, want, base, ours, theirs, l, []report.Conflict{c}); err != nil {
			t.Fatal(err)
		}
	}
	changed := 0
	for _, c := range sameTreeChanges(t, w.o, res.Tree, want) {
		b, err := w.o.ReadBlob(c.newOID)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "<<<<<<< upstream\n") && strings.Contains(string(b), ">>>>>>> carry\n") && c.oldMode == c.newMode {
			changed++
		}
	}
	if changed != 40 {
		t.Errorf("relabeled %d files, want 40", changed)
	}
	for range 5 {
		if got, err := relabel(w.o, res.Tree, base, ours, theirs, l, res.Conflicts); err != nil || got != want {
			t.Fatalf("got %s %v, want %s", got, err, want)
		}
	}
	// The lanes start again after a close.
	if err := w.o.close(); err != nil {
		t.Fatal(err)
	}
	l.Ours = "other"
	if got, err := relabel(w.o, res.Tree, base, ours, theirs, l, res.Conflicts); err != nil || got == want {
		t.Fatalf("got %s %v", got, err)
	}
}
