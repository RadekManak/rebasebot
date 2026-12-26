package engine

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge/local"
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
	if !canReuseCarryChecks(g, carryMod.BaseTree, carryMod.Tree, baseTree, modTree, parentC1, treeC1) {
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
	if !canReuseCarryChecks(g, carryAdd.BaseTree, carryAdd.Tree, baseTree, carryTree, parentMod, treeMod) {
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
	if canReuseCarryChecks(g, carryAdd.BaseTree, carryAdd.Tree, oldParentFile, oldTreeFile, newParentFile, newTreeFile) {
		t.Fatalf("Case 2: must refuse reuse when delta path was a directory in orig.Base")
	}

	// Negative: delta deletes a file while carry adds a file (Case 3 dropped).
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "pdel", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentDel := commitFiles(t, g, nil, ".github/x.txt")
	_, treeDel := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carryAdd.BaseTree, carryAdd.Tree, baseTree, carryTree, parentDel, treeDel) {
		t.Fatalf("must refuse reuse when delta deletes a file and carry adds a file")
	}

	// Negative: delta touches .gitattributes.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "pattr", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, parentAttr := commitFiles(t, g, map[string]string{".gitattributes": "* text=auto\n"})
	_, treeAttr := commitFiles(t, g, map[string]string{"apps/a.txt": "a2\n", "apps/new.txt": "n1\n"})
	if canReuseCarryChecks(g, carryAdd.BaseTree, carryAdd.Tree, baseTree, carryTree, parentAttr, treeAttr) {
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

	// File/directory conflict: when parent holds file "clash" and the carry adds
	// directory "clash/sub.txt", v.Carry embeds clash~<parentTree> in evidence,
	// so checksMentionTree must block reuse when oldParent changes to newParent.
	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "fd-carry", "main~1"}); err != nil {
		t.Fatal(err)
	}
	fdSHA, fdTree := commitFiles(t, g, map[string]string{"clash/sub.txt": "carry dir\n"})
	carryFD := report.Carry{SHA: fdSHA, BaseTree: baseTree, Tree: fdTree}

	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "fd-old", "main~1"}); err != nil {
		t.Fatal(err)
	}
	_, fdOldParent := commitFiles(t, g, map[string]string{"clash": "upstream file\n"})
	fdOldTree := fdOldParent

	if _, err := g.Run(nil, []string{"checkout", "-q", "-b", "fd-new", "fd-old"}); err != nil {
		t.Fatal(err)
	}
	_, fdNewParent := commitFiles(t, g, map[string]string{"docs/b.txt": "b2\n"})
	fdNewTree := fdNewParent

	v, err := verify.Open(g)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	fdOrig := verify.Change{Base: carryFD.BaseTree, Tree: carryFD.Tree}
	oldChecks, err := v.Carry(fdOrig, fdOldParent, fdOldTree)
	if err != nil {
		t.Fatal(err)
	}
	newChecks, err := v.Carry(fdOrig, fdNewParent, fdNewTree)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(oldChecks, newChecks) {
		t.Fatalf("expected file/directory conflict checks to differ by parent tree ID, got identical: %+v", oldChecks)
	}
	if !checksMentionTree(oldChecks, fdOldParent) {
		t.Fatalf("checksMentionTree must detect oldParent %s in file/directory conflict checks: %+v", fdOldParent, oldChecks)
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

func makeTwoConflictRepo(t *testing.T) git.Repo {
	t.Helper()
	g := initTestRepo(t)
	commitFiles(t, g, map[string]string{
		"a.txt":     "a-base\n",
		"b.txt":     "b-base\n",
		"other.txt": "other1\n",
	})
	if _, err := g.Run(nil, []string{"branch", "upstream"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"checkout", "-q", "upstream"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{
		"a.txt": "a-upstream\n",
		"b.txt": "b-upstream\n",
	})
	if _, err := g.Run(nil, []string{"checkout", "-q", "main"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{"a.txt": "a-fork\n"})
	commitFiles(t, g, map[string]string{"b.txt": "b-fork\n"})
	return g
}

func TestContinueClosePreservesEditsMadeBeforePark(t *testing.T) {
	t.Run("tracked edit", func(t *testing.T) {
		g := makeTwoConflictRepo(t)
		r, err := Sync(g.Dir, "upstream", "sync", SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if r.Outcome != report.NeedsResolver {
			t.Fatalf("got outcome %s, want needs-resolver", r.Outcome)
		}
		n, err := Next(g.Dir, "", "", false, "next")
		if err != nil {
			t.Fatal(err)
		}
		wt := n.Repair.Worktree
		if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a-upstream\na-fork\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		prevHook := beforePark
		beforePark = func(worktree string) {
			if err := os.WriteFile(filepath.Join(worktree, "other.txt"), []byte("late unsaved edit\n"), 0o644); err != nil {
				t.Errorf("write late edit: %v", err)
			}
		}
		defer func() { beforePark = prevHook }()

		cont, err := Continue(g.Dir, "", false)
		if err != nil {
			t.Fatalf("Continue: %v", err)
		}
		if !exists(wt) {
			t.Fatalf("repair worktree %s was deleted despite late tracked edit before park", wt)
		}
		got, err := os.ReadFile(filepath.Join(wt, "other.txt"))
		if err != nil {
			t.Fatalf("read late edit: %v", err)
		}
		if string(got) != "late unsaved edit\n" {
			t.Fatalf("late edit = %q, want %q", string(got), "late unsaved edit\n")
		}
		if !strings.Contains(strings.Join(cont.Summary, "\n"), "Kept "+wt) {
			t.Fatalf("expected Kept summary for %s, got: %v", wt, cont.Summary)
		}
		pool := filepath.Join(g.Dir, ".rebasebot", "wt", cont.Session.ID, poolWorktreeName)
		if exists(pool) {
			t.Fatalf("pool %s should not exist after unsafe park", pool)
		}
	})

	t.Run("staged edit", func(t *testing.T) {
		g := makeTwoConflictRepo(t)
		if _, err := Sync(g.Dir, "upstream", "sync", SyncOptions{}); err != nil {
			t.Fatal(err)
		}
		n, err := Next(g.Dir, "", "", false, "next")
		if err != nil {
			t.Fatal(err)
		}
		wt := n.Repair.Worktree
		if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a-upstream\na-fork\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		prevHook := beforePark
		beforePark = func(worktree string) {
			wg := git.Repo{Dir: worktree}
			if err := os.WriteFile(filepath.Join(worktree, "other.txt"), []byte("staged late edit\n"), 0o644); err != nil {
				t.Errorf("write staged edit: %v", err)
				return
			}
			if _, err := wg.Run(nil, []string{"add", "other.txt"}); err != nil {
				t.Errorf("git add: %v", err)
				return
			}
			if err := os.WriteFile(filepath.Join(worktree, "other.txt"), []byte("other1\n"), 0o644); err != nil {
				t.Errorf("restore disk file: %v", err)
			}
		}
		defer func() { beforePark = prevHook }()

		cont, err := Continue(g.Dir, "", false)
		if err != nil {
			t.Fatalf("Continue: %v", err)
		}
		if !exists(wt) {
			t.Fatalf("repair worktree %s was deleted despite late staged edit before park", wt)
		}
		staged, err := (git.Repo{Dir: wt}).Out("show", ":other.txt")
		if err != nil {
			t.Fatalf("git show :other.txt: %v", err)
		}
		if staged != "staged late edit" {
			t.Fatalf("staged other.txt = %q, want %q", staged, "staged late edit")
		}
		if !strings.Contains(strings.Join(cont.Summary, "\n"), "Kept "+wt) {
			t.Fatalf("expected Kept summary for %s, got: %v", wt, cont.Summary)
		}
	})
}

func TestContinueChmodOnlyMarkerlessConflictStillUnresolved(t *testing.T) {
	g := initTestRepo(t)
	commitFiles(t, g, map[string]string{
		"blob.bin": "\x00\x01\x02base\n",
	})
	if _, err := g.Run(nil, []string{"branch", "upstream"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"checkout", "-q", "upstream"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{
		"blob.bin": "\x00\x01\x02upstream\n",
	})
	if _, err := g.Run(nil, []string{"checkout", "-q", "main"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{
		"blob.bin": "\x00\x01\x02fork\n",
	})

	r, err := Sync(g.Dir, "upstream", "sync", SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Outcome != report.NeedsResolver {
		t.Fatalf("got outcome %s, want needs-resolver", r.Outcome)
	}
	n, err := Next(g.Dir, "", "", false, "next")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(n.Repair.Worktree, "blob.bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Continue(g.Dir, "", false)
	var amb *AmbiguousError
	if !errors.As(err, &amb) || !strings.Contains(amb.Msg, "still conflicted and unchanged") {
		t.Fatalf("expected AmbiguousError for unresolved chmod-only binary conflict, got %v", err)
	}
}

func makeTwoCleanCarryRepo(t *testing.T) (git.Repo, string, string) {
	t.Helper()
	g := initTestRepo(t)
	commitFiles(t, g, map[string]string{"base.txt": "base\n"})
	if _, err := g.Run(nil, []string{"branch", "upstream"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"checkout", "-q", "upstream"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{"up.txt": "up\n"})
	if _, err := g.Run(nil, []string{"checkout", "-q", "main"}); err != nil {
		t.Fatal(err)
	}
	c0, _ := commitFiles(t, g, map[string]string{"c0.txt": "carry 0\n"})
	c1, _ := commitFiles(t, g, map[string]string{"c1.txt": "carry 1\n"})
	return g, c0, c1
}

func TestResumeTamperedFinalTreeRecomputesFresh(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", origin).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v: %s", err, out)
	}
	forgeDir := filepath.Join(origin, local.DirName)

	g, _, c1 := makeTwoCleanCarryRepo(t)
	if _, err := g.Run(nil, []string{"remote", "add", "origin", origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"push", "-q", "origin", "main", "upstream"}); err != nil {
		t.Fatal(err)
	}
	synced, err := Sync(g.Dir, "upstream", "sync", SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantTree0 := synced.Results[0].FinalTree
	ontoTree, err := g.Tree("upstream")
	if err != nil {
		t.Fatal(err)
	}
	if wantTree0 == ontoTree {
		t.Fatal("carry 0 tree unexpectedly equals onto tree")
	}
	if _, err := Publish(g.Dir, "", PublishOptions{To: "origin/sync", Base: "main", ForgeDir: forgeDir}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// Tamper the published manifest on origin so carry 0 claims ontoTree as its FinalTree.
	og := git.Repo{Dir: origin}
	recSHA, err := og.Commit(recordRef("sync"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := og.Run(nil, []string{"cat-file", "blob", recSHA + ":manifest.json"})
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Session.Results[0].FinalTree = ontoTree
	tampered, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	blobOut, err := og.Run(append(tampered, '\n'), []string{"hash-object", "-w", "--stdin"})
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(string(blobOut))
	treeOut, err := og.Run([]byte("100644 blob "+blob+"\tmanifest.json\n"), []string{"mktree"})
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(string(treeOut))
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	}
	commitOut, err := og.RunEnv(commitEnv, []byte("tampered manifest\n"), []string{"commit-tree", tree, "-p", recSHA})
	if err != nil {
		t.Fatal(err)
	}
	newRec := strings.TrimSpace(string(commitOut))
	if _, err := og.Run(nil, []string{"update-ref", recordRef("sync"), newRec}); err != nil {
		t.Fatal(err)
	}

	// Path A: fresh clone resumes tampered manifest (no local provenance), then drops c1.
	other := filepath.Join(root, "other")
	if out, err := exec.Command("git", "clone", "-q", origin, other).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	for _, args := range [][]string{
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := (git.Repo{Dir: other}).Run(nil, args); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := Resume(other, "origin/sync", ResumeOptions{ForgeDir: forgeDir})
	if err != nil {
		t.Fatalf("Resume in fresh clone: %v", err)
	}
	if readProvenance(resumed.Session.Dir) != nil {
		t.Fatalf("expected no local replay provenance after importing manifest")
	}
	dropped, err := Drop(other, "", c1, "drop c1", false, false)
	if err != nil {
		t.Fatalf("Drop after Resume: %v", err)
	}
	if dropped.Results[0].FinalTree != wantTree0 {
		t.Fatalf("Drop reused tampered imported FinalTree %s, want fresh %s", dropped.Results[0].FinalTree, wantTree0)
	}

	// Path B: checkout with a local decision resumes tampered manifest (hits resume.go replayAll).
	if _, err := Drop(g.Dir, "", c1, "local drop", false, false); err != nil {
		t.Fatalf("local Drop: %v", err)
	}
	joined, err := Resume(g.Dir, "origin/sync", ResumeOptions{ForgeDir: forgeDir})
	if err != nil {
		t.Fatalf("Resume with local decision: %v", err)
	}
	if joined.Results[0].FinalTree != wantTree0 {
		t.Fatalf("Resume reused tampered imported FinalTree %s, want fresh %s", joined.Results[0].FinalTree, wantTree0)
	}
}

func TestGitVersionTransitionABAAvoidsStaleReuse(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "git")
	script := "#!/bin/sh\nlast=\"\"\nfor a in \"$@\"; do last=\"$a\"; done\nif [ \"$last\" = \"version\" ] && [ -n \"$REBASEBOT_TEST_GIT_VERSION\" ]; then\n  printf '%s\\n' \"$REBASEBOT_TEST_GIT_VERSION\"\n  exit 0\nfi\nexec " + quote(realGit) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const (
		gitA = "git version 2.99.0-A"
		gitB = "git version 2.99.0-B"
	)
	t.Setenv("REBASEBOT_TEST_GIT_VERSION", gitA)

	g, c0, c1 := makeTwoCleanCarryRepo(t)
	ontoTree, err := g.Tree("upstream")
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: Sync with Git A.
	r1, err := Sync(g.Dir, "upstream", "sync", SyncOptions{})
	if err != nil {
		t.Fatalf("Sync under A: %v", err)
	}
	wantTree0 := r1.Results[0].FinalTree
	if r1.Inputs.GitVersion != gitA {
		t.Fatalf("Inputs.GitVersion = %q, want %q", r1.Inputs.GitVersion, gitA)
	}
	prov := readProvenance(r1.Session.Dir)
	if prov == nil || prov.ReplayGit != gitA || prov.ChecksGit != gitA {
		t.Fatalf("provenance after A = %+v, want ReplayGit/ChecksGit=%q", prov, gitA)
	}

	// Step 2: Repair with Git B. Inputs.GitVersion stays A, but provenance records B.
	t.Setenv("REBASEBOT_TEST_GIT_VERSION", gitB)
	r2, err := Drop(g.Dir, "", c1, "drop under B", false, false)
	if err != nil {
		t.Fatalf("Drop under B: %v", err)
	}
	if r2.Inputs.GitVersion != gitA {
		t.Fatalf("Inputs.GitVersion changed to %q, want %q", r2.Inputs.GitVersion, gitA)
	}
	prov = readProvenance(r2.Session.Dir)
	if prov == nil || prov.ReplayGit != gitB || prov.ChecksGit != gitB {
		t.Fatalf("provenance after B = %+v, want ReplayGit/ChecksGit=%q", prov, gitB)
	}

	// Plant a valid Git-B-provenance canary on carry 0 (wrong FinalTree + canary check).
	// If returning to Git A erroneously trusted Inputs.GitVersion == A, it would reuse this.
	r2.Results[0].FinalTree = ontoTree
	r2.Results[0].Checks = []report.Check{{Name: "canary-from-B", Result: report.Flag, Evidence: "stale from B"}}
	r2.LocalProvenance = &report.LocalProvenance{
		ReplayGit:  gitB,
		ReplayHash: replayDigest(r2, r2.Results),
		ChecksGit:  gitB,
		ChecksHash: checksDigest(r2, r2.Results),
	}
	if err := save(g, r2); err != nil {
		t.Fatalf("save canary: %v", err)
	}

	// Step 3: Return to Git A -> must NOT reuse Git B's results or checks.
	t.Setenv("REBASEBOT_TEST_GIT_VERSION", gitA)
	r3, err := Drop(g.Dir, "", c1, "", true, false)
	if err != nil {
		t.Fatalf("Undo drop under A: %v", err)
	}
	if r3.Results[0].FinalTree != wantTree0 {
		t.Fatalf("A->B->A reused Git B FinalTree %s, want fresh %s", r3.Results[0].FinalTree, wantTree0)
	}
	for _, ch := range r3.Results[0].Checks {
		if ch.Name == "canary-from-B" {
			t.Fatalf("A->B->A reused Git B check: %+v", ch)
		}
	}
	prov = readProvenance(r3.Session.Dir)
	if prov == nil || prov.ReplayGit != gitA || prov.ChecksGit != gitA {
		t.Fatalf("provenance after return to A = %+v, want %q", prov, gitA)
	}

	// Step 4: Last-stop path (stop.go checkAll) must also respect ChecksGit across Git versions.
	r3.Stop = &report.Stop{Mode: report.StopCarry, Target: c0, At: c0}
	r3.Results[0].Checks = []report.Check{{Name: "canary-stop-B", Result: report.Flag, Evidence: "stale stop from B"}}
	r3.LocalProvenance.ChecksGit = gitB
	r3.LocalProvenance.ChecksHash = checksDigest(r3, r3.Results)
	s := &session{g: g, r: r3}
	if err := s.step(0); err != nil {
		t.Fatalf("step(0) under A: %v", err)
	}
	for _, ch := range r3.Results[0].Checks {
		if ch.Name == "canary-stop-B" {
			t.Fatalf("stop.step reused Git B check under Git A: %+v", ch)
		}
	}
	if r3.LocalProvenance.ChecksGit != gitA {
		t.Fatalf("ChecksGit after step under A = %q, want %q", r3.LocalProvenance.ChecksGit, gitA)
	}
}

func TestResumeVerifyDropTamperedReplayedSHARecomputesChecks(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", origin).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v: %s", err, out)
	}
	forgeDir := filepath.Join(origin, local.DirName)

	g, c0, c1 := makeTwoCleanCarryRepo(t)
	if _, err := g.Run(nil, []string{"remote", "add", "origin", origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"push", "-q", "origin", "main", "upstream"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(g.Dir, "upstream", "sync", SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	// Edit carry 1 to a resolution that differs from plain Git's clean replay,
	// so fresh verification flags intent-preserved (differs-from-git).
	n, err := Next(g.Dir, "", c1, false, "edit")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.Repair.Worktree, "c1.txt"), []byte("carry 1 edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cont, err := Continue(g.Dir, "", false)
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	hasDiffersFlag := func(cs []report.Check) bool {
		for _, ch := range cs {
			if ch.Name == verify.CheckIntent && ch.Result == report.Flag && ch.Kind == "differs-from-git" {
				return true
			}
		}
		return false
	}
	if !hasDiffersFlag(cont.Results[1].Checks) {
		t.Fatalf("expected differs-from-git flag on edited carry 1, got %+v", cont.Results[1].Checks)
	}
	if _, err := Publish(g.Dir, "", PublishOptions{To: "origin/sync", Base: "main", ForgeDir: forgeDir}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// Tamper the published manifest on origin so carry 1's ReplayedSHA points to
	// the original carry commit c1 (which passes v.Carry cleanly), while keeping
	// the proposed resolution's ParentTree and FinalTree.
	og := git.Repo{Dir: origin}
	recSHA, err := og.Commit(recordRef("sync"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := og.Run(nil, []string{"cat-file", "blob", recSHA + ":manifest.json"})
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Session.Results[1].ReplayedSHA = c1
	tampered, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	blobOut, err := og.Run(append(tampered, '\n'), []string{"hash-object", "-w", "--stdin"})
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(string(blobOut))
	treeOut, err := og.Run([]byte("100644 blob "+blob+"\tmanifest.json\n"), []string{"mktree"})
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(string(treeOut))
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	}
	commitOut, err := og.RunEnv(commitEnv, []byte("tampered replayed_sha manifest\n"), []string{"commit-tree", tree, "-p", recSHA})
	if err != nil {
		t.Fatal(err)
	}
	newRec := strings.TrimSpace(string(commitOut))
	if _, err := og.Run(nil, []string{"update-ref", recordRef("sync"), newRec}); err != nil {
		t.Fatal(err)
	}

	// Fresh clone: Resume -> Verify -> Drop carry 0.
	other := filepath.Join(root, "other")
	if out, err := exec.Command("git", "clone", "-q", origin, other).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	for _, args := range [][]string{
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := (git.Repo{Dir: other}).Run(nil, args); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := Resume(other, "origin/sync", ResumeOptions{ForgeDir: forgeDir})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	verified, err := Verify(other, "", false)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if prov := readProvenance(resumed.Session.Dir); prov != nil && prov.ChecksGit != "" {
		t.Fatalf("Verify granted reusable ChecksGit %q despite ReplayedSHA/tree mismatch", prov.ChecksGit)
	}
	_ = verified
	dropped, err := Drop(other, "", c0, "drop unrelated carry 0", false, false)
	if err != nil {
		t.Fatalf("Drop after Resume+Verify: %v", err)
	}
	if !hasDiffersFlag(dropped.Results[1].Checks) {
		t.Fatalf("Drop reused mismatched Verify pass instead of flagging differs-from-git on carry 1: %+v", dropped.Results[1].Checks)
	}
}

func TestResumeVerifyUndoDropTamperedBaseTreeReportsDiffersFromGit(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", origin).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v: %s", err, out)
	}
	forgeDir := filepath.Join(origin, local.DirName)

	// Base has y.txt. Upstream adds u.txt.
	// Carry A adds x.txt.
	// Carry B deletes x.txt and modifies y.txt.
	// Carry C restores x.txt with identical content.
	g := initTestRepo(t)
	_, baseTree := commitFiles(t, g, map[string]string{"y.txt": "y1\n"})
	if _, err := g.Run(nil, []string{"branch", "upstream"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"checkout", "-q", "upstream"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{"u.txt": "u1\n"})
	if _, err := g.Run(nil, []string{"checkout", "-q", "main"}); err != nil {
		t.Fatal(err)
	}
	cA, _ := commitFiles(t, g, map[string]string{"x.txt": "x1\n"})
	commitFiles(t, g, map[string]string{"y.txt": "y2\n"}, "x.txt")
	commitFiles(t, g, map[string]string{"x.txt": "x1\n"})

	if _, err := g.Run(nil, []string{"remote", "add", "origin", origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"push", "-q", "origin", "main", "upstream"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(g.Dir, "upstream", "sync", SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drop(g.Dir, "", cA, "drop A", false, false); err != nil {
		t.Fatalf("Drop A: %v", err)
	}
	if _, err := Publish(g.Dir, "", PublishOptions{To: "origin/sync", Base: "main", ForgeDir: forgeDir}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// Tamper carry B's manifest BaseTree to A's parent tree (baseTree), leaving
	// B's SHA and replayed trees intact.
	og := git.Repo{Dir: origin}
	recSHA, err := og.Commit(recordRef("sync"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := og.Run(nil, []string{"cat-file", "blob", recSHA + ":manifest.json"})
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Session.Plan.Carries[1].BaseTree = baseTree
	tampered, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	blobOut, err := og.Run(append(tampered, '\n'), []string{"hash-object", "-w", "--stdin"})
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(string(blobOut))
	treeOut, err := og.Run([]byte("100644 blob "+blob+"\tmanifest.json\n"), []string{"mktree"})
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(string(treeOut))
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	}
	commitOut, err := og.RunEnv(commitEnv, []byte("tampered base_tree manifest\n"), []string{"commit-tree", tree, "-p", recSHA})
	if err != nil {
		t.Fatal(err)
	}
	newRec := strings.TrimSpace(string(commitOut))
	if _, err := og.Run(nil, []string{"update-ref", recordRef("sync"), newRec}); err != nil {
		t.Fatal(err)
	}

	// Fresh clone: Resume -> Verify -> undo Drop A.
	other := filepath.Join(root, "other")
	if out, err := exec.Command("git", "clone", "-q", origin, other).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	for _, args := range [][]string{
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := (git.Repo{Dir: other}).Run(nil, args); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := Resume(other, "origin/sync", ResumeOptions{ForgeDir: forgeDir})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := Verify(other, "", false); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if prov := readProvenance(resumed.Session.Dir); prov != nil && prov.ChecksGit != "" {
		t.Fatalf("Verify granted reusable ChecksGit %q despite tampered plan BaseTree", prov.ChecksGit)
	}
	undone, err := Drop(other, "", cA, "", true, false)
	if err != nil {
		t.Fatalf("Undo Drop A: %v", err)
	}
	found := false
	for _, ch := range undone.Results[1].Checks {
		if ch.Name == verify.CheckIntent && ch.Result == report.Flag && ch.Kind == "differs-from-git" && ch.Path == "x.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected differs-from-git flag on x.txt for carry B after undoing drop A, got %+v", undone.Results[1].Checks)
	}
}

func TestResumeVerifySyncTamperedSourceNewReportsCarryOrigin(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", origin).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v: %s", err, out)
	}
	forgeDir := filepath.Join(origin, local.DirName)

	// Strategy: merge. Fork cherry-picks an upstream addition that upstream
	// later removes, so a fresh sync flags carry-origin/upstream-commit.
	g := initTestRepo(t)
	commitFiles(t, g, map[string]string{"up.txt": "line1\nline2\n"})
	if _, err := g.Run(nil, []string{"branch", "upstream"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, map[string]string{".rebasebot.yaml": "strategy: merge\n"})

	if _, err := g.Run(nil, []string{"checkout", "-q", "upstream"}); err != nil {
		t.Fatal(err)
	}
	upAdd, _ := commitFiles(t, g, map[string]string{"gone.txt": "gone\n"})

	if _, err := g.Run(nil, []string{"checkout", "-q", "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"cherry-pick", upAdd}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"checkout", "-q", "upstream"}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, g, nil, "gone.txt")
	commitFiles(t, g, map[string]string{"later.txt": "later\n"})

	if _, err := g.Run(nil, []string{"checkout", "-q", "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"remote", "add", "origin", origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(nil, []string{"push", "-q", "origin", "main", "upstream"}); err != nil {
		t.Fatal(err)
	}

	hasOriginFlag := func(r *report.Report) bool {
		for _, ch := range r.FinalChecks {
			if ch.Name == report.CheckCarryOrigin && ch.Kind == "upstream-commit" && ch.Result == report.Flag {
				return true
			}
		}
		for _, res := range r.Results {
			for _, ch := range res.Checks {
				if ch.Name == report.CheckCarryOrigin && ch.Kind == "upstream-commit" && ch.Result == report.Flag {
					return true
				}
			}
		}
		return false
	}

	initial, err := Sync(g.Dir, "upstream", "sync", SyncOptions{})
	if err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	if !hasOriginFlag(initial) || initial.Outcome == report.Ready {
		t.Fatalf("expected carry-origin/upstream-commit flag on initial sync, got outcome=%s checks=%+v final=%+v", initial.Outcome, initial.Results, initial.FinalChecks)
	}
	if _, err := Publish(g.Dir, "", PublishOptions{To: "origin/sync", Base: "main", ForgeDir: forgeDir}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// Tamper manifest Plan.SourceNew to Plan.DestTip so Verify sees no authored carries.
	og := git.Repo{Dir: origin}
	recSHA, err := og.Commit(recordRef("sync"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := og.Run(nil, []string{"cat-file", "blob", recSHA + ":manifest.json"})
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Session.Plan.SourceNew = m.Session.Plan.DestTip
	tampered, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	blobOut, err := og.Run(append(tampered, '\n'), []string{"hash-object", "-w", "--stdin"})
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(string(blobOut))
	treeOut, err := og.Run([]byte("100644 blob "+blob+"\tmanifest.json\n"), []string{"mktree"})
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(string(treeOut))
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	}
	commitOut, err := og.RunEnv(commitEnv, []byte("tampered source_new manifest\n"), []string{"commit-tree", tree, "-p", recSHA})
	if err != nil {
		t.Fatal(err)
	}
	newRec := strings.TrimSpace(string(commitOut))
	if _, err := og.Run(nil, []string{"update-ref", recordRef("sync"), newRec}); err != nil {
		t.Fatal(err)
	}

	// Fresh clone: Resume -> Verify -> Sync again with identical inputs.
	other := filepath.Join(root, "other")
	if out, err := exec.Command("git", "clone", "-q", "-b", "main", origin, other).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	otherRepo := git.Repo{Dir: other}
	for _, args := range [][]string{
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"branch", "upstream", "origin/upstream"},
	} {
		if _, err := otherRepo.Run(nil, args); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Resume(other, "origin/sync", ResumeOptions{ForgeDir: forgeDir}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	verified, err := Verify(other, "", false)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if hasOriginFlag(verified) {
		t.Fatalf("expected tampered Plan.SourceNew to hide carry-origin during Verify")
	}
	resynced, err := Sync(other, "upstream", "sync", SyncOptions{})
	if err != nil {
		t.Fatalf("resync after Resume+Verify: %v", err)
	}
	if !hasOriginFlag(resynced) || resynced.Outcome == report.Ready {
		t.Fatalf("resync suppressed carry-origin/upstream-commit flag: outcome=%s checks=%+v final=%+v", resynced.Outcome, resynced.Results, resynced.FinalChecks)
	}
}
