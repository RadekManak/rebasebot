package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// In a linked worktree Git exports GIT_DIR to an alias. A sync, its verify
// command and a repair still work there and leave the caller's index alone.
func TestGitAliasInALinkedWorktree(t *testing.T) {
	t.Parallel()
	r, carry := conflictingFork(t, map[string]string{".rebasebot.yaml": policyYAML("grep -q fork x")})
	wt := filepath.Join(t.TempDir(), "linked")
	r.git("config", "alias.rb", "!"+binary)
	r.git("worktree", "add", "-q", "-b", "work", wt, "main")
	r.dir = wt
	alias := func(want int, args ...string) {
		t.Helper()
		if res := r.run(exec.Command("git", append([]string{"rb"}, args...)...)); res.code != want {
			t.Fatalf("git rb %v: exit %d, want %d\n%s%s", args, res.code, want, res.stdout, res.stderr)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "mine"), []byte("staged work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.git("add", "mine")
	head := r.git("rev-parse", "HEAD")

	alias(2, "sync", "--onto", "upstream", "--no-publish", "--exit-code")
	alias(0, "next")
	if got := r.git("status", "--porcelain"); got != "A  mine" {
		t.Fatalf("next changed the caller's index:\n%s", got)
	}
	rep, _ := r.json("report")
	if err := os.WriteFile(filepath.Join(rep.Repair.Worktree, "x"), []byte(lines("upstream", "fork")), 0o644); err != nil {
		t.Fatal(err)
	}
	alias(0, "continue")
	rep, _ = r.json("report")
	if got := resultFor(t, rep, carry); got.Outcome == report.Pending || rep.Outcome != report.Ready {
		t.Fatalf("after continue: carry %s, outcome %s (%s)", got.Outcome, rep.Outcome, rep.Reason)
	}
	if got := r.git("rev-parse", "HEAD"); got != head || r.git("status", "--porcelain") != "A  mine" {
		t.Fatalf("the caller's worktree is at %s, was at %s:\n%s", got, head, r.git("status", "--porcelain"))
	}
}
