package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// replayed commits files as orig replayed: with its author and author
// date, under msg.
func (r *repo) replayed(orig, msg string, files map[string]string) string {
	r.t.Helper()
	r.commit(msg, files)
	r.git("commit", "-q", "--amend", "--allow-empty", "--no-edit", "--date", r.git("show", "-s", "--format=@%at +0000", orig))
	return r.git("rev-parse", "HEAD")
}

// inventory is the one inventory check of a result.
func inventory(t *testing.T, res report.Result) report.Check {
	t.Helper()
	cs := checksNamed(res.Checks, "inventory")
	if len(cs) != 1 {
		t.Fatalf("%s has %d inventory checks: %+v", res.Carry.Subject, len(cs), res.Checks)
	}
	return cs[0]
}

// A reworded carry keeps its author and author date, so an audit still
// compares it with its original and sees what it lost.
func TestAuditPairsARewordedCarryAndFlagsWhatItLost(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x.go": numbered(20, nil)})
	r.git("branch", "upstream")
	orig := r.commit("UPSTREAM: <drop>: revert annotations", map[string]string{"x.go": numbered(20, map[int]string{4: "fork 4", 16: "fork 16"})})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream moves", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	landed := r.replayed(orig, "UPSTREAM: <carry>: revert annotations", map[string]string{"x.go": numbered(20, map[int]string{4: "fork 4"})})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")

	rep, code := r.json("audit", "--sync", m)
	res := resultFor(t, rep, orig)
	if res.Landed == nil || res.Landed.SHA != landed || len(rep.Results) != 1 {
		t.Fatalf("results %+v, want %s paired with %s", rep.Results, orig, landed)
	}
	if cs := checksNamed(res.Checks, "intent-preserved"); code != 3 || len(cs) != 1 || cs[0].Path != "x.go" || !cs[0].Open() {
		t.Fatalf("exit %d checks %+v, want the lost line flagged", code, res.Checks)
	}
	if replayed, _ := r.json("replay", "--sync", m); replayed.Comparison == nil || replayed.Comparison.Matched != 1 {
		t.Fatalf("replay --sync comparison %+v", replayed.Comparison)
	}
}

// Two carries can share a subject and author. Each pairs with the commit
// that has its author date, whatever order they landed in.
func TestAuditPairsRepeatedSubjectsByAuthorDate(t *testing.T) {
	t.Parallel()
	const subject = "UPSTREAM: <carry>: update image"
	r := newRepo(t)
	r.commit("base", map[string]string{"base.txt": lines("base")})
	r.git("branch", "upstream")
	a := r.commit(subject, map[string]string{"a.txt": lines("a")})
	b := r.commit(subject, map[string]string{"b.txt": lines("b")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream moves", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	landedB := r.replayed(b, subject, map[string]string{"b.txt": lines("b")})
	landedA := r.replayed(a, subject, map[string]string{"a.txt": lines("a")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")

	rep, code := r.json("audit", "--sync", m)
	for orig, landed := range map[string]string{a: landedA, b: landedB} {
		if res := resultFor(t, rep, orig); res.Landed == nil || res.Landed.SHA != landed {
			t.Errorf("%s landed as %+v, want %s", orig, res.Landed, landed)
		}
	}
	if code != 0 {
		t.Errorf("exit %d: %s", code, rep.Reason)
	}
}

// unlanded is a fork whose carries each meet a different end in a sync
// that lands only what land commits.
type unlanded struct {
	*repo
	first, second, lossy string
	upstreamed, undone   string
	superseded, bumped   string
	merge, squash, fresh string
	pick, modules        string
	docsA, docsB, docs   string
}

func unlandedFork(t *testing.T) *unlanded {
	r := newRepo(t)
	f := &unlanded{repo: r}
	r.commit("base", map[string]string{"x.go": numbered(20, nil), "image": lines("FROM one"), "go.mod": lines("module m"),
		"vendor/modules.txt": lines("# a.example/a v1.0.0", "## explicit", "a.example/a"), "vendor/a.example/a/a.go": lines("package a")})
	r.git("branch", "upstream")
	f.first = r.commit("UPSTREAM: <carry>: add scripts", map[string]string{"hack/a.sh": lines("a")})
	f.second = r.commit("UPSTREAM: <carry>: add more scripts", map[string]string{"hack/b.sh": lines("b")})
	f.lossy = r.commit("UPSTREAM: <carry>: add last scripts", map[string]string{"hack/c.sh": lines("c1", "c2"), "hack/d.sh": lines("d")})
	f.upstreamed = r.commit("UPSTREAM: 12: fix line 9", map[string]string{"x.go": numbered(20, map[int]string{9: "fixed 9"})})
	f.undone = r.commit("UPSTREAM: <carry>: try an experiment", map[string]string{"experiment.txt": lines("e")})
	r.commit("UPSTREAM: <carry>: end the experiment", map[string]string{"experiment.txt": ""})
	f.superseded = r.commit("UPSTREAM: <carry>: bump image to two", map[string]string{"image": lines("FROM two")})
	f.bumped = r.commit("UPSTREAM: <carry>: bump image to three", map[string]string{"image": lines("FROM three")})
	f.docsA = r.commit("UPSTREAM: <carry>: add docs a", map[string]string{"docs/a.md": lines("a")})
	f.docsB = r.commit("UPSTREAM: <carry>: add docs b", map[string]string{"docs/b.md": lines("b")})
	r.git("checkout", "-q", "upstream")
	r.commit("fix line 9", map[string]string{"x.go": numbered(20, map[int]string{9: "fixed 9"})})
	r.git("checkout", "-q", "main")
	f.merge = r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", f.merge)
	f.squash = r.replayed(f.first, "UPSTREAM: <carry>: add files the fork needs",
		map[string]string{"hack/a.sh": lines("a"), "hack/b.sh": lines("b"), "hack/c.sh": lines("c1"), "hack/d.sh": lines("d")})
	r.replayed(f.bumped, "UPSTREAM: <carry>: bump image to three", map[string]string{"image": lines("FROM three")})
	f.pick = r.commit("UPSTREAM: 34: fix line 12", map[string]string{"x.go": numbered(20, map[int]string{9: "fixed 9", 12: "fixed 12"})})
	f.modules = r.commit("UPSTREAM: <drop>: update modules", map[string]string{"go.sum": lines("s"), "vendor/a.example/a/a.go": lines("package a", "// two")})
	f.docs = r.commit("UPSTREAM: <carry>: add docs", map[string]string{"docs/a.md": lines("a"), "docs/b.md": lines("b")})
	f.fresh = r.commit("UPSTREAM: <carry>: make the build pass", map[string]string{"build.sh": lines("build")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")
	return f
}

// An audit says why an original has no landed commit when Git can prove
// that nothing of it is missing. One whose lines are missing stays a
// flag that names the paths, even inside a squash that holds the rest.
func TestAuditExplainsOriginalsThatDidNotLand(t *testing.T) {
	t.Parallel()
	f := unlandedFork(t)
	rep, code := f.json("audit", "--sync", f.merge)
	if code != 3 {
		t.Fatalf("exit %d: %s", code, rep.Reason)
	}
	for _, c := range []struct {
		name, sha, kind, commit, says string
		level                         report.Level
	}{
		{"in the docs commit", f.docsA, "folded", f.docs, "holds this whole change", report.Note},
		{"also in the docs commit", f.docsB, "folded", f.docs, "holds this whole change", report.Note},
		{"second of the squash", f.second, "folded", f.squash, "holds this whole change", report.Note},
		{"lost in the squash", f.lossy, "unexplained", "", "hack/c.sh", report.Flag},
		{"upstream has it", f.upstreamed, "already-upstream", "", "new upstream", report.Note},
		{"undone", f.undone, "undone", "", "destination tip", report.Note},
		{"superseded", f.superseded, "superseded", "", "later", report.Note},
	} {
		res := resultFor(t, rep, c.sha)
		k := inventory(t, res)
		if res.Outcome != report.Dropped || res.Landed != nil || k.Kind != c.kind || k.Result != c.level || k.Commit != c.commit || !strings.Contains(k.Evidence, c.says) {
			t.Errorf("%s: outcome %s check %+v, want %s %s at %q saying %q", c.name, res.Outcome, k, c.level, c.kind, c.commit, c.says)
		}
	}
	if k := inventory(t, resultFor(t, rep, f.lossy)); !slices.Equal(k.Paths, []string{"hack/c.sh"}) {
		t.Errorf("the lossy squash names %v, want only the path that lost a line", k.Paths)
	}
	text := f.cli("audit", "--sync", f.merge).stdout
	for _, want := range []string{
		"8 original carries have no landed commit of their own: 3 folded into another landed commit, 2 already in the new upstream, 1 undone before the sync, 1 superseded before the sync, 1 unexplained.",
		"inventory (unexplained): ",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
}

// A landed commit that replays no single original stays flagged, and the
// audit says what Git shows about it.
func TestAuditExplainsLandedCommitsWithNoOriginal(t *testing.T) {
	t.Parallel()
	f := unlandedFork(t)
	rep, _ := f.json("audit", "--sync", f.merge)
	for _, c := range []struct{ name, sha, kind, says string }{
		{"squash", f.docs, "squash", f.docsA[:12] + ", " + f.docsB[:12]},
		{"upstream pick", f.pick, "upstream-pick", "#34"},
		{"modules", f.modules, "modules", "go.sum"},
		{"new commit", f.fresh, "new", "after the destination tip"},
	} {
		res := resultFor(t, rep, c.sha)
		k := inventory(t, res)
		if res.Landed == nil || res.Landed.SHA != c.sha || k.Kind != c.kind || !k.Open() || !strings.Contains(k.Evidence, c.says) {
			t.Errorf("%s: landed %+v check %+v, want an open %s saying %q", c.name, res.Landed, k, c.kind, c.says)
		}
	}
	// A squash that kept its first commit's author and date is compared
	// with that one, so what it adds beyond it is flagged path by path.
	res := resultFor(t, rep, f.first)
	k := inventory(t, res)
	if res.Landed == nil || res.Landed.SHA != f.squash || res.RewordedSubject != "UPSTREAM: <carry>: add files the fork needs" ||
		k.Kind != "squash" || k.Result != report.Note || !strings.Contains(k.Evidence, f.second[:12]) || strings.Contains(k.Evidence, f.lossy[:12]) {
		t.Errorf("squash of the first carry: %+v", res)
	}
	var extra []string
	for _, c := range checksNamed(res.Checks, "intent-preserved") {
		if c.Open() {
			extra = append(extra, c.Path)
		}
	}
	if !slices.Equal(extra, []string{"hack/b.sh", "hack/c.sh", "hack/d.sh"}) {
		t.Errorf("the squash flags %v", extra)
	}
	text := f.cli("audit", "--sync", f.merge).stdout
	if want := "4 landed commits replay no original carry: 1 squash, 1 pick of an upstream pull request, 1 that changes only Go modules, 1 written during the sync."; !strings.Contains(text, want) {
		t.Errorf("text lacks %q:\n%s", want, text)
	}
}

// The policy's own drop explains an original that did not land.
func TestAuditExplainsAClassifiedDrop(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x.txt": lines("x")})
	r.git("branch", "upstream")
	r.commit("UPSTREAM: <carry>: policy", map[string]string{".rebasebot.yaml": dropPolicy})
	drop := r.commit("drop me: temporary", map[string]string{"tmp.txt": lines("t")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream moves", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	r.commit("UPSTREAM: <carry>: policy", map[string]string{".rebasebot.yaml": dropPolicy})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")
	rep, code := r.json("audit", "--sync", m)
	if k := inventory(t, resultFor(t, rep, drop)); code != 0 || k.Kind != "classified-drop" || k.Result != report.Note || !strings.Contains(k.Evidence, "classify entry 2") {
		t.Fatalf("exit %d (%s) check %+v", code, rep.Reason, k)
	}
}

// The new upstream never had a line that one carry adds and a later one takes
// out, so Git finds nothing to do there for the later one. That is no proof
// when the sync landed the first carry only: its line is back.
func TestAuditFlagsALineThatALostRemovalBringsBack(t *testing.T) {
	t.Parallel()
	for _, landed := range []bool{true, false} {
		r := newRepo(t)
		r.commit("base", map[string]string{"x.go": numbered(20, nil)})
		r.git("branch", "upstream")
		adds := r.commit("UPSTREAM: <carry>: log the request", map[string]string{"x.go": numbered(20, map[int]string{5: "line 5\nlog request", 15: "fork 15"})})
		removes := r.commit("UPSTREAM: <carry>: keep requests out of the log", map[string]string{"x.go": numbered(20, map[int]string{15: "fork 15"})})
		r.git("checkout", "-q", "upstream")
		r.commit("upstream moves", map[string]string{"u.txt": lines("u")})
		r.git("checkout", "-q", "main")
		m := r.syncMerge("main", "upstream")
		r.git("checkout", "-q", "-b", "sync", m)
		r.replayed(adds, "UPSTREAM: <carry>: log the request", map[string]string{"x.go": r.git("show", adds+":x.go") + "\n"})
		if landed {
			r.commit("rework the log", map[string]string{"x.go": numbered(20, map[int]string{15: "fork 15"})})
		}
		r.git("checkout", "-q", "main")
		r.mergeNoFF("sync", "land")

		rep, _ := r.json("audit", "--sync", m)
		k := inventory(t, resultFor(t, rep, removes))
		if landed {
			if k.Result != report.Note || k.Kind != "already-upstream" {
				t.Errorf("with the line gone: %+v", k)
			}
			continue
		}
		if k.Result != report.Flag || k.Kind != "unexplained" || !slices.Equal(k.Lines, []string{"x.go: log request"}) || !slices.Equal(k.Paths, []string{"x.go"}) || rep.Outcome != report.VerificationFailed {
			t.Errorf("with the line back: %s, %+v", rep.Outcome, k)
		}
	}
}
