package github

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
)

// Checks reads every external check run and commit status on a head,
// across pages, and leaves out rebasebot's own check.
func TestChecksReadsExternalCI(t *testing.T) {
	s := fake(t)
	s.PerPage = 1
	f := open(t, "acme/fork")
	if err := f.PostCheck(forge.CheckRun{Name: forge.CheckName, HeadSHA: "aaa111", Conclusion: forge.Fail, Summary: "1 pending"}); err != nil {
		t.Fatal(err)
	}
	s.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "unit", HeadSHA: "aaa111", Conclusion: "failure", Title: "3 tests failed",
		Summary: "long\ntext", DetailsURL: "https://ci.example/unit/1"})
	s.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "e2e", HeadSHA: "aaa111", Status: "in_progress"})
	s.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "lint", HeadSHA: "aaa111", Conclusion: "success", Summary: "clean\nmore"})
	s.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "other-head", HeadSHA: "bbb222", Conclusion: "failure"})
	s.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: "aaa111", Context: "ci/prow/images", State: "pending", Description: "Job triggered."})
	s.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: "aaa111", Context: "ci/prow/verify", State: "error", TargetURL: "https://prow.example/verify"})
	s.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: "aaa111", Context: forge.CheckName, State: "failure"})

	got, err := f.Checks("aaa111")
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.CICheck{
		{Name: "unit", Status: "completed", Conclusion: "failure", Summary: "3 tests failed", URL: "https://ci.example/unit/1"},
		{Name: "e2e", Status: "in_progress"},
		{Name: "lint", Status: "completed", Conclusion: "success", Summary: "clean"},
		{Name: "ci/prow/images", Status: "pending", Summary: "Job triggered."},
		{Name: "ci/prow/verify", Status: "completed", Conclusion: "error", URL: "https://prow.example/verify"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Checks =\n%+v\nwant\n%+v", got, want)
	}
	if !slices.ContainsFunc(s.Requests(), func(r githubtest.Request) bool {
		return strings.Contains(r.Path, "check-runs") && strings.Contains(r.Path, "page=3")
	}) {
		t.Fatal("did not follow the check runs' Link header")
	}
}

// A token that cannot read check runs still gets the commit statuses.
func TestChecksWithoutChecksRead(t *testing.T) {
	s := fake(t)
	s.ChecksReadForbidden = true
	f := open(t, "acme/fork")
	s.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: "aaa111", Context: "ci/prow/unit", State: "failure", Description: "failed"})
	got, err := f.Checks("aaa111")
	if err != nil || len(got) != 1 || got[0].Name != "ci/prow/unit" || got[0].Conclusion != "failure" {
		t.Fatalf("Checks = %+v, %v", got, err)
	}
}
