package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

const trailerPolicy = `classify:
  - {trailer: Upstream-PR, as: upstream-pr}
`

func carryNamed(t *testing.T, cs []report.Carry, sha string) report.Carry {
	t.Helper()
	for _, c := range cs {
		if c.SHA == sha {
			return c
		}
	}
	t.Fatalf("no carry %s in %+v", sha, cs)
	return report.Carry{}
}

// A carry whose Upstream-PR trailer names a PR upstream squash-merged in
// onto's history, with its own implementation, replays in the
// reproduction check and is then omitted from the sync with its diff,
// and the final tree keeps upstream's version without intent flags. The one
// question is about the line that upstream did not merge.
func TestUpstreamPRTrailerSquashMergeDropsTheCarry(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": trailerPolicy, "sidebar.txt": lines("sidebar", "items")})
	r.git("branch", "upstream")
	carry := r.commit("fork: add sidebar filter\n\nBackport until upstream lands it.\n\nUpstream-PR: 25069", map[string]string{"sidebar.txt": lines("sidebar", "fork filter", "items")})
	plain := r.commit("Fork tweak", map[string]string{"d.txt": lines("d")})
	r.git("checkout", "-q", "upstream")
	merged := r.commit("feat: filter sidebar (#25069)", map[string]string{"sidebar.txt": lines("sidebar", "items", "upstream filter")})
	r.git("checkout", "-q", "main")

	p, code := r.json("plan", "--onto", "upstream")
	if code != 0 || p.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("plan exit %d %+v", code, p.Plan.Reproduction)
	}
	c := carryNamed(t, p.Plan.Carries, carry)
	if c.Tag != "upstream-pr" || !slices.Equal(c.PRs, []int{25069}) || c.AbsorbedPR != 25069 || c.AbsorbedBy != merged ||
		c.Classified != "classify entry 1 (line 2) matches trailer Upstream-PR" {
		t.Fatalf("carry %+v", c)
	}
	if got := p.Plan.Absorbed; len(got) != 1 || got[25069] != merged {
		t.Fatalf("absorbed %v, want 25069 -> %s", got, merged)
	}
	if want := "1 carries tagged upstream-pr have their PR merged in " + merged[:12] + "; they replay in the reproduction check, then are omitted from the sync with their diff in the report."; !slices.Contains(p.Plan.Explain, want) {
		t.Fatalf("plan explain %q lacks %q", p.Plan.Explain, want)
	}
	if pc := carryNamed(t, p.Plan.Carries, plain); pc.Tag != "untagged" || pc.Classified != "no classify entry matches" || pc.AbsorbedBy != "" {
		t.Fatalf("plain carry %+v", pc)
	}

	explain := r.cli("plan", "--onto", "upstream", "--explain")
	for _, want := range []string{
		"Classify, first match wins; unmatched commits are untagged carries: 1. line 2: trailer Upstream-PR as upstream-pr",
		"1 carries tagged upstream-pr have their PR merged in " + merged[:7] + "; they replay in the reproduction check, then are omitted from the sync with their diff in the report.",
		"fork: add sidebar filter [upstream-pr(#25069): merged in " + merged[:7] + ", omitted after reproduction]",
		"tagged upstream-pr(#25069): classify entry 1 (line 2) matches trailer Upstream-PR",
		"upstream merged #25069 in " + merged[:7] + ", so the sync omits it after reproduction",
		"tagged untagged: no classify entry matches",
	} {
		if !strings.Contains(explain.stdout, want) {
			t.Errorf("plan --explain lacks %q:\n%s", want, explain.stdout)
		}
	}

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || !onlyLacks(rep, "sidebar.txt: +fork filter") {
		t.Fatalf("sync exit %d %s: %s", code, rep.Outcome, rep.Reason)
	}
	d := resultFor(t, rep, carry)
	if d.Outcome != report.Dropped || !strings.Contains(d.Diff, "+fork filter") ||
		!strings.Contains(d.Evidence, "upstream merged #25069 in "+merged[:12]) {
		t.Fatalf("absorbed result %+v", d)
	}
	notes := checksNamed(d.Checks, "classify")
	if len(d.Checks) != 1 || len(notes) != 1 || notes[0].Result != report.Note ||
		!strings.Contains(notes[0].Evidence, "#25069") || !strings.Contains(notes[0].Evidence, merged[:12]) {
		t.Fatalf("absorbed checks %+v", d.Checks)
	}
	if res := resultFor(t, rep, plain); res.Outcome != report.Clean {
		t.Fatalf("plain result %+v", res)
	}
	if got := r.blob(rep.Head, "sidebar.txt"); got != lines("sidebar", "items", "upstream filter") {
		t.Fatalf("final sidebar.txt %q, want upstream's implementation", got)
	}
	for _, name := range []string{"intent-preserved", "upstream-preserved"} {
		for _, ch := range checksNamed(rep.FinalChecks, name) {
			if ch.Open() {
				t.Fatalf("final %s flag %+v", name, ch)
			}
		}
	}
	if accounted := checksNamed(rep.FinalChecks, "drops-accounted"); len(accounted) != 1 || accounted[0].Result != report.Note || !strings.Contains(accounted[0].Evidence, carry[:12]) {
		t.Fatalf("final checks %+v", rep.FinalChecks)
	}

	why := "is omitted from this sync by .rebasebot.yaml: classify entry 1 (line 2) matches trailer Upstream-PR, which tags it upstream-pr(#25069), and upstream merged #25069 in " + merged[:12] + ". To keep it, change classify in .rebasebot.yaml on the destination branch and sync again"
	next, code := r.json("next", carry[:10])
	if code != 1 || !strings.Contains(next.Reason, why) {
		t.Fatalf("next exit %d: %s", code, next.Reason)
	}
	edit, code := r.json("edit", carry[:10])
	if code != 1 || !strings.Contains(edit.Reason, why) {
		t.Fatalf("edit exit %d: %s", code, edit.Reason)
	}
	fold, code := r.json("edit", carry[:10], "--fold-in", "HEAD")
	if code != 1 || !strings.Contains(fold.Reason, why) {
		t.Fatalf("edit --fold-in exit %d: %s", code, fold.Reason)
	}
	dropped, code := r.json("drop", carry[:10], "--reason", "manual")
	if code != 3 || len(dropped.Decisions) != 0 || !strings.Contains(strings.Join(dropped.Summary, " "), why+". Nothing changed.") {
		t.Fatalf("drop exit %d decisions %+v summary %q", code, dropped.Decisions, dropped.Summary)
	}
	undo, code := r.json("drop", "--undo", carry[:10])
	if code != 1 || !strings.Contains(undo.Reason, why) {
		t.Fatalf("drop --undo exit %d: %s", code, undo.Reason)
	}
}

// Only a squash-merge subject ending in (#N), or a real merge commit
// starting Merge pull request #N from, in onto's history counts. A body
// that mentions the PR, a longer number, a revert of the PR and a merge
// on a branch onto does not contain all leave the carry in the replay.
func TestUpstreamPRTrailerUnmergedStaysInTheReplay(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": trailerPolicy, "sidebar.txt": lines("sidebar", "items")})
	r.git("branch", "upstream")
	carry := r.commit("fork: add sidebar filter\n\nUpstream-PR: #25069", map[string]string{"sidebar.txt": lines("sidebar", "fork filter", "items")})
	r.git("checkout", "-q", "upstream")
	r.commit("docs: mention the sidebar\n\nFollows feat: filter sidebar (#25069).", map[string]string{"docs.txt": lines("docs")})
	r.commit("chore: bump deps (#250690)", map[string]string{"deps.txt": lines("deps")})
	r.commit("Revert \"feat: filter sidebar (#25069)\" (#25100)", map[string]string{"revert.txt": lines("r")})
	r.git("checkout", "-q", "-b", "elsewhere")
	r.commit("feat: filter sidebar (#25069)", map[string]string{"sidebar.txt": lines("sidebar", "items", "upstream filter")})
	r.git("checkout", "-q", "main")
	onto := r.git("rev-parse", "upstream")

	p, code := r.json("plan", "--onto", "upstream")
	if code != 0 || p.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("plan exit %d %+v", code, p.Plan.Reproduction)
	}
	if c := carryNamed(t, p.Plan.Carries, carry); c.Tag != "upstream-pr" || !slices.Equal(c.PRs, []int{25069}) || c.AbsorbedBy != "" || c.AbsorbedPR != 0 {
		t.Fatalf("carry %+v", c)
	}
	if p.Plan.Absorbed != nil {
		t.Fatalf("absorbed %v", p.Plan.Absorbed)
	}
	explain := r.cli("plan", "--onto", "upstream", "--explain")
	if want := "1 carries tagged upstream-pr stay in the replay: none of their PRs is merged in " + onto[:7] + "."; !strings.Contains(explain.stdout, want) {
		t.Errorf("plan --explain lacks %q:\n%s", want, explain.stdout)
	}
	if !strings.Contains(explain.stdout, "fork: add sidebar filter [upstream-pr(#25069)]") {
		t.Errorf("plan --explain lacks the tag:\n%s", explain.stdout)
	}

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("sync exit %d %s: %s", code, rep.Outcome, rep.Reason)
	}
	res := resultFor(t, rep, carry)
	notes := checksNamed(res.Checks, "classify")
	if res.Outcome != report.Clean || len(notes) != 1 ||
		notes[0].Evidence != "tagged upstream-pr(#25069) by classify entry 1 (line 2) matches trailer Upstream-PR; none of its PRs is merged in "+onto[:12]+", so it stays in the replay" {
		t.Fatalf("result %+v", res)
	}
	if got := r.blob(rep.Head, "sidebar.txt"); got != lines("sidebar", "fork filter", "items") {
		t.Fatalf("final sidebar.txt %q", got)
	}
}

// A subject entry's upstream-pr carry is absorbed when any listed PR is
// merged in onto, here #456 by a GitHub merge commit. A single-parent
// commit that only looks like a merge does not absorb #123.
func TestUpstreamPRSubjectMergeCommitDropsTheCarry(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": classifyPolicy, "a.txt": lines("a")})
	r.git("branch", "upstream")
	both := r.commit("UPSTREAM: 123|456: backport a fix", map[string]string{"c.txt": lines("c")})
	only123 := r.commit("UPSTREAM: 123: backport another fix", map[string]string{"e.txt": lines("e")})
	r.git("checkout", "-q", "upstream")
	r.commit("Merge pull request #123 from someone/not-a-merge", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "-b", "feature")
	r.commit("fix it upstream", map[string]string{"c.txt": lines("c upstream")})
	r.git("checkout", "-q", "upstream")
	merge := r.mergeNoFF("feature", "Merge pull request #456 from user/branch")
	r.git("checkout", "-q", "main")
	onto := r.git("rev-parse", "upstream")

	p, code := r.json("plan", "--onto", "upstream")
	if code != 0 || p.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("plan exit %d %+v", code, p.Plan.Reproduction)
	}
	if c := carryNamed(t, p.Plan.Carries, both); !slices.Equal(c.PRs, []int{123, 456}) || c.AbsorbedPR != 456 || c.AbsorbedBy != merge {
		t.Fatalf("123|456 carry %+v", c)
	}
	if c := carryNamed(t, p.Plan.Carries, only123); c.AbsorbedBy != "" {
		t.Fatalf("123 carry %+v", c)
	}
	if len(p.Plan.Absorbed) != 1 || p.Plan.Absorbed[456] != merge {
		t.Fatalf("absorbed %v", p.Plan.Absorbed)
	}
	explain := r.cli("plan", "--onto", "upstream", "--explain")
	for _, want := range []string{
		"1 carries tagged upstream-pr have their PR merged in " + onto[:7],
		"1 carries tagged upstream-pr stay in the replay: none of their PRs is merged in " + onto[:7],
		"backport a fix [upstream-pr(#123, #456): merged in " + merge[:7] + ", omitted after reproduction]",
		"backport another fix [upstream-pr(#123)]",
	} {
		if !strings.Contains(explain.stdout, want) {
			t.Errorf("plan --explain lacks %q:\n%s", want, explain.stdout)
		}
	}

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || !onlyLacks(rep, "c.txt: +c") {
		t.Fatalf("sync exit %d %s: %s", code, rep.Outcome, rep.Reason)
	}
	if d := resultFor(t, rep, both); d.Outcome != report.Dropped || !strings.Contains(d.Diff, "+c") || !strings.Contains(d.Evidence, "upstream merged #456 in "+merge[:12]) {
		t.Fatalf("absorbed result %+v", d)
	}
	if res := resultFor(t, rep, only123); res.Outcome != report.Clean {
		t.Fatalf("123 result %+v", res)
	}
	if got := r.blob(rep.Head, "c.txt"); got != lines("c upstream") {
		t.Fatalf("final c.txt %q", got)
	}
}

// The absorbed map follows onto: the carry stays while onto lacks the
// PR, and a later sync onto an upstream that merged it omits it and asks about
// what upstream did not merge.
func TestUpstreamPRCarryIsDroppedOnceOntoMergesIt(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": trailerPolicy, "sidebar.txt": lines("sidebar", "items")})
	r.git("branch", "upstream")
	carry := r.commit("fork: add sidebar filter\n\nUpstream-PR: 25069", map[string]string{"sidebar.txt": lines("sidebar", "fork filter", "items")})
	r.git("checkout", "-q", "upstream")
	older := r.commit("upstream work", map[string]string{"u.txt": lines("u")})
	merged := r.commit("feat: filter sidebar (#25069)", map[string]string{"sidebar.txt": lines("sidebar", "items", "upstream filter")})
	r.git("checkout", "-q", "main")

	first, code := r.json("sync", "--onto", older, "--no-publish", "--exit-code")
	if code != 0 || first.Outcome != report.Ready {
		t.Fatalf("first sync exit %d %s: %s", code, first.Outcome, first.Reason)
	}
	if res := resultFor(t, first, carry); res.Outcome != report.Clean || len(checksNamed(res.Checks, "classify")) != 1 {
		t.Fatalf("first result %+v", res)
	}

	second, code := r.json("sync", "--onto", merged, "--no-publish", "--exit-code")
	if code != 3 || !onlyLacks(second, "sidebar.txt: +fork filter") {
		t.Fatalf("second sync exit %d %s: %s", code, second.Outcome, second.Reason)
	}
	if res := resultFor(t, second, carry); res.Outcome != report.Dropped || !strings.Contains(res.Evidence, "upstream merged #25069 in "+merged[:12]) {
		t.Fatalf("second result %+v", res)
	}
	if second.Plan.Absorbed[25069] != merged {
		t.Fatalf("absorbed %v", second.Plan.Absorbed)
	}
}
