package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
)

func TestWorktreeOthersMatchesGit(t *testing.T) {
	dir := t.TempDir()
	g := git.Repo{Dir: dir}
	mustRun := func(args ...string) {
		t.Helper()
		if _, err := g.Run(nil, args); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	mustRun("init", "-q")
	mustRun("config", "user.name", "Test")
	mustRun("config", "user.email", "test@example.com")

	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "a\n")
	write("sub/b.txt", "b\n")
	write(".gitignore", "*.ignored\n")
	mustRun("add", "a.txt", "sub/b.txt", ".gitignore")
	mustRun("commit", "-q", "-m", "init")

	check := func(name string, wantFast bool) {
		t.Helper()
		stageOut, err := g.Run(nil, []string{"ls-files", "-z", "--stage"})
		if err != nil {
			t.Fatal(err)
		}
		si := parseStageIndex(stageOut)
		diskFiles, walkOK := walkWorktreeFiles(dir)
		fast := allFilesTracked(si, diskFiles, walkOK)
		if fast != wantFast {
			t.Fatalf("%s: allFilesTracked=%v want %v", name, fast, wantFast)
		}
		got, err := worktreeOthers(g, si, diskFiles, walkOK)
		if err != nil {
			t.Fatalf("%s: worktreeOthers: %v", name, err)
		}
		want, err := g.Run(nil, []string{"ls-files", "-z", "--others"})
		if err != nil {
			t.Fatalf("%s: git ls-files --others: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: mismatch got=%q want=%q", name, got, want)
		}
	}

	// 1. Clean worktree takes fast path.
	check("clean", true)

	// 2. Modified and deleted tracked files still take fast path.
	write("a.txt", "changed\n")
	if err := os.Remove(filepath.Join(dir, "sub", "b.txt")); err != nil {
		t.Fatal(err)
	}
	check("modified-and-deleted", true)

	// 3. Empty untracked directory still has zero untracked files.
	if err := os.MkdirAll(filepath.Join(dir, "empty-dir", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	check("empty-dir", true)

	// 4. Untracked file triggers fallback and matches git.
	write("untracked.txt", "u\n")
	check("untracked-file", false)
	if err := os.Remove(filepath.Join(dir, "untracked.txt")); err != nil {
		t.Fatal(err)
	}

	// 5. Ignored file triggers fallback and matches git.
	write("foo.ignored", "ign\n")
	check("ignored-file", false)
	if err := os.Remove(filepath.Join(dir, "foo.ignored")); err != nil {
		t.Fatal(err)
	}

	// 6. Untracked symlink to existing dir triggers fallback and matches git.
	if err := os.Symlink(filepath.Join(dir, "sub"), filepath.Join(dir, "symdir")); err != nil {
		t.Fatal(err)
	}
	check("untracked-symlink-dir", false)
	if err := os.Remove(filepath.Join(dir, "symdir")); err != nil {
		t.Fatal(err)
	}

	// 7. Nested git repo triggers fallback and matches git.
	nested := filepath.Join(dir, "nested-repo")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := (git.Repo{Dir: nested}).Run(nil, []string{"init", "-q"}); err != nil {
		t.Fatal(err)
	}
	check("nested-git-repo", false)
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	check("clean-again", true)
}
