package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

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
