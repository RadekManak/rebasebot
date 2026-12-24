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
// once, with the files to look at.
func TestAMergeThatTookOneSideIsAskedAboutOnce(t *testing.T) {
	t.Parallel()
	const tls = "TLS min 1.2"
	fork4 := map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4"})}
	for name, c := range map[string]struct {
		history func(*repo)
		has     string // The file at the end.
	}{
		"a landed sync lost upstream's line": {func(r *repo) {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": numbered(14, map[int]string{7: "upstream 7", 11: tls})})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			r.git("branch", "rebase", rep.Head)
			both := map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4", 7: "fork 7"})}
			r.commit("UPSTREAM: <carry>: fork 7", both)
			r.landBy("rebase", both)
		}, numbered(14, map[int]string{4: "fork 4", 7: "fork 7"})},
		"a merge of upstream lost upstream's line": {func(r *repo) {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4", 11: tls})})
			r.landBy("upstream", fork4)
		}, fork4["a.txt"]},
		"a merge of upstream kept a line that upstream deleted": {func(r *repo) {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": without(11, map[int]string{4: "upstream 4"})})
			r.landBy("upstream", fork4)
		}, fork4["a.txt"]},
		"a merge of two branches lost a carry's line": {func(r *repo) {
			r.git("branch", "feature", "upstream")
			r.commit("UPSTREAM: <carry>: fork 11", map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4", 11: tls})})
			r.git("checkout", "-q", "feature")
			side := map[string]string{"a.txt": numbered(14, map[int]string{4: "feature 4"})}
			r.commit("UPSTREAM: <carry>: feature", side)
			r.git("checkout", "-q", "main")
			r.landBy("feature", side)
		}, numbered(14, map[int]string{4: "feature 4"})},
		"a merge of upstream took upstream's file": {func(r *repo) {
			up := map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4"})}
			r.upstreamHas("upstream: fix", up)
			r.commit("UPSTREAM: <carry>: other", map[string]string{"other.txt": lines("other")})
			r.commit("UPSTREAM: <carry>: fork 11", map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4", 11: tls})})
			r.landBy("upstream", up)
		}, numbered(14, map[int]string{4: "upstream 4"})},
		"a merge of two branches took one of two versions": {func(r *repo) {
			r.git("branch", "feature", "upstream")
			r.git("checkout", "-q", "feature")
			side := map[string]string{"a.txt": numbered(14, map[int]string{4: "feature 4"})}
			r.commit("UPSTREAM: <carry>: feature", side)
			r.git("checkout", "-q", "main")
			r.landBy("feature", side)
		}, numbered(14, map[int]string{4: "feature 4"})},
		"a merge that kept both sides": {func(r *repo) {
			r.upstreamHas("upstream: fix", map[string]string{"a.txt": numbered(14, map[int]string{4: "upstream 4", 11: tls})})
			r.landBy("upstream", map[string]string{"a.txt": numbered(14, map[int]string{4: "fork 4\nupstream 4", 11: tls})})
		}, numbered(14, map[int]string{4: "fork 4\nupstream 4", 11: tls})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := settledFork(t, map[int]string{4: "fork 4"})
			c.history(r)
			r.upstreamHas("upstream: more", map[string]string{"up.txt": lines("more")})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			i := slices.IndexFunc(rep.Plan.Carries, func(c report.Carry) bool { return c.Kind == report.KindFolded })
			if i < 0 || rep.Outcome != report.VerificationFailed {
				t.Fatalf("%s (%s) with carries %+v", rep.Outcome, rep.Reason, rep.Plan.Carries)
			}
			fold := rep.Plan.Carries[i].SHA
			if rep = r.acceptMerge(rep, fold, "a.txt"); r.blob(rep.Head, "a.txt") != c.has {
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
