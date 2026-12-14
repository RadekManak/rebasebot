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
