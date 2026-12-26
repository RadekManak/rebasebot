package engine

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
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
	for _, p := range remove {
		if _, err := g.Run(nil, []string{"rm", "-q", "-r", "--", p}); err != nil {
			t.Fatal(err)
		}
	}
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

func assertCarryChecksEqual(t *testing.T, g git.Repo, c report.Carry, oldParent, oldTree, newParent, newTree string) {
	t.Helper()
	v, err := verify.Open(g)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	orig := verify.Change{Base: c.BaseTree, Tree: c.Tree}
	want, err := v.Carry(orig, oldParent, oldTree)
	if err != nil {
		t.Fatal(err)
	}
	got, err := v.Carry(orig, newParent, newTree)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Carry checks differ despite canReuseCarryChecks=true:\nold: %+v\nnew: %+v", want, got)
	}
}

func TestCanReuseCarryChecks(t *testing.T) {
	g := initTestRepo(t)
	_, baseTree := commitFiles(t, g, map[string]string{
		"apps/a.txt":     "a1\n",
		"docs/b.txt":     "b1\n",
		".github/x.txt":  "x1\n",
		"dirpath/sub.go": "s1\n",
	})

	// Carry 1: modify-only carry (Case 1).
	modSHA, modTree := commitFiles(t, g, map[string]string{
		"apps/a.txt": "a2\n",
	})
	carryMod := report.Carry{SHA: modSHA, BaseTree: baseTree, Tree: modTree}

	// Case 1 positive: unrelated deletion in delta while carry only modifies apps/a.txt.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "c1", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentC1 := commitFiles(t, g, nil, ".github/x.txt")
	_, treeC1 := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n"})
	if !canReuseCarryChecks(g, carryMod, baseTree, modTree, parentC1, treeC1) {
		t.Fatalf("Case 1: expected reuse for modify-only carry with unrelated deletion")
	}
	assertCarryChecksEqual(t, g, carryMod, baseTree, modTree, parentC1, treeC1)

	// Carry 2: modifies apps/a.txt and adds apps/new.txt (M + A).
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "carry2", "main~1"}); err != nil {
		t.Fatal(err)
	}
	carrySHA, carryTree := commitFiles(t, g, map[string]string{
		"apps/a.txt":   "a2\n",
		"apps/new.txt": "n1\n",
	})
	carryAdd := report.Carry{SHA: carrySHA, BaseTree: baseTree, Tree: carryTree}

	// Case 2 positive: delta only modifies docs/b.txt in place (existing file in baseTree).
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "p2", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentMod := commitFiles(t, g, map[string]string{"docs/b.txt": "b2\n"})
	_, treeMod := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if !canReuseCarryChecks(g, carryAdd, baseTree, carryTree, parentMod, treeMod) {
		t.Fatalf("Case 2: expected reuse when delta only modifies docs/b.txt in place")
	}
	assertCarryChecksEqual(t, g, carryAdd, baseTree, carryTree, parentMod, treeMod)

	// Case 2 negative: delta modifies a regular file at a path that was a directory in baseTree.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "dir2file", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, oldParentFile := commitFiles(t, g, map[string]string{"dirpath": "file1\n"}, "dirpath/sub.go")
	_, oldTreeFile := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "dir2file2", "dir2file~1"}); err != nil {
		t.Fatal(err)
	}
	_, newParentFile := commitFiles(t, g, map[string]string{"dirpath": "file2\n"})
	_, newTreeFile := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carryAdd, oldParentFile, oldTreeFile, newParentFile, newTreeFile) {
		t.Fatalf("Case 2: must refuse reuse when delta path was a directory in orig.Base")
	}

	// Negative: delta deletes a file while carry adds a file (Case 3 dropped).
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "pdel", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentDel := commitFiles(t, g, nil, ".github/x.txt")
	_, treeDel := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carryAdd, baseTree, carryTree, parentDel, treeDel) {
		t.Fatalf("must refuse reuse when delta deletes a file and carry adds a file")
	}

	// Negative: delta touches .gitattributes.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "pattr", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentAttr := commitFiles(t, g, map[string]string{".gitattributes": "* text=auto\n"})
	_, treeAttr := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carryAdd, baseTree, carryTree, parentAttr, treeAttr) {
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

func TestCleanPoolTreeRejectsStagedChanges(t *testing.T) {
	g := initTestRepo(t)
	sha, tree := commitFiles(t, g, map[string]string{"a.txt": "one\n"})
	s := &session{
		g: g,
		r: &report.Report{Session: &report.Session{ID: "pooltest"}},
	}
	pool := s.poolWorktreePath()
	if err := os.MkdirAll(filepath.Dir(pool), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"worktree", "add", "--detach", pool, sha}); err != nil {
		t.Fatal(err)
	}
	pg := git.Repo{Dir: pool}
	d, err := pg.WorktreeGitDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(filepath.Join(d, poolTreeMarkerFile), []byte(tree+"\n")); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.cleanPoolTree(pool); !ok || got != tree {
		t.Fatalf("clean pool: got (%q, %v), want (%q, true)", got, ok, tree)
	}
	// Stage a modification matching disk: diff-files --quiet passes, but write-tree != poolTree.
	if err := os.WriteFile(filepath.Join(pool, "a.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Run(nil, []string{"add", "a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.cleanPoolTree(pool); ok {
		t.Fatalf("cleanPoolTree accepted staged modification as clean: %q", got)
	}
}
