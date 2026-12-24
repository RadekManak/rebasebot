package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A job decides by the report whether the PR may merge, and people go by the
// commands that a refusal prints. These tests say what both have to show.

// rawJob is the unattended sync with the report as a workflow reads it.
func rawJob(f *publishFork) result {
	f.t.Helper()
	return f.clone().cli("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--json", "--exit-code")
}

// retarget points PR n at another base branch, as a person can at any time.
func retarget(f *publishFork, n int, base string) {
	f.t.Helper()
	path := filepath.Join(f.remote, local.DirName, "pulls", fmt.Sprintf("%d.json", n))
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	was := `"base_branch": "main"`
	if !strings.Contains(string(b), was) {
		f.t.Fatalf("PR #%d has no %s:\n%s", n, was, b)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), was, `"base_branch": "`+base+`"`, 1)), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// The sync was planned and verified for main, so its PR goes there. One that a
// person moved to another branch is theirs.
func TestAPRMovedToAnotherBranchGetsASuccessor(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	f.sync()
	f.git("branch", "release", "main")
	f.git("push", "-q", "origin", "release")
	retarget(f, 1, "release")
	moved := f.pr(1)
	f.advanceUpstream()
	for _, want := range []struct{ publish, pr string }{{"pushed", "created"}, {"unchanged", "unchanged"}} {
		rep, code := f.job()
		if code != 0 || rep.Publish == nil || rep.Publish.PR == nil {
			t.Fatalf("the job: exit %d %s", code, rep.Reason)
		}
		if got := rep.Publish; got.Action != want.publish || got.PR.Number != 2 || got.PR.Action != want.pr || f.pr(2).BaseBranch != "main" {
			t.Errorf("%s, PR #%d into %s is %s; want PR #2 into main %s", got.Action, got.PR.Number, f.pr(got.PR.Number).BaseBranch, got.PR.Action, want.pr)
		}
	}
	if pr := f.pr(1); pr.Body != moved.Body || pr.Title != moved.Title || pr.State != moved.State || pr.BaseBranch != "release" {
		t.Errorf("the job changed PR #1: %+v", pr)
	}
}

// The same, with work on the branch. The printed commands bring it into a PR
// into main, or end it.
func TestWorkOnAPRMovedToAnotherBranchNeedsAPerson(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	f.sync()
	f.pushWork("Fix the notes", "fix")
	f.git("branch", "release", "main")
	f.git("push", "-q", "origin", "release")
	retarget(f, 1, "release")
	f.advanceUpstream()
	before := f.remoteState()
	rep, _ := f.job()
	if rep.Outcome != report.NeedsResolver || len(rep.NextActions) == 0 || f.remoteState() != before {
		t.Fatalf("the job: %s: %s", rep.Outcome, rep.Reason)
	}
	for _, want := range []string{"no PR into main is open", rep.NextActions[0].Command} {
		if !strings.Contains(rep.Reason, want) {
			t.Errorf("the reason does not say %q: %s", want, rep.Reason)
		}
	}
	p := f.clone()
	if rep, code := p.json(strings.Fields(strings.TrimPrefix(rep.NextActions[0].Command, "rebasebot "))...); code != 0 || rep.Publication == nil || rep.Publication.Base != "main" {
		t.Errorf("resume: exit %d %s", code, rep.Reason)
	}
	f.git("push", "-q", "origin", "--delete", "rebase-main")
	if rep, code := f.job(); code != 0 || rep.Publish.Action != "pushed" || rep.Publish.PR.Number != 2 {
		t.Errorf("the job without the branch: exit %d %s %+v", code, rep.Reason, rep.Publish)
	}
}

// Somebody opens a PR of their own from the sync branch into another branch.
// The PR into main still belongs to rebasebot and still needs its syncs.
func TestAPRIntoAnotherBranchDoesNotHideTheOneIntoMain(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	f.sync()
	f.git("branch", "release", "main")
	f.git("push", "-q", "origin", "release")
	lf, err := local.Open(f.remote, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lf.Create(forge.PR{HeadRepo: lf.Repo, HeadBranch: "rebase-main", BaseBranch: "release", Title: "Take the sync into release", Body: "by hand"}); err != nil {
		t.Fatal(err)
	}
	f.advanceUpstream()
	rep, code := f.job()
	if code != 0 || rep.Publish == nil || rep.Publish.PR == nil {
		t.Fatalf("the job: exit %d %s", code, rep.Reason)
	}
	if rep.Publish.PR.Number != 1 || rep.Publish.Action != "pushed" {
		t.Errorf("PR #%d is %s: %v; want PR #1 pushed", rep.Publish.PR.Number, rep.Publish.Action, rep.Summary)
	}
}

// A sync fails, so publish leaves out the session from before it and prints
// commands. The first one publishes the work that the session holds. A new sync
// can lack it, and says so.
func TestARefusedPublishPrintsHowToPublishTheSessionFirst(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		work func(f *publishFork, ann func(args ...string) (report.Report, int))
	}{
		{"decided after a resume of the job's PR", func(f *publishFork, ann func(args ...string) (report.Report, int)) {
			ann("resume", f.url)
			if rep, code := ann("drop", f.third, "--reason", "nobody uses it"); code != 0 {
				f.t.Fatalf("drop: exit %d %s", code, rep.Reason)
			}
		}},
		{"excluded in the sync", func(f *publishFork, ann func(args ...string) (report.Report, int)) {
			if rep, code := ann("sync", "--onto", "origin/upstream", "--no-publish", "--exclude-commits", f.third, "--reason", "nobody uses it"); code != 0 {
				f.t.Fatalf("sync: exit %d %s", code, rep.Reason)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := prFork(t, true)
			f.sync()
			p := f.clone()
			// The job and the person have identities of their own.
			ann := func(args ...string) (report.Report, int) {
				t.Helper()
				var rep report.Report
				res := p.cliEnv([]string{"GIT_COMMITTER_NAME=Ann", "GIT_COMMITTER_EMAIL=ann@example.com"}, append(args, "--json", "--full")...)
				decodeOne(t, args, res, &rep)
				return rep, res.code
			}
			c.work(f, ann)
			if rep, code := ann("sync", "--onto", "origin/gone", "--no-publish"); code != 1 {
				t.Fatalf("a sync onto a branch that is gone: exit %d %s", code, rep.Reason)
			}
			to := []string{"publish", "--to", "origin/rebase-main", "--base", "main"}
			rep, code := ann(to...)
			if code != 1 || len(rep.NextActions) == 0 {
				t.Fatalf("publish: exit %d %s; want a refusal with commands", code, rep.Reason)
			}
			for _, a := range rep.NextActions {
				if strings.HasPrefix(a.Command, "rebasebot sync ") && !strings.Contains(a.Description, "start over") {
					t.Errorf("%s: %q does not say that it starts over", a.Command, a.Description)
				}
			}
			first := rep.NextActions[0].Command
			if pub, code := ann(strings.Fields(strings.TrimPrefix(first, "rebasebot "))...); code != 0 || pub.Publish == nil || pub.Publish.Action != "pushed" || countDecisions(pub, report.DecisionDrop, report.DecisionActive) != 1 {
				t.Errorf("%s: exit %d %s, %+v with decisions %+v; want the work of the session published", first, code, pub.Reason, pub.Publish, pub.Decisions)
			}
		})
	}
}
