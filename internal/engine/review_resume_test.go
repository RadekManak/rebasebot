package engine_test

import (
	"path/filepath"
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
