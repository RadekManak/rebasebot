package main

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// pastFork is a fork with no policy whose past syncs people merged by
// hand: main holds dest, one fork commit since base, and upstream holds
// onto.
type pastFork struct {
	*repo
	dest, onto string
}

func newPastFork(t *testing.T, base, carry, upstream map[string]string) *pastFork {
	t.Helper()
	r, dest := prepFork(t, "", base, carry, upstream)
	return &pastFork{repo: r, dest: dest, onto: r.git("rev-parse", "upstream")}
}

// cleanPastFork is a fork whose merge with upstream has no conflict.
func cleanPastFork(t *testing.T) *pastFork {
	t.Helper()
	return newPastFork(t,
		map[string]string{"f.txt": numbered(12, nil)},
		map[string]string{"f.txt": numbered(12, map[int]string{2: "fork 2"}), "fork.txt": lines("fork one", "fork two")},
		map[string]string{"f.txt": numbered(12, map[int]string{10: "up 10"}), "up.txt": lines("up")})
}

// mergeTree commits tree's content as a merge of the parents, in the
// order given, and moves branch to it.
func (r *repo) mergeTree(branch, msg string, files map[string]string, first, second string) string {
	r.t.Helper()
	r.git("checkout", "-q", "-B", branch, first)
	r.tick++
	// A conflict is fine: files hold the resolution.
	r.sh("git merge -q --no-ff --no-commit " + second)
	for p, c := range files {
		r.write(filepath.Join(r.dir, p), c)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// land merges a PR branch into main with a merge commit, the way GitHub
// does, and returns that merge.
func (r *repo) land(branch, title string) string {
	r.t.Helper()
	r.git("checkout", "-q", "main")
	return r.mergeNoFF(branch, title)
}

// history runs audit without --sync and decodes its one result.
func (r *repo) history(args ...string) (report.History, int) {
	r.t.Helper()
	var h report.History
	args = append([]string{"audit"}, args...)
	res := r.cli(append(args, "--json")...)
	decodeOne(r.t, args, res, &h)
	return h, res.code
}

func syncIDs(h report.History) []string {
	var out []string
	for _, s := range h.Syncs {
		out = append(out, s.SyncMerge)
	}
	return out
}

func kinds(l *report.Landing) []string {
	var out []string
	for _, c := range l.Commits {
		out = append(out, c.Kind+" "+c.SHA)
	}
	return out
}

func wantLanding(t *testing.T, rep report.Report, want report.Landing, commits ...string) {
	t.Helper()
	l := rep.Landing
	if l == nil {
		t.Fatalf("no landing in the %s report", rep.Command)
	}
	if l.Branch != want.Branch || l.Merge != want.Merge || l.Tip != want.Tip || l.Later != want.Later || l.Base != want.Base || l.NextSync != want.NextSync || l.Destination == "" {
		t.Errorf("landing %+v\nwant %+v", *l, want)
	}
	if got := kinds(l); !slices.Equal(got, commits) {
		t.Errorf("commits that belong to the sync %v, want %v", got, commits)
	}
}

// wantMergeAudit checks that a past merge was audited as a merge of dest
// and onto.
func wantMergeAudit(t *testing.T, rep report.Report, merge, dest, onto string) report.Result {
	t.Helper()
	if rep.Plan.Strategy != "merge" || rep.SyncMerge != merge || rep.Inputs.DestTip != dest || rep.Inputs.Onto != onto || len(rep.Results) != 1 {
		t.Fatalf("audited %s as %s of dest %s onto %s with %d results (%s)\nwant merge %s of dest %s onto %s",
			rep.SyncMerge, rep.Plan.Strategy, rep.Inputs.DestTip, rep.Inputs.Onto, len(rep.Results), rep.Reason, merge, dest, onto)
	}
	return rep.Results[0]
}

// A clean merge that landed by a PR passes. Commits that reached main
// after the PR are later work, not part of the sync.
func TestAuditMergeSyncLandedByPR(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.git("checkout", "-q", "-b", "sync")
	m := f.mergeNoFF("upstream", "Merge upstream/main into main")
	pr := f.land("sync", "Merge pull request #1 from bot/sync")
	f.commit("later work", map[string]string{"fork.txt": lines("changed later")})

	rep, code := f.json("audit", "--sync", m)
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	res := wantMergeAudit(t, rep, m, f.dest, f.onto)
	if res.Outcome != report.Clean || res.Landed == nil || res.Landed.SHA != m || !res.Landed.TreeEqual {
		t.Fatalf("merge result %+v landed %+v", res, res.Landed)
	}
	wantLanding(t, rep, report.Landing{Branch: "main", Merge: pr, Tip: m, Later: 1})
	if rep.Head != m || rep.Session != nil {
		t.Fatalf("head %s session %v", rep.Head, rep.Session)
	}
	text := f.cli("audit", "--sync", m).stdout
	for _, want := range []string{"Audited merge sync " + m[:7], "Landed in main by merge " + pr[:7], "1 later commit on main"} {
		if !strings.Contains(text, want) {
			t.Errorf("audit text lacks %q:\n%s", want, text)
		}
	}
	if c, _ := f.compactJSON("audit", "--sync", m); c.Landing == nil || c.Landing.Merge != pr {
		t.Errorf("compact landing %+v", c.Landing)
	}
}

// toolSync lands, by PR, a merge this tool made with its regenerate
// commit and a person's fix-up on top. It returns the saved sync and the
// fix-up. runs counts what the policy's commands ran.
func toolSync(t *testing.T, fix map[string]string) (r *repo, rep report.Report, fixup, landing, runs string) {
	t.Helper()
	runs = filepath.Join(t.TempDir(), "runs")
	policy := lines(
		"strategy: merge",
		"regenerate:",
		"  run: 'sha256sum src.txt > gen.txt && echo ran >> "+runs+"'",
		"  outputs: [gen.txt]",
		"verify:",
		"  - 'echo ran >> "+runs+"'",
	)
	base := numbered(10, nil)
	r, _ = prepFork(t, policy,
		map[string]string{"src.txt": base, "gen.txt": sum(base)},
		map[string]string{"src.txt": numbered(10, map[int]string{2: "fork 2"}), "fork.txt": lines("gate: pre-upgrade", "gate: post-upgrade", "other")},
		map[string]string{"src.txt": numbered(10, map[int]string{8: "up 8"})})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.RegenCommit == "" {
		t.Fatalf("sync exit %d (%s) regenerate commit %q: %+v", code, rep.Reason, rep.RegenCommit, failing(rep))
	}
	r.git("checkout", "-q", "-b", "sync", rep.Head)
	fixup = r.commit("fix the upstream test", fix)
	landing = r.land("sync", "Merge pull request #2 from bot/sync")
	return r, rep, fixup, landing, runs
}

// A regenerate commit and a person's fix-up pushed to the sync's PR
// belong to the sync. The audit names both and runs none of the policy's
// commands.
func TestAuditMergeSyncNamesItsFollowUps(t *testing.T) {
	t.Parallel()
	r, synced, fixup, landing, runs := toolSync(t, map[string]string{"test.txt": lines("fixed")})
	before := runCount(t, runs)
	rep, code := r.json("audit", "--sync", synced.SyncMerge)
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, synced.SyncMerge, synced.Inputs.DestTip, synced.Inputs.Onto)
	wantLanding(t, rep, report.Landing{Branch: "main", Merge: landing, Tip: fixup},
		report.SyncRegenerate+" "+synced.RegenCommit, report.SyncFollowUp+" "+fixup)
	if rep.Head != fixup || runCount(t, runs) != before {
		t.Fatalf("head %s, want %s; commands ran %d times, want %d", rep.Head, fixup, runCount(t, runs), before)
	}
	for _, c := range append(prepChecks(rep), repoChecks(rep)...) {
		if c.Result != report.Note {
			t.Errorf("historical command check %+v", c)
		}
	}
	text := r.cli("audit", "--sync", synced.SyncMerge).stdout
	for _, want := range []string{"2 commits after the merge belong to the sync", synced.RegenCommit[:7] + " [regenerate]", fixup[:7] + " [follow-up] fix the upstream test"} {
		if !strings.Contains(text, want) {
			t.Errorf("audit text lacks %q:\n%s", want, text)
		}
	}
}

// A fix-up that deletes the fork's own lines to make an upstream test
// pass is flagged, and the finding names the fix-up, not the merge.
func TestAuditFlagsForkLinesAFollowUpDeleted(t *testing.T) {
	t.Parallel()
	r, synced, fixup, _, _ := toolSync(t, map[string]string{"fork.txt": lines("other")})
	rep, code := r.json("audit", "--sync", synced.SyncMerge)
	res := wantMergeAudit(t, rep, synced.SyncMerge, synced.Inputs.DestTip, synced.Inputs.Onto)
	if code != 3 || rep.Outcome != report.VerificationFailed || report.Worst(res.Checks) != report.Pass {
		t.Fatalf("exit %d outcome %s, checks on the merge %+v", code, rep.Outcome, res.Checks)
	}
	lost := checksNamed(failing(rep), "intent-preserved")
	if len(lost) != 1 || lost[0].Path != "fork.txt" || lost[0].Kind != "lost-addition" || lost[0].Commit != fixup ||
		!slices.Equal(lost[0].Lines, []string{"gate: post-upgrade", "gate: pre-upgrade"}) {
		t.Fatalf("findings %+v", failing(rep))
	}
	if !hasAction(rep.NextActions, "git show "+fixup[:12]+" -- fork.txt") {
		t.Fatalf("next actions %+v", rep.NextActions)
	}
	text := r.cli("audit", "--sync", synced.SyncMerge).stdout
	if !strings.Contains(text, "since "+fixup[:7]+" · fix the upstream test") {
		t.Fatalf("the text does not name the fix-up:\n%s", text)
	}

	h, code := r.history("--onto", "upstream")
	if code != 3 || h.Outcome != report.VerificationFailed || len(h.Syncs) != 1 || h.Syncs[0].Findings != 1 || !slices.Equal(h.Syncs[0].Flagged, []string{"fork.txt"}) {
		t.Fatalf("audit without --sync: exit %d %+v", code, h)
	}
}

// A sync's PR can add refresh: or regenerate: and hold what that command
// made. The policy before the sync has no such command, so its declared
// outputs are unknown there.
func TestAuditMergeSyncWhosePRAddsItsPreparation(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"refresh", "regenerate"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := cleanPastFork(t)
			f.git("checkout", "-q", "-b", "sync")
			m := f.mergeNoFF("upstream", "Merge upstream/main into main")
			f.commit("Add the policy", map[string]string{".rebasebot.yaml": "strategy: merge\n" + name + ":\n  run: 'echo made > made.txt'\n  outputs: [made.txt]\n"})
			f.write(filepath.Join(f.dir, "made.txt"), lines("made"))
			f.git("add", "made.txt")
			f.git("commit", "-q", "-m", "rebasebot: "+name, "-m", "Written by rebasebot from the policy's "+name+" command:")
			made := f.git("rev-parse", "HEAD")
			f.land("sync", "Merge pull request #1 from dev/sync")

			rep, code := f.json("audit", "--sync", m)
			if bad := failing(rep); code != 3 || len(bad) != 1 || bad[0].Name != "policy-from-destination" || !slices.Contains(kinds(rep.Landing), name+" "+made) {
				t.Fatalf("exit %d (%s), commits %v, findings %+v; want only the new policy", code, rep.Reason, kinds(rep.Landing), bad)
			}
			notes := checksNamed(rep.FinalChecks, "declared-outputs")
			if len(notes) != 1 || notes[0].Result != report.Note || notes[0].Commit != made {
				t.Errorf("checks of the outputs %+v", notes)
			}
			if h, code := f.history("--onto", "upstream"); code != 3 || !slices.Equal(syncIDs(h), []string{m}) || h.Syncs[0].Findings != 1 {
				t.Errorf("audit without --sync: exit %d %+v", code, h)
			}
		})
	}
}

// People made conflicted merges on a branch of upstream, so upstream is
// the first parent. The branch the PR landed on tells which parent is the
// destination, and each loss is charged to the right side.
func TestAuditMergeSyncWithReversedParents(t *testing.T) {
	t.Parallel()
	f := newPastFork(t,
		map[string]string{"go.mod": lines("a 1", "b 1", "c 1"), "x.txt": lines("x")},
		map[string]string{"go.mod": lines("a 1", "b fork", "c 1"), "fork.txt": lines("fork")},
		map[string]string{"go.mod": lines("a 1", "b up", "c 1"), "x.txt": lines("x", "up x")})
	m := f.mergeTree("sync", "merge main into upstream", map[string]string{"go.mod": lines("a 1", "b fork", "c 1")}, "upstream", "main")
	pr := f.land("sync", "Merge pull request #267 from dev/sync")
	if ps := parents(f.repo, m); !slices.Equal(ps, []string{f.onto, f.dest}) {
		t.Fatalf("parents %v are not reversed", ps)
	}

	rep, code := f.json("audit", "--sync", m)
	res := wantMergeAudit(t, rep, m, f.dest, f.onto)
	if code != 3 || res.Outcome != report.Proposed || len(res.Conflicts) != 1 || res.Conflicts[0].Path != "go.mod" {
		t.Fatalf("exit %d outcome %s conflicts %+v", code, res.Outcome, res.Conflicts)
	}
	lost := checksNamed(res.Checks, "upstream-preserved")
	if len(lost) != 1 || lost[0].Kind != "lost" || !slices.Equal(lost[0].Lines, []string{"b up"}) || report.Worst(checksNamed(res.Checks, "intent-preserved")) != report.Pass {
		t.Fatalf("checks %+v", res.Checks)
	}
	if rep.Reason != "review 1 finding on 1 commit" || report.Worst(rep.FinalChecks) == report.Flag {
		t.Errorf("the merge's finding is repeated on the final tree: %s %+v", rep.Reason, rep.FinalChecks)
	}
	wantLanding(t, rep, report.Landing{Branch: "main", Merge: pr, Tip: m})
	if !strings.Contains(rep.Landing.Destination, "second parent") {
		t.Errorf("destination evidence %q", rep.Landing.Destination)
	}
	// The suggested diff compares with upstream, which is not the parent
	// the usual order puts there.
	if !hasAction(rep.NextActions, "git diff "+f.onto[:12]+" "+m[:12]+" -- go.mod") {
		t.Errorf("next actions %+v", rep.NextActions)
	}

	rep, code = f.json("replay", "--sync", m)
	res = wantMergeAudit(t, rep, rep.SyncMerge, f.dest, f.onto)
	if code != 2 || res.Outcome != report.Pending || res.Landed == nil || res.Landed.SHA != m || !slices.Equal(res.Landed.DifferingPaths, []string{"go.mod"}) {
		t.Fatalf("replay exit %d %+v landed %+v", code, res, res.Landed)
	}
	if ps := parents(f.repo, rep.SyncMerge); !slices.Equal(ps, []string{f.dest, f.onto}) {
		t.Fatalf("the replayed merge has parents %v", ps)
	}
}

// Someone who keeps the destination's side whole in a reversed merge
// gives it its second parent's tree, as a replay sync's merge has. The
// destination is still known, so upstream's loss is flagged.
func TestAuditReversedMergeThatKeptDownstreamWhole(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.tick++
	m := f.git("commit-tree", "main^{tree}", "-p", "upstream", "-p", "main", "-m", "merge")
	f.git("branch", "sync", m)
	f.land("sync", "Merge pull request #4 from dev/sync")
	rep, code := f.json("audit", "--sync", m)
	res := wantMergeAudit(t, rep, m, f.dest, f.onto)
	if code != 3 || !slices.ContainsFunc(res.Checks, func(c report.Check) bool { return c.Name == "upstream-preserved" && c.Path == "up.txt" && c.Open() }) {
		t.Fatalf("exit %d checks %+v", code, res.Checks)
	}
}

// A merge made straight on the branch has only its parent order to tell
// the sides apart, so audit and replay refuse until --onto names
// upstream. Nothing after such a merge belongs to it but the commits this
// tool wrote.
func TestDirectMergeSyncNeedsUpstreamNamed(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"downstream first", "upstream first"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			f := cleanPastFork(t)
			first, second := "main", "upstream"
			if order == "upstream first" {
				first, second = "upstream", "main"
			}
			m := f.mergeTree("work", "sync", nil, first, second)
			f.git("checkout", "-q", "-B", "main", m)
			f.git("branch", "-q", "-D", "work")
			later := f.commit("ordinary work", map[string]string{"later.txt": lines("later")})
			f.git("update-ref", "refs/remotes/kube/main", "upstream")

			for _, cmd := range []string{"audit", "replay"} {
				out := f.cli(cmd, "--sync", m)
				if out.code != 1 || !strings.Contains(out.stderr, "cannot tell which parent of "+m[:12]+" is the destination") ||
					!strings.Contains(out.stderr, "rebasebot "+cmd+" --sync "+m[:12]+" --onto refs/remotes/kube/main") {
					t.Fatalf("%s: exit %d\n%s", cmd, out.code, out.stderr)
				}
				rep, code := f.json(cmd, "--sync", m, "--onto", "upstream")
				if code != 0 || rep.Outcome != report.Ready {
					t.Fatalf("%s --onto: exit %d (%s): %+v", cmd, code, rep.Reason, failing(rep))
				}
				wantMergeAudit(t, rep, rep.SyncMerge, f.dest, f.onto)
				wantLanding(t, rep, report.Landing{Branch: "main", Tip: m, Later: 1})
			}
			rep, _ := f.json("audit", "--sync", m, "--onto", "upstream", "--landed", later)
			wantLanding(t, rep, report.Landing{Branch: "main", Tip: later}, report.SyncFollowUp+" "+later)
		})
	}
}

// The merge this tool writes records its upstream range, so one pushed
// straight to the branch needs no --onto, and its regenerate commit
// belongs to it.
func TestAuditToolMergePushedDirectly(t *testing.T) {
	t.Parallel()
	r, _ := prepFork(t, lines("strategy: merge", "regenerate:", "  run: 'cp src.txt gen.txt'", "  outputs: [gen.txt]"),
		map[string]string{"src.txt": numbered(10, nil), "gen.txt": numbered(10, nil)},
		map[string]string{"src.txt": numbered(10, map[int]string{2: "fork 2"})},
		map[string]string{"src.txt": numbered(10, map[int]string{8: "up 8"})})
	synced, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || synced.RegenCommit == "" {
		t.Fatalf("sync exit %d (%s)", code, synced.Reason)
	}
	r.git("merge", "-q", "--ff-only", synced.Head)
	r.commit("ordinary work", map[string]string{"later.txt": lines("later")})
	rep, code := r.json("audit", "--sync", synced.SyncMerge)
	if code != 0 {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, synced.SyncMerge, synced.Inputs.DestTip, synced.Inputs.Onto)
	wantLanding(t, rep, report.Landing{Branch: "main", Tip: synced.RegenCommit, Later: 1}, report.SyncRegenerate+" "+synced.RegenCommit)
}

// A squashed sync is one ordinary commit. Both commands say so, and
// audit without --sync says it leaves no merge to find.
func TestSquashedSyncCannotBeAudited(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.tick++
	f.git("merge", "-q", "--squash", "upstream")
	f.git("commit", "-q", "-m", "Rebasebot upstream sync (#37)")
	squash := f.git("rev-parse", "HEAD")
	for _, cmd := range []string{"audit", "replay"} {
		out := f.cli(cmd, "--sync", squash)
		if out.code != 1 || !strings.Contains(out.stderr, squash[:12]+" has one parent, so it is not a sync merge") || !strings.Contains(out.stderr, "squash") {
			t.Fatalf("%s: exit %d\n%s", cmd, out.code, out.stderr)
		}
	}
	h, code := f.history("--onto", "upstream")
	if code != 0 || len(h.Syncs) != 0 || !strings.Contains(h.Reason, "no sync merges") {
		t.Fatalf("exit %d %+v", code, h)
	}
	if text := f.cli("audit", "--onto", "upstream").stdout; !strings.Contains(text, "squash") {
		t.Fatalf("text:\n%s", text)
	}
}

// audit without --sync finds every merge of upstream, newest first, in
// either parent order, and leaves out feature branches, the merges that
// land them, and merges of main into them.
func TestAuditFindsMergeSyncsInHistory(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.git("checkout", "-q", "-b", "sync1")
	m1 := f.mergeNoFF("upstream", "Merge upstream/main into main")
	pr1 := f.land("sync1", "Merge pull request #1 from bot/sync1")

	f.git("checkout", "-q", "-b", "feature", f.dest)
	f.commit("feature", map[string]string{"feature.txt": lines("feature")})
	f.mergeNoFF("main", "Merge remote-tracking branch 'midstream/main' into feature")
	f.land("feature", "Merge pull request #2 from dev/feature")

	onto2 := f.upstreamHas("upstream drops a line", map[string]string{"f.txt": numbered(12, map[int]string{6: "up 6", 10: "up 10"})})
	dest2 := f.git("rev-parse", "HEAD")
	m2 := f.mergeTree("sync2", "sync again", map[string]string{"up.txt": lines("up", "fork edit made in the merge")}, "upstream", "main")
	pr2 := f.land("sync2", "Merge pull request #3 from dev/sync2")
	f.commit("later work", map[string]string{"later.txt": lines("later")})

	h, code := f.history("--onto", "upstream")
	if got := syncIDs(h); !slices.Equal(got, []string{m2, m1}) {
		t.Fatalf("found %v, want %v", got, []string{m2, m1})
	}
	if code != 3 || h.Outcome != report.VerificationFailed || h.Head != f.git("rev-parse", "main") || h.Branch != "main" || h.Onto != onto2 {
		t.Fatalf("exit %d %+v", code, h)
	}
	two, one := h.Syncs[0], h.Syncs[1]
	if two.DestTip != dest2 || two.Onto != onto2 || two.Landing == nil || two.Landing.Merge != pr2 || two.Clean || two.Outcome != report.VerificationFailed || !slices.Equal(two.Flagged, []string{"up.txt"}) {
		t.Errorf("second sync %+v landing %+v", two, two.Landing)
	}
	if one.DestTip != f.dest || one.Onto != f.onto || one.Landing == nil || one.Landing.Merge != pr1 || !one.Clean || one.Outcome != report.Ready || one.Strategy != "merge" {
		t.Errorf("first sync %+v landing %+v", one, one.Landing)
	}
	if out := f.sh(one.Command); out.code != 0 || !strings.Contains(out.stdout, "Audited merge sync "+m1[:7]) {
		t.Errorf("%s: exit %d\n%s%s", one.Command, out.code, out.stdout, out.stderr)
	}
	text := f.cli("audit", "--onto", "upstream")
	if text.code != 3 || !strings.Contains(text.stdout, "Found 2 sync merges") || !strings.Contains(text.stdout, m2[:7]) || strings.Contains(text.stdout, "feature") {
		t.Errorf("exit %d text:\n%s", text.code, text.stdout)
	}

	// Without --onto the branch's own policy names upstream, and a branch
	// with neither is refused with the choices.
	f.refuses("pass --onto", "audit")
	f.commit("add a policy", map[string]string{".rebasebot.yaml": lines("strategy: merge", "onto: refs/heads/upstream")})
	if h, _ := f.history(); !slices.Equal(syncIDs(h), []string{m2, m1}) {
		t.Errorf("audit with onto: found %v", syncIDs(h))
	}
	f.refuses("--landed", "audit", "--landed", m1)
}

// A merge of a feature branch is not a sync when --onto names upstream,
// and the merge that landed a sync's PR points at the sync merge in it.
func TestAuditRefusesMergesThatAreNotSyncs(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.git("checkout", "-q", "-b", "sync")
	m := f.mergeNoFF("upstream", "Merge upstream/main into main")
	pr := f.land("sync", "Merge pull request #1 from bot/sync")
	f.git("checkout", "-q", "-b", "feature", f.dest)
	f.commit("feature", map[string]string{"feature.txt": lines("feature")})
	inner := f.mergeNoFF("main", "Merge branch 'main' into feature")
	f.land("feature", "Merge pull request #2 from dev/feature")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--sync", inner, "--onto", "upstream"}, "upstream contains neither parent of " + inner[:12]},
		{[]string{"--sync", pr, "--onto", "upstream"}, "the sync merge it landed is " + m[:12]},
		{[]string{"--sync", pr}, "it lands a PR rather than merging upstream; pass the sync merge in that PR to --sync, one of " + m[:12]},
	} {
		f.refuses(c.want, append([]string{"audit"}, c.args...)...)
	}
}

// Plain audit checks a replay sync as audit --sync does.
func TestAuditChecksReplaySyncs(t *testing.T) {
	t.Parallel()
	s := tlsFork(t, awsCarry, awsCarry)
	h, code := s.history("--onto", "upstream")
	if code != 3 || len(h.Syncs) != 1 || h.Syncs[0].SyncMerge != s.merge || h.Syncs[0].Strategy != "replay" || h.Syncs[0].Outcome != report.VerificationFailed {
		t.Fatalf("exit %d %+v", code, h)
	}
	if p := h.Syncs[0]; p.Findings == 0 || !slices.Equal(p.Flagged, []string{"aws.go"}) {
		t.Errorf("%+v", p)
	}
	if out := s.sh(h.Syncs[0].Command); out.code != 3 || !strings.Contains(out.stdout, "upstream-preserved (lost) aws.go") {
		t.Fatalf("%s: exit %d\n%s", h.Syncs[0].Command, out.code, out.stdout)
	}
}

// A destination whose every change is already upstream merges to
// upstream's own tree. With no carry after it, that is a merge sync.
func TestAuditMergeWhoseTreeIsUpstreams(t *testing.T) {
	t.Parallel()
	f := newPastFork(t,
		map[string]string{"f.txt": numbered(12, nil)},
		map[string]string{"f.txt": numbered(12, map[int]string{2: "backport"})},
		map[string]string{"f.txt": numbered(12, map[int]string{2: "backport", 10: "up 10"})})
	f.git("checkout", "-q", "-b", "sync")
	m := f.mergeNoFF("upstream", "Merge main into release")
	f.land("sync", "Merge pull request #1 from bot/sync")
	if f.git("rev-parse", m+"^{tree}") != f.git("rev-parse", "upstream^{tree}") {
		t.Fatal("the merge's tree is not upstream's")
	}
	rep, code := f.json("audit", "--sync", m)
	if code != 0 {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, m, f.dest, f.onto)
}

// History that crossed has several merge bases. No single change stands
// for downstream, so the sync is refused, and audit without --sync lists
// it as one it cannot audit.
func TestCrissCrossMergeSyncIsRefused(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	a, b := f.dest, f.onto
	f.git("checkout", "-q", "--detach", a)
	left := f.mergeNoFF(b, "left")
	f.git("checkout", "-q", "--detach", b)
	right := f.mergeNoFF(a, "right")
	f.git("checkout", "-q", "-B", "main", left)
	dest := f.commit("fork work", map[string]string{"fork2.txt": lines("fork2")})
	f.git("checkout", "-q", "-B", "upstream", right)
	f.commit("upstream work", map[string]string{"up2.txt": lines("up2")})
	f.git("checkout", "-q", "-b", "sync", dest)
	m := f.mergeNoFF("upstream", "sync")
	f.land("sync", "Merge pull request #1 from bot/sync")
	for _, cmd := range []string{"audit", "replay"} {
		f.refuses("2 merge bases", cmd, "--sync", m)
	}
	h, code := f.history("--onto", "upstream")
	if code != 3 || len(h.Syncs) != 1 || h.Syncs[0].SyncMerge != m || !strings.Contains(h.Syncs[0].Error, "2 merge bases") || h.Syncs[0].Outcome != "" {
		t.Fatalf("exit %d %+v", code, h)
	}
}

// replay --sync recomputes a past merge from its parents and says whether
// the landed merge has the same tree. It runs no command or driver of
// the past policy, then or in verify.
func TestReplayMergeSyncComparesTheLandedTree(t *testing.T) {
	t.Parallel()
	t.Run("same tree", func(t *testing.T) {
		t.Parallel()
		r, synced, fixup, _, runs := toolSync(t, map[string]string{"test.txt": lines("fixed")})
		before := runCount(t, runs)
		rep, code := r.json("replay", "--sync", synced.SyncMerge)
		res := wantMergeAudit(t, rep, rep.SyncMerge, synced.Inputs.DestTip, synced.Inputs.Onto)
		if code != 0 || rep.Outcome != report.Ready || res.Landed == nil || res.Landed.SHA != synced.SyncMerge || !res.Landed.TreeEqual {
			t.Fatalf("exit %d (%s) landed %+v", code, rep.Reason, res.Landed)
		}
		cmp := rep.Comparison
		if cmp == nil || cmp.SyncMerge != synced.SyncMerge || cmp.LandedTip != fixup || cmp.Matched != 1 || cmp.SameTree != 1 || len(cmp.UnmatchedLanded) != 0 {
			t.Fatalf("comparison %+v", cmp)
		}
		if len(rep.Landing.Commits) != 2 || rep.RegenCommit != "" {
			t.Fatalf("landing %+v regenerate %q", rep.Landing, rep.RegenCommit)
		}
		if text := r.cli("replay", "--sync", synced.SyncMerge).stdout; !strings.Contains(text, "The replayed merge has the same tree as "+synced.SyncMerge[:7]) {
			t.Fatalf("text:\n%s", text)
		}
		if v, code := r.json("verify", "--state-dir", rep.Session.Dir); code != 0 || v.Plan.Strategy != "merge" || runCount(t, runs) != before {
			t.Fatalf("verify exit %d (%s), commands ran %d times, want %d", code, v.Reason, runCount(t, runs), before)
		}
	})
	t.Run("different tree", func(t *testing.T) {
		t.Parallel()
		f := cleanPastFork(t)
		m := f.mergeTree("sync", "sync", map[string]string{"fork.txt": lines("fork one")}, "main", "upstream")
		f.land("sync", "Merge pull request #1 from dev/sync")
		rep, code := f.json("replay", "--sync", m)
		res := wantMergeAudit(t, rep, rep.SyncMerge, f.dest, f.onto)
		if code != 0 || res.Landed == nil || res.Landed.TreeEqual || !slices.Equal(res.Landed.DifferingPaths, []string{"fork.txt"}) || rep.Comparison.SameTree != 0 {
			t.Fatalf("exit %d landed %+v comparison %+v", code, res.Landed, rep.Comparison)
		}
		if text := f.cli("replay", "--sync", m).stdout; !strings.Contains(text, "The landed merge "+m[:7]+" differs from the replayed one in 1 path: fork.txt") {
			t.Fatalf("text:\n%s", text)
		}
	})
	t.Run("a driver rule does not run", func(t *testing.T) {
		t.Parallel()
		ran := filepath.Join(t.TempDir(), "ran")
		r, dest := prepFork(t, lines("strategy: merge", "rules:", "  - {paths: [f.txt], as: driver, driver: 'touch "+ran+" && cp %B %A'}"),
			map[string]string{"f.txt": lines("a")}, map[string]string{"f.txt": lines("fork")}, map[string]string{"f.txt": lines("up")})
		m := r.mergeTree("sync", "sync", map[string]string{"f.txt": lines("fork", "up")}, "main", "upstream")
		r.land("sync", "Merge pull request #1 from dev/sync")
		rep, code := r.json("replay", "--sync", m)
		if res := wantMergeAudit(t, rep, rep.SyncMerge, dest, r.git("rev-parse", "upstream")); code != 2 || res.Outcome != report.Pending || exists(ran) {
			t.Fatalf("exit %d outcome %s driver ran %v", code, res.Outcome, exists(ran))
		}
		if rep, _ := r.json("audit", "--sync", m); exists(ran) || rep.Plan.Strategy != "merge" {
			t.Fatalf("audit ran the driver: %v", exists(ran))
		}
	})
}

// A PR brought up to date with main holds newer fork changes than the
// merge's own parent. They are the fork's, so a line of upstream they
// delete is no loss, and the update is no sync of its own.
func TestAuditMergeSyncUpdatedFromItsBranch(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.git("checkout", "-q", "-b", "sync")
	m := f.mergeNoFF("upstream", "Merge upstream/main into main")
	f.git("checkout", "-q", "main")
	newer := f.commit("fork drops lines", map[string]string{"f.txt": strings.Replace(numbered(12, map[int]string{2: "fork 2"}), "line 6\n", "", 1)})
	f.git("checkout", "-q", "sync")
	update := f.mergeNoFF("main", "Merge branch 'main' into sync")
	fix := f.commit("fix", map[string]string{"fix.txt": lines("fix")})
	pr := f.land("sync", "Merge pull request #1 from bot/sync")
	rep, code := f.json("audit", "--sync", m)
	if code != 0 {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, m, f.dest, f.onto)
	wantLanding(t, rep, report.Landing{Branch: "main", Merge: pr, Tip: fix, Base: newer}, report.SyncUpdate+" "+update, report.SyncFollowUp+" "+fix)
	if h, _ := f.history("--onto", "upstream"); !slices.Equal(syncIDs(h), []string{m}) {
		t.Fatalf("found %v", syncIDs(h))
	}
}

// Two merges of upstream in one PR are two syncs. The first ends where
// the second starts.
func TestAuditTwoMergeSyncsInOnePR(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.git("checkout", "-q", "-b", "sync")
	m1 := f.mergeNoFF("upstream", "Merge upstream/main into main")
	fix := f.commit("fix", map[string]string{"fix.txt": lines("fix")})
	f.git("checkout", "-q", "upstream")
	onto2 := f.commit("upstream again", map[string]string{"up.txt": lines("up", "up two")})
	f.git("checkout", "-q", "sync")
	m2 := f.mergeNoFF("upstream", "Merge upstream/main into main")
	pr := f.land("sync", "Merge pull request #1 from bot/sync")
	rep, code := f.json("audit", "--sync", m1)
	if code != 0 {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, m1, f.dest, f.onto)
	wantLanding(t, rep, report.Landing{Branch: "main", Merge: pr, Tip: fix, NextSync: m2}, report.SyncFollowUp+" "+fix)
	rep, code = f.json("audit", "--sync", m2)
	if code != 0 {
		t.Fatalf("second sync: exit %d (%s): %+v", code, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, m2, fix, onto2)
	wantLanding(t, rep, report.Landing{Branch: "main", Merge: pr, Tip: m2})
	if h, code := f.history("--onto", "upstream"); code != 0 || !slices.Equal(syncIDs(h), []string{m2, m1}) {
		t.Fatalf("exit %d found %v", code, syncIDs(h))
	}
}

// A release branch holds main's sync through later merges of main. The
// commits of the sync are still those of the PR that landed it on main.
func TestAuditMergeSyncFromAReleaseBranch(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	f.git("branch", "release")
	f.git("checkout", "-q", "-b", "sync")
	m := f.mergeNoFF("upstream", "Merge upstream/main into main")
	pr := f.land("sync", "Merge pull request #1 from bot/sync")
	work := f.commit("work on main", map[string]string{"fork.txt": lines("changed on main")})
	f.git("checkout", "-q", "release")
	releaseDest := f.commit("release only", map[string]string{"release.txt": lines("release")})
	f.git("checkout", "-q", "-b", "sync-release")
	r := f.mergeNoFF("main", "Merge main into release")
	f.git("checkout", "-q", "release")
	f.mergeNoFF("sync-release", "Merge pull request #2 from bot/sync-release")

	rep, code := f.json("audit", "--sync", m)
	if code != 0 {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, failing(rep))
	}
	wantMergeAudit(t, rep, m, f.dest, f.onto)
	if l := rep.Landing; l.Merge != pr || l.Tip != m || len(l.Commits) != 0 {
		t.Fatalf("landing %+v, want merge %s", l, pr)
	}
	h, code := f.history("--onto", "main")
	if code != 0 || !slices.Equal(syncIDs(h), []string{r}) || h.Syncs[0].DestTip != releaseDest || h.Syncs[0].Onto != work {
		t.Fatalf("exit %d %+v", code, h)
	}
}

// onto: can select a tag that is no commit. The refusal names the tag and
// says where it comes from.
func TestPastSyncNamesTheRefThatOntoSelects(t *testing.T) {
	t.Parallel()
	r, _ := prepFork(t, lines("strategy: merge", "onto: latest-tag:v*"),
		map[string]string{"f.txt": lines("x")}, map[string]string{"fork.txt": lines("fork")}, map[string]string{"up.txt": lines("up")})
	m := r.mergeNoFF("upstream", "Merge upstream/main into main")
	r.git("tag", "v9", "HEAD:f.txt")
	for _, command := range []string{"audit", "replay"} {
		r.refuses("cannot resolve refs/tags/v9, which onto: in .rebasebot.yaml selects", command, "--sync", m)
	}
}

// audit --json without --sync is one object with the documented keys.
func TestAuditHistoryJSONIsOneObject(t *testing.T) {
	t.Parallel()
	f := cleanPastFork(t)
	out := f.cli("audit", "--onto", "upstream", "--json")
	var raw map[string]json.RawMessage
	decodeOne(t, []string{"audit"}, out, &raw)
	for _, k := range []string{"version", "command", "outcome", "reason", "head", "onto", "syncs", "next_actions"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("no %s in %s", k, out.stdout)
		}
	}
	if string(raw["syncs"]) != "[]" {
		t.Errorf("syncs %s, want an empty list", raw["syncs"])
	}
}
