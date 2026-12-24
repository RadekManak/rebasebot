package main

import (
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

// A commit that replays no original, and an original with no landed commit,
// are each a flag: nothing was compared with them. An original that a squash
// holds as a whole is a note.
func TestAuditFlagsEachCommitWithNoPartner(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"base.txt": lines("base")})
	r.git("branch", "upstream")
	a := r.commit("UPSTREAM: <carry>: add docs a", map[string]string{"docs/a.md": lines("a")})
	b := r.commit("UPSTREAM: <carry>: add docs b", map[string]string{"docs/b.md": lines("b")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream moves", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	docs := r.commit("UPSTREAM: <carry>: add docs", map[string]string{"docs/a.md": lines("a")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")

	rep, code := r.json("audit", "--sync", m)
	if code != 3 {
		t.Fatalf("exit %d: %s", code, rep.Reason)
	}
	for _, sha := range []string{a, b, docs} {
		res := resultFor(t, rep, sha)
		if k := inventory(t, res); k.Open() == (sha == a) || (res.Landed != nil) != (sha == docs) {
			t.Errorf("%s: landed %+v check %+v", res.Carry.Subject, res.Landed, k)
		}
	}
	text := r.cli("audit", "--sync", m).stdout
	for _, want := range []string{"2 original carries have no landed commit of their own.", "1 landed commit replays no original carry."} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
}

// A carry whose change upstream has is empty at its place, also when a later
// carry changes the same line again.
func TestAuditNotesACarryThatWasEmptyAtItsPlace(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x.txt": lines("old")})
	r.git("branch", "upstream")
	both := r.commit("UPSTREAM: <carry>: as upstream", map[string]string{"x.txt": lines("both")})
	own := r.commit("UPSTREAM: <carry>: our own", map[string]string{"x.txt": lines("own")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream moves", map[string]string{"x.txt": lines("both")})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	r.replayed(own, "UPSTREAM: <carry>: our own", map[string]string{"x.txt": lines("own")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")

	rep, code := r.json("audit", "--sync", m)
	if k := inventory(t, resultFor(t, rep, both)); code != 0 || k.Result != report.Note || k.Kind != report.InventoryPresent {
		t.Fatalf("exit %d (%s) check %+v", code, rep.Reason, k)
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
	if k := inventory(t, resultFor(t, rep, drop)); code != 0 || k.Result != report.Note || !strings.Contains(k.Evidence, "classify entry 2") {
		t.Fatalf("exit %d (%s) check %+v", code, rep.Reason, k)
	}
}
