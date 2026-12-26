package report

import "testing"

// A report marked up to date before its plan ran still takes the plan's
// verdict, so a plan that fails never comes back as up to date.
func TestDecideNeverKeepsUpToDateOverAPlan(t *testing.T) {
	r := &Report{Outcome: UpToDate, Plan: Plan{Reproduction: Check{Name: "plan-reproduces-dest", Result: Fail}}}
	r.Decide()
	if r.Outcome != NeedsResolver {
		t.Fatalf("outcome %s, want needs-resolver", r.Outcome)
	}
	r = &Report{Outcome: UpToDate}
	r.Decide()
	if r.Outcome != UpToDate {
		t.Fatalf("nothing planned: outcome %s, want up-to-date", r.Outcome)
	}
}

// A replay stopped for review is never ready, but a conflict still
// names itself first, and a stop with no carry yet decides nothing.
func TestDecideKeepsAStoppedReplayOpen(t *testing.T) {
	clean := []Result{{Carry: CarryRef{SHA: "aaaaaaaaaaaaaaaa"}, Outcome: Clean}}
	r := &Report{Command: "replay", Results: clean, Stop: &Stop{Mode: StopAll, At: "aaaaaaaaaaaaaaaa"}}
	r.Decide()
	if r.Outcome != NeedsResolver || r.Reason != "the replay stopped at aaaaaaaaaaaa for review (--stop-at all)" {
		t.Fatalf("stopped: %s (%s)", r.Outcome, r.Reason)
	}
	r = &Report{Command: "replay", Results: clean, Stop: &Stop{Mode: StopCarry, Target: "aaaaaaaaaaaaaaaa"}}
	r.Decide()
	if r.Outcome != Ready {
		t.Fatalf("stop not placed yet: %s (%s)", r.Outcome, r.Reason)
	}
	pending := []Result{{Carry: CarryRef{SHA: "bbbb"}, Outcome: Pending}}
	r = &Report{Command: "replay", Results: pending, Stop: &Stop{Mode: StopConflicts, At: "bbbb"}}
	r.Decide()
	if r.Reason != "1 carry has unresolved conflicts" {
		t.Fatalf("pending stop: %s (%s)", r.Outcome, r.Reason)
	}
}

func TestSome(t *testing.T) {
	for _, c := range []struct {
		n    int
		want string
	}{{2, "a, b and 1 more"}, {3, "a, b, c"}, {4, "a, b, c"}} {
		if got := Some([]string{"a", "b", "c"}, c.n); got != c.want {
			t.Errorf("Some(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}
