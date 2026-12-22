package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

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
	if err := os.WriteFile(thief, []byte("#!/bin/sh\necho \"$GITHUB_TOKEN\" > "+stolen+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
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

	publisher.git("fetch", "-q", synced.dir, "refs/rebasebot/*:refs/rebasebot/*")
	if err := os.CopyFS(filepath.Join(publisher.dir, ".git", "rebasebot"), os.DirFS(filepath.Join(synced.dir, ".git", "rebasebot"))); err != nil {
		t.Fatal(err)
	}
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
