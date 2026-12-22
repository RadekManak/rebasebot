package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// mergeFork is prepFork under strategy: merge, with a bare remote that
// holds main and upstream for publishing. It returns the destination tip
// and onto.
func mergeFork(t *testing.T, policy string, base, carry, upstream map[string]string) (*repo, string, string, string) {
	t.Helper()
	r, dest := prepFork(t, lines("strategy: merge")+policy, base, carry, upstream)
	remote := filepath.Join(t.TempDir(), "fork.git")
	r.git("init", "-q", "--bare", "-b", "main", remote)
	r.git("remote", "add", "origin", remote)
	r.git("push", "-q", "origin", "main", "upstream")
	return r, dest, r.git("rev-parse", "upstream"), remote
}

// parents lists a commit's parents in order.
func parents(r *repo, commit string) []string {
	r.t.Helper()
	return strings.Fields(r.git("rev-list", "--no-walk", "--parents", "-n1", commit))[1:]
}

// mergeResult checks the shape every merge sync has: one merge carry
// standing for the destination, replayed as the sync merge, whose parents
// are the destination and onto.
func mergeResult(t *testing.T, r *repo, rep report.Report, dest, onto string) report.Result {
	t.Helper()
	if rep.Plan.Strategy != "merge" || len(rep.Plan.Carries) != 1 || rep.Plan.Carries[0].Kind != report.KindMerge ||
		rep.Plan.Carries[0].SHA != dest || rep.Plan.SourceOld != r.git("merge-base", dest, onto) || len(rep.Results) != 1 {
		t.Fatalf("plan %+v results %d", rep.Plan, len(rep.Results))
	}
	res := rep.Results[0]
	if rep.SyncMerge == "" || res.ReplayedSHA != rep.SyncMerge {
		t.Fatalf("sync merge %q replayed %q", rep.SyncMerge, res.ReplayedSHA)
	}
	if ps := parents(r, rep.SyncMerge); !slices.Equal(ps, []string{dest, onto}) {
		t.Fatalf("merge parents %v, want [%s %s]", ps, dest, onto)
	}
	return res
}

// A clean merge sync publishes one merge commit of the destination and
// onto with the merged tree, then regenerate and refresh commits, and
// every check passes.
func TestMergeStrategyPublishesOneMergeCommit(t *testing.T) {
	t.Parallel()
	isolate(t)
	policy := lines(
		"regenerate:",
		"  run: 'sha256sum src.txt > vendor/lib.go'",
		"  outputs: ['vendor/**']",
		"refresh:",
		"  run: 'echo 2 > deps.txt'",
		"  outputs: [deps.txt]",
	)
	base := numbered(10, nil)
	merged := numbered(10, map[int]string{2: "fork 2", 8: "up 8"})
	r, dest, onto, remote := mergeFork(t, policy,
		map[string]string{"src.txt": base, "vendor/lib.go": sum(base), "deps.txt": lines("1")},
		map[string]string{"src.txt": numbered(10, map[int]string{2: "fork 2"}), "fork.txt": lines("fork")},
		map[string]string{"src.txt": numbered(10, map[int]string{8: "up 8"})})

	rep, code := r.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	res := mergeResult(t, r, rep, dest, onto)
	if res.Outcome != report.Clean || r.blob(rep.SyncMerge, "src.txt") != merged || r.blob(rep.SyncMerge, "fork.txt") != lines("fork") {
		t.Fatalf("merge outcome %s src.txt %q", res.Outcome, r.blob(rep.SyncMerge, "src.txt"))
	}
	if subject := r.git("log", "-1", "--format=%s", rep.SyncMerge); subject != "Merge upstream upstream ("+onto[:12]+") into main" {
		t.Fatalf("merge subject %q", subject)
	}
	if rep.RegenCommit == "" || parents(r, rep.RegenCommit)[0] != rep.SyncMerge ||
		rep.RefreshCommit == "" || parents(r, rep.RefreshCommit)[0] != rep.RegenCommit || rep.Head != rep.RefreshCommit {
		t.Fatalf("merge %s regen %s refresh %s head %s", rep.SyncMerge, rep.RegenCommit, rep.RefreshCommit, rep.Head)
	}
	if r.blob(rep.Head, "vendor/lib.go") != sum(merged) || r.blob(rep.Head, "deps.txt") != lines("2") {
		t.Fatalf("prepared head vendor/lib.go %q deps.txt %q", r.blob(rep.Head, "vendor/lib.go"), r.blob(rep.Head, "deps.txt"))
	}
	for _, name := range []string{"no-new-markers", "upstream-preserved", "intent-preserved"} {
		if cs := checksNamed(res.Checks, name); len(cs) != 1 || cs[0].Result != report.Pass {
			t.Fatalf("merge %s %+v", name, res.Checks)
		}
	}
	if bad := failing(rep); len(bad) != 0 || len(checksNamed(rep.FinalChecks, "intent-preserved")) != 1 {
		t.Fatalf("final checks %+v", rep.FinalChecks)
	}
	if got := r.git("--git-dir", remote, "rev-parse", "rebase-main"); got != rep.Head {
		t.Fatalf("pushed %s, want %s", got, rep.Head)
	}
	f := &publishFork{repairFork: &repairFork{repo: r}, remote: remote}
	if pr := f.pr(1); pr.HeadSHA != rep.Head || pr.Draft || !strings.Contains(pr.Body, "Merges upstream `upstream ("+onto[:12]+")` into `main` ("+dest[:12]+")") {
		t.Fatalf("PR head %s draft %v\n%s", pr.HeadSHA, pr.Draft, pr.Body)
	}
	if c := f.check(rep.Head); c == nil || c.Conclusion != forge.Pass {
		t.Fatalf("check %+v", c)
	}
	if v, code := r.json("verify"); code != 0 || v.Outcome != report.Ready || v.Head != rep.Head {
		t.Fatalf("verify exit %d outcome %s (%s): %+v", code, v.Outcome, v.Reason, failing(v))
	}
	if text := r.cli("report").stdout; !strings.Contains(text, "Planned the merge of upstream "+onto[:7]) {
		t.Fatalf("report text:\n%s", text)
	}
}

// A path rule settles a conflicted path in the merge as it does in a
// carry, and the merge records it.
func TestMergeStrategyRuleSettlesAConflict(t *testing.T) {
	t.Parallel()
	r, dest, onto, _ := mergeFork(t, lines("rules:", "  - {paths: [.gitignore], as: union}"),
		map[string]string{".gitignore": lines("a")},
		map[string]string{".gitignore": lines("a", "fork")},
		map[string]string{".gitignore": lines("a", "up")})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := mergeResult(t, r, rep, dest, onto)
	if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Rule {
		t.Fatalf("exit %d outcome %s (%s) merge %s: %+v", code, rep.Outcome, rep.Reason, res.Outcome, failing(rep))
	}
	if len(res.Rules) != 1 || res.Rules[0].Rule != "union" || !res.Rules[0].Applied || res.Rules[0].Path != ".gitignore" || res.GitTree == "" {
		t.Fatalf("rules %+v git tree %q", res.Rules, res.GitTree)
	}
	if got := r.blob(rep.SyncMerge, ".gitignore"); got != lines("a", "up", "fork") {
		t.Fatalf(".gitignore %q", got)
	}
}

// An owned path the destination rewrote while upstream reordered it
// takes the destination's file whole. The merge keeps every downstream
// edit, so intent passes on the merge and the final tree.
func TestMergeStrategyOwnedRewriteKeepsIntent(t *testing.T) {
	t.Parallel()
	owners := lines("reviewers:", "  - aliok", "  - Cali0707", "  - matzew", "  - radek",
		"approvers:", "  - aliok", "  - Cali0707", "  - matzew", "  - radek", "component: x")
	r, dest, onto, _ := mergeFork(t, lines("rules:", "  - {paths: [OWNERS], as: owned}"),
		map[string]string{"OWNERS": lines("# docs", "", "approvers:", "  - aliok", "  - matzew", "  - mikebrow", "  - Cali0707", "", "emeritus:", "  - arango")},
		map[string]string{"OWNERS": owners},
		map[string]string{"OWNERS": lines("# docs", "", "approvers:", "  - aliok", "  - Cali0707", "  - matzew", "  - mikebrow", "", "emeritus:", "  - arango")})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := mergeResult(t, r, rep, dest, onto)
	if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Rule {
		t.Fatalf("exit %d outcome %s (%s) merge %s: %+v", code, rep.Outcome, rep.Reason, res.Outcome, failing(rep))
	}
	if got := r.blob(rep.Head, "OWNERS"); got != owners {
		t.Fatalf("OWNERS %q", got)
	}
	for _, cs := range [][]report.Check{res.Checks, rep.FinalChecks} {
		if in := checksNamed(cs, "intent-preserved"); len(in) != 1 || in[0].Result != report.Pass {
			t.Fatalf("intent-preserved %+v", in)
		}
	}
}

// A merge no rule settles is published as the merge commit with Git's
// markers in the conflicted path, and the PR is marked as needing a
// resolver. next is offered; the commands that pick carries one by one
// are refused.
func TestMergeStrategyPublishesAConflictWithMarkers(t *testing.T) {
	t.Parallel()
	r, dest, onto, remote := mergeFork(t, "",
		map[string]string{"f.txt": lines("a", "b", "c")},
		map[string]string{"f.txt": lines("a", "fork", "c")},
		map[string]string{"f.txt": lines("a", "up", "c")})

	rep, code := r.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	res := mergeResult(t, r, rep, dest, onto)
	if code != 2 || rep.Outcome != report.NeedsResolver || rep.Reason != "the merge has 1 unresolved conflicted path" || res.Outcome != report.Pending {
		t.Fatalf("exit %d outcome %s (%s) merge %s", code, rep.Outcome, rep.Reason, res.Outcome)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "f.txt" {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	base := r.git("merge-base", dest, onto)
	if got, want := r.blob(rep.SyncMerge, "f.txt"), lines("a", "<<<<<<< upstream upstream ("+onto[:12]+")", "up", "||||||| merge base "+base[:12], "b", "=======", "fork",
		">>>>>>> downstream main ("+dest[:12]+")", "c"); got != want {
		t.Fatalf("f.txt in the merge:\n%s\nwant:\n%s", got, want)
	}
	if ms := checksNamed(res.Checks, "no-new-markers"); len(ms) != 1 || ms[0].Result != report.Fail {
		t.Fatalf("markers %+v", res.Checks)
	}
	if got := r.git("--git-dir", remote, "rev-parse", "rebase-main"); got != rep.SyncMerge || rep.Head != rep.SyncMerge {
		t.Fatalf("pushed %s head %s, want the merge %s", got, rep.Head, rep.SyncMerge)
	}
	f := &publishFork{repairFork: &repairFork{repo: r}, remote: remote}
	if pr := f.pr(1); pr.HeadSHA != rep.SyncMerge || !pr.Draft {
		t.Fatalf("PR head %s draft %v", pr.HeadSHA, pr.Draft)
	}
	if c := f.check(rep.SyncMerge); c == nil || c.Conclusion != forge.Fail {
		t.Fatalf("check %+v", c)
	}
	offered := func(verb string) bool {
		return slices.ContainsFunc(rep.NextActions, func(a report.Action) bool { return strings.HasPrefix(a.Command, "rebasebot "+verb) })
	}
	if !offered("next") || offered("drop") || offered("arrange") {
		t.Fatalf("next actions %+v", rep.NextActions)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"drop", dest[:12], "--reason", "x"}, "strategy: merge merges downstream as one change, so there are no carries to drop; revert a downstream commit in an ordinary PR"},
		{[]string{"arrange", "--print"}, "so there are no carries to arrange"},
		{[]string{"publish", "--shape", "linear", "--dry-run"}, "--shape linear does not apply under strategy: merge"},
	} {
		if out := r.cli(c.args...); out.code != 1 || !strings.Contains(out.stderr, c.want) {
			t.Errorf("%v: exit %d, want %q\n%s", c.args, out.code, c.want, out.stderr)
		}
	}
}

// Under merge, a rule that drops an upstream line and a regenerate that
// drops a downstream edit raise the flags they raise under replay.
func TestMergeStrategyChecksPreservation(t *testing.T) {
	t.Parallel()
	isolate(t)
	policy := lines(
		"rules:",
		"  - {paths: [Makefile], as: prefer-fork}",
		"regenerate:",
		"  run: 'echo base > gen.txt'",
		"  outputs: [gen.txt]",
	)
	r, dest, onto, _ := mergeFork(t, policy,
		map[string]string{"Makefile": numbered(6, nil), "gen.txt": lines("base")},
		map[string]string{"Makefile": numbered(6, map[int]string{3: "fork 3"}), "gen.txt": lines("fork")},
		map[string]string{"Makefile": numbered(6, map[int]string{3: "upstream 3"})})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := mergeResult(t, r, rep, dest, onto)
	if code != 3 || rep.Outcome != report.VerificationFailed || res.Outcome != report.Rule {
		t.Fatalf("exit %d outcome %s (%s) merge %s", code, rep.Outcome, rep.Reason, res.Outcome)
	}
	lost := checksNamed(res.Checks, "upstream-preserved")
	if len(lost) != 1 || lost[0].Result != report.Flag || lost[0].Kind != "lost" || lost[0].Path != "Makefile" || !slices.Contains(lost[0].Lines, "upstream 3") {
		t.Fatalf("upstream-preserved on the merge %+v", res.Checks)
	}
	if !slices.ContainsFunc(rep.FinalChecks, func(c report.Check) bool {
		return c.Name == "intent-preserved" && c.Result == report.Flag && c.Path == "gen.txt"
	}) {
		t.Fatalf("the downstream edit regenerate dropped is not flagged: %+v", rep.FinalChecks)
	}
}

// The options and commands that pick carries one by one are refused
// under strategy: merge, each naming what to do instead.
func TestMergeStrategyRefusesPerCarryOptions(t *testing.T) {
	t.Parallel()
	r, dest, onto, _ := mergeFork(t, "",
		map[string]string{"f.txt": lines("a")},
		map[string]string{"fork.txt": lines("fork")},
		map[string]string{"up.txt": lines("up")})
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"sync", "--onto", "upstream", "--no-publish", "--exclude-commits", dest[:12], "--reason", "x"}, "--exclude-commits does not apply under strategy: merge, which merges downstream as one change; revert those commits in an ordinary PR"},
		{[]string{"sync", "--onto", "upstream", "--no-publish", "--force-rebase"}, "--force-rebase does not apply under strategy: merge"},
	} {
		if out := r.cli(c.args...); out.code != 1 || !strings.Contains(out.stderr, c.want) {
			t.Errorf("%v: exit %d, want %q\n%s", c.args, out.code, c.want, out.stderr)
		}
	}
	if rep, code := r.json("plan", "--onto", "upstream"); code != 0 || rep.Plan.Strategy != "merge" || rep.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("plan exit %d %+v", code, rep.Plan)
	}
	// A past merge that took upstream's tree whole looks like a replay
	// sync's. The policy says it was a merge, so what it lost is flagged.
	past := r.syncMerge(dest, "upstream")
	rep, code := r.json("audit", "--sync", past, "--landed", past)
	res := wantMergeAudit(t, rep, past, dest, onto)
	if in := checksNamed(res.Checks, "intent-preserved"); code != 3 || len(in) != 1 || in[0].Path != "fork.txt" || in[0].Result != report.Flag {
		t.Fatalf("audit exit %d checks %+v", code, res.Checks)
	}
}

// conflictedMerge is a merge fork whose one path conflicts, with the
// resolution a person would write.
func conflictedMerge(t *testing.T) (*repo, string, string, string) {
	t.Helper()
	return mergeFork(t, "",
		map[string]string{"f.txt": lines("a", "b", "c"), "g.txt": lines("g")},
		map[string]string{"f.txt": lines("a", "fork", "c"), "fork.txt": lines("fork")},
		map[string]string{"f.txt": lines("a", "up", "c"), "up.txt": lines("up")})
}

var mergeResolved = lines("a", "up", "fork", "c")

// A resolver opens the conflicted merge on upstream with Git's markers
// and unmerged entries, resolves it, and continue saves it as the merge
// commit of the destination and onto. Publishing makes the PR ready with
// one merge commit, and a rerun of the same sync keeps the resolution.
func TestMergeStrategyRepairsAConflictedMerge(t *testing.T) {
	t.Parallel()
	r, dest, onto, remote := conflictedMerge(t)
	synced, code := r.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 2 || len(synced.NextActions) == 0 || synced.NextActions[0] != (report.Action{Command: "rebasebot next", Description: "resolve the merge"}) {
		t.Fatalf("sync exit %d, next actions %+v", code, synced.NextActions)
	}

	opened, code := r.json("next")
	if code != 0 || opened.Repair == nil || opened.Repair.Carry != dest || opened.Repair.Start != onto || !slices.Equal(opened.Repair.Conflicted, []string{"f.txt"}) {
		t.Fatalf("next: exit %d (%s) repair %+v", code, opened.Reason, opened.Repair)
	}
	wt := opened.Repair.Worktree
	if r.git("-C", wt, "rev-parse", "HEAD") != onto || r.git("-C", wt, "ls-files", "-u", "--", "f.txt") == "" ||
		!strings.Contains(r.read(filepath.Join(wt, "f.txt")), "<<<<<<< upstream upstream") || r.read(filepath.Join(wt, "fork.txt")) != lines("fork") {
		t.Fatalf("the merge worktree is not the conflicted merge on onto:\n%s", r.read(filepath.Join(wt, "f.txt")))
	}
	if text := r.cli("next").stdout; !strings.Contains(text, "The merge · Merge upstream upstream ("+onto[:7]+") into main") ||
		!strings.Contains(text, "the first side is upstream, the middle is the merge base, and the last side is downstream") {
		t.Fatalf("next text:\n%s", text)
	}

	r.write(filepath.Join(wt, "f.txt"), mergeResolved)
	done, code := r.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d outcome %s (%s): %+v", code, done.Outcome, done.Reason, failing(done))
	}
	res := mergeResult(t, r, done, dest, onto)
	if res.Outcome != report.Proposed || r.blob(done.SyncMerge, "f.txt") != mergeResolved || r.blob(done.SyncMerge, "fork.txt") != lines("fork") ||
		r.blob(done.SyncMerge, "up.txt") != lines("up") || done.Head != done.SyncMerge {
		t.Fatalf("merge %s outcome %s f.txt %q", done.SyncMerge, res.Outcome, r.blob(done.SyncMerge, "f.txt"))
	}
	if d := decisionFor(done, report.DecisionResolve, dest); d == nil || d.Status != report.DecisionActive || len(failing(done)) != 0 {
		t.Fatalf("decision %+v failing %+v", d, failing(done))
	}
	if exists(wt) || !strings.Contains(strings.Join(done.Summary, " "), "The merge is resolved") {
		t.Fatalf("worktree kept %v, summary %q", exists(wt), done.Summary)
	}

	pub, code := r.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Draft {
		t.Fatalf("publish: exit %d publish %+v", code, pub.Publish)
	}
	if got := r.git("--git-dir", remote, "rev-parse", "rebase-main"); got != done.SyncMerge || !slices.Equal(parents(r, got), []string{dest, onto}) {
		t.Fatalf("published %s, want the one merge %s", got, done.SyncMerge)
	}
	f := &publishFork{repairFork: &repairFork{repo: r}, remote: remote}
	if c := f.check(done.SyncMerge); c == nil || c.Conclusion != forge.Pass {
		t.Fatalf("check %+v", c)
	}
	// The review commits show the resolution against Git's conflicted
	// merge, which sits on onto.
	ref := "refs/rebasebot/review/main/" + dest
	resolution := r.git("--git-dir", remote, "rev-parse", ref)
	conflicts := r.git("--git-dir", remote, "rev-parse", ref+"^")
	if r.git("--git-dir", remote, "rev-parse", conflicts+"^") != onto || !strings.Contains(r.git("--git-dir", remote, "show", conflicts+":f.txt"), "<<<<<<< upstream") ||
		r.git("--git-dir", remote, "rev-parse", resolution+"^{tree}") != r.git("rev-parse", done.SyncMerge+"^{tree}") {
		t.Fatalf("review commits %s on %s", resolution, conflicts)
	}
	if diff := r.git("--git-dir", remote, "diff", conflicts, resolution); !strings.Contains(diff, "-<<<<<<< upstream") || strings.Contains(diff, "fork.txt") {
		t.Fatalf("the review diff is not the resolution:\n%s", diff)
	}
	if pr := f.pr(1); !strings.Contains(pr.Body, "The merge has two review commits under `"+ref+"`") {
		t.Fatalf("PR body does not link the review commits:\n%s", pr.Body)
	}

	again, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || again.Head != done.Head || again.Session.ID != done.Session.ID {
		t.Fatalf("rerun: exit %d (%s) head %s, want %s", code, again.Reason, again.Head, done.Head)
	}
	if d := decisionFor(again, report.DecisionResolve, dest); d == nil || d.Status != report.DecisionActive {
		t.Fatalf("rerun lost the resolution: %+v", again.Decisions)
	}
}

// replay --stop-at opens the merge on a conflict, and continue finishes
// it. Stopping at the merge by its SHA again opens the saved resolution,
// and continue keeps it.
func TestMergeStrategyStopAtOpensTheMerge(t *testing.T) {
	t.Parallel()
	r, dest, onto, _ := conflictedMerge(t)
	for _, c := range []struct{ at, file string }{{"conflicts", ""}, {dest[:10], mergeResolved}} {
		rep, code := r.json("replay", "--onto", "upstream", "--stop-at", c.at)
		if rep.Repair == nil || rep.Repair.Carry != dest || rep.Repair.Start != onto || rep.Stop == nil || rep.Stop.At != dest {
			t.Fatalf("--stop-at %s: exit %d (%s) repair %+v stop %+v", c.at, code, rep.Reason, rep.Repair, rep.Stop)
		}
		f := filepath.Join(rep.Repair.Worktree, "f.txt")
		if got := r.read(f); c.file == "" && !strings.Contains(got, "<<<<<<<") || c.file != "" && got != c.file {
			t.Fatalf("--stop-at %s opened f.txt as %q", c.at, got)
		}
		r.write(f, mergeResolved)
		done, code := r.json("continue")
		if code != 0 || done.Outcome != report.Ready || done.Stop != nil || r.blob(done.SyncMerge, "f.txt") != mergeResolved {
			t.Fatalf("continue after --stop-at %s: exit %d outcome %s (%s) stop %+v", c.at, code, done.Outcome, done.Reason, done.Stop)
		}
	}
}

// publishedConflict publishes a conflicted merge sync and returns a
// fresh clone of the remote to push from, the PR URL and the published
// merge.
func publishedConflict(t *testing.T) (*repo, *repo, string, string, string, string, string) {
	t.Helper()
	r, dest, onto, remote := conflictedMerge(t)
	rep, code := r.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || rep.Publication == nil || rep.Publication.PR == "" {
		t.Fatalf("sync exit %d (%s)", code, rep.Reason)
	}
	f := &publishFork{repairFork: &repairFork{repo: r}, remote: remote}
	c := f.clone()
	c.git("checkout", "-q", "--detach", "origin/rebase-main")
	return r, c, dest, onto, remote, rep.Publication.PR, rep.SyncMerge
}

// A fix-up a person pushes on top of the published conflicted merge
// folds into the merge, and the result is still one merge commit.
func TestMergeStrategyResumeFoldsAFixUp(t *testing.T) {
	t.Parallel()
	r, c, dest, onto, remote, url, _ := publishedConflict(t)
	fix := c.commit("Resolve f.txt", map[string]string{"f.txt": mergeResolved})
	c.git("push", "-q", "origin", "HEAD:refs/heads/rebase-main")

	re, code := r.json("resume", url)
	if code != 0 || len(re.Publication.Unmapped) != 1 || re.Publication.Unmapped[0].SHA != fix ||
		!slices.Equal(re.Publication.Unmapped[0].Candidates, []string{dest}) {
		t.Fatalf("resume: exit %d (%s) publication %+v", code, re.Reason, re.Publication)
	}
	fold := "rebasebot edit " + dest[:12] + " --fold-in " + fix[:12]
	if !hasAction(re.NextActions, fold) || !strings.Contains(strings.Join(re.Summary, " "), "folded into the merge") {
		t.Fatalf("resume does not offer %q: %v %q", fold, re.NextActions, re.Summary)
	}
	if _, code := r.json(strings.Fields(fold)[1:]...); code != 0 {
		t.Fatalf("%s: exit %d", fold, code)
	}
	done, code := r.json("continue")
	if code != 0 || done.Outcome != report.Ready || r.blob(done.SyncMerge, "f.txt") != mergeResolved {
		t.Fatalf("continue: exit %d outcome %s (%s): %+v", code, done.Outcome, done.Reason, failing(done))
	}
	if d := decisionFor(done, report.DecisionResolve, dest); d == nil || !slices.Equal(d.FoldedIn, []string{fix}) {
		t.Fatalf("decision %+v", d)
	}
	if pub, code := r.json("publish"); code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Draft {
		t.Fatalf("publish: exit %d publish %+v", code, pub.Publish)
	}
	if head := r.git("--git-dir", remote, "rev-parse", "rebase-main"); head != done.SyncMerge || !slices.Equal(parents(r, head), []string{dest, onto}) {
		t.Fatalf("published %s, want the one merge %s", head, done.SyncMerge)
	}
}

// A merge a person pushes in place of the published one is its
// resolution when it merges the destination and onto, in that order:
// resume takes and verifies it, and publish writes it as the session's
// merge. Any other merge is refused, and nothing is resumed.
func TestMergeStrategyResumeTakesAReplacementMerge(t *testing.T) {
	t.Parallel()
	r, c, dest, onto, remote, url, published := publishedConflict(t)
	c.write("f.txt", mergeResolved)
	c.git("add", "f.txt")
	tree := c.git("write-tree")

	swapped := c.git("commit-tree", tree, "-p", onto, "-p", dest, "-m", "Merge the other way")
	c.git("push", "-q", "-f", "origin", swapped+":refs/heads/rebase-main")
	session := func() string {
		return r.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/sessions", "refs/rebasebot/saved") + r.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup")
	}
	before := session()
	reason, actions := failure(t, r.cli("resume", url, "--json"))
	if !strings.Contains(reason, "the PR branch holds merge "+swapped[:12]+" of "+onto[:12]+", "+dest[:12]) ||
		!strings.Contains(reason, "parents are destination "+dest[:12]+" and upstream "+onto[:12]+", in that order") ||
		!hasAction(actions, "git checkout --detach "+dest[:12]+" && git merge "+onto[:12]) {
		t.Fatalf("swapped parents: %s %v", reason, actions)
	}
	if session() != before {
		t.Fatal("the refused resume changed the session")
	}

	m := c.git("commit-tree", tree, "-p", dest, "-p", onto, "-m", "Merge upstream, resolved")
	c.git("push", "-q", "-f", "origin", m+":refs/heads/rebase-main")
	re, code := r.json("resume", url)
	if code != 0 || re.Outcome != report.Ready || len(re.Publication.Unmapped) != 0 || re.Publication.ExpectedHead != m {
		t.Fatalf("resume: exit %d outcome %s (%s) publication %+v: %+v", code, re.Outcome, re.Reason, re.Publication, failing(re))
	}
	d := decisionFor(re, report.DecisionResolve, dest)
	if d == nil || d.Status != report.DecisionActive || d.Tree != tree || !strings.Contains(d.Reason, m[:12]) ||
		!strings.Contains(strings.Join(re.Summary, " "), "Took merge "+m[:12]) || strings.Contains(strings.Join(re.Summary, " "), "rewritten") {
		t.Fatalf("decision %+v summary %q", d, re.Summary)
	}
	res := mergeResult(t, r, re, dest, onto)
	if res.Outcome != report.Proposed || re.SyncMerge == published || r.git("rev-parse", re.SyncMerge+"^{tree}") != tree {
		t.Fatalf("merge %s outcome %s", re.SyncMerge, res.Outcome)
	}
	if again, code := r.json("resume", url); code != 0 || len(again.Decisions) != len(re.Decisions) || again.Head != re.Head {
		t.Fatalf("resume again: exit %d decisions %d head %s", code, len(again.Decisions), again.Head)
	}
	if pub, code := r.json("publish"); code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Draft {
		t.Fatalf("publish: exit %d publish %+v", code, pub.Publish)
	}
	if head := r.git("--git-dir", remote, "rev-parse", "rebase-main"); head != re.SyncMerge {
		t.Fatalf("published %s, want %s", head, re.SyncMerge)
	}
}
