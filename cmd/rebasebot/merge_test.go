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
	if pr := f.pr(1); pr.HeadSHA != rep.Head || pr.Draft || !strings.Contains(pr.Body, "Merges upstream "+onto[:12]+" into "+dest[:12]) {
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

// A merge no rule settles is published as the merge commit with Git's
// markers in the conflicted path, and the PR is marked as needing a
// resolver. The repair commands that work carry by carry are refused.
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
	if slices.ContainsFunc(rep.NextActions, func(a report.Action) bool { return strings.HasPrefix(a.Command, "rebasebot next") }) {
		t.Fatalf("next actions offer a refused command: %+v", rep.NextActions)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"next"}, "repairing a strategy: merge sync is not supported yet; merge commit " + rep.SyncMerge[:12]},
		{[]string{"continue"}, "repairing a strategy: merge sync is not supported yet"},
		{[]string{"edit", dest[:12]}, "repairing a strategy: merge sync is not supported yet"},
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
	r, dest, _, _ := mergeFork(t, "",
		map[string]string{"f.txt": lines("a")},
		map[string]string{"fork.txt": lines("fork")},
		map[string]string{"up.txt": lines("up")})
	past := r.syncMerge(dest, "upstream")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"sync", "--onto", "upstream", "--no-publish", "--exclude-commits", dest[:12], "--reason", "x"}, "--exclude-commits does not apply under strategy: merge, which merges downstream as one change; revert those commits in an ordinary PR"},
		{[]string{"sync", "--onto", "upstream", "--no-publish", "--force-rebase"}, "--force-rebase does not apply under strategy: merge"},
		{[]string{"replay", "--onto", "upstream", "--stop-at", "conflicts"}, "--stop-at cannot stop a strategy: merge sync yet"},
		{[]string{"audit", "--sync", past, "--landed", past}, "audit checks a sync made by strategy: replay, and the policy of " + dest[:12] + " picks strategy: merge"},
	} {
		if out := r.cli(c.args...); out.code != 1 || !strings.Contains(out.stderr, c.want) {
			t.Errorf("%v: exit %d, want %q\n%s", c.args, out.code, c.want, out.stderr)
		}
	}
	if rep, code := r.json("plan", "--onto", "upstream"); code != 0 || rep.Plan.Strategy != "merge" || rep.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("plan exit %d %+v", code, rep.Plan)
	}
}
