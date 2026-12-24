package main

import (
	"maps"
	"os"
	"path/filepath"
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
		// Such a merge has upstream's tree, as one that starts the fork again has.
		"a merge of upstream took upstream's side of the only conflict": {func(r *repo) string {
			up := map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4"})}
			r.upstreamHas("upstream: fix", up)
			lost := r.git("rev-parse", "main")
			r.landBy("upstream", up)
			return lost
		}, []string{"+fork 4"}, numbered(14, map[int]string{4: "upstream 4"})},
		"a merge of upstream took back a file that the fork had deleted": {func(r *repo) string {
			up := map[string]string{"a.txt": numbered(14, map[int]string{9: "upstream 9"})}
			r.upstreamHas("upstream: fix", up)
			lost := r.commit("UPSTREAM: <carry>: no a.txt", map[string]string{"a.txt": ""})
			r.landBy("upstream", up)
			return lost
		}, []string{"the removal of the file"}, numbered(14, map[int]string{9: "upstream 9"})},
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
			i := slices.IndexFunc(rep.Plan.Carries, func(c report.Carry) bool { return c.Kind == report.KindFolded })
			if i < 0 || rep.Outcome != report.VerificationFailed {
				t.Fatalf("%s (%s) with carries %+v", rep.Outcome, rep.Reason, rep.Plan.Carries)
			}
			fold := rep.Plan.Carries[i].SHA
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

// A conflict that nobody settled is no text that the fork keeps, whatever
// text it keeps beside it, and no person can accept it.
func TestAConflictLeftInAMergeFails(t *testing.T) {
	t.Parallel()
	file := func(at9 string) map[string]string {
		return map[string]string{"a.txt": strings.Replace(numbered(14, map[int]string{9: at9}), "line 4\n", fixture+"line 4\n", 1)}
	}
	conflict := func(theirs string) map[string]string {
		return file("<<<<<<< HEAD\nfork 9\n=======\n" + theirs + "\n>>>>>>> upstream")
	}
	ofUpstream := func(r *repo) string {
		r.commit("UPSTREAM: <carry>: test data", file("fork 9"))
		r.upstreamHas("upstream: 9", map[string]string{"a.txt": numbered(14, map[int]string{9: "upstream 9"})})
		return r.landBy("upstream", conflict("upstream 9"))
	}
	for name, c := range map[string]struct {
		history func(*repo) string // Returns the merge that has the conflict.
		policy  string
	}{
		"a merge of upstream":                       {ofUpstream, foldedPolicy},
		"a merge of upstream, under strategy merge": {ofUpstream, "strategy: merge\n"},
		"a merge of two branches": {func(r *repo) string {
			r.git("checkout", "-q", "-b", "feature")
			r.commit("UPSTREAM: <carry>: feature", map[string]string{"a.txt": numbered(14, map[int]string{9: "feature 9"})})
			r.git("checkout", "-q", "main")
			r.commit("UPSTREAM: <carry>: test data", file("fork 9"))
			return r.landBy("feature", conflict("feature 9"))
		}, foldedPolicy},
		"a merge that no commit folds into": {func(r *repo) string {
			r.commit("UPSTREAM: <carry>: test data", file("line 9"))
			r.upstreamHas("upstream: 9", map[string]string{"up.txt": lines("upstream")})
			return r.landBy("upstream", conflict("other 9"))
		}, foldedPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := settledFork(t, nil)
			r.git("checkout", "-q", "upstream")
			r.commit("policy", map[string]string{".rebasebot.yaml": c.policy})
			r.git("checkout", "-q", "main")
			r.git("reset", "-q", "--hard", "upstream")
			m := c.history(r)
			r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			if rep.Outcome != report.VerificationFailed || !slices.Equal(markerFailures(rep), []string{"a.txt"}) {
				t.Fatalf("%s (%s) %+v", rep.Outcome, rep.Reason, failing(rep))
			}
			for _, k := range failing(rep) {
				if k.Name == "no-new-markers" && (k.Result != report.Fail || !strings.Contains(k.Evidence, "merge "+m[:12])) {
					t.Errorf("%+v does not name merge %s", k, m[:12])
				}
			}
		})
	}
}

// The fork merged with a conflict and settled it in the next commit. The final
// tree is fine, but the sync would write the conflict into the history again,
// so a person settles it in the carry, once.
func TestAConflictThatALaterCommitSettledIsEditedOnce(t *testing.T) {
	t.Parallel()
	r := settledFork(t, map[int]string{9: "fork 9"})
	r.upstreamHas("upstream: 9", map[string]string{"a.txt": numbered(14, map[int]string{9: "upstream 9"})})
	m := r.landBy("upstream", map[string]string{"a.txt": numbered(14, map[int]string{9: "<<<<<<< HEAD\nfork 9\n=======\nupstream 9\n>>>>>>> upstream"})})
	settled := numbered(14, map[int]string{9: "both 9"})
	last := r.commit("UPSTREAM: <carry>: settle it", map[string]string{"a.txt": settled})
	r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if rep.Outcome != report.VerificationFailed || r.blob(rep.Head, "a.txt") != settled || !slices.Equal(markerFailures(rep), []string{"a.txt"}) {
		t.Fatalf("%s (%s) %+v", rep.Outcome, rep.Reason, failing(rep))
	}
	resolveWith(t, r, []string{"edit", m[:12]}, "a.txt", settled)
	rep, _ = r.json("report")
	if rep.Outcome == report.NeedsResolver {
		resolveWith(t, r, []string{"next"}, "a.txt", settled)
		rep, _ = r.json("report")
	}
	if len(markerFailures(rep)) > 0 || r.blob(rep.Head, "a.txt") != settled {
		t.Errorf("%s (%s) after the edit, with %s: %+v", rep.Outcome, rep.Reason, last[:7], failing(rep))
	}
}

// A commit that holds a conflict may be a test fixture, a merge that somebody
// squashed without settling it, or one where they missed a marker. It stays,
// and a note names it.
func TestAConflictInACommitIsNamed(t *testing.T) {
	t.Parallel()
	const whole, part = "whole-conflict", "part-conflict"
	for name, c := range map[string]struct {
		policy string
		text   string
		kind   string
		line   int
		says   string
	}{
		"rebase":              {foldedPolicy, fixture, whole, 4, "a whole conflict"},
		"merge":               {"strategy: merge\n", fixture, whole, 4, "a whole conflict"},
		"with a diff3 middle": {foldedPolicy, "<<<<<<< HEAD\nours\n||||||| base\nwas\n=======\ntheirs\n>>>>>>> upstream\n", whole, 4, "a whole conflict"},
		"no opening":          {foldedPolicy, "ours\n=======\ntheirs\n>>>>>>> upstream\n", part, 7, "line 7 reads as a marker"},
		"no opening, merge":   {"strategy: merge\n", "ours\n=======\ntheirs\n>>>>>>> upstream\n", part, 7, "line 7 reads as a marker"},
		"no closing":          {foldedPolicy, "<<<<<<< HEAD\nours\n=======\ntheirs\n", part, 4, "line 4 reads as a marker"},
		"no middle":           {foldedPolicy, "<<<<<<< HEAD\nours\n>>>>>>> upstream\n", part, 4, "line 4 and 1 line below read as markers"},
		"only an opening":     {foldedPolicy, "<<<<<<< HEAD\n", part, 4, "line 4 reads as a marker"},
		"only a closing":      {foldedPolicy, "ours\n>>>>>>> upstream\n", part, 5, "line 5 reads as a marker"},
		"a list of markers":   {foldedPolicy, "<<<<<<< HEAD\n=======\n>>>>>>> upstream\n", "", 0, ""},
		"a heading":           {foldedPolicy, "Heading\n=======\n", "", 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"a.txt": numbered(14, nil), "up.txt": lines("up"), ".rebasebot.yaml": c.policy})
			r.git("branch", "upstream")
			sha := r.commit("UPSTREAM: <carry>: some data", map[string]string{"a.txt": strings.Replace(numbered(14, nil), "line 4\n", c.text+"line 4\n", 1)})
			r.commit("UPSTREAM: <carry>: later", map[string]string{"a.txt": strings.Replace(numbered(14, map[int]string{12: "fork 12"}), "line 4\n", c.text+"line 4\n", 1)})
			r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			if code != 0 || rep.Outcome != report.Ready {
				t.Fatalf("exit %d, %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
			}
			cs := slices.Clone(rep.FinalChecks)
			for _, res := range rep.Results {
				cs = append(cs, res.Checks...)
			}
			cs = slices.DeleteFunc(cs, func(k report.Check) bool { return k.Kind != whole && k.Kind != part })
			if c.kind == "" {
				if len(cs) > 0 {
					t.Errorf("noted %+v", cs)
				}
				return
			}
			if len(cs) != 1 || cs[0].Result != report.Note || cs[0].Kind != c.kind || cs[0].Path != "a.txt" || cs[0].Line != c.line || !strings.Contains(cs[0].Evidence, c.says) || !strings.Contains(cs[0].Evidence, sha[:12]+" UPSTREAM: <carry>: some data") {
				t.Fatalf("notes %+v, want one that names %s", cs, sha[:12])
			}
			if out := r.cli("report").stdout; !strings.Contains(out, sha[:7]) || !strings.Contains(out, c.says) {
				t.Errorf("report does not show it:\n%s", out)
			}
		})
	}
}

// The merge took out the line that both a carry and a <drop> commit had
// changed. Leaving the folded carry out undoes that, so the carry's line
// comes back although the fork had decided against it.
func TestADroppedFoldNamesTheLinesThatItsMergeTookOut(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		subject string
		merged  map[string]string
		result  report.Level
		lines   []string
	}{
		"the policy drops it":   {"UPSTREAM: <drop>: regenerate", map[string]string{"a.txt": without(7, nil)}, report.Flag, []string{"a.txt: fork 7"}},
		"a person drops it":     {"UPSTREAM: <carry>: regenerate", map[string]string{"a.txt": without(7, nil)}, report.Note, []string{"a.txt: fork 7"}},
		"its merge took a side": {"UPSTREAM: <drop>: regenerate", map[string]string{"a.txt": numbered(14, map[int]string{7: "generated 7"})}, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := settledFork(t, map[int]string{7: "fork 7"})
			r.git("checkout", "-q", "-b", "bot", "main~1")
			r.commit(c.subject, map[string]string{"a.txt": numbered(14, map[int]string{7: "generated 7"})})
			r.git("checkout", "-q", "main")
			m := r.landBy("bot", c.merged)
			r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			if name == "a person drops it" {
				rep, _ = r.json("drop", m[:12], "--reason", "not needed")
			}
			if got := r.blob(rep.Head, "a.txt"); got != numbered(14, map[int]string{7: "fork 7"}) {
				t.Fatalf("%s (%s), a.txt\n%s", rep.Outcome, rep.Reason, got)
			}
			var got []report.Check
			for _, k := range finalCheck(rep, report.CheckForkChange) {
				if k.Kind == "restored" {
					got = append(got, k)
				}
			}
			if c.lines == nil {
				if len(got) > 0 || rep.Outcome != report.Ready {
					t.Errorf("%s (%s) %+v", rep.Outcome, rep.Reason, got)
				}
				return
			}
			if len(got) != 1 || got[0].Result != c.result || !slices.Equal(got[0].Lines, c.lines) || (rep.Outcome == report.Ready) != (c.result == report.Note) {
				t.Errorf("%s (%s) %+v", rep.Outcome, rep.Reason, got)
			}
		})
	}
}

// The union driver keeps what both sides have. Upstream took the fork's entry
// and added one of its own, so the carry is empty and nothing is lost. An
// entry that the fork had taken out is back when upstream changed the line
// next to it, and a person has to say whether that is right.
func TestAnEmptyCarryOfAUnionFile(t *testing.T) {
	t.Parallel()
	const base = "a v1\nb v1\n"
	for name, c := range map[string]struct {
		fork, up string
		lines    []string
	}{
		"upstream has the entry":      {base + "c v1\n", base + "c v1\nd v1\n", nil},
		"upstream keeps a taken line": {"a v1\nc v1\n", base + "c v1\n", []string{"-b v1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"go.sum": base, ".gitattributes": "go.sum merge=union\n"})
			r.git("branch", "upstream")
			sha := r.commit("carry: use c", map[string]string{"go.sum": c.fork})
			r.upstreamHas("upstream: use c", map[string]string{"go.sum": c.up})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			if got := r.blob(rep.Head, "go.sum"); got != c.up {
				t.Fatalf("go.sum is\n%swant\n%s", got, c.up)
			}
			open := openChecks(resultFor(t, rep, sha).Checks)
			if c.lines == nil {
				if rep.Outcome != report.Ready || len(open) > 0 {
					t.Errorf("%s (%s) %+v", rep.Outcome, rep.Reason, failing(rep))
				}
				return
			}
			if len(open) != 1 || open[0].Name != "empty-replay" || open[0].Kind != "union" || open[0].Path != "go.sum" || !slices.Equal(open[0].Lines, c.lines) {
				t.Fatalf("%s (%s) %+v", rep.Outcome, rep.Reason, open)
			}
			// The final tree asks about the line as well.
			args := []string{"accept", "--reason", "keep it"}
			for _, k := range failing(rep) {
				args = append(args, "--flag", k.ID)
			}
			if rep, code := r.json(args...); code != 0 || rep.Outcome != report.Ready {
				t.Errorf("accept: exit %d, %s (%s)", code, rep.Outcome, rep.Reason)
			}
		})
	}
}

// resolveWith opens a carry with a command, writes its file in the repair
// worktree and continues.
func resolveWith(t *testing.T, r *repo, open []string, path, text string) {
	t.Helper()
	rep, _ := r.json(open...)
	if rep.Focus == nil || rep.Focus.Worktree == "" {
		t.Fatalf("%v opened nothing: %+v", open, rep)
	}
	if err := os.WriteFile(filepath.Join(rep.Focus.Worktree, path), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := r.cli("continue"); res.code == 1 {
		t.Fatalf("continue: %s", res.stderr)
	}
}

// landBy lands branch on main in a merge that holds files, whatever Git's
// own merge would give, and returns it.
func (r *repo) landBy(branch string, files map[string]string) string {
	r.t.Helper()
	return r.mergeTree("main", "Merge branch "+branch, files, "main", branch)
}
