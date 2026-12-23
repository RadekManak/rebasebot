package main

import (
	"os"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// publish, push and pr go by the last sync, in its clone and in one that took
// its sessions over. When it left no session, they do not fall back on one
// from before it. That one is published only when --state-dir names it.
func TestPublishLeavesOutASessionFromBeforeTheLastSync(t *testing.T) {
	t.Parallel()
	const to = "origin/rebase-main"
	for _, c := range []struct {
		name string
		// last is the last sync. By then main has upstream.
		last    func(t *testing.T, f *publishFork, r *repo)
		nothing bool
	}{
		{"it found nothing", func(t *testing.T, f *publishFork, r *repo) {
			if rep, code := r.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 || rep.Outcome != report.UpToDate {
				t.Fatalf("sync: exit %d outcome %s: %s", code, rep.Outcome, rep.Reason)
			}
		}, true},
		{"it was to publish and found nothing", func(t *testing.T, f *publishFork, r *repo) {
			if rep, code := r.json("sync", "--onto", "origin/upstream", "--to", to); code != 0 || rep.Outcome != report.UpToDate {
				t.Fatalf("sync: exit %d outcome %s: %s", code, rep.Outcome, rep.Reason)
			}
		}, true},
		{"it failed before it planned anything", func(t *testing.T, f *publishFork, r *repo) {
			if res := r.cli("sync", "--onto", "origin/gone", "--no-publish"); res.code != 1 {
				t.Fatalf("a sync onto a branch that is gone: exit %d", res.code)
			}
		}, false},
		{"its options do not go together", func(t *testing.T, f *publishFork, r *repo) {
			if res := r.cli("sync", "--onto", "origin/upstream", "--no-publish", "--exclude-commits", f.third); res.code != 1 {
				t.Fatalf("a sync that excludes a carry without a reason: exit %d", res.code)
			}
		}, false},
		{"its session is gone", func(t *testing.T, f *publishFork, r *repo) {
			f.advanceUpstream()
			r.git("fetch", "-q", "origin")
			rep, code := r.json("sync", "--onto", "origin/upstream", "--no-publish")
			if code != 0 || rep.Session == nil {
				t.Fatalf("sync with work: exit %d outcome %s: %s", code, rep.Outcome, rep.Reason)
			}
			if err := os.RemoveAll(rep.Session.Dir); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := autoMergeFork(t, true)
			r := f.clone()
			old, code := r.json("sync", "--onto", "origin/upstream", "--no-publish")
			if code != 0 || old.Outcome != report.Ready {
				t.Fatalf("the first sync: exit %d %s", code, old.Reason)
			}
			r.git("merge", "-q", "-X", "ours", "-m", "Merge upstream by hand", "origin/upstream")
			r.git("push", "-q", "origin", "main")
			c.last(t, f, r)
			// A command that saves the old session does not make it the
			// result of the last sync.
			r.cli("verify")
			copied := f.clone()
			copied.take(r)

			before := f.remoteState()
			for where, r := range map[string]*repo{"in the clone of the sync": r, "in another clone": copied} {
				for _, args := range [][]string{
					{"publish"}, {"publish", "--dry-run"}, {"push"}, {"pr"},
				} {
					res := r.cli(append(args, "--to", to, "--base", "main")...)
					want, code, out := "Nothing to publish.", 0, res.stdout
					if !c.nothing {
						want, code, out = "is from before the last sync", 1, res.stderr
					}
					if res.code != code || !strings.Contains(out, want) || !strings.Contains(out, old.Session.ID) {
						t.Errorf("%v %s: exit %d, want %d and %q about session %s\n%s%s", args, where, res.code, code, want, old.Session.ID, res.stdout, res.stderr)
					}
				}
			}
			if f.remoteState() != before {
				t.Error("the remote changed")
			}

			rep, _ := r.json("publish", "--to", to, "--base", "main")
			var named []string
			for _, a := range rep.NextActions {
				if strings.Contains(a.Command, "--state-dir") {
					named = strings.Fields(strings.TrimPrefix(a.Command, "rebasebot "))
				}
			}
			if len(named) == 0 {
				t.Fatalf("no command names the old session: %+v", rep.NextActions)
			}
			if pub, code := r.json(named...); code != 0 || pub.Head != old.Head || pub.Publish == nil || pub.Publish.Action != "pushed" {
				t.Errorf("%v: exit %d %s %+v", named, code, pub.Reason, pub.Publish)
			}
		})
	}
}

// Work on a PR goes on after a sync that left no session. The commands that a
// person is told to run name the session, and a resume makes it the one that
// publish takes again.
func TestResumeAfterASyncThatLeftNoSession(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"the printed command", "a resume"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := autoMergeFork(t, true)
			f.sync()
			p := f.clone()
			p.json("resume", f.url)
			if res := p.cli("sync", "--onto", "origin/gone", "--no-publish"); res.code != 1 {
				t.Fatalf("a sync onto a branch that is gone: exit %d", res.code)
			}
			rep, code := p.json("drop", f.third, "--reason", "nobody uses it")
			if code != 0 {
				t.Fatalf("drop: exit %d %s", code, rep.Reason)
			}
			before := f.remoteState()
			for _, command := range []string{"publish", "push"} {
				if res := p.cli(command); res.code != 1 || !strings.Contains(res.stderr, "is from before the last sync") {
					t.Errorf("%s: exit %d\n%s%s", command, res.code, res.stdout, res.stderr)
				}
			}
			if f.remoteState() != before {
				t.Fatal("the remote changed")
			}

			publish := []string{"publish"}
			if how == "a resume" {
				if rep, code := p.json("resume", f.url); code != 0 || countDecisions(rep, report.DecisionDrop, report.DecisionActive) != 1 {
					t.Fatalf("resume: exit %d %s %+v", code, rep.Reason, rep.Decisions)
				}
			} else {
				publish = nil
				for _, a := range rep.NextActions {
					if strings.HasPrefix(a.Command, "rebasebot publish") && !strings.Contains(a.Command, "--dry-run") {
						publish = strings.Fields(strings.TrimPrefix(a.Command, "rebasebot "))
					}
				}
			}
			if pub, code := p.json(publish...); code != 0 || pub.Publish == nil || pub.Publish.Action != "pushed" || countDecisions(pub, report.DecisionDrop, report.DecisionActive) != 1 {
				t.Errorf("%v: exit %d %s %+v", publish, code, pub.Reason, pub.Publish)
			}
		})
	}
}

// A sync speaks for its worktree and for those that have no work of their own,
// also in another clone. A worktree that has a session goes on with that one
// when a sync fails in a worktree that never had it or went on to another.
func TestASyncThatLeftNoSessionStopsNoOtherWork(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// do gets the worktree that made the first session and a new one,
		// and returns the one that publishes.
		do func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo
		// refused is set when that session must stay where it is.
		refused bool
	}{
		{"the second worktree has a session of its own", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			if rep, code := second.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 {
				t.Fatalf("sync in the second worktree: exit %d %s", code, rep.Reason)
			}
			fail(second)
			return first
		}, false},
		{"the second worktree has none and failed", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			fail(second)
			return first
		}, false},
		{"the second worktree publishes after its failure", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			fail(second)
			return second
		}, true},
		{"the second worktree publishes for the first, which failed", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			fail(first)
			return second
		}, true},
		{"another clone publishes for the second worktree, which failed", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			fail(second)
			copied := f.clone()
			copied.take(first)
			return copied
		}, true},
		{"a worktree of another clone publishes for the first, which failed", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			fail(first)
			copied := f.clone()
			copied.take(first)
			return copied.worktree()
		}, true},
		{"the first worktree went on to other work", func(t *testing.T, f *publishFork, first, second *repo, fail func(r *repo)) *repo {
			syncAsBefore(t, second)
			if rep, code := first.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 {
				t.Fatalf("sync in the first worktree: exit %d %s", code, rep.Reason)
			}
			return second
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := autoMergeFork(t, true)
			first := f.clone()
			old, code := first.json("sync", "--onto", "origin/upstream", "--no-publish")
			if code != 0 {
				t.Fatalf("sync in the first worktree: exit %d %s", code, old.Reason)
			}
			second := first.worktree()
			f.advanceUpstream()
			first.git("fetch", "-q", "origin")
			r := c.do(t, f, first, second, func(r *repo) {
				if res := r.cli("sync", "--onto", "origin/gone", "--no-publish"); res.code != 1 {
					t.Fatalf("a sync onto a branch that is gone: exit %d", res.code)
				}
			})
			before := f.remoteState()
			pub, code := r.json("publish", "--to", "origin/rebase-main", "--base", "main")
			switch {
			case c.refused && (code != 1 || f.remoteState() != before || !strings.Contains(pub.Reason, "is from before the last sync")):
				t.Errorf("publish: exit %d %s %+v; want a refusal", code, pub.Reason, pub.Publish)
			case !c.refused && (code != 0 || pub.Session == nil || pub.Session.ID != old.Session.ID || pub.Publish == nil || pub.Publish.Action != "pushed"):
				t.Errorf("publish: exit %d %s %+v; want session %s pushed", code, pub.Reason, pub.Publish, old.Session.ID)
			}
			if !c.refused {
				return
			}
			// Once a sync saves that session again, it is the last one's.
			syncAsBefore(t, r)
			if pub, code := r.json("publish", "--to", "origin/rebase-main", "--base", "main"); code != 0 || pub.Session == nil || pub.Session.ID != old.Session.ID || pub.Publish == nil || pub.Publish.Action != "pushed" {
				t.Errorf("publish after the same sync: exit %d %s %+v", code, pub.Reason, pub.Publish)
			}
		})
	}
}

// syncAsBefore syncs onto the upstream from before its last commit, which
// saves the session of that upstream again.
func syncAsBefore(t *testing.T, r *repo) {
	t.Helper()
	const upstream = "refs/remotes/origin/upstream"
	now := r.git("rev-parse", upstream)
	r.git("update-ref", upstream, upstream+"~1")
	if rep, code := r.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 {
		t.Fatalf("the same sync again: exit %d %s", code, rep.Reason)
	}
	r.git("update-ref", upstream, now)
}
