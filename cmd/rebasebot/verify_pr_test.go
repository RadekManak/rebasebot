package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// resolved publishes the repair fork's conflicted sync, resumes it in a
// fresh clone, writes content as the resolution there, accepts the flags
// that leaves and publishes the result. It returns the clone and its
// published report.
func resolved(t *testing.T, f *publishFork, content string) (*repo, report.Report) {
	t.Helper()
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Outcome != report.NeedsResolver {
		t.Fatalf("stage 1: exit %d (%s)", code, a.Reason)
	}
	b := f.clone()
	if res, code := b.json("resume", f.url); code != 0 {
		t.Fatalf("resume: exit %d (%s)", code, res.Reason)
	}
	opened, _ := b.json("next")
	b.write(filepath.Join(opened.Repair.Worktree, settings), content)
	if done, code := settle(b, "The fork keeps its five second timeout"); code != 0 || done.Outcome != report.Ready {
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
	t.Parallel()
	f := newPublishFork(t)
	b, pub := resolved(t, f, settingsCorrect)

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
	t.Parallel()
	f := newPublishFork(t)
	b, _ := resolved(t, f, settingsCorrect)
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

// localState is every rebasebot ref of a checkout and its saved
// sessions. The session lock file is not state.
func localState(r *repo) string {
	r.t.Helper()
	var b strings.Builder
	b.WriteString(r.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/", "refs/notes/"))
	filepath.WalkDir(filepath.Join(r.dir, ".git", "rebasebot"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() != ".lock" {
			data, _ := os.ReadFile(p)
			b.WriteString("\n" + p + " " + string(data))
		}
		return nil
	})
	return b.String()
}

// pushFix pushes a reviewer's commit to the PR branch and returns it.
func pushFix(f *publishFork, configure ...string) string {
	f.t.Helper()
	c := f.clone()
	if len(configure) > 0 {
		c.git(configure...)
	}
	c.git("checkout", "-q", "-b", "fix", "origin/rebase-main")
	fix := c.commit("Turn on debugging", map[string]string{settings: strings.Replace(settingsCorrect, "port=80", "port=8080", 1) + "debug=on\n"})
	c.git("push", "-q", "origin", "fix:rebase-main")
	return fix
}

// verify --pr reruns the published session's checks in a fresh clone
// and in the checkout that holds the session, and repeats what publish
// posted, so it posts nothing new. Neither checkout's sessions or refs
// change.
func TestVerifyPRRechecksThePublishedHead(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	b, pub := resolved(t, f, settingsCorrect)
	head := f.bare("rev-parse", "refs/heads/rebase-main")
	before := f.remoteState()

	d := f.clone()
	clean := localState(d)
	rep, code := d.json("verify", "--pr", f.url)
	if code != 0 || rep.Outcome != report.Ready || rep.Publish == nil || rep.Publish.Check == nil || rep.Publish.Check.HeadSHA != head ||
		rep.Publish.Check.Conclusion != "pass" || rep.Publish.Check.Posted || rep.Publish.Revision != pub.Publish.Revision {
		t.Fatalf("verify --pr: exit %d (%s) publish %+v", code, rep.Reason, rep.Publish)
	}
	if !slices.ContainsFunc(rep.FinalChecks, func(c report.Check) bool { return c.Name == "upstream-preserved" && c.Result == report.Pass }) {
		t.Fatalf("verify --pr did not rerun the final checks: %+v", rep.FinalChecks)
	}
	if f.remoteState() != before || localState(d) != clean {
		t.Fatal("verify --pr changed the remote or the fresh clone")
	}

	held := localState(b)
	if rep, code := b.json("verify", "--pr", f.url); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("verify --pr beside the local session: exit %d (%s)", code, rep.Reason)
	}
	if localState(b) != held || f.remoteState() != before {
		t.Fatal("verify --pr changed the local session")
	}
	if text := d.cli("verify", "--pr", f.url); text.code != 0 || !strings.Contains(text.stdout, "Verified PR #1 ("+f.url+"), revision 2") ||
		!strings.Contains(text.stdout, "Verified published session ") || strings.Contains(text.stdout, "Verified saved session") ||
		strings.Contains(text.stdout, "Saved head ") || !strings.Contains(text.stdout, "already says this") {
		t.Fatalf("verify --pr text: exit %d\n%s%s", text.code, text.stdout, text.stderr)
	}
}

// A commit pushed by hand makes verify --pr fail the check on the new
// head as needs-resolver. The check names the commit and the commands
// that fold it in; --dry-run posts nothing.
func TestVerifyPRFailsAHandPushedCommit(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	resolved(t, f, settingsCorrect)
	fix := pushFix(f)
	before := f.remoteState()

	d := f.clone()
	dry, code := d.json("verify", "--pr", f.url, "--dry-run")
	if code != 2 || dry.Outcome != report.NeedsResolver || !dry.Publish.DryRun || !dry.Publish.Check.Posted || dry.Publish.Check.HeadSHA != fix ||
		dry.Publish.Check.Conclusion != "fail" || f.remoteState() != before || f.check(fix) != nil {
		t.Fatalf("verify --pr --dry-run: exit %d (%s) publish %+v", code, dry.Reason, dry.Publish)
	}

	rep, code := d.json("verify", "--pr", f.url)
	if code != 2 || rep.Outcome != report.NeedsResolver || !strings.Contains(rep.Reason, "1 commit on the PR branch is not part of any carry") ||
		len(rep.Publication.Unmapped) != 1 || rep.Publication.Unmapped[0].SHA != fix {
		t.Fatalf("verify --pr: exit %d (%s) publication %+v", code, rep.Reason, rep.Publication)
	}
	fold := "rebasebot edit " + f.second[:12] + " --fold-in " + fix[:12]
	if !hasAction(rep.NextActions, "rebasebot resume "+f.url) || !hasAction(rep.NextActions, fold) {
		t.Fatalf("verify --pr actions: %v", rep.NextActions)
	}
	c := f.check(fix)
	if c == nil || c.Conclusion != forge.Fail {
		t.Fatalf("check on the hand-pushed head: %+v", c)
	}
	for _, w := range []string{fix[:12] + " `Turn on debugging`", "rebasebot resume " + f.url, "--fold-in"} {
		if !strings.Contains(c.Summary, w) {
			t.Errorf("check summary lacks %q:\n%s", w, c.Summary)
		}
	}
	if refs := d.git("for-each-ref", "refs/rebasebot/"); refs != "" {
		t.Fatalf("verify --pr left refs behind:\n%s", refs)
	}
	again := f.remoteState()
	if rep, code := d.json("verify", "--pr", f.url); code != 2 || rep.Publish.Check.Posted || f.remoteState() != again {
		t.Fatalf("verify --pr again: exit %d publish %+v", code, rep.Publish)
	}
}

// verify --pr fails closed, with exit 1, on a missing pinned input, and
// refuses --state-dir and the --pr flags without --pr.
func TestVerifyPRFailsClosed(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 {
		t.Fatalf("sync exit %d (%s)", code, a.Reason)
	}
	for _, args := range [][]string{
		{"verify", "--pr", f.url, "--state-dir", a.Session.Dir, "--json"},
		{"verify", "--dry-run", "--json"},
		{"verify", "--forge-dir", f.remote, "--json"},
	} {
		if res := f.cli(args...); res.code != 1 {
			t.Fatalf("%v: exit %d\n%s%s", args, res.code, res.stdout, res.stderr)
		}
	}
	ref := "refs/rebasebot/sync/" + a.Session.ID + "/inputs/onto"
	f.bare("update-ref", "-d", ref)
	before := f.remoteState()
	d := f.clone()
	reason, actions := failure(t, d.cli("verify", "--pr", f.url, "--json"))
	if !strings.Contains(reason, ref) || !strings.Contains(reason, "nothing verified") || !hasAction(actions, "rebasebot publish") {
		t.Fatalf("verify --pr with a missing input: %s %v", reason, actions)
	}
	if f.remoteState() != before {
		t.Fatal("the failed verify --pr changed the remote")
	}
}

// An audit of a sync that landed runs no command of the policy. A record that
// says it is one does not keep verify --pr from running them.
func TestVerifyPRRunsTheChecksOfARecordThatSaysItLanded(t *testing.T) {
	t.Parallel()
	f := prFork(t, "verify:", "  - echo broken >&2; exit 1")
	f.sync()
	verdict := func() (report.Outcome, string) {
		rep, _ := f.clone().json("verify", "--pr", f.url, "--dry-run")
		return rep.Outcome, rep.Reason
	}
	outcome, reason := verdict()
	if outcome != report.VerificationFailed {
		t.Fatalf("%s (%s)", outcome, reason)
	}
	f.alterRecord(func(_, s map[string]any) {
		s["comparison"] = map[string]any{"sync_merge": s["sync_merge"], "landed_tip": s["head"]}
	})
	if o, r := verdict(); o != outcome || r != reason {
		t.Errorf("%s (%s), want %s (%s)", o, r, outcome, reason)
	}
}

// Only a refresh on an up-to-date destination has no tree for regenerate to
// rebuild. A record that leaves out regenerate, or the carries as well, does
// not pass for one.
func TestVerifyPRRegenerateNeedsItsRecord(t *testing.T) {
	t.Parallel()
	policy := lines("regenerate:", "  run: 'date +%s%N > gen.txt'", "  outputs: [gen.txt]") + refreshPolicy("echo v2 > deps.txt")
	repro := func(f *publishFork) (report.Report, int, report.Check) {
		t.Helper()
		rep, code := f.clone().json("verify", "--pr", f.url, "--regenerate")
		cs := checksNamed(rep.FinalChecks, "regenerate-reproducible")
		if len(cs) != 1 {
			t.Fatalf("exit %d (%s), checks %+v", code, rep.Reason, cs)
		}
		return rep, code, cs[0]
	}

	r, _ := prepFork(t, policy, map[string]string{"f.txt": lines("x")}, map[string]string{"fork.txt": lines("fork")}, map[string]string{"u.txt": lines("u")})
	f := attachBareRemote(t, r)
	if rep, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("sync: exit %d (%s)", code, rep.Reason)
	}
	for _, step := range []struct {
		name  string
		alter func(m, s map[string]any)
	}{
		{"without regenerate", func(_, s map[string]any) { s["preparation"] = s["preparation"].([]any)[1:] }},
		{"without the sync merge too", func(_, s map[string]any) { delete(s, "sync_merge") }},
		{"without the carries too", func(_, s map[string]any) {
			s["results"], s["plan"].(map[string]any)["carries"] = []any{}, []any{}
		}},
	} {
		f.alterRecord(step.alter)
		if rep, code, c := repro(f); code != 3 || rep.Outcome != report.VerificationFailed || c.Result != report.Fail || !strings.Contains(c.Evidence, "has no record") {
			t.Errorf("%s: exit %d outcome %s, check %+v", step.name, code, rep.Outcome, c)
		}
	}

	f = attachBareRemote(t, upToDateFork(t, policy))
	if rep, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || rep.RefreshCommit == "" {
		t.Fatalf("refresh: exit %d (%s)", code, rep.Reason)
	}
	if rep, code, c := repro(f); code != 0 || rep.Outcome != report.Ready || c.Result != report.Note {
		t.Errorf("a refresh alone: exit %d outcome %s, check %+v", code, rep.Outcome, c)
	}
}

// On GitHub, verify --pr reads the PR by its URL with no remote for it,
// repeats the stage 1 check without a write, and posts a failing check
// on a hand-pushed head.
func TestVerifyPROnGitHub(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Outcome != report.NeedsResolver {
		t.Fatalf("stage 1: exit %d (%s)", code, a.Reason)
	}
	d := f.clone()
	d.git("config", "url."+f.remote+".insteadOf", ghRemote)
	writes := f.gh.Writes()
	rep, code := d.json("verify", "--pr", ghPR)
	if code != 2 || rep.Outcome != report.NeedsResolver || rep.Publish.Check.Posted || f.gh.Writes() != writes {
		t.Fatalf("verify --pr: exit %d (%s) publish %+v, %d writes", code, rep.Reason, rep.Publish, f.gh.Writes()-writes)
	}
	fix := pushFix(f.publishFork, "config", "url."+f.remote+".insteadOf", ghRemote)
	if rep, code = d.json("verify", "--pr", ghPR); code != 2 || !rep.Publish.Check.Posted {
		t.Fatalf("verify --pr after a push: exit %d (%s) publish %+v", code, rep.Reason, rep.Publish)
	}
	i := slices.IndexFunc(f.gh.Checks(), func(c githubtest.CheckRun) bool { return c.HeadSHA == fix })
	if i < 0 || f.gh.Checks()[i].Conclusion != "failure" || !strings.Contains(f.gh.Checks()[i].Summary, fix[:12]+" `Turn on debugging`") {
		t.Fatalf("checks after verify --pr: %+v", f.gh.Checks())
	}
}

// pr opens the PR for a session push already pushed, and pushes
// nothing. Before the push it fails with the command that pushes, and a
// review ref missing from the remote stops it the same way.
func TestPRPlumbingOpensThePRForAPushedSession(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 {
		t.Fatalf("stage 1: exit %d (%s)", code, a.Reason)
	}
	b := f.clone()
	b.json("resume", f.url)
	b.resolve(f.first, map[string]string{settings: settingsCorrect})

	before := f.remoteState()
	reason, actions := failure(t, b.cli("pr", "--json"))
	if !strings.Contains(reason, "pushes nothing") || !hasAction(actions, "rebasebot push --to origin/rebase-main") || f.remoteState() != before {
		t.Fatalf("pr before push: %s %v", reason, actions)
	}

	pushed, code := b.json("push")
	if code != 0 || pushed.Publish.Action != "pushed" {
		t.Fatalf("push: exit %d (%s)", code, pushed.Reason)
	}
	head := f.bare("rev-parse", "refs/heads/rebase-main")
	review := "refs/rebasebot/review/main/" + f.first
	resolution := f.bare("rev-parse", review)
	f.bare("update-ref", "-d", review)
	before = f.remoteState()
	localBefore := localState(b)
	reason, actions = failure(t, b.cli("pr", "--json"))
	if !strings.Contains(reason, "review refs") || !hasAction(actions, "rebasebot push --to origin/rebase-main") || f.remoteState() != before || localState(b) != localBefore {
		t.Fatalf("pr without the review ref: %s %v", reason, actions)
	}
	if rep, code := b.json("push"); code != 0 || rep.Publish.Action != "unchanged" || f.bare("rev-parse", review) != resolution {
		t.Fatalf("push restoring the review ref: exit %d publish %+v", code, rep.Publish)
	}

	before = f.remoteState()
	dry, code := b.json("pr", "--dry-run")
	if code != 0 || dry.Publish.PR.Action != "updated" || !dry.Publish.Check.Posted || len(dry.Publish.Pushed) != 0 || f.remoteState() != before ||
		!hasAction(dry.NextActions, "rebasebot pr") {
		t.Fatalf("pr --dry-run: exit %d publish %+v actions %v", code, dry.Publish, dry.NextActions)
	}
	rep, code := b.json("pr")
	if code != 0 || rep.Publish.PR.Action != "updated" || rep.Publish.PR.Draft || len(rep.Publish.Pushed) != 0 {
		t.Fatalf("pr: exit %d publish %+v", code, rep.Publish)
	}
	if pr := f.pr(1); pr.Draft || pr.HeadSHA != head || !strings.Contains(pr.Body, "resolution "+resolution[:12]) {
		t.Fatalf("PR after pr: %+v", pr)
	}
	if c := f.check(head); c == nil || c.Conclusion != forge.Pass {
		t.Fatalf("check after pr: %+v", c)
	}
	if f.bare("rev-parse", "refs/heads/rebase-main") != head {
		t.Fatal("pr moved the branch")
	}
	after := f.remoteState()
	if again, code := b.json("pr"); code != 0 || again.Publish.PR.Action != "unchanged" || again.Publish.Check.Posted || f.remoteState() != after {
		t.Fatalf("pr again: exit %d publish %+v", code, again.Publish)
	}
}
