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
