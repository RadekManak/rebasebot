package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// advanceMain adds a commit to main on the remote, as a merged PR does
// while a repair is in progress, and returns it.
func (f *publishFork) advanceMain(msg string, files map[string]string) string {
	f.t.Helper()
	c := f.clone()
	sha := c.commit(msg, files)
	c.git("push", "-q", "origin", "main")
	return sha
}

// resolvedPR publishes the repair fork's PR from a clone whose resolver
// kept the fork's timeout over upstream's and accepted the lost upstream
// line, so the PR holds a resolution and path-scoped acceptances on
// settings.
func resolvedPR(t *testing.T) (*publishFork, *repo, report.Report) {
	f := newPublishFork(t)
	b, done := resolved(t, f, settingsCarry)
	if countDecisions(done, report.DecisionAccept, report.DecisionActive) == 0 {
		t.Fatalf("no acceptance recorded: %+v", done.Decisions)
	}
	return f, b, done
}

func countDecisions(rep report.Report, kind string, status string) int {
	n := 0
	for _, d := range rep.Decisions {
		if d.Kind == kind && d.Status == status {
			n++
		}
	}
	return n
}

func summaryHas(rep report.Report, s string) bool {
	return strings.Contains(strings.Join(rep.Summary, "\n"), s)
}

// resume and offline status both say when the PR's base branch moved
// past the session's destination, and resume offers --dest.
func TestResumeAndStatusWarnWhenDestMoves(t *testing.T) {
	t.Parallel()
	f, b, done := resolvedPR(t)
	newMain := f.advanceMain("Add the extra tool", map[string]string{"extra": lines("tool")})

	warning := "Warning: destination origin/main moved 1 commit past this session's destination " + done.Inputs.DestTip[:12] + " (now at " + newMain[:12] + ")"
	rep, code := b.json("resume", f.url)
	if code != 0 || !summaryHas(rep, warning) || !summaryHas(rep, "--dest "+newMain) {
		t.Fatalf("resume: exit %d summary %q", code, rep.Summary)
	}
	if !hasAction(rep.NextActions, "rebasebot resume "+f.url+" --dest "+newMain) {
		t.Fatalf("resume does not offer --dest: %+v", rep.NextActions)
	}
	if rep.Inputs.DestTip != done.Inputs.DestTip || rep.Outcome != report.Ready {
		t.Fatalf("resume moved the session on its own: dest %s outcome %s", rep.Inputs.DestTip, rep.Outcome)
	}

	before := f.remoteState()
	st, code := b.json("status")
	if code != 0 || !summaryHas(st, warning) {
		t.Fatalf("status: exit %d summary %q", code, st.Summary)
	}
	if f.remoteState() != before {
		t.Fatal("status changed the remote")
	}
}

// resume --dest moves the session onto the new destination. The new
// carry from main replays, and the resolution and the acceptances on the
// untouched path carry forward, so the PR updates without new work and a
// fresh clone resumes and verifies the result.
func TestResumeDestCarriesForwardDisjointResolutions(t *testing.T) {
	t.Parallel()
	f, b, done := resolvedPR(t)
	newMain := f.advanceMain("Add the extra tool", map[string]string{"extra": lines("tool")})
	accepted := countDecisions(done, report.DecisionAccept, report.DecisionActive)

	moved, code := b.json("resume", f.url, "--dest", newMain)
	if code != 0 || moved.Inputs.DestTip != newMain || moved.Inputs.Onto != done.Inputs.Onto || moved.Session.ID == done.Session.ID || moved.Outcome != report.Ready {
		t.Fatalf("resume --dest: exit %d outcome %s (%s) dest %s %+v", code, moved.Outcome, moved.Reason, moved.Inputs.DestTip, failing(moved))
	}
	if !summaryHas(moved, "Moved the session from destination "+done.Inputs.DestTip[:12]+" onto "+newMain[:12]) || summaryHas(moved, "Warning: destination") || summaryHas(moved, "no longer appl") {
		t.Fatalf("summary %q", moved.Summary)
	}
	if res := resultFor(t, moved, newMain); res.Outcome != report.Clean {
		t.Fatalf("the new carry from main is %s", res.Outcome)
	}
	if d := decisionFor(moved, report.DecisionResolve, f.first); d == nil || d.Status != report.DecisionActive {
		t.Fatalf("the resolution did not carry forward: %+v", d)
	}
	if n := countDecisions(moved, report.DecisionAccept, report.DecisionActive); n != accepted {
		t.Fatalf("%d acceptances active after the move, want %d: %+v", n, accepted, moved.Decisions)
	}
	if st, _ := b.json("status"); summaryHas(st, "Warning:") || !summaryHas(st, "the session moved to destination "+newMain[:12]) {
		t.Fatalf("status after the move: %q", st.Summary)
	}

	pub, code := b.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Number != 1 || record(t, f.pr(1)).DestTip != newMain {
		t.Fatalf("publish on the new destination: exit %d publish %+v", code, pub.Publish)
	}
	if got := f.bare("show", "refs/heads/rebase-main:extra"); got != "tool" {
		t.Fatalf("the PR lacks the new carry: %q", got)
	}

	e := f.clone()
	again, code := e.json("resume", f.url)
	if code != 0 || again.Head != pub.Head || again.Outcome != report.Ready || summaryHas(again, "Warning:") {
		t.Fatalf("resume in a fresh clone: exit %d head %s want %s outcome %s summary %q", code, again.Head, pub.Head, again.Outcome, again.Summary)
	}
	if v, code := e.json("verify"); code != 0 || v.FinalTree != pub.FinalTree {
		t.Fatalf("verify in a fresh clone: exit %d tree %s, want %s", code, v.FinalTree, pub.FinalTree)
	}
}

// An acceptance that the new destination makes needless asks nobody for a
// new decision.
func TestResumeDestSaysWhichAcceptancesNothingNeeds(t *testing.T) {
	t.Parallel()
	f, b, _ := resolvedPR(t)
	newMain := f.advanceMain("Follow upstream's settings", map[string]string{settings: settingsUpstream})

	moved, _ := b.json("resume", f.url, "--dest", newMain)
	settled := 0
	for _, d := range moved.Decisions {
		if d.Settled() {
			settled++
		}
	}
	if settled == 0 || countDecisions(moved, report.DecisionAccept, report.DecisionStale) != settled {
		t.Fatalf("%d acceptances settled: %+v", settled, moved.Decisions)
	}
	if !summaryHas(moved, "no longer needed, because") || summaryHas(moved, "a new decision") {
		t.Fatalf("summary %q", moved.Summary)
	}
	if again, _ := b.json("resume", moved.Session.ID); summaryHas(again, "no longer needed") {
		t.Fatalf("said again: %q", again.Summary)
	}
}

// When main is rewritten under the PR, the warning says it diverged, and
// resume --dest reopens the rewritten carry: the old resolution goes
// stale with its tree kept, and the session needs a resolver again.
func TestResumeDestReopensResolutionOnRewrittenDest(t *testing.T) {
	t.Parallel()
	f, b, done := resolvedPR(t)
	c := f.clone()
	c.git("reset", "-q", "--hard", f.first+"^")
	c.commit("Turn on caching", map[string]string{settings: settingsBase + "cache=on\n"})
	c.commit("Retry slow requests", map[string]string{settings: lines("timeout=5", "retries=3", "log=on", "port=80", "cache=on")})
	c.commit("Use an unprivileged port", map[string]string{settings: lines("timeout=5", "retries=3", "log=on", "port=8080", "cache=on")})
	rewritten := c.commit("Keep the independent file", map[string]string{"unrelated": lines("ok")})
	c.git("push", "-q", "-f", "origin", "main")
	first := c.git("rev-parse", "HEAD~2")

	rep, _ := b.json("resume", f.url)
	if !summaryHas(rep, "Warning: destination origin/main is at "+rewritten[:12]+", which diverged from this session's destination "+done.Inputs.DestTip[:12]) {
		t.Fatalf("resume summary %q", rep.Summary)
	}

	moved, code := b.json("resume", f.url, "--dest", rewritten)
	if code != 0 || moved.Inputs.DestTip != rewritten || moved.Outcome != report.NeedsResolver {
		t.Fatalf("resume --dest: exit %d outcome %s (%s) dest %s", code, moved.Outcome, moved.Reason, moved.Inputs.DestTip)
	}
	d := decisionFor(moved, report.DecisionResolve, f.first)
	if d == nil || d.Status != report.DecisionStale || d.Saved == "" || !strings.Contains(d.Note, d.Saved) {
		t.Fatalf("the old resolution is not stale with its tree kept: %+v", d)
	}
	if res := resultFor(t, moved, first); res.Outcome != report.Pending {
		t.Fatalf("the rewritten carry is %s, want pending", res.Outcome)
	}
	if !summaryHas(moved, "made on the old destination no longer apply") || summaryHas(moved, "Warning: destination") {
		t.Fatalf("summary %q", moved.Summary)
	}
}

// A drop does not follow the session to a destination that no longer has the
// carry. Left active, it would count as a resolver's work on the PR.
func TestResumeDestSetsADropOfAMissingCarryAside(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"base": lines("b")})
	r.git("branch", "upstream")
	one := r.commit("carry: one", map[string]string{"one": lines("1")})
	two := r.commit("carry: two", map[string]string{"two": lines("2")})
	r.upstreamHas("upstream: u", map[string]string{"u": lines("u")})
	f := attachBareRemote(t, r)
	f.json("sync", "--onto", "upstream", "--no-publish")
	f.json("drop", two, "--reason", "x")
	if pub, code := f.json("publish", "--to", "origin/rebase-main"); code != 0 {
		t.Fatalf("publish: exit %d (%s)", code, pub.Reason)
	}
	f.git("push", "-q", "-f", "origin", one+":refs/heads/main")
	moved, code := f.json("resume", f.url, "--dest", one)
	if d := decisionFor(moved, report.DecisionDrop, two); code != 0 || d == nil || d.Status != report.DecisionStale {
		t.Fatalf("resume --dest: exit %d (%s), the drop is %+v", code, moved.Reason, d)
	}
	f.json("publish")
	if rec := record(t, f.pr(1)); rec.DestTip != one || rec.HasResolverWork {
		t.Errorf("the PR is on %s, resolver work %v", rec.DestTip, rec.HasResolverWork)
	}
}

// resume --dest --onto moves both inputs at once and carries the
// resolution forward onto its new parent.
func TestResumeDestAndOntoTogether(t *testing.T) {
	t.Parallel()
	f, _, done := resolvedPR(t)
	newMain := f.advanceMain("Add the extra tool", map[string]string{"extra": lines("tool")})
	newUpstream := f.advanceUpstream()

	d := f.clone()
	moved, code := d.json("resume", f.url, "--dest", newMain, "--onto", newUpstream)
	if code != 0 || moved.Inputs.DestTip != newMain || moved.Inputs.Onto != newUpstream || moved.Outcome != report.Ready {
		t.Fatalf("resume --dest --onto: exit %d outcome %s (%s) %+v", code, moved.Outcome, moved.Reason, failing(moved))
	}
	if !summaryHas(moved, "Moved the session from destination "+done.Inputs.DestTip[:12]+" and upstream "+done.Inputs.Onto[:12]+" onto destination "+newMain[:12]+" and upstream "+newUpstream[:12]) {
		t.Fatalf("summary %q", moved.Summary)
	}
	if dec := decisionFor(moved, report.DecisionResolve, f.first); dec == nil || dec.Status != report.DecisionActive || !strings.Contains(dec.Note, "carried forward") {
		t.Fatalf("the resolution is not carried forward: %+v", dec)
	}
	pub, code := d.json("publish")
	if rec := record(t, f.pr(1)); code != 0 || pub.Publish.Action != "pushed" || rec.DestTip != newMain || rec.Onto != newUpstream {
		t.Fatalf("publish: exit %d publish %+v record %+v", code, pub.Publish, rec)
	}
	if f.bare("show", "refs/heads/rebase-main:extra") != "tool" || !strings.Contains(f.bare("show", "refs/heads/rebase-main:README"), "service") {
		t.Fatal("the PR lacks the new destination or upstream")
	}
}

// A local session warns when the branch the caller is on moved past its
// destination.
func TestStatusWarnsWhenLocalBranchMoves(t *testing.T) {
	t.Parallel()
	r := newRepairFork(t)
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if st, _ := r.json("status"); summaryHas(st, "Warning:") {
		t.Fatalf("status before main moved: %q", st.Summary)
	}
	tip := r.commit("Add the extra tool", map[string]string{"extra": lines("tool")})
	st, code := r.json("status")
	if want := "Warning: branch main moved 1 commit past this session's destination " + rep.Inputs.DestTip[:12] + " (now at " + tip[:12] + ")."; code != 0 || !summaryHas(st, want) {
		t.Fatalf("status: exit %d summary %q", code, st.Summary)
	}
}

// Stage 1 leaves a PR with resolver work alone when only the destination
// moved, and offers resume --dest, which moves the PR onto it.
func TestLeaveAloneOffersDestWhenDestMoves(t *testing.T) {
	t.Parallel()
	f, b, done := resolvedPR(t)
	tip := f.commit("Add the extra tool", map[string]string{"extra": lines("tool")})
	f.git("push", "-q", "origin", "main")
	before := f.remoteState()
	stage1, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	want := "rebasebot resume " + f.url + " --dest " + tip
	if code != 0 || stage1.Publish.Action != "left-alone" || f.remoteState() != before ||
		!summaryHas(stage1, "The destination moved from "+done.Inputs.DestTip[:12]+" to "+tip[:12]) ||
		len(stage1.NextActions) != 1 || stage1.NextActions[0].Command != want {
		t.Fatalf("stage 1: exit %d publish %+v summary %q actions %+v", code, stage1.Publish, stage1.Summary, stage1.NextActions)
	}
	moved, code := b.json(strings.Fields(strings.TrimPrefix(want, "rebasebot "))...)
	if code != 0 || moved.Inputs.DestTip != tip || moved.Outcome != report.Ready {
		t.Fatalf("%s: exit %d outcome %s (%s)", want, code, moved.Outcome, moved.Reason)
	}
}
