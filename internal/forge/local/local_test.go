package local

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
)

func bare(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "fork.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dir, _ = filepath.EvalSymlinks(dir)
	return dir
}

func TestURLRoundTrip(t *testing.T) {
	repo, n, err := ParseURL(URL("/srv/a/pull/b.git", 12))
	if err != nil || repo != "/srv/a/pull/b.git" || n != 12 {
		t.Fatalf("%q %d %v", repo, n, err)
	}
	for _, bad := range []string{"https://github.com/o/r/pull/1", "local://rel/pull/1", "local:///x/pull/0", "local:///x/pulls/1"} {
		if _, _, err := ParseURL(bad); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

func TestRepoPath(t *testing.T) {
	repo := bare(t)
	for _, u := range []string{repo, "file://" + repo} {
		if got, ok := RepoPath(u, "/"); !ok || got != repo {
			t.Errorf("RepoPath(%q) = %q %v", u, got, ok)
		}
	}
	rel, _ := filepath.Rel(filepath.Dir(repo), repo)
	if got, ok := RepoPath(rel, filepath.Dir(repo)); !ok || got != repo {
		t.Errorf("relative: %q %v", got, ok)
	}
	for _, u := range []string{"https://github.com/o/r.git", "git@github.com:o/r.git", filepath.Dir(repo)} {
		if _, ok := RepoPath(u, "/"); ok {
			t.Errorf("RepoPath(%q) accepted", u)
		}
	}
}

// PRs and checks land as files with atomic writes. A closed PR refuses
// updates.
func TestForgeFiles(t *testing.T) {
	repo := bare(t)
	f, err := Open(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.Create(forge.PR{HeadRepo: repo, HeadBranch: "rebase", BaseBranch: "main", Title: "t", Body: "b"})
	if err != nil || pr.Number != 1 || pr.URL != "local://"+repo+"/pull/1" || pr.HeadSHA != "" {
		t.Fatalf("%+v %v", pr, err)
	}
	if _, err := os.Stat(filepath.Join(repo, DirName, "pulls", "1.md")); err != nil {
		t.Fatal(err)
	}
	got, err := f.Get(pr.URL)
	if err != nil || got.Title != "t" {
		t.Fatalf("%+v %v", got, err)
	}
	if err := f.SetState(1, forge.Closed); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Update(*got); err == nil || !strings.Contains(err.Error(), "never reopens") {
		t.Fatalf("update of a closed PR: %v", err)
	}
	c := forge.CheckRun{Name: forge.CheckName, HeadSHA: "abc", Conclusion: forge.Pass, Summary: "ok"}
	if err := f.PostCheck(c); err != nil {
		t.Fatal(err)
	}
	if got, err := f.Check("abc", forge.CheckName); err != nil || got.Conclusion != forge.Pass {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := f.Check("def", forge.CheckName); err != nil || got != nil {
		t.Fatalf("%+v %v", got, err)
	}
}
