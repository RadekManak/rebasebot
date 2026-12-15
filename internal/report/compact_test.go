package report

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCompact(t *testing.T) {
	r := &Report{
		Version: Version, Command: "sync", Outcome: VerificationFailed,
		Inputs: Inputs{DestTip: "d", Onto: "o", OntoArg: "upstream/main", GitVersion: "2.50", MergeOptions: []string{"-Xdiff-algorithm=histogram"}},
		Plan:   Plan{Strategy: "s", Reproduction: Check{Name: "reproduction", Result: Fail}},
		Results: []Result{
			{Outcome: Clean, Checks: []Check{{Result: Flag}, {Result: Flag, Accepted: &Acceptance{}}}},
			{Outcome: Pending, Checks: []Check{{Result: Fail}, {Result: Note}}},
		},
		FinalChecks: []Check{{Result: Fail}, {Result: Pass}},
		Decisions:   []Decision{{ID: "d1", Kind: DecisionResolve}},
		Head:        "h",
	}
	before, _ := json.Marshal(r)
	c := Compact(r)
	if after, _ := json.Marshal(r); string(after) != string(before) {
		t.Fatal("Compact changed the report")
	}
	if c.Plan != nil || c.OpenChecks != 4 || !reflect.DeepEqual(c.Counts, map[CarryOutcome]int{Clean: 1, Pending: 1}) ||
		!reflect.DeepEqual(c.Inputs, CompactInputs{DestTip: "d", Onto: "o", OntoArg: "upstream/main"}) || c.Head != "h" {
		t.Fatalf("compact %+v", c)
	}

	r.Command = "plan"
	if c := Compact(r); c.Plan == nil || c.Plan.Strategy != "s" {
		t.Fatalf("plan compact has plan %+v", c.Plan)
	}
	if c := Compact(&Report{Command: "status"}); c.Counts != nil || c.OpenChecks != 0 {
		t.Fatalf("empty compact %+v", c)
	}
}
