package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// A job that syncs in one step and publishes in the next leaves a PR alone
// that a person repaired or paused since, as sync --to does: its session
// never read that PR. A resume brings the session up to date with it, and
// then publish goes ahead.
func TestPublishOfASessionThatNeverReadThePR(t *testing.T) {
	t.Parallel()
	for _, held := range []string{"repaired", "paused"} {
		t.Run(held, func(t *testing.T) {
			t.Parallel()
			f := newPublishFork(t)
			var want string
			if held == "repaired" {
				f, _, _ = resolvedPR(t)
				want = "holds resolver work"
			} else {
				f.commit("pause label", map[string]string{".rebasebot.yaml": lines("pr: {pause-labels: [hold]}")})
				f.git("push", "-q", "origin", "main")
				f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
				f.label(1, "hold")
				want = "carries the pause label hold"
			}
			f.advanceUpstream()
			before := f.remoteState()

			job := f.clone()
			job.json("sync", "--onto", "origin/upstream", "--no-publish")
			rep, code := job.json("publish", "--to", "origin/rebase-main")
			if code != 0 || f.remoteState() != before || !strings.Contains(strings.Join(rep.Summary, " "), want) {
				t.Fatalf("publish: exit %d publish %+v summary %q, remote changed: %v", code, rep.Publish, rep.Summary, f.remoteState() != before)
			}
			if held == "paused" && rep.Outcome != report.Paused {
				t.Errorf("outcome %s", rep.Outcome)
			}

			person := f.clone()
			person.json("resume", f.url, "--onto", "origin/upstream")
			if rep, _ := person.json("publish"); rep.Publish == nil || rep.Publish.Action != "pushed" {
				t.Errorf("publish after resume: %+v %q", rep.Publish, rep.Summary)
			}
		})
	}
}
