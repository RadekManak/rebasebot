package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// decide drops a carry in p, which has no other decision then.
func decide(f *publishFork, p *repo) {
	f.t.Helper()
	if rep, code := p.json("drop", f.third, "--reason", "nobody uses it"); code != 0 {
		f.t.Fatalf("drop: exit %d %s", code, rep.Reason)
	}
}

// first saves decisions in a new clone, for a branch that has no PR yet.
func first(f *publishFork) *repo {
	f.t.Helper()
	p := f.clone()
	if rep, code := p.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 {
		f.t.Fatalf("sync: exit %d %s", code, rep.Reason)
	}
	decide(f, p)
	return p
}

// resumed takes the job's PR over into a new clone and decides something
// there, after end closed or merged that PR.
func resumed(f *publishFork, end func()) *repo {
	f.t.Helper()
	f.sync()
	p := f.clone()
	p.json("resume", f.url)
	end()
	decide(f, p)
	return p
}

func pushed(f *publishFork, p *repo) {
	f.t.Helper()
	if rep, code := p.json("push", "--to", "origin/rebase-main", "--base", "main"); code != 0 || rep.Publish.Action != "pushed" {
		f.t.Fatalf("push: exit %d %s", code, rep.Reason)
	}
}

// Nobody waits for decisions that no PR shows, and the job may not replace
// them. So it says that a person is needed, every time, until one takes them
// up. The command that it prints does.
func TestDecisionsThatNoPRShowsNeedAPerson(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		do   func(f *publishFork)
	}{
		{"pushed without a PR", func(f *publishFork) { pushed(f, first(f)) }},
		{"a publish failed after its push", func(f *publishFork) {
			p := first(f)
			if rep, code := f.withoutForge(func() (report.Report, int) { return p.json("publish", "--to", "origin/rebase-main", "--base", "main") }); code != 1 || f.bare("rev-parse", "rebase-main") == "" {
				f.t.Fatalf("publish: exit %d %s; want a failure after the push", code, rep.Reason)
			}
		}},
		{"decided after the PR was closed", func(f *publishFork) {
			pushed(f, resumed(f, func() { f.end(1, "closed") }))
			f.advanceUpstream()
		}},
		{"decided after the PR was closed, same inputs", func(f *publishFork) {
			pushed(f, resumed(f, func() { f.end(1, "closed") }))
		}},
		{"decided after the PR was merged", func(f *publishFork) {
			pushed(f, resumed(f, func() { f.end(1, "merged") }))
			f.advanceUpstream()
		}},
		{"the PR was closed when a publish had failed after its push", func(f *publishFork) {
			p := resumed(f, func() {})
			if _, code := f.withoutForge(func() (report.Report, int) { return p.json("publish") }); code != 1 {
				f.t.Fatalf("publish: exit %d; want a failure after the push", code)
			}
			f.end(1, "closed")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := prFork(t)
			c.do(f)
			before := f.remoteState()
			told := filepath.Join(t.TempDir(), "told.json")
			job := []string{"sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--notify", "cat > '" + told + "'"}
			rep, code := f.clone().json(job...)
			if code != 0 || rep.Outcome != report.NeedsResolver || rep.Publish == nil || rep.Publish.Action != "left-alone" {
				t.Fatalf("the job: exit %d %s (%s) %+v", code, rep.Outcome, rep.Reason, rep.Publish)
			}
			if len(rep.NextActions) == 0 || !strings.HasPrefix(rep.NextActions[0].Command, "rebasebot resume origin/rebase-main") {
				t.Fatalf("next: %+v", rep.NextActions)
			}
			for _, want := range []string{"decisions are saved on origin/rebase-main", "no PR into main is open", rep.NextActions[0].Command} {
				if !strings.Contains(rep.Reason, want) {
					t.Errorf("the reason %q does not say %q", rep.Reason, want)
				}
			}
			var sent report.Report
			if b, err := os.ReadFile(told); err != nil || json.Unmarshal(b, &sent) != nil || sent.Outcome != report.NeedsResolver || sent.Reason != rep.Reason {
				t.Errorf("the notify command got %s (%s), %v", sent.Outcome, sent.Reason, err)
			}
			if _, code := f.clone().json(append(job, "--exit-code")...); code != 2 {
				t.Errorf("with --exit-code: exit %d", code)
			}
			// The same job in two steps.
			two := f.clone()
			two.json("sync", "--onto", "origin/upstream", "--no-publish")
			if rep, code := two.json("publish", "--to", "origin/rebase-main", "--base", "main"); code != 0 || rep.Outcome != report.NeedsResolver {
				t.Errorf("the job in two steps: exit %d %s (%s)", code, rep.Outcome, rep.Reason)
			}
			if f.remoteState() != before {
				t.Fatal("the job changed the remote")
			}

			p := f.clone()
			p.git("fetch", "-q", "origin")
			taken, code := p.json(strings.Fields(strings.TrimPrefix(rep.NextActions[0].Command, "rebasebot "))...)
			if code != 0 {
				t.Fatalf("%s: exit %d %s", rep.NextActions[0].Command, code, taken.Reason)
			}
			// The merged PR brought the carry back as another commit, so the
			// drop is set aside and the person drops that one.
			if c.name == "decided after the PR was merged" {
				if n := countDecisions(taken, report.DecisionDrop, report.DecisionStale); n != 1 {
					t.Errorf("%d drops are set aside, want 1", n)
				}
				p.json("drop", taken.Plan.Carries[2].SHA, "--reason", "nobody uses it")
			}
			pub, code := p.json("publish")
			if code != 0 || pub.Publish.PR == nil || pub.Publish.PR.Action != "created" || countDecisions(pub, report.DecisionDrop, report.DecisionActive) != 1 {
				t.Fatalf("publish: exit %d %s %+v", code, pub.Reason, pub.Publish)
			}
			if rep, code := f.clone().json(append(job, "--exit-code")...); code != 0 || rep.Outcome != report.Ready || rep.Publish.Action != "left-alone" {
				t.Errorf("the job with the PR open: exit %d %s (%s) %+v", code, rep.Outcome, rep.Reason, rep.Publish)
			}
		})
	}
}

// A person's work on a PR that is open, or that ended with it, needs nobody
// else. The job reports its own sync, as it does without that work.
func TestDecisionsThatAPRShowsAlertNobody(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, action string
		outcome      report.Outcome
		do           func(f *publishFork)
	}{
		{"open", "left-alone", report.Ready, func(f *publishFork) { f.publish(resumed(f, func() {})) }},
		{"open, and a publish failed after its push", "left-alone", report.Ready, func(f *publishFork) {
			p := resumed(f, func() {})
			if _, code := f.withoutForge(func() (report.Report, int) { return p.json("publish") }); code != 1 {
				f.t.Fatalf("publish: exit %d; want a failure after the push", code)
			}
		}},
		{"closed", "up-to-date", report.UpToDate, func(f *publishFork) {
			f.publish(resumed(f, func() {}))
			f.end(1, "closed")
		}},
		{"closed, then upstream moved", "pushed", report.Ready, func(f *publishFork) {
			f.publish(resumed(f, func() {}))
			f.end(1, "closed")
			f.advanceUpstream()
		}},
		{"merged, then upstream moved", "pushed", report.Ready, func(f *publishFork) {
			f.publish(resumed(f, func() {}))
			f.end(1, "merged")
			f.advanceUpstream()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := prFork(t)
			c.do(f)
			rep, code := f.clone().json("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--exit-code")
			if code != 0 || rep.Outcome != c.outcome || rep.Publish == nil || rep.Publish.Action != c.action {
				t.Errorf("exit %d %s (%s) %+v; want %s, %s", code, rep.Outcome, rep.Reason, rep.Publish, c.outcome, c.action)
			}
		})
	}
}

// Commits that someone pushed to a branch that never had a PR stop the job
// the same way.
func TestCommitsPushedToABranchWithoutAPRNeedAPerson(t *testing.T) {
	t.Parallel()
	f := prFork(t)
	p := f.clone()
	p.json("sync", "--onto", "origin/upstream", "--no-publish")
	pushed(f, p)
	f.pushWork("Fix the notes", "fix")
	before := f.remoteState()
	rep, code := f.clone().json("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 2 || rep.Outcome != report.NeedsResolver || !strings.Contains(rep.Reason, "someone pushed to origin/rebase-main") || !strings.Contains(rep.Reason, "no PR into main is open") || f.remoteState() != before {
		t.Errorf("exit %d %s (%s)", code, rep.Outcome, rep.Reason)
	}
	// push reads no PR, so it cannot say that none is open.
	again := f.clone()
	again.json("sync", "--onto", "origin/upstream", "--no-publish")
	if res := again.cli("push", "--to", "origin/rebase-main"); res.code != 0 || !strings.Contains(res.stdout, "was left as is") || strings.Contains(res.stdout, "No PR into") || strings.Contains(res.stdout, "--delete") {
		t.Errorf("push: exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
}
