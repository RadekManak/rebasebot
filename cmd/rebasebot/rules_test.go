package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// ruleFork has policy in the shared base, so dest and upstream both
// carry it, then one carry and one upstream commit that each change file.
func ruleFork(t *testing.T, policy, file, base, upstream, carry string) (*repo, string) {
	t.Helper()
	return prepFork(t, policy, map[string]string{file: base, "other.txt": lines("o")},
		map[string]string{file: carry}, map[string]string{file: upstream})
}

func (r *repo) blob(rev, path string) string {
	r.t.Helper()
	return r.git("cat-file", "-p", rev+":"+path) + "\n"
}

// owned takes the carry's file whole, keeps Git's merge for comparison,
// and reports upstream's change as a note with its delta, not a flag.
func TestOwnedTakesTheForkVersionAndShowsUpstreamDelta(t *testing.T) {
	t.Parallel()
	r, carry := ruleFork(t, lines("rules:", "  - {paths: [OWNERS, '**/OWNERS'], as: owned}"), "OWNERS",
		lines("approvers:", "- alice"), lines("approvers:", "- upstream-bob"), lines("approvers:", "- fork-carol"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Rule {
		t.Fatalf("exit %d outcome %s result %s %s %+v", code, rep.Outcome, res.Outcome, rep.Reason, res.Checks)
	}
	if got := r.blob(res.ReplayedSHA, "OWNERS"); got != lines("approvers:", "- fork-carol") {
		t.Fatalf("owned result %q", got)
	}
	if res.GitTree == "" || res.GitTree == res.FinalTree || !strings.Contains(r.blob(res.GitTree, "OWNERS"), "<<<<<<<") {
		t.Fatalf("Git's own merge was not kept: git_tree %s final %s", res.GitTree, res.FinalTree)
	}
	if len(res.Rules) != 1 || !res.Rules[0].Applied || res.Rules[0].Rule != "owned" || res.Rules[0].Line != 2 ||
		!strings.Contains(res.Rules[0].UpstreamDelta, "+- upstream-bob") || len(res.Conflicts) != 1 {
		t.Fatalf("rules %+v conflicts %+v", res.Rules, res.Conflicts)
	}
	notes := checksNamed(res.Checks, "upstream-preserved")
	if len(notes) != 1 || notes[0].Result != report.Note || notes[0].Kind != "lost" || !slices.Contains(notes[0].Lines, "- upstream-bob") ||
		!strings.Contains(notes[0].Evidence, "declares this path owned (line 2)") {
		t.Fatalf("upstream's delta on the owned path is not a visible note: %+v", res.Checks)
	}
	final := checksNamed(rep.FinalChecks, "upstream-preserved")
	if len(final) != 1 || final[0].Result != report.Note || final[0].Path != "OWNERS" {
		t.Fatalf("final upstream-preserved %+v", rep.FinalChecks)
	}
	out := r.cli("report")
	if !strings.Contains(out.stdout, "rule owned (line 2) on OWNERS: took the carry's version whole") {
		t.Fatalf("report text does not show the rule:\n%s", out.stdout)
	}
}

// The repository need not have a submodule's commits, so owned leaves a
// submodule that one side removed and the other moved to a resolver.
func TestOwnedLeavesSubmodulesToAResolver(t *testing.T) {
	t.Parallel()
	for name, to := range map[string]struct{ carry, upstream string }{
		"upstream removes it":  {carry: "2"},
		"the carry removes it": {upstream: "2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			move := func(msg, to string) string {
				r.tick++
				if to == "" {
					r.git("update-index", "--force-remove", "vendor/sub")
				} else {
					r.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat(to, 40)+",vendor/sub")
				}
				r.git("commit", "-q", "-m", msg)
				return r.git("rev-parse", "HEAD")
			}
			r.commit("base", map[string]string{".rebasebot.yaml": lines("rules:", "  - {paths: [vendor/sub], as: owned}")})
			move("add the submodule", "1")
			r.git("branch", "upstream")
			carry := move("carry: move the submodule", to.carry)
			r.git("checkout", "-q", "upstream")
			move("upstream moves the submodule", to.upstream)
			r.git("checkout", "-q", "main")

			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			res := resultFor(t, rep, carry)
			if code != 2 || res.Outcome != report.Pending || len(res.Rules) != 1 || res.Rules[0].Applied || !strings.Contains(res.Rules[0].Evidence, "needs a resolver") {
				t.Fatalf("exit %d result %s rules %+v", code, res.Outcome, res.Rules)
			}
		})
	}
}

// prefer-fork favors the carry on colliding hunks, and the result is still
// checked: an upstream deletion the carry edited passes, and a line
// upstream changed that the fork's side replaces is flagged as lost.
func TestPreferForkIsCheckedLikeAnyResolution(t *testing.T) {
	t.Parallel()
	policy := lines("rules:", "  - {paths: [Makefile, '**/Dockerfile*'], as: prefer-fork}")
	base := numbered(6, nil)

	r, carry := ruleFork(t, policy, "images/Dockerfile.rhel", base, numbered(6, map[int]string{3: "upstream 3"}), numbered(6, map[int]string{3: "fork 3"}))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 3 || res.Outcome != report.Rule || r.blob(res.ReplayedSHA, "images/Dockerfile.rhel") != numbered(6, map[int]string{3: "fork 3"}) {
		t.Fatalf("exit %d outcome %s result %s", code, rep.Outcome, res.Outcome)
	}
	lost := checksNamed(res.Checks, "upstream-preserved")
	if len(lost) != 1 || lost[0].Result != report.Flag || lost[0].Kind != "lost" || !slices.Equal(lost[0].Lines, []string{"upstream 3"}) {
		t.Fatalf("prefer-fork hid an upstream loss: %+v", res.Checks)
	}

	upDeletes := lines("line 1", "line 2", "line 4", "line 5", "line 6")
	r, carry = ruleFork(t, policy, "Makefile", base, upDeletes, numbered(6, map[int]string{3: "fork 3"}))
	rep, code = r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res = resultFor(t, rep, carry)
	if code != 0 || res.Outcome != report.Rule || r.blob(res.ReplayedSHA, "Makefile") != numbered(6, map[int]string{3: "fork 3"}) {
		t.Fatalf("exit %d outcome %s %s result %s %+v", code, rep.Outcome, rep.Reason, res.Outcome, res.Checks)
	}
}

// union keeps both sides. It settles an append on both sides cleanly,
// and a resurrected upstream deletion is still flagged.
func TestUnionKeepsBothSidesAndFlagsResurrection(t *testing.T) {
	t.Parallel()
	policy := lines("rules:", "  - {paths: [.gitignore], as: union}")
	r, carry := ruleFork(t, policy, ".gitignore", lines("*.o"), lines("*.o", "a.out"), lines("*.o", "*.tmp"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 0 || res.Outcome != report.Rule || r.blob(res.ReplayedSHA, ".gitignore") != lines("*.o", "a.out", "*.tmp") {
		t.Fatalf("exit %d %s %s result %s %+v", code, rep.Outcome, rep.Reason, res.Outcome, res.Checks)
	}

	r, carry = ruleFork(t, policy, ".gitignore", lines("a", "b", "c", "d"), lines("a", "d"), lines("a", "b", "C", "d"))
	rep, code = r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res = resultFor(t, rep, carry)
	if code != 3 || res.Outcome != report.Rule {
		t.Fatalf("exit %d result %s", code, res.Outcome)
	}
	back := checksNamed(res.Checks, "upstream-preserved")
	if len(back) != 1 || back[0].Result != report.Flag || back[0].Kind != "resurrected" || !slices.Equal(back[0].Lines, []string{"b"}) {
		t.Fatalf("union's resurrected line was not flagged: %+v", res.Checks)
	}
}

// A rule that empties a nonempty carry is a Rule result with an intent
// flag, never Empty.
func TestRuleThatEmptiesACarryIsFlagged(t *testing.T) {
	t.Parallel()
	r, carry := ruleFork(t, lines("rules:", "  - {paths: [list.txt], as: union}"), "list.txt",
		lines("a", "x", "c"), lines("a", "y", "c"), lines("a", "c"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 3 || res.Outcome != report.Rule || res.FinalTree != res.ParentTree {
		t.Fatalf("exit %d result %s final %s parent %s", code, res.Outcome, res.FinalTree, res.ParentTree)
	}
	intent := checksNamed(res.Checks, "intent-preserved")
	if len(intent) != 1 || intent[0].Result != report.Flag || intent[0].Kind != "empty-after-conflict" {
		t.Fatalf("a rule-emptied carry was not flagged: %+v", res.Checks)
	}
}

// Without a regenerate command, a generated conflict stays pending and names its path.
func TestGeneratedWithoutRegenerateNeedsAResolver(t *testing.T) {
	t.Parallel()
	r, carry := ruleFork(t, lines("rules:", "  - {paths: ['vendor/**', go.sum], as: generated}", "  - {paths: ['**'], as: owned}"),
		"vendor/lib/lib.go", lines("v1"), lines("v2-upstream"), lines("v2-fork"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 2 || rep.Outcome != report.NeedsResolver || res.Outcome != report.Pending {
		t.Fatalf("exit %d %s result %s", code, rep.Outcome, res.Outcome)
	}
	if len(res.Rules) != 1 || res.Rules[0].Applied || res.Rules[0].Rule != "generated" || !strings.Contains(res.Evidence, "regeneration required for generated vendor/lib/lib.go") {
		t.Fatalf("rules %+v evidence %q", res.Rules, res.Evidence)
	}
	regen := checksNamed(res.Checks, "regeneration-required")
	if len(regen) != 1 || regen[0].Result != report.Fail || regen[0].Path != "vendor/lib/lib.go" {
		t.Fatalf("checks %+v", res.Checks)
	}
	if got := r.blob(res.ReplayedSHA, "vendor/lib/lib.go"); !strings.Contains(got, "v2-fork") || !strings.Contains(got, "v2-upstream") {
		t.Fatalf("the carry's generated change was not kept for repair: %q", got)
	}
	if out := r.cli("sync", "--onto", "upstream", "--no-publish"); !strings.Contains(out.stdout, "regeneration required") {
		t.Fatalf("text does not say regeneration is required:\n%s", out.stdout)
	}
}

// Rules apply per path: a carry with an owned conflict and an uncovered
// code conflict settles the owned path while staying Pending on the
// uncovered path, and only the uncovered path goes to the repair worktree.
func TestPartlySettledCarryStaysPending(t *testing.T) {
	t.Parallel()
	r, carry := prepFork(t, lines("rules:", "  - {paths: [OWNERS], as: owned}"), map[string]string{"OWNERS": lines("a"), "main.go": lines("x")},
		map[string]string{"OWNERS": lines("fork"), "main.go": lines("fork")}, map[string]string{"OWNERS": lines("up"), "main.go": lines("up")})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 2 || res.Outcome != report.Pending || len(res.Rules) != 1 || !res.Rules[0].Applied ||
		!strings.Contains(res.Rules[0].UpstreamDelta, "+up") {
		t.Fatalf("exit %d result %s rules %+v", code, res.Outcome, res.Rules)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "main.go" {
		t.Fatalf("conflicts %+v, want only main.go", res.Conflicts)
	}
	if got := r.blob(res.ReplayedSHA, "OWNERS"); got != lines("fork") {
		t.Fatalf("OWNERS was not settled in pending commit: %q", got)
	}
	if got := r.blob(res.ReplayedSHA, "main.go"); !strings.Contains(got, "<<<<<<<") {
		t.Fatalf("main.go should still hold conflict markers: %q", got)
	}
	if res.GitTree == "" || !strings.Contains(r.blob(res.GitTree, "OWNERS"), "<<<<<<<") {
		t.Fatalf("git_tree %q did not preserve Git's unmodified merge of OWNERS", res.GitTree)
	}

	opened, code := r.json("next")
	if code != 0 || opened.Repair == nil || !slices.Equal(opened.Repair.Conflicted, []string{"main.go"}) {
		t.Fatalf("next: exit %d repair %+v", code, opened.Repair)
	}
	if got := r.read(filepath.Join(opened.Repair.Worktree, "OWNERS")); got != lines("fork") {
		t.Fatalf("repair worktree OWNERS %q, want settled fork version", got)
	}
	r.write(filepath.Join(opened.Repair.Worktree, "main.go"), lines("up", "fork"))
	done, code := r.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d outcome %s (%s) checks %+v", code, done.Outcome, done.Reason, failing(done))
	}
	if got := r.blob(done.Head, "OWNERS"); got != lines("fork") {
		t.Fatalf("final OWNERS %q, want fork", got)
	}
}

const classifyPolicy = `classify:
  - {subject: '^UPSTREAM: <drop>:', as: drop}
  - {subject: '^UPSTREAM: ([\d|]+):', as: upstream-pr, pr: $1}
  - {subject: '^UPSTREAM: <carry>:', as: carry}
rules:
  - {paths: [OWNERS], as: owned}
`

// classify tags every carry. The plan reproduces dest with the drop
// still in it, then the sync omits the drop with its reason and diff and
// keeps an upstream-pr carry.
func TestClassifyDropsAfterThePlanReproducesDest(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": classifyPolicy, "a.txt": lines("a")})
	r.git("branch", "upstream")
	drop := r.commit("UPSTREAM: <drop>: regenerate bindata", map[string]string{"gen.txt": lines("generated")})
	keep := r.commit("UPSTREAM: <carry>: keep a fork file", map[string]string{"b.txt": lines("b")})
	pr := r.commit("UPSTREAM: 123|456: backport a fix", map[string]string{"c.txt": lines("c")})
	plain := r.commit("Fork tweak", map[string]string{"d.txt": lines("d")})
	r.upstreamHas("upstream", map[string]string{"u.txt": lines("u")})

	p, code := r.json("plan", "--onto", "upstream")
	if code != 0 || p.Plan.Reproduction.Result != report.Pass || len(p.Plan.Carries) != 4 ||
		!strings.Contains(p.Plan.Reproduction.Evidence, "the 4 planned carries") {
		t.Fatalf("plan exit %d %+v", code, p.Plan.Reproduction)
	}
	tags := map[string]string{}
	for _, c := range p.Plan.Carries {
		tags[c.SHA] = c.Tag
	}
	if tags[drop] != "drop" || tags[keep] != "carry" || tags[pr] != "upstream-pr" || tags[plain] != "untagged" || !slices.Equal(p.Plan.Carries[2].PRs, []int{123, 456}) {
		t.Fatalf("tags %v prs %v", tags, p.Plan.Carries[2].PRs)
	}
	if !strings.Contains(p.Plan.Carries[0].Classified, "classify entry 1 (line 2)") {
		t.Fatalf("classified %q", p.Plan.Carries[0].Classified)
	}

	explain := r.cli("plan", "--onto", "upstream", "--explain")
	for _, want := range []string{
		"Classify, first match wins; unmatched commits are untagged carries: 1. line 2: /^UPSTREAM: <drop>:/ as drop;",
		"1 carries tagged drop replay in the reproduction check, then are omitted",
		"1 carries tagged upstream-pr stay in the replay",
		"Path rules, first match wins, settle only conflicted paths, and Git's own merge is kept for comparison: 1. line 6: OWNERS as owned.",
		"regenerate bindata [drop: omitted after reproduction]",
		"backport a fix [upstream-pr(#123, #456)]",
		"tagged drop: classify entry 1 (line 2) matches subject /^UPSTREAM: <drop>:/",
		"tagged untagged: no classify entry matches the subject",
	} {
		if !strings.Contains(explain.stdout, want) {
			t.Errorf("plan --explain lacks %q:\n%s", want, explain.stdout)
		}
	}

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("sync exit %d %s: %s", code, rep.Outcome, rep.Reason)
	}
	d := resultFor(t, rep, drop)
	if d.Outcome != report.Dropped || !strings.Contains(d.Evidence, "tagged drop by classify entry 1") || !strings.Contains(d.Diff, "+generated") ||
		len(d.Checks) != 1 || d.Checks[0].Name != "classify" || d.Checks[0].Result != report.Note {
		t.Fatalf("drop result %+v", d)
	}
	if res := resultFor(t, rep, pr); res.Outcome != report.Clean || len(checksNamed(res.Checks, "classify")) != 1 {
		t.Fatalf("upstream-pr result %+v", res)
	}
	if files := r.git("ls-tree", "--name-only", rep.Head); files != ".rebasebot.yaml\na.txt\nb.txt\nc.txt\nd.txt\nu.txt" {
		t.Fatalf("the dropped gen.txt should be gone, the rest kept: %q", files)
	}
	accounted := checksNamed(rep.FinalChecks, "drops-accounted")
	if len(accounted) != 1 || !strings.Contains(accounted[0].Evidence, drop[:12]) {
		t.Fatalf("final checks %+v", rep.FinalChecks)
	}
}

// The policy comes from dest's tip, never from upstream or the working
// tree, so neither can declare a path owned and hide a conflict.
func TestPolicyComesOnlyFromDest(t *testing.T) {
	t.Parallel()
	r, carry := prepFork(t, "", map[string]string{"OWNERS": lines("a")}, map[string]string{"OWNERS": lines("fork")},
		map[string]string{"OWNERS": lines("up"), ".rebasebot.yaml": lines("rules:", "  - {paths: [OWNERS], as: owned}")})
	r.write(".rebasebot.yaml", lines("rules:", "  - {paths: ['**'], as: owned}"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 2 || res.Outcome != report.Pending || len(res.Rules) != 0 || len(rep.Inputs.Policy.Rules) != 0 {
		t.Fatalf("exit %d result %s rules %+v policy %+v", code, res.Outcome, res.Rules, rep.Inputs.Policy)
	}
}

// A carry classify omitted is kept only by changing .rebasebot.yaml on
// dest, so next, show and drop say that instead of offering drop --undo
// or recording a second drop.
func TestClassifyDroppedCarryPointsAtThePolicy(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": classifyPolicy, "a.txt": lines("a")})
	r.git("branch", "upstream")
	drop := r.commit("UPSTREAM: <drop>: regenerate bindata", map[string]string{"gen.txt": lines("generated")})
	r.commit("UPSTREAM: <carry>: keep a fork file", map[string]string{"b.txt": lines("b")})
	r.upstreamHas("upstream", map[string]string{"u.txt": lines("u")})
	if rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 0 || resultFor(t, rep, drop).Outcome != report.Dropped {
		t.Fatalf("sync exit %d %s: %s", code, rep.Outcome, rep.Reason)
	}
	const why = "omitted from this sync by .rebasebot.yaml: classify entry 1 (line 2) matches subject /^UPSTREAM: <drop>:/, which tags it drop. To keep it, change classify in .rebasebot.yaml on the destination branch and sync again"
	explain := "rebasebot plan --onto " + r.git("rev-parse", "upstream") + " --explain"
	pointsAtPolicy := func(name, reason string, actions []report.Action) {
		t.Helper()
		if !strings.Contains(reason, why) || len(actions) != 1 || actions[0].Command != explain {
			t.Errorf("%s: %q %+v", name, reason, actions)
		}
	}

	next, code := r.json("next", drop[:10])
	if code != 1 {
		t.Fatalf("next exit %d", code)
	}
	pointsAtPolicy("next", next.Reason, next.NextActions)

	undo, code := r.json("drop", "--undo", drop[:10])
	if code != 1 || !strings.Contains(undo.Reason, "drop --undo restores only drops recorded in this session, so nothing changed") {
		t.Fatalf("drop --undo exit %d: %s", code, undo.Reason)
	}
	pointsAtPolicy("drop --undo", undo.Reason, undo.NextActions)

	show, code := r.json("show", drop[:10])
	if code != 0 {
		t.Fatalf("show exit %d", code)
	}
	pointsAtPolicy("show", strings.Join(show.Summary, " "), show.NextActions)

	for _, args := range [][]string{{"drop", drop[:10]}, {"drop", drop[:10], "--reason", "manual", "--dry-run"}, {"drop", drop[:10], "--reason", "manual"}} {
		rep, code := r.json(args...)
		if code != 0 || len(rep.Decisions) != 0 || !strings.Contains(strings.Join(rep.Summary, " "), why+". Nothing changed.") {
			t.Fatalf("%v exit %d decisions %+v summary %q", args, code, rep.Decisions, rep.Summary)
		}
		pointsAtPolicy(strings.Join(args, " "), strings.Join(rep.Summary, " "), rep.NextActions)
	}
	if rep, _ := r.json("show", drop[:10]); len(rep.Decisions) != 0 || resultFor(t, rep, drop).Outcome != report.Dropped {
		t.Fatalf("the session changed: %+v", rep.Decisions)
	}

	fold, code := r.json("edit", drop[:10], "--fold-in", "HEAD")
	if code != 1 {
		t.Fatalf("edit --fold-in exit %d", code)
	}
	pointsAtPolicy("edit --fold-in", fold.Reason, fold.NextActions)

	stopped, code := r.json("replay", "--onto", "upstream", "--stop-at", drop[:10])
	if code != 0 || stopped.Stop != nil || !strings.Contains(strings.Join(stopped.Summary, " "), why+", so the replay ran to the end without stopping.") ||
		strings.Contains(strings.Join(stopped.Summary, " "), "drop --undo") {
		t.Fatalf("replay --stop-at drop: exit %d stop %+v summary %q", code, stopped.Stop, stopped.Summary)
	}
}
