package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Dropping a carry that is dropped already changes nothing and offers the
// undo. Only the preview describes the carry too.
func TestDropOfADroppedCarry(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	if rep, code := f.json("drop", f.third, "--reason", "not needed"); code == 1 || len(rep.Decisions) != 1 {
		t.Fatalf("drop exit %d, decisions %+v", code, rep.Decisions)
	}
	for _, c := range []struct {
		args  []string
		focus bool
	}{
		{[]string{"drop", f.third}, true},
		{[]string{"drop", f.third, "--reason", "again", "--dry-run"}, true},
		{[]string{"drop", f.third, "--reason", "again"}, false},
	} {
		rep, code := f.json(c.args...)
		if code == 1 || !slices.Contains(rep.Summary, f.third[:12]+" is already dropped in this sync. Nothing changed.") {
			t.Errorf("%v exit %d: %q", c.args, code, rep.Summary)
		}
		if len(rep.NextActions) != 1 || rep.NextActions[0].Command != "rebasebot drop --undo "+f.third[:12] {
			t.Errorf("%v offers %+v, want the undo", c.args, rep.NextActions)
		}
		if (rep.Focus != nil) != c.focus || len(rep.Decisions) != 1 || rep.Decisions[0].Reason != "not needed" {
			t.Errorf("%v focus %+v, decisions %+v", c.args, rep.Focus, rep.Decisions)
		}
	}
}

// A carry that --exclude-commits names more than once is dropped once.
func TestExcludeCommitsNamesACarryTwice(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	rep, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exclude-commits", strings.Join([]string{f.first[:8], f.first, f.first[:12]}, ","), "--reason", "Replaced upstream")
	if code != 0 || len(rep.Decisions) != 1 || rep.Decisions[0].Kind != report.DecisionDrop || rep.Decisions[0].Carry != f.first {
		t.Fatalf("exit %d decisions %+v, want one drop", code, rep.Decisions)
	}
	if !slices.Equal(rep.Inputs.ExcludeCommits, []string{f.first}) {
		t.Fatalf("excluded %v", rep.Inputs.ExcludeCommits)
	}
}
