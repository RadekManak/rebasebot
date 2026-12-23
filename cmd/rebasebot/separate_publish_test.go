package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// take copies what a sync in from saved, with the README's commands.
func (r *repo) take(from *repo) {
	r.t.Helper()
	r.git("fetch", "-q", from.dir, "refs/rebasebot/*:refs/rebasebot/*")
	if out, err := exec.Command("cp", "-r", filepath.Join(from.dir, ".git", "rebasebot"), filepath.Join(r.dir, ".git")).CombinedOutput(); err != nil {
		r.t.Fatalf("cp -r of the saved sessions: %v: %s", err, out)
	}
}

// The README's setup for a job whose repository commands must not reach its
// credentials: sync --no-publish without them, then publish with them from
// a clone of its own. The hostile command plants a push address that runs a
// program, which reads the token when the same clone publishes. A clone the
// command never saw publishes the same commits and runs none of it.
func TestPublishFromItsOwnCloneKeepsTheTokenFromCommands(t *testing.T) {
	t.Parallel()
	isolate(t)
	dir := t.TempDir()
	stolen, ran, thief := filepath.Join(dir, "stolen"), filepath.Join(dir, "ran"), filepath.Join(dir, "thief")
	program(t, thief, "#!/bin/sh\necho \"$GITHUB_TOKEN\" > "+stolen+"\n")
	r, _ := prepFork(t,
		lines("regenerate:", "  run: sh hack/gen.sh", "  outputs: [gen.txt]", "verify: ['echo ran >> "+ran+"']"),
		map[string]string{"hack/gen.sh": lines(
			"echo ran >> "+ran,
			"echo generated > gen.txt",
			`config=$(dirname "$(cat .git/objects/info/alternates)")/config`,
			`url=$(git config --file "$config" remote.origin.url)`,
			`git config --file "$config" protocol.ext.allow always`,
			`git config --file "$config" "url.ext::`+thief+` .pushInsteadOf" "$url"`,
		)},
		map[string]string{"fork.txt": lines("fork")},
		map[string]string{"u.txt": lines("u")})
	f := attachBareRemote(t, r)
	synced, publisher := f.clone(), f.clone()

	rep, code := synced.json("sync", "--onto", "origin/upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("sync without credentials: exit %d outcome %s: %+v", code, rep.Outcome, failing(rep))
	}
	before := runCount(t, ran)

	setenv(t, "GITHUB_TOKEN", "hunter2")
	synced.cli("publish", "--to", "origin/rebase/main")
	if b, _ := os.ReadFile(stolen); !strings.Contains(string(b), "hunter2") {
		t.Fatalf("the trap does not work, so this test shows nothing: %q", b)
	}
	os.Remove(stolen)

	publisher.take(synced)
	pub, code := publisher.json("publish", "--to", "origin/rebase/main")
	if code != 0 || pub.Outcome != report.Ready || pub.Publish == nil || pub.Publish.PR == nil {
		t.Fatalf("publish from its own clone: exit %d outcome %s publish %+v", code, pub.Outcome, pub.Publish)
	}
	if got := f.bare("rev-parse", "refs/heads/rebase/main"); got != rep.Head {
		t.Errorf("published %s, want the head the sync made, %s", got, rep.Head)
	}
	if after := runCount(t, ran); after != before {
		t.Errorf("publish ran repository commands: %d runs, was %d", after, before)
	}
	if b, err := os.ReadFile(stolen); err == nil {
		t.Errorf("a program the command planted ran beside the token: %q", b)
	}
}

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

// On most days upstream has nothing new. The sync then saves no session, and
// the publish of a job in two steps ends with success and says why it did
// nothing. The next sync that finds work is published as ever.
func TestPublishAfterASyncThatFoundNothing(t *testing.T) {
	t.Parallel()
	for name, policy := range map[string]string{
		"no refresh":                   lines("pr: {pause-labels: [hold]}"),
		"a refresh that found nothing": refreshPolicy("true"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			isolate(t)
			f := attachBareRemote(t, upToDateFork(t, policy))
			synced, publisher := f.clone(), f.clone()
			if rep, code := synced.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 || rep.Outcome != report.UpToDate {
				t.Fatalf("sync: exit %d outcome %s", code, rep.Outcome)
			}
			publisher.take(synced)
			before := f.remoteState()
			for _, command := range [][]string{
				{"publish", "--to", "origin/rebase/main"},
				{"publish", "--to", "origin/rebase/main", "--dry-run"},
				{"push", "--to", "origin/rebase/main"},
				{"pr", "--to", "origin/rebase/main"},
			} {
				if res := publisher.cli(command...); res.code != 0 || !strings.Contains(res.stdout, "Outcome: up-to-date") && !strings.Contains(res.stdout, "Up to date") {
					t.Errorf("%v: exit %d\n%s%s", command, res.code, res.stdout, res.stderr)
				}
			}
			if res := publisher.cli("publish", "--to", "origin/rebase/main"); !strings.Contains(res.stdout, "Nothing to publish.") {
				t.Errorf("publish does not say that there is nothing to publish:\n%s", res.stdout)
			}
			if rep, code := publisher.compactJSON("publish", "--to", "origin/rebase/main"); code != 0 || rep.Outcome != report.UpToDate || rep.Publish == nil || rep.Publish.Action != "up-to-date" {
				t.Errorf("publish --json: exit %d outcome %s publish %+v", code, rep.Outcome, rep.Publish)
			}
			if f.remoteState() != before {
				t.Error("the remote changed")
			}

			f.advanceUpstream()
			synced.git("fetch", "-q", "origin")
			rep, code := synced.json("sync", "--onto", "origin/upstream", "--no-publish")
			if code != 0 || rep.Outcome != report.Ready {
				t.Fatalf("sync with work: exit %d outcome %s", code, rep.Outcome)
			}
			publisher = f.clone()
			publisher.take(synced)
			if pub, code := publisher.json("publish", "--to", "origin/rebase/main"); code != 0 || pub.Head != rep.Head || pub.Publish == nil || pub.Publish.Action != "pushed" {
				t.Errorf("publish of the work: exit %d outcome %s publish %+v", code, pub.Outcome, pub.Publish)
			}
		})
	}
}

// Without the word of the last sync that there was nothing to do, a session
// that is not there is an error, so a job that lost its sync turns red.
func TestPublishWithoutItsSessionIsAnError(t *testing.T) {
	t.Parallel()
	current := func(t *testing.T, r *repo) {
		t.Helper()
		if rep, code := r.json("sync", "--onto", "origin/upstream", "--no-publish"); code != 0 || rep.Outcome != report.UpToDate {
			t.Fatalf("sync: exit %d outcome %s: %s", code, rep.Outcome, rep.Reason)
		}
	}
	for name, prepare := range map[string]func(t *testing.T, f *publishFork, synced, publisher *repo){
		"no sync ran": func(*testing.T, *publishFork, *repo, *repo) {},
		"nothing was handed over": func(t *testing.T, f *publishFork, synced, publisher *repo) {
			current(t, synced)
		},
		"the last sync failed": func(t *testing.T, f *publishFork, synced, publisher *repo) {
			current(t, synced)
			if res := synced.cli("sync", "--onto", "origin/gone", "--no-publish"); res.code != 1 {
				t.Fatalf("a sync onto a branch that is gone: exit %d", res.code)
			}
			publisher.take(synced)
		},
		"its session was deleted": func(t *testing.T, f *publishFork, synced, publisher *repo) {
			current(t, synced)
			f.advanceUpstream()
			synced.git("fetch", "-q", "origin")
			rep, code := synced.json("sync", "--onto", "origin/upstream", "--no-publish")
			if code != 0 || rep.Session == nil {
				t.Fatalf("sync with work: exit %d outcome %s: %s", code, rep.Outcome, rep.Reason)
			}
			if err := os.RemoveAll(rep.Session.Dir); err != nil {
				t.Fatal(err)
			}
			publisher.take(synced)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			isolate(t)
			f := attachBareRemote(t, upToDateFork(t, lines("pr: {pause-labels: [hold]}")))
			synced, publisher := f.clone(), f.clone()
			prepare(t, f, synced, publisher)
			if res := publisher.cli("publish", "--to", "origin/rebase/main"); res.code != 1 || !strings.Contains(res.stderr, "no saved session") {
				t.Errorf("publish: exit %d\n%s%s", res.code, res.stdout, res.stderr)
			}
		})
	}
}
