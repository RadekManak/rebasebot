package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func initTestRepo(t *testing.T) git.Repo {
	t.Helper()
	dir := t.TempDir()
	g := git.Repo{Dir: dir}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := g.Run(nil, args); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	return g
}

func commitFiles(t *testing.T, g git.Repo, files map[string]string, remove ...string) (sha, tree string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(g.Dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Run(nil, []string{"add", "--", p}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range remove {
		if _, err := g.Run(nil, []string{"rm", "-q", "--", p}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Run(nil, []string{"commit", "-q", "-m", "step"}); err != nil {
		t.Fatal(err)
	}
	sha, err := g.Commit("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tree, err = g.Tree("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return sha, tree
}

func TestCanReuseCarryChecks(t *testing.T) {
	g := initTestRepo(t)
	_, baseTree := commitFiles(t, g, map[string]string{
		"apps/a.txt":     "a1\n",
		"docs/b.txt":     "b1\n",
		".github/x.txt":  "x1\n",
		"rootdel.txt":    "r1\n",
		"shared/old.txt": "s1\n",
	})
	// Carry modifies apps/a.txt and adds apps/new.txt (M + A, zero D).
	carrySHA, carryTree := commitFiles(t, g, map[string]string{
		"apps/a.txt":   "a2\n",
		"apps/new.txt": "n1\n",
	})
	carry := report.Carry{SHA: carrySHA, BaseTree: baseTree, Tree: carryTree}

	// Build oldParent == baseTree, oldTree == carryTree.
	// Case 2: delta modifies docs/b.txt in-place (present in baseTree).
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "p2", "HEAD~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentMod := commitFiles(t, g, map[string]string{"docs/b.txt": "b2\n"})
	_, treeMod := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if !canReuseCarryChecks(g, carry, baseTree, carryTree, parentMod, treeMod) {
		t.Fatalf("Case 2: expected reuse when delta only modifies docs/b.txt in place")
	}

	// Case 3 positive: delta deletes .github/x.txt (different top-level dir from apps/new.txt).
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "p3", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentDelDisjoint := commitFiles(t, g, nil, ".github/x.txt")
	_, treeDelDisjoint := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if !canReuseCarryChecks(g, carry, baseTree, carryTree, parentDelDisjoint, treeDelDisjoint) {
		t.Fatalf("Case 3: expected reuse when delta deletes .github/x.txt (disjoint top-level dir from apps/new.txt)")
	}

	// Case 3 positive: delta deletes rootdel.txt (repo root) and carry only adds under apps/.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "p3root", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentDelRoot := commitFiles(t, g, nil, "rootdel.txt")
	_, treeDelRoot := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if !canReuseCarryChecks(g, carry, baseTree, carryTree, parentDelRoot, treeDelRoot) {
		t.Fatalf("Case 3: expected reuse when delta deletes root file and carry adds under apps/")
	}

	// Case 3 negative: delta deletes a file in the SAME top-level dir (apps/) as carry's added file.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "p3same", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, baseWithAppsOther := commitFiles(t, g, map[string]string{"apps/other.txt": "o1\n"})
	_, treeWithAppsOther := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	carrySame := report.Carry{SHA: carrySHA, BaseTree: baseWithAppsOther, Tree: treeWithAppsOther}
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "p3same2", "p3same~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentDelSameTop := commitFiles(t, g, nil, "apps/other.txt")
	_, treeDelSameTop := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carrySame, baseWithAppsOther, treeWithAppsOther, parentDelSameTop, treeDelSameTop) {
		t.Fatalf("Case 3: must refuse reuse when delta deletes in same top-level dir as carry's added file")
	}

	// Case 3 negative: delta touches .gitattributes.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "pattr", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentAttr := commitFiles(t, g, map[string]string{".gitattributes": "* text=auto\n"})
	_, treeAttr := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carry, baseTree, carryTree, parentAttr, treeAttr) {
		t.Fatalf("must refuse reuse when delta touches .gitattributes")
	}

	// Prefix collision helper check.
	if !hasPathPrefixCollision([]string{"foo"}, []string{"foo/bar.txt"}) {
		t.Fatalf("expected prefix collision for foo vs foo/bar.txt")
	}
	if !hasPathPrefixCollision([]string{"foo/bar.txt"}, []string{"foo"}) {
		t.Fatalf("expected prefix collision for foo/bar.txt vs foo")
	}
	if hasPathPrefixCollision([]string{"foo.txt"}, []string{"foo/bar.txt"}) {
		t.Fatalf("unexpected prefix collision for foo.txt vs foo/bar.txt")
	}
}
