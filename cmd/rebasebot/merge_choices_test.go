package main

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// settledFork is a fork with one carry, in a.txt.
func settledFork(t *testing.T, fork map[int]string) *repo {
	t.Helper()
	r := newRepo(t)
	r.commit("base", map[string]string{"a.txt": numbered(14, nil), "up.txt": lines("up"), ".rebasebot.yaml": foldedPolicy})
	r.git("branch", "upstream")
	r.commit("UPSTREAM: <carry>: fork setting", map[string]string{"a.txt": numbered(14, fork)})
	return r
}

// upstreamHas commits files on upstream.
func (r *repo) upstreamHas(msg string, files map[string]string) {
	r.t.Helper()
	r.git("checkout", "-q", "upstream")
	r.commit(msg, files)
	r.git("checkout", "-q", "main")
}

// without is a.txt with the lines in over and without line n.
func without(n int, over map[int]string) string {
	over = maps.Clone(over)
	if over == nil {
		over = map[int]string{}
	}
	over[n] = "GONE"
	return strings.Replace(numbered(14, over), "GONE\n", "", 1)
}

// A person settles a conflict by taking one side of the whole file. What the
// other side had away from the conflict goes with it, and the merge becomes a
// folded carry under the name of the fork's commit. A person is asked about it
// once, with the lines that went or came back.
func TestAMergeThatTookOneSideIsAskedAboutOnce(t *testing.T) {
	t.Parallel()
	const tls = "TLS min 1.2"
	fork4 := map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4"})}
	for name, c := range map[string]struct {
		// history returns the commit that lost the lines.
		history func(*repo) string
		lines   []string
		has     string // The file at the end.
	}{
		"a landed sync lost upstream's line": {func(r *repo) string {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": numbered(14, map[int]string{7: "upstream 7", 11: tls})})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			r.git("branch", "rebase", rep.Head)
			both := map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4", 7: "fork 7"})}
			r.commit("UPSTREAM: <carry>: fork 7", both)
			r.landBy("rebase", both)
			return rep.Head
		}, []string{"+" + tls, "-line 11", "+upstream 7"}, numbered(14, map[int]string{4: "fork 4", 7: "fork 7"})},
		"a merge of upstream lost upstream's line": {func(r *repo) string {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4", 11: tls})})
			r.landBy("upstream", fork4)
			return r.git("rev-parse", "upstream")
		}, []string{"+" + tls, "-line 11", "+upstream 4"}, fork4["a.txt"]},
		"a merge of upstream kept a line that upstream deleted": {func(r *repo) string {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": without(11, map[int]string{4: "upstream 4"})})
			r.landBy("upstream", fork4)
			return r.git("rev-parse", "upstream")
		}, []string{"-line 11", "+upstream 4"}, fork4["a.txt"]},
		"a merge of two branches lost a carry's line": {func(r *repo) string {
			r.git("branch", "feature", "upstream")
			lost := r.commit("UPSTREAM: <carry>: fork 11", map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4", 11: tls})})
			r.git("checkout", "-q", "feature")
			side := map[string]string{"a.txt": numbered(14, map[int]string{4: "feature 4"})}
			r.commit("UPSTREAM: <carry>: feature", side)
			r.git("checkout", "-q", "main")
			r.landBy("feature", side)
			return lost
		}, []string{"+" + tls, "-line 11", "+fork 4"}, numbered(14, map[int]string{4: "feature 4"})},
		"a merge of upstream took upstream's file": {func(r *repo) string {
			up := map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4"})}
			r.upstreamHas("upstream: fix", up)
			r.commit("UPSTREAM: <carry>: other", map[string]string{"other.txt": lines("other")})
			lost := r.commit("UPSTREAM: <carry>: fork 11", map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4", 11: tls})})
			r.landBy("upstream", up)
			return lost
		}, []string{"+" + tls, "-line 11", "+fork 4"}, numbered(14, map[int]string{4: "upstream 4"})},
		"a merge of two branches took one of two versions": {func(r *repo) string {
			r.git("branch", "feature", "upstream")
			r.git("checkout", "-q", "feature")
			side := map[string]string{"a.txt": numbered(14, map[int]string{4: "feature 4"})}
			r.commit("UPSTREAM: <carry>: feature", side)
			r.git("checkout", "-q", "main")
			lost := r.git("rev-parse", "main")
			r.landBy("feature", side)
			return lost
		}, []string{"+fork 4"}, numbered(14, map[int]string{4: "feature 4"})},
		"a merge that kept both sides": {func(r *repo) string {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4", 11: tls})})
			r.landBy("upstream", map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4\nupstream 4", 11: tls})})
			return r.git("rev-parse", "upstream")
		}, nil, numbered(14, map[int]string{4: "fork 4\nupstream 4", 11: tls})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := settledFork(t, map[int]string{4: "fork 4"})
			sha := c.history(r)
			var want []string
			for _, l := range c.lines {
				want = append(want, lost(sha, l))
			}
			r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			fold := rep.Plan.Carries[slices.IndexFunc(rep.Plan.Carries, func(c report.Carry) bool { return c.Kind == report.KindFolded })].SHA
			if rep.Outcome != report.VerificationFailed {
				t.Fatalf("%s (%s)", rep.Outcome, rep.Reason)
			}
			out := r.cli("report").stdout
			for _, l := range want {
				if !strings.Contains(out, l) {
					t.Errorf("the report lacks %q:\n%s", l, out)
				}
			}
			// It says whether nothing is lost, and which lines the other side
			// can have replaced.
			says := "of them where Git had no conflict. Both sides had changed the same place at the others"
			switch len(want) {
			case 0:
				says = "The merge has every change of both sides"
			case 1:
				says = "not in the merge. Both sides had changed the same place there"
			}
			if ev := openChecks(resultFor(t, rep, fold).Checks)[0].Evidence; !strings.Contains(ev, says) {
				t.Errorf("lacks %q: %s", says, ev)
			}
			if rep = r.acceptMerge(rep, fold, want...); r.blob(rep.Head, "a.txt") != c.has {
				t.Fatalf("a.txt\n%swant\n%s", r.blob(rep.Head, "a.txt"), c.has)
			}
			r.git("branch", "sync2", rep.Head)
			r.landTree("sync2", "Merge pull request #9 from bot/sync2")
			r.upstreamHas("upstream: later", map[string]string{"up.txt": lines("later")})
			rep, _ = r.json("sync", "--onto", "upstream", "--no-publish")
			if rep.Outcome != report.Ready || r.blob(rep.Head, "a.txt") != c.has {
				t.Errorf("after it landed: %s (%s) %+v\n%s", rep.Outcome, rep.Reason, failing(rep), r.blob(rep.Head, "a.txt"))
			}
			for _, res := range rep.Results {
				if cs := checksNamed(res.Checks, report.CheckFolded); len(cs) > 0 {
					t.Errorf("after it landed: %+v", cs)
				}
			}
		})
	}
}

// A merge that nobody folded asks about its own change, and says with it what
// its sides lost there.
func TestARecoveredMergeNamesWhatItsSidesLost(t *testing.T) {
	t.Parallel()
	r := settledFork(t, map[int]string{4: "fork 4"})
	r.upstreamHas("upstream: fix", map[string]string{"b.txt": lines("fix")})
	m := r.landBy("upstream", map[string]string{"b.txt": lines("own")})
	r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	up := r.git("rev-parse", "upstream~1")[:12]
	want := []string{"b.txt: lost from " + up + ": +fix", "b.txt: only in merge " + m[:12] + ": +own"}
	open := openChecks(resultFor(t, rep, m).Checks)
	i := slices.IndexFunc(open, func(c report.Check) bool { return c.Name == report.CheckRecovered })
	if i < 0 || !slices.Equal(open[i].Lines, want) {
		t.Errorf("%s (%s) %+v, want lines %q", rep.Outcome, rep.Reason, open, want)
	}
}
