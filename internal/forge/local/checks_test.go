package local

import (
	"slices"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func TestChecksListsOtherChecks(t *testing.T) {
	f := &Forge{Dir: t.TempDir()}
	if got, err := f.Checks("abc"); err != nil || got != nil {
		t.Fatalf("no checks: %+v %v", got, err)
	}
	for _, c := range []forge.CheckRun{
		{Name: forge.CheckName, HeadSHA: "abc", Conclusion: forge.Fail},
		{Name: "unit", HeadSHA: "abc", Conclusion: forge.Fail, Summary: "2 failed"},
		{Name: "lint", HeadSHA: "abc", Conclusion: forge.Pass},
		{Name: "unit", HeadSHA: "other", Conclusion: forge.Pass},
	} {
		if err := f.PostCheck(c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.Checks("abc")
	want := []report.PRCheck{
		{Name: "lint", Status: forge.Completed, Conclusion: "success"},
		{Name: "unit", Status: forge.Completed, Conclusion: "failure", Summary: "2 failed"},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("Checks = %+v, %v", got, err)
	}
}
