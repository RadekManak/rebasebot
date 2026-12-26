package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func scratch(t *testing.T) (Repo, func(args ...string) string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir,
			"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com",
			"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	return Repo{Dir: dir}, run
}

// The name of the checked-out branch is the same beside a tag of that name.
func TestBranchBesideATagOfItsName(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	run("commit", "-q", "--allow-empty", "-m", "one")
	run("checkout", "-q", "-b", "team/topic")
	run("tag", "team/topic")
	if got := g.Branch(); got != "team/topic" {
		t.Errorf("on team/topic: %q", got)
	}
	run("checkout", "-q", "--detach")
	if got := g.Branch(); got != "" {
		t.Errorf("detached: %q", got)
	}
}

// A full object ID, with or without ^ steps, resolves once and keeps its
// tree. A ref is read again every time, and a failure is never kept.
func TestTreeKeepsOnlyObjectIDs(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	commit := func(body string) string {
		if err := os.WriteFile(filepath.Join(g.Dir, "f"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", "f")
		run("commit", "-q", "-m", body)
		return run("rev-parse", "HEAD")
	}
	first := commit("one")
	second := commit("two")
	blob := run("rev-parse", "HEAD:f")

	for rev, want := range map[string]string{
		second:       run("rev-parse", second+"^{tree}"),
		second + "^": run("rev-parse", first+"^{tree}"),
		"HEAD":       run("rev-parse", second+"^{tree}"),
	} {
		if got, err := g.Tree(rev); err != nil || got != want {
			t.Fatalf("Tree(%s) = %q, %v; want %q", rev, got, err, want)
		}
	}
	if _, err := g.Tree(blob); err == nil {
		t.Fatalf("Tree(blob %s) succeeded", blob)
	}

	third := commit("three")
	if got, err := g.Tree("HEAD"); err != nil || got != run("rev-parse", third+"^{tree}") {
		t.Fatalf("Tree(HEAD) after a new commit = %q, %v; it kept the old answer", got, err)
	}

	treeMu.Lock()
	_, blobKept := treeCache[[2]string{g.Dir, blob}]
	_, headKept := treeCache[[2]string{g.Dir, "HEAD"}]
	treeMu.Unlock()
	if blobKept || headKept {
		t.Fatalf("cached a failure (%v) or a ref (%v)", blobKept, headKept)
	}

	// With the repository gone, only the kept answers still resolve.
	want := run("rev-parse", second+"^{tree}")
	if err := os.RemoveAll(filepath.Join(g.Dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if got, err := g.Tree(second); err != nil || got != want {
		t.Fatalf("Tree(%s) without the repository = %q, %v; want the kept %q", second, got, err, want)
	}
	if _, err := g.Tree("HEAD"); err == nil {
		t.Fatal("Tree(HEAD) without the repository succeeded")
	}
}

func TestIsObjectID(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("0123456789", 4)
	for s, want := range map[string]bool{
		sha1:                     true,
		strings.Repeat("ab", 32): true,
		sha1[:39]:                false,
		sha1[:39] + "G":          false,
		"A" + sha1[1:]:           false,
		"HEAD":                   false,
		"":                       false,
	} {
		if got := IsObjectID(s); got != want {
			t.Errorf("IsObjectID(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestEntriesParentAndChild(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	if err := os.MkdirAll(filepath.Join(g.Dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.Dir, "a", "b", "file.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a/b/file.txt")
	run("commit", "-q", "-m", "nested")
	tree := run("rev-parse", "HEAD^{tree}")

	got, err := g.Entries(tree, []string{"a", "a/b", "a/b/file.txt", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got["a"], "040000 tree ") {
		t.Errorf("Entries missing parent dir a: %v", got)
	}
	if !strings.HasPrefix(got["a/b"], "040000 tree ") {
		t.Errorf("Entries missing nested dir a/b: %v", got)
	}
	if !strings.HasPrefix(got["a/b/file.txt"], "100644 blob ") {
		t.Errorf("Entries missing file a/b/file.txt: %v", got)
	}
	if _, ok := got["missing"]; ok {
		t.Errorf("Entries unexpectedly included missing: %v", got)
	}

	onlyFile, err := g.Entries(tree, []string{"a/b/file.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(onlyFile) != 1 || !strings.HasPrefix(onlyFile["a/b/file.txt"], "100644 blob ") {
		t.Errorf("Entries for single file returned unexpected map: %v", onlyFile)
	}
}
