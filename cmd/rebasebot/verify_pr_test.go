package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// resolved publishes the repair fork's conflicted sync, resumes it in a
// fresh clone, resolves the conflict there and publishes the result. It
// returns the clone and its published report.
func resolved(t *testing.T, f *publishFork) (*repo, report.Report) {
	t.Helper()
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Outcome != report.NeedsResolver {
		t.Fatalf("stage 1: exit %d (%s)", code, a.Reason)
	}
	b := f.clone()
	if res, code := b.json("resume", f.url); code != 0 {
		t.Fatalf("resume: exit %d (%s)", code, res.Reason)
	}
	opened, _ := b.json("next")
	b.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	if done, code := b.json("continue"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	pub, code := b.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" {
		t.Fatalf("publish: exit %d (%s) %+v", code, pub.Reason, pub.Publish)
	}
	return b, pub
}

// A carry a resolver changed gets two review commits on the remote:
// Git's merge with its markers on the published predecessor, then the
// published tree. The PR body names the resolution and the resolver. A
// fresh checkout rebuilds the same commits, so its push changes nothing,
// and a push removes review refs for carries no longer reviewed.
func TestReviewRefsFollowEachPublish(t *testing.T) {
	f := newPublishFork(t)
	b, pub := resolved(t, f)

	ref := "refs/rebasebot/review/main/" + f.first
	resolution := f.bare("rev-parse", ref)
	conflicts := f.bare("rev-parse", ref+"^")
	first := resultFor(t, pub, f.first)
	if got := f.bare("log", "-1", "--format=%s", resolution); got != "resolution: Retry slow requests" {
		t.Fatalf("resolution subject %q", got)
	}
	if got := f.bare("log", "-1", "--format=%s", conflicts); got != "conflicts: Retry slow requests" {
		t.Fatalf("conflicts subject %q", got)
	}
	if got, want := f.bare("rev-parse", conflicts+"^"), f.bare("rev-parse", first.ReplayedSHA+"^"); got != want {
		t.Fatalf("conflicts commit sits on %s, want the published predecessor %s", got, want)
	}
	if f.bare("rev-parse", resolution+"^{tree}") != f.bare("rev-parse", first.ReplayedSHA+"^{tree}") {
		t.Fatal("the resolution commit does not hold the published tree")
	}
	if !strings.Contains(f.bare("show", conflicts+":"+settings), "<<<<<<<") {
		t.Fatal("the conflicts commit lacks Git's markers")
	}
	if others := f.bare("for-each-ref", "--format=%(refname)", "refs/rebasebot/review/"); others != ref {
		t.Fatalf("review refs on the remote: %q, want only %s", others, ref)
	}
	if !slices.ContainsFunc(pub.Publish.Pushed, func(u report.RefUpdate) bool { return u.Ref == ref && u.New == resolution }) {
		t.Fatalf("publish does not report the review ref: %+v", pub.Publish.Pushed)
	}
	body := f.pr(1).Body
	for _, w := range []string{"resolution " + resolution[:12], "`refs/rebasebot/review/main/<carry>`", "How each settled path was resolved",
		"`" + settings + "` by resolver "} {
		if !strings.Contains(body, w) {
			t.Errorf("PR body lacks %q:\n%s", w, body)
		}
	}

	c := f.clone()
	c.json("resume", f.url)
	before := f.remoteState()
	if rep, code := c.json("push"); code != 0 || rep.Publish.Action != "unchanged" || len(rep.Publish.Pushed) != 0 || f.remoteState() != before {
		t.Fatalf("push from a fresh resume: exit %d (%s) %+v", code, rep.Reason, rep.Publish)
	}

	stale := "refs/rebasebot/review/main/" + strings.Repeat("0", 40)
	nested := "refs/rebasebot/review/main/x/" + strings.Repeat("0", 40)
	f.bare("update-ref", stale, resolution)
	f.bare("update-ref", nested, resolution)
	rep, code := b.json("push")
	if code != 0 || !slices.ContainsFunc(rep.Publish.Pushed, func(u report.RefUpdate) bool { return u.Ref == stale && u.New == "" }) {
		t.Fatalf("push over a stale review ref: exit %d %+v", code, rep.Publish)
	}
	if got := f.bare("for-each-ref", "--format=%(refname)", "refs/rebasebot/review/"); got != ref+"\n"+nested {
		t.Fatalf("review refs after the push: %q", got)
	}
}

// The synthetic merge names the upstream range and records a manual drop
// with its actor and reason, so dest's history keeps the decision.
func TestPublishRecordsDecisionsInTheSyncMerge(t *testing.T) {
	f := newPublishFork(t)
	b, _ := resolved(t, f)
	if rep, code := b.json("drop", f.third[:10], "--reason", "Ship it separately"); code != 0 {
		t.Fatalf("drop: exit %d (%s)", code, rep.Reason)
	}
	pub, code := b.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" {
		t.Fatalf("publish: exit %d (%s)", code, pub.Reason)
	}
	msg := f.bare("log", "-1", "--format=%B", pub.SyncMerge)
	for _, w := range []string{"Upstream range: " + pub.Plan.SourceOld + ".." + pub.Inputs.Onto, "Dropped carries:\n- " + f.third + " Keep the independent file, dropped by ",
		"(person): Ship it separately"} {
		if !strings.Contains(msg, w) {
			t.Errorf("sync merge message lacks %q:\n%s", w, msg)
		}
	}
}
