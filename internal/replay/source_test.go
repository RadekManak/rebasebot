package replay

import (
	"fmt"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// commits writes a commit for each tree, each on the one before it.
func commits(t *testing.T, g git.Repo, trees ...string) []string {
	t.Helper()
	var shas []string
	for _, tree := range trees {
		args := []string{"-c", "user.name=x", "-c", "user.email=x@x", "commit-tree", "-m", "x", tree}
		if len(shas) > 0 {
			args = append(args, "-p", shas[len(shas)-1])
		}
		sha, err := g.Out(args...)
		if err != nil {
			t.Fatal(err)
		}
		shas = append(shas, sha)
	}
	return shas
}

func TestPatchSourceOfAChangeWithVeryManyPaths(t *testing.T) {
	base, change := files{}, files{}
	// Together the names are longer than the arguments of a command can be.
	for i := range 30 {
		name := fmt.Sprintf("%d%s", i, strings.Repeat("x", 100_000))
		base[name], change[name] = "a\n", "b\n"
	}
	g, start, cs := stack(t, base, change)
	up := commits(t, g, start, cs[0].Tree)
	if got, err := PatchSource(g, start, cs[0].Tree, up[0], up[1]); err != nil || got != up[1] {
		t.Fatalf("got %q %.300v, want %s", got, err, up[1])
	}
}

// Git reads one path from each line of its standard input.
func TestPatchSourceOfAPathWithALineBreak(t *testing.T) {
	for _, path := range []string{"a\nb", "\na", "a\r"} {
		g, start, cs := stack(t, files{path: "a\n", "g": "a\n"}, files{path: "b\n"}, files{"g": "b\n"})
		up := commits(t, g, start, cs[0].Tree, cs[1].Tree)
		if got, err := PatchSource(g, start, cs[0].Tree, up[0], up[2]); err != nil || got != up[1] {
			t.Errorf("%q: got %q %v, want %s", path, got, err, up[1])
		}
	}
}

// An upstream commit that makes the change and another one has another patch
// ID, so it is no source of the change.
func TestPatchSourceNeedsTheWholeCommitToMatch(t *testing.T) {
	g, start, cs := stack(t, files{"f": lines("a b"), "g": lines("a b")}, files{"f": lines("a B")}, files{"g": lines("a B")}, files{"f": lines("a b")}, files{"f": lines("a B")})
	fix, both, undone := cs[0].Tree, cs[1].Tree, cs[2].Tree
	up := commits(t, g, start, both, undone, both)
	for _, tc := range []struct{ name, to, want string }{
		{"a commit that changes g too", up[1], ""},
		{"a later commit with the change alone", up[3], up[3]},
	} {
		if got, err := PatchSource(g, start, fix, up[0], tc.to); err != nil || got != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.name, got, err, tc.want)
		}
	}
}
