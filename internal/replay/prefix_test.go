package replay

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func runGitTest(t *testing.T, g git.Repo, args ...string) string {
	t.Helper()
	out, err := g.RunEnv([]string{"GIT_CONFIG_GLOBAL=" + os.DevNull}, nil,
		append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...))
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func TestRunWithPrefixMatchesFullRun(t *testing.T) {
	t.Parallel()
	g := git.Repo{Dir: t.TempDir()}
	runGitTest(t, g, "init", "-q", "-b", "main")
	writeCommit := func(msg string, files map[string]string) (sha, baseTree, tree string) {
		t.Helper()
		baseTree, _ = g.Tree("HEAD")
		for p, c := range files {
			full := filepath.Join(g.Dir, p)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitTest(t, g, "add", p)
		}
		runGitTest(t, g, "commit", "-q", "-m", msg)
		sha = runGitTest(t, g, "rev-parse", "HEAD")
		tree, err := g.Tree(sha)
		if err != nil {
			t.Fatal(err)
		}
		return sha, baseTree, tree
	}

	writeCommit("base", map[string]string{"a.txt": "a1\n", "b.txt": "b1\n", "c.txt": "c1\n"})
	runGitTest(t, g, "branch", "upstream")

	s1, b1, t1 := writeCommit("carry 1", map[string]string{"a.txt": "a2\n"})
	s2, b2, t2 := writeCommit("carry 2", map[string]string{"b.txt": "b-fork\n"})
	s3, b3, t3 := writeCommit("carry 3", map[string]string{"b.txt": "b-fork-2\n", "c.txt": "c2\n"})
	s4, b4, t4 := writeCommit("carry 4", map[string]string{"c.txt": "c3\n"})

	runGitTest(t, g, "checkout", "-q", "upstream")
	ontoSHA, _, ontoTree := writeCommit("upstream", map[string]string{"b.txt": "b-up\n"})
	_ = ontoSHA

	carries := []report.Carry{
		{SHA: s1, Subject: "carry 1", BaseTree: b1, Tree: t1},
		{SHA: s2, Subject: "carry 2", BaseTree: b2, Tree: t2},
		{SHA: s3, Subject: "carry 3", BaseTree: b3, Tree: t3},
		{SHA: s4, Subject: "carry 4", BaseTree: b4, Tree: t4},
	}
	labels := func(i int) Labels {
		return Labels{Ours: "upstream", Base: "base", Theirs: carries[i].Subject}
	}

	// Initial run: carry 1 clean, carry 2 pending (conflict on b.txt),
	// carry 3 blocked by carry 2 and propagates blocker to c.txt, carry 4 blocked by carry 2 via c.txt.
	prev, err := Run(g, ontoTree, carries, nil, policy.Policy{}, nil, labels)
	if err != nil {
		t.Fatal(err)
	}
	if prev[1].Outcome != report.Pending || len(prev[2].BlockedBy) != 1 || len(prev[3].BlockedBy) != 1 {
		t.Fatalf("unexpected initial results: %+v", prev)
	}

	// Simulate resolving carry 3 (index 2) while keeping prefix 0..1 (clean + pending).
	fix := func(i int, parent string) Fix {
		if i == 2 {
			return Fix{Tree: prev[1].FinalTree, Evidence: "resolved"}
		}
		return Fix{}
	}
	want, err := Run(g, ontoTree, carries, fix, policy.Policy{}, nil, labels)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RunWithPrefix(g, ontoTree, carries, fix, policy.Policy{}, nil, labels, prev)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RunWithPrefix mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Reusing the full prefix (no changes) must also match identically.
	gotAll, err := RunWithPrefix(g, ontoTree, carries, fix, policy.Policy{}, nil, labels, want)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotAll, want) {
		t.Fatalf("full prefix reuse mismatch:\ngot:  %+v\nwant: %+v", gotAll, want)
	}
}
