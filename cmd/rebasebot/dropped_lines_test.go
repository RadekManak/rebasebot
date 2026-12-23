package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

const dropPolicy = `classify:
  - {trailer: Upstream-PR, as: upstream-pr}
  - {subject: '^drop me:', as: drop}
`

// waysToDrop is each way a carry leaves a sync, as the message its commit
// needs. The last one needs a drop decision too.
var waysToDrop = map[string]string{
	"retired by its upstream PR": "fork: filter the menu\n\nUpstream-PR: 25069",
	"dropped by classify":        "drop me: filter the menu",
	"dropped by a decision":      "fork: filter the menu",
}

// dropFork is a fork whose first carry adds "filter" to a menu, the
// second a filter page and the same menu entry, the third a guide right
// after that entry. The sync leaves out the second, since upstream merged
// its own filter. That filter moves "beep", which the second carry
// deleted.
type dropFork struct {
	*repo
	same, dropped, guide string
}

func newDropFork(t *testing.T, message string) *dropFork {
	r := newRepo(t)
	f := &dropFork{repo: r}
	r.commit("base", map[string]string{".rebasebot.yaml": dropPolicy,
		"menu": lines("open", "close", "view", "zoom", "help", "beep", "about", "quit")})
	r.git("branch", "upstream")
	f.same = r.commit("fork: filter the view", map[string]string{
		"menu": lines("open", "close", "view", "filter", "zoom", "help", "beep", "about", "quit")})
	f.dropped = r.commit(message, map[string]string{
		"filter": lines("filter by name", "filter by date"),
		"menu":   lines("open", "filter", "close", "view", "filter", "zoom", "help", "about", "quit")})
	f.guide = r.commit("fork: add a guide", map[string]string{
		"guide": lines("read me"),
		"menu":  lines("open", "filter", "guide", "close", "view", "filter", "zoom", "help", "about", "quit")})
	r.git("checkout", "-q", "upstream")
	r.commit("feat: filter the menu (#25069)", map[string]string{
		"menu": lines("open", "upstream filter", "beep", "close", "view", "zoom", "help", "about", "quit")})
	r.git("checkout", "-q", "main")
	return f
}

// sync leaves out the dropped carry and resolves the guide's conflict
// with menu.
func (f *dropFork) sync(menu string) report.Report {
	f.t.Helper()
	rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	if rep.Results[1].Outcome != report.Dropped {
		f.json("drop", f.dropped, "--reason", "upstream has its own filter")
	}
	return f.resolve(f.guide, map[string]string{"menu": menu})
}

// resolve opens a carry and saves files as its resolution. Empty content
// deletes the path.
func (r *repo) resolve(carry string, files map[string]string) report.Report {
	r.t.Helper()
	opened, _ := r.json("next", carry)
	if opened.Repair == nil || opened.Repair.Carry != carry {
		r.t.Fatalf("next opened %+v, want %s: %s", opened.Repair, carry, opened.Reason)
	}
	for path, content := range files {
		if content == "" {
			r.git("-C", opened.Repair.Worktree, "rm", "-q", "-f", "--", path)
			continue
		}
		r.write(filepath.Join(opened.Repair.Worktree, path), content)
	}
	rep, _ := r.json("continue")
	if res := resultFor(r.t, rep, carry); res.Outcome != report.Proposed {
		r.t.Fatalf("continue left %s %s: %s", carry, res.Outcome, rep.Reason)
	}
	return rep
}

func openChecks(cs []report.Check) []report.Check {
	return slices.DeleteFunc(slices.Clone(cs), func(c report.Check) bool { return !c.Open() })
}

// besides are the open checks other than the question about what upstream did
// not merge of a dropped carry, which partly_merged_test.go tests.
func besides(cs []report.Check) []report.Check {
	return slices.DeleteFunc(openChecks(cs), func(c report.Check) bool { return c.Kind == report.ForkChangePartlyMerged })
}

// The next carry added its own line right after a dropped carry's lines, and
// so conflicts without them. That resolution needs no acceptance. Only what
// upstream did not merge of its version is a question.
func TestDroppedLinesNextToAKeptCarryNeedNoDecision(t *testing.T) {
	t.Parallel()
	for name, message := range waysToDrop {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newDropFork(t, message)
			rep := f.sync(lines("open", "upstream filter", "guide", "beep", "close", "view", "filter", "zoom", "help", "about", "quit"))
			if res := resultFor(t, rep, f.dropped); res.Outcome != report.Dropped {
				t.Fatalf("dropped carry %+v", res)
			}
			asked, want := 0, report.Ready
			if name == "retired by its upstream PR" {
				asked, want = 1, report.VerificationFailed
			}
			if rep.Outcome != want || rep.OpenChecks() != asked || len(partlyMerged(rep)) != asked {
				t.Fatalf("outcome %s (%s), open final checks %+v, guide %+v", rep.Outcome, rep.Reason, openChecks(rep.FinalChecks), openChecks(resultFor(t, rep, f.guide).Checks))
			}
			got := checksNamed(rep.FinalChecks, "drops-accounted")
			if len(got) != 1 || got[0].Result != report.Note || !strings.Contains(got[0].Evidence, "without the dropped "+f.dropped[:12]) {
				t.Fatalf("drops-accounted %+v", got)
			}
		})
	}
}

// Dropping a carry excuses its own lines only. A line the final tree
// lacks still raises a flag when a kept carry added it, when a kept carry
// added the same text as the dropped one, when upstream's version brought
// it, and when only the dropped carry had deleted it.
func TestLossesNextToADroppedCarryAreFlagged(t *testing.T) {
	t.Parallel()
	losses := map[string]struct {
		menu              string
		check, kind, line string
	}{
		"a kept carry's line": {
			lines("open", "upstream filter", "beep", "close", "view", "filter", "zoom", "help", "about", "quit"),
			"intent-preserved", "lost-addition", "guide"},
		"a kept carry's copy of a dropped line": {
			lines("open", "upstream filter", "guide", "beep", "close", "view", "zoom", "help", "about", "quit"),
			"intent-preserved", "lost-addition", "filter"},
		"a line of upstream's version": {
			lines("open", "guide", "beep", "close", "view", "filter", "zoom", "help", "about", "quit"),
			"upstream-preserved", "lost", "upstream filter"},
		"an upstream line only the dropped carry deleted": {
			lines("open", "upstream filter", "guide", "close", "view", "filter", "zoom", "help", "about", "quit"),
			"upstream-preserved", "lost", "beep"},
	}
	for way, message := range waysToDrop {
		for name, loss := range losses {
			t.Run(way+"/"+name, func(t *testing.T) {
				t.Parallel()
				rep := newDropFork(t, message).sync(loss.menu)
				got := besides(rep.FinalChecks)
				if rep.Outcome != report.VerificationFailed || len(got) != 1 || got[0].Name != loss.check || got[0].Kind != loss.kind ||
					got[0].Path != "menu" || !slices.Equal(got[0].Lines, []string{loss.line}) {
					t.Fatalf("outcome %s, open final checks %+v, want one %s %s on menu for %q", rep.Outcome, got, loss.check, loss.kind, loss.line)
				}
			})
		}
	}
}

// overlapFork is a fork whose second carry rewrites lines the first one
// wrote, in two files, and adds a file of its own. The first is retired.
func overlapFork(t *testing.T) (r *repo, dropped, kept, other string) {
	r = newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": dropPolicy, "menu": lines("open", "find", "limit 10", "view", "help", "close"), "tail": lines("x")})
	r.git("branch", "upstream")
	dropped = r.commit("fork: filter the menu\n\nUpstream-PR: 25069", map[string]string{
		"menu": lines("open", "find", "limit 20", "view", "help", "close"), "filter": lines("by name", "by date", "by size")})
	kept = r.commit("fork: tune the filter", map[string]string{
		"menu": lines("open", "find", "limit 20 tuned", "view", "help", "close"), "filter": lines("by name", "by date tuned", "by size"), "own": lines("a", "b")})
	other = r.commit("fork: tail", map[string]string{"tail": lines("x", "fork tail")})
	r.git("checkout", "-q", "upstream")
	r.commit("feat: filter the menu (#25069)", map[string]string{"menu": lines("limit 10", "upstream filter", "open", "find", "view", "help", "close")})
	r.git("checkout", "-q", "main")
	return r, dropped, kept, other
}

// Where a kept carry rewrote a dropped carry's lines, no comparison can
// tell them apart. One flag lists every such path with all its findings,
// the upstream line that only the dropped carry deleted included, and a
// loss anywhere else keeps its own flag. Accepting it holds while other
// paths change, and not once one of its own does.
func TestLinesAKeptCarryRewroteNeedOneDecision(t *testing.T) {
	t.Parallel()
	r, dropped, kept, other := overlapFork(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	rep := r.resolve(kept, map[string]string{"menu": lines("upstream filter", "open", "find", "view", "help", "close"), "own": lines("a"), "filter": ""})

	got := besides(rep.FinalChecks)
	if len(got) != 2 {
		t.Fatalf("open final checks %+v, want the overlap and the lost line of own", got)
	}
	if c := got[0]; c.Name != "intent-preserved" || c.Path != "own" || !slices.Equal(c.Lines, []string{"b"}) {
		t.Errorf("flag on the kept carry's own file %+v", c)
	}
	c := got[1]
	if c.Name != "drops-accounted" || c.Kind != "overlap" || !slices.Equal(c.Paths, []string{"filter", "menu"}) ||
		!strings.Contains(c.Evidence, dropped[:12]) || !strings.Contains(c.Evidence, kept[:12]+" in filter, menu") {
		t.Errorf("overlap flag %+v", c)
	}
	want := []string{"filter: lost-addition: by date tuned", "menu: lost-addition: limit 20 tuned", "menu: lost: limit 10"}
	for _, l := range want {
		if !slices.Contains(c.Lines, l) {
			t.Errorf("overlap flag lines %q lack %q", c.Lines, l)
		}
	}
	for _, n := range checksNamed(rep.FinalChecks, "intent-preserved") {
		if n.Path == "menu" && (n.Result != report.Note || !strings.Contains(n.Evidence, "drops-accounted")) {
			t.Errorf("finding on an overlapping path %+v", n)
		}
	}

	rep, _ = r.json("accept", "--flag", c.ID, "--reason", "upstream's filter replaces both")
	if left := besides(rep.FinalChecks); len(left) != 1 || left[0].Path != "own" {
		t.Fatalf("open after accepting the overlap: %+v", left)
	}
	edited := func(carry, path, content string) report.Report {
		t.Helper()
		opened, _ := r.json("edit", carry)
		r.write(filepath.Join(opened.Repair.Worktree, path), content)
		rep, _ := r.json("continue")
		return rep
	}
	accepted := func(rep report.Report) bool {
		return !slices.ContainsFunc(checksNamed(rep.FinalChecks, "drops-accounted"), func(c report.Check) bool { return c.Open() })
	}
	if rep = edited(other, "tail", lines("x", "fork tail", "more")); !accepted(rep) {
		t.Errorf("a change to tail reopened the overlap: %+v", checksNamed(rep.FinalChecks, "drops-accounted"))
	}
	if rep = edited(kept, "menu", lines("open", "find", "view", "help", "close")); accepted(rep) {
		t.Errorf("the overlap stayed accepted after menu changed: %+v", checksNamed(rep.FinalChecks, "drops-accounted"))
	}
}

// An overlap covers only the lines both carries changed. A kept line lost
// elsewhere in the same file is certainly the fork's own, so it keeps its
// own flag, with no dropped line in it.
func TestLossBesideAnOverlapInTheSameFile(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"retired by its upstream PR", "dropped by classify"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{".rebasebot.yaml": dropPolicy, "menu": lines("open", "limit 10", "view", "zoom", "help", "about", "quit")})
			r.git("branch", "upstream")
			r.commit(waysToDrop[way], map[string]string{"menu": lines("open", "limit 20", "view", "zoom", "filter", "help", "about", "quit")})
			kept := r.commit("fork: tune the filter", map[string]string{"menu": lines("open", "limit 20 tuned", "view", "zoom", "filter", "help", "about", "guide", "quit")})
			r.git("checkout", "-q", "upstream")
			r.commit("feat: filter the menu (#25069)", map[string]string{"menu": lines("open", "limit 30", "view", "zoom", "help", "about", "quit")})
			r.git("checkout", "-q", "main")
			r.json("sync", "--onto", "upstream", "--no-publish")

			rep := r.resolve(kept, map[string]string{"menu": lines("open", "limit 30", "view", "zoom", "help", "about", "quit")})
			got := besides(rep.FinalChecks)
			if len(got) != 2 || got[0].Name != "intent-preserved" || got[0].Path != "menu" || !slices.Equal(got[0].Lines, []string{"guide"}) {
				t.Fatalf("open final checks %+v, want menu's lost guide and the overlap", got)
			}
			if c := got[1]; c.Kind != "overlap" || !slices.Equal(c.Lines, []string{"menu: lost-addition: limit 20 tuned"}) {
				t.Errorf("overlap flag %+v", c)
			}

			rep, _ = r.json("edit", kept)
			r.write(filepath.Join(rep.Repair.Worktree, "menu"), lines("open", "limit 30", "view", "zoom", "help", "about", "guide", "quit"))
			rep, _ = r.json("continue")
			if got := besides(rep.FinalChecks); len(got) != 1 || got[0].Kind != "overlap" {
				t.Errorf("with guide back, open final checks %+v, want the overlap", got)
			}
		})
	}
}

// A path the policy's driver settles gives notes, not flags, so an
// overlap there needs no decision either. It stays listed.
func TestOverlapOnADriverSettledPathIsANote(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{
		".rebasebot.yaml": dropPolicy + "rules:\n  - {paths: [catalog], as: driver, driver: sh merge.sh %A %B}\n",
		"merge.sh":        lines(`grep -v -x -e filter -e filter, "$2" > "$1.new"`, `cat "$1.new" > "$1"`),
		"catalog":         lines("{", "open", "}")})
	r.git("branch", "upstream")
	dropped := r.commit("fork: filter the menu\n\nUpstream-PR: 25069", map[string]string{"catalog": lines("{", "open,", "filter", "}"), "page": lines("filter page")})
	guide := r.commit("fork: add a guide", map[string]string{"catalog": lines("{", "open,", "filter,", "guide", "}")})
	r.git("checkout", "-q", "upstream")
	r.commit("feat: filter the menu (#25069)", map[string]string{"up": lines("upstream filter")})
	r.git("checkout", "-q", "main")
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if res := resultFor(t, rep, guide); res.Outcome != report.Rule || rep.OpenChecks() != 1 || len(besides(rep.FinalChecks)) != 0 {
		t.Fatalf("guide %s, outcome %s (%s), open final checks %+v", res.Outcome, rep.Outcome, rep.Reason, openChecks(rep.FinalChecks))
	}
	got := checksNamed(rep.FinalChecks, "drops-accounted")
	if len(got) != 1 || !strings.Contains(got[0].Evidence, dropped[:12]) || !strings.Contains(got[0].Evidence, guide[:12]+" in catalog") {
		t.Fatalf("drops-accounted %+v", got)
	}
}
