package engine_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// savedResolutions checks that every resolution's ref still holds the tree
// the decision records.
func savedResolutions(t *testing.T, dir string, r *report.Report) {
	t.Helper()
	for _, d := range r.Decisions {
		if d.Kind != report.DecisionResolve {
			continue
		}
		got, err := try(dir, nil, "rev-parse", d.Saved+"^{tree}")
		if err != nil || strings.TrimSpace(got) != d.Tree {
			t.Errorf("%s (%s) records tree %.12s, and its ref %s holds %.12s", d.ID, d.Status, d.Tree, d.Saved, got)
		}
	}
}

// Two checkouts of a PR work on different carries. One publishes, and the
// other resumes. What the other had resolved must stay in the repository,
// also when the published change made it stale.
func TestResumeKeepsLocalResolutions(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	published(t, dir)
	other := filepath.Join(filepath.Dir(dir), "other")
	run(t, filepath.Dir(dir), nil, "clone", "-q", "origin.git", "other")
	again := func(dir string, carry int, edits map[int]string) *report.Report {
		t.Helper()
		r := must(t, dir, "verify")
		n, err := engine.Next(dir, "", r.Results[carry].Carry.SHA, false, "edit")
		if err != nil {
			t.Fatal(err)
		}
		write(t, n, edits)
		return must(t, dir, "continue")
	}
	const five, work = "upstream five\nfork five", "an hour of work"
	must(t, other, "resume")
	again(other, 0, map[int]string{5: five, 30: "the other checkout's thirty"})
	must(t, other, "publish")

	savedResolutions(t, dir, again(dir, 2, map[int]string{5: five, 30: work}))
	r := must(t, dir, "resume")
	savedResolutions(t, dir, r)
	must(t, dir, "next", "--reset")
	run(t, dir, nil, "reflog", "expire", "--expire=now", "--all")
	run(t, dir, nil, "prune", "--expire=now")
	if !keeps(t, dir, work) {
		t.Error("no ref, worktree or backup holds the resolution made here")
	}
}

// A person undoes a drop that the PR still has. Before they publish that,
// someone else publishes, so they are told to resume. The undo must stay,
// or resume must say that it went.
func TestResumeKeepsAnUndoneDrop(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	published(t, dir)
	carries := must(t, dir, "verify").Results
	must(t, dir, "drop", carries[1].Carry.SHA)
	must(t, dir, "publish")
	other := checkout(t, dir, "other")
	must(t, other, "resume")
	must(t, other, "drop", carries[2].Carry.SHA)
	must(t, other, "publish")

	must(t, dir, "undrop", carries[1].Carry.SHA)
	if _, err := command(dir, "publish"); err == nil {
		t.Fatal("publish replaced the other checkout's revision")
	}
	r := must(t, dir, "resume")
	for _, d := range r.Decisions {
		if d.Kind == report.DecisionDrop && d.Carry == carries[1].Carry.SHA && d.Status == report.DecisionActive {
			t.Errorf("the undone drop %s applies again, and resume says only %q", d.ID, r.Summary)
		}
	}
}

// A session's ID depends on its commits and on the name given for the
// upstream. Work saved under another ID still belongs to the same branch.
func TestResumeKeepsDecisionsOfAnotherSessionID(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	published(t, dir)
	other := checkout(t, dir, "other")
	carries := must(t, dir, "verify").Results
	kept := func(dir, carry string) {
		t.Helper()
		was := must(t, dir, "drop", carry)
		r := must(t, dir, "resume")
		if r.Session.ID == was.Session.ID {
			t.Fatal("the session ID did not change")
		}
		if !slices.ContainsFunc(r.Decisions, func(d report.Decision) bool {
			return d.Kind == report.DecisionDrop && d.Carry == carry && d.Status == report.DecisionActive
		}) {
			t.Errorf("resume lost the local drop and says only %q", r.Summary)
		}
	}
	// A session that was never published, on the same commits.
	if _, err := engine.Sync(other, "origin/upstream", "sync", engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	kept(other, carries[2].Carry.SHA)
	// A published session that somebody else has replaced since.
	newerUpstream(t, other)
	must(t, other, "sync")
	resolveFive(t, must(t, other, "next"))
	must(t, other, "continue")
	must(t, other, "publish")
	kept(dir, carries[1].Carry.SHA)
}
