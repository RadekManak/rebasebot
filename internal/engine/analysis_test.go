package engine

import (
	"reflect"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Each finding goes to one group, in order: its carry, the preparation
// step that wrote it, or the rest of the final tree. How the tool worked
// is no finding, and accepting a flag asks nothing new.
func TestTriageGroups(t *testing.T) {
	sha := func(c string) string { return strings.Repeat(c, 40) }
	regen := report.Prep{Name: report.GroupRegenerate, Commit: sha("c"), Subject: "regenerate"}
	r := &report.Report{Preparation: []report.Prep{regen}, Results: []report.Result{
		{Carry: report.CarryRef{SHA: sha("a"), Subject: "first"}, Checks: []report.Check{{Name: "context", Result: report.Note, Evidence: "how it worked"}, {Name: "fine", Result: report.Pass}}},
		{Carry: report.CarryRef{SHA: sha("b"), Subject: "second"}, Checks: []report.Check{
			{Name: "intent-preserved", ID: "f1", Result: report.Flag, Path: "x"},
			{Name: report.CheckAnalysis, Kind: "reach", ID: "n1", Result: report.Note}}},
	}, FinalChecks: []report.Check{
		{Name: "dropped-lines", Result: report.Flag, Paths: []string{"p", "q"}},
		{Name: "undeclared-output", Result: report.Flag, Evidence: "wrote y" + prepTag(regen)},
		{Name: "verify", Command: "make test", Result: report.Fail, Evidence: "exited 1"},
	}}
	groups := func() (out [][]string) {
		for _, q := range triageGroups(r) {
			g := []string{q.Group}
			for _, f := range q.Findings {
				g = append(g, f.Check)
			}
			out = append(out, g)
		}
		return out
	}
	want := [][]string{{sha("b"), "intent-preserved", "analysis"}, {"regenerate", "undeclared-output"}, {"final", "dropped-lines", "verify"}}
	if got := groups(); !reflect.DeepEqual(got, want) {
		t.Errorf("groups %v, want %v", got, want)
	}
	if got := triageGroups(r)[2].Findings[0].Paths; !reflect.DeepEqual(got, []string{"p", "q"}) {
		t.Errorf("paths %v", got)
	}
	before := triageGroups(r)
	r.Results[1].Checks[0].Accepted = &report.Acceptance{Reason: "fine"}
	if !reflect.DeepEqual(triageGroups(r), before) {
		t.Error("accepting a flag changes the question")
	}
}
