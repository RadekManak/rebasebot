package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// refusesWorktree runs next --reset, which would back up and remove the
// worktree at wt, and wants the refusal why, with the worktree untouched.
func (r *repo) refusesWorktree(wt, carry, why string) {
	r.t.Helper()
	r.write(filepath.Join(wt, "mine"), lines("someone else's work"))
	res := r.cli("next", carry, "--reset")
	if want := wt + " " + why + ", so rebasebot leaves it alone; nothing changed"; res.code != 1 || !strings.Contains(res.stdout+res.stderr, want) {
		r.t.Fatalf("exit %d, want %q:\n%s%s", res.code, want, res.stdout, res.stderr)
	}
	if r.read(filepath.Join(wt, "mine")) != lines("someone else's work") {
		r.t.Fatal("the worktree was touched")
	}
	if refs := r.git("for-each-ref", "refs/rebasebot/backup/"); refs != "" {
		r.t.Fatalf("the refusal wrote %s", refs)
	}
}

// A worktree at the path of a repair is this session's only when its HEAD
// descends from both sides of the sync. next --reset leaves any other alone.
func TestLeftoverWorktreeMustHoldAReplayCommit(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	wt := filepath.Join(f.dir, ".rebasebot", "wt", rep.Session.ID, f.first[:12])
	dest, onto := f.git("rev-parse", "main"), f.git("rev-parse", "upstream")
	child := func(parents ...string) string {
		args := []string{"commit-tree", "-m", "mine", "main^{tree}"}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		return f.git(args...)
	}
	for _, c := range []struct{ head, why string }{
		{dest, "which is not a replay commit of this session"},
		{onto, "which is not a replay commit of this session"},
		{child(onto), "which does not descend from destination " + dest[:12]},
		{child(dest), "which does not descend from upstream " + onto[:12]},
	} {
		f.git("worktree", "add", "-q", "--detach", wt, c.head)
		f.refusesWorktree(wt, f.first, "is checked out at "+c.head[:12]+", "+c.why)
		f.git("worktree", "remove", "--force", wt)
	}
	f.git("worktree", "add", "-q", "-b", "mine", wt, child(dest, onto))
	f.refusesWorktree(wt, f.first, "is checked out on branch mine")

	f.git("-C", wt, "checkout", "-q", "--detach")
	if res := f.cli("next", f.first, "--reset"); res.code != 0 {
		t.Fatalf("next over a leftover of this session exit %d:\n%s%s", res.code, res.stdout, res.stderr)
	}
	ref := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
	if exists(filepath.Join(wt, "mine")) || ref == "" || f.git("show", ref+":mine") != "someone else's work" {
		t.Fatalf("backup %q lacks the file of the leftover", ref)
	}
}

// The merge of strategy: merge is repaired on upstream itself, so its
// worktree needs to descend from upstream only.
func TestLeftoverMergeWorktreeMustDescendFromUpstream(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.git("checkout", "-q", "--", "notes")
	f.commit("Merge downstream as one change", map[string]string{".rebasebot.yaml": "strategy: merge\n"})
	rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	carry := rep.Results[0].Carry.SHA
	wt := filepath.Join(f.dir, ".rebasebot", "wt", rep.Session.ID, carry[:12])
	dest, onto := f.git("rev-parse", "main"), f.git("rev-parse", "upstream")

	f.git("worktree", "add", "-q", "--detach", wt, dest)
	f.refusesWorktree(wt, carry, "is checked out at "+dest[:12]+", which does not descend from upstream "+onto[:12])

	f.git("-C", wt, "checkout", "-q", "--detach", onto)
	if res := f.cli("next", carry, "--reset"); res.code != 0 || exists(filepath.Join(wt, "mine")) {
		t.Fatalf("next over a leftover of this session exit %d:\n%s%s", res.code, res.stdout, res.stderr)
	}
}

// The open repair's worktree is not this session's either once its HEAD left
// the commit that next started it at, or Git no longer has it.
func TestOpenRepairMustDescendFromItsStart(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt, start := opened.Repair.Worktree, opened.Repair.Start
	onto := f.git("rev-parse", "upstream")

	f.git("-C", wt, "checkout", "-q", "--force", "--detach", onto)
	f.refusesWorktree(wt, f.first, "is checked out at "+onto[:12]+", which does not descend from "+start[:12])
	f.git("-C", wt, "symbolic-ref", "HEAD", "refs/heads/none")
	f.refusesWorktree(wt, f.first, "has no readable HEAD")
	f.git("worktree", "remove", "--force", wt)
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	f.refusesWorktree(wt, f.first, "is not a worktree of this repository")
}
