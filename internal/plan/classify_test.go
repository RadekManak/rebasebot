package plan

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// subjects.recovered gets the merge, the upstream the plan is onto and
// the destination tip, every field Parse told the author it could use.
func TestClassifyRendersRecoveredSubjectsWithEveryRef(t *testing.T) {
	merge, onto, dest := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	pol, err := policy.Parse([]byte("subjects:\n  recovered: 'UPSTREAM: <carry>: recover {{.Merge.Short}} onto {{.Onto.Short}} ({{.Onto.SHA}}) from {{.Dest.Short}}'\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := report.Plan{SourceNew: onto, DestTip: dest, Carries: []report.Carry{
		{SHA: merge, Subject: "changes made in merge", Kind: report.KindRecovered},
		{SHA: strings.Repeat("4", 40), Subject: "Fork tweak"},
	}}
	if err := Classify(git.Repo{}, &p, pol); err != nil {
		t.Fatal(err)
	}
	want := "UPSTREAM: <carry>: recover 111111111111 onto 222222222222 (" + onto + ") from 333333333333"
	if got := p.Carries[0].Subject; got != want {
		t.Fatalf("recovered subject %q, want %q", got, want)
	}
	if got := p.Carries[1].Subject; got != "Fork tweak" {
		t.Fatalf("a commit's own subject changed to %q", got)
	}
}
