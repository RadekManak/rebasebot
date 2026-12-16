package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// markerFork has one carry writing x and an unrelated upstream change, so
// the replay leaves x exactly as the carry wrote it.
func markerFork(t *testing.T, x string) (*repo, string) {
	r := newRepo(t)
	r.commit("base", map[string]string{"x": lines("foo")})
	r.git("branch", "upstream")
	carry := r.commit("carry: write x", map[string]string{"x": x})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: add other", map[string]string{"other": lines("release")})
	r.git("checkout", "-q", "main")
	return r, carry
}

// A carry that commits a conflict block is not ready, even though the
// replay reproduces it exactly.
func TestCarryCommittingConflictMarkersFails(t *testing.T) {
	t.Parallel()
	r, carry := markerFork(t, lines("<<<<<<< left", "foo", "=======", "right", ">>>>>>> right"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d outcome %s (%s), want verification-failed", code, rep.Outcome, rep.Reason)
	}
	cs := checksNamed(resultFor(t, rep, carry).Checks, "no-new-markers")
	if len(cs) != 1 || cs[0].Result != report.Fail || cs[0].Path != "x" || cs[0].Line != 1 {
		t.Fatalf("marker checks %+v, want one failure on x:1", cs)
	}
}

// A Markdown heading underline is prose, not a conflict marker.
func TestHeadingUnderlineIsNotAMarker(t *testing.T) {
	t.Parallel()
	r, _ := markerFork(t, lines("Title", "=======", "", "text"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s), want ready", code, rep.Outcome, rep.Reason)
	}
}

// sizedMarkerFork commits attrs as .gitattributes in the base, then a
// carry that writes f, with an unrelated upstream change.
func sizedMarkerFork(t *testing.T, attrs, f string) *repo {
	r := newRepo(t)
	files := map[string]string{"f": lines("hi")}
	if attrs != "" {
		files[".gitattributes"] = attrs
	}
	r.commit("base", files)
	r.git("branch", "upstream")
	r.commit("carry: write f", map[string]string{"f": f})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: add u", map[string]string{"u": lines("upstream")})
	r.git("checkout", "-q", "main")
	return r
}

func sized(n int) string {
	return lines(strings.Repeat("<", n)+" HEAD", "ours", strings.Repeat("=", n), "theirs", strings.Repeat(">", n)+" upstream")
}

// A path's conflict-marker-size sets what its markers look like. A clean
// carry committing size 3 or 9 markers fails its carry check. A pending
// conflict leaves Git's size 3 markers in the final tree, and the final
// check finds them. A size 3 heading underline outside a block is prose.
func TestConfiguredMarkerSizeIsChecked(t *testing.T) {
	t.Parallel()
	for _, n := range []int{3, 9} {
		r := sizedMarkerFork(t, fmt.Sprintf("f conflict-marker-size=%d\n", n), sized(n))
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 3 || rep.Outcome != report.VerificationFailed {
			t.Fatalf("size %d: exit %d outcome %s (%s)", n, code, rep.Outcome, rep.Reason)
		}
		if cs := checksNamed(rep.Results[0].Checks, "no-new-markers"); len(cs) != 1 || cs[0].Result != report.Fail || cs[0].Line != 1 {
			t.Fatalf("size %d: carry checks %+v", n, rep.Results[0].Checks)
		}
	}

	r := newRepo(t)
	r.commit("base", map[string]string{"f": lines("base"), ".gitattributes": "f conflict-marker-size=3\n"})
	r.git("branch", "upstream")
	r.commit("carry: edit f", map[string]string{"f": lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: edit f", map[string]string{"f": lines("upstream")})
	r.git("checkout", "-q", "main")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 || !strings.HasPrefix(r.git("show", rep.Head+":f"), "<<< ") {
		t.Fatalf("conflict: exit %d, f has no size 3 markers:\n%s", code, r.git("show", rep.Head+":f"))
	}
	if cs := checksNamed(rep.FinalChecks, "no-new-markers"); len(cs) != 1 || cs[0].Result != report.Fail || cs[0].Path != "f" {
		t.Fatalf("final checks %+v", rep.FinalChecks)
	}

	r = sizedMarkerFork(t, "f conflict-marker-size=3\n", lines("Title", "===", "", "text"))
	if rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 0 {
		t.Fatalf("heading: exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
}

// A repository can set any conflict-marker-size. A size of two billion on
// a short normal file is checked without building a marker that long, and
// the default size 7 markers are still found.
func TestHugeMarkerSizeIsCheap(t *testing.T) {
	t.Parallel()
	const attrs = "f conflict-marker-size=2000000000\n"
	r := sizedMarkerFork(t, attrs, lines("hello", "==="))
	if rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s), want ready", code, rep.Outcome, rep.Reason)
	}
	r = sizedMarkerFork(t, attrs, sized(7))
	if rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("size 7 markers: exit %d outcome %s (%s), want verification-failed", code, rep.Outcome, rep.Reason)
	}
}

// Marker sizes come from the destination commit's attributes. An
// uncommitted .gitattributes in the working tree changes nothing.
func TestMarkerSizeIgnoresWorkingTreeAttributes(t *testing.T) {
	t.Parallel()
	r := sizedMarkerFork(t, "", sized(3))
	if err := os.WriteFile(filepath.Join(r.dir, ".gitattributes"), []byte("f conflict-marker-size=3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s), want the dirty attribute ignored", code, rep.Outcome, rep.Reason)
	}
}

// Git's markers in a replayed conflict name upstream, the carry's
// parent and the carry for people, and a later carry's markers say it
// lands on the carries before it.
func TestReplayMarkersNameTheirSides(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x": lines("a", "b", "c"), "y": lines("a", "b", "c")})
	r.git("branch", "upstream")
	first := r.commit("Edit x", map[string]string{"x": lines("a", "fork", "c")})
	second := r.commit("Edit y", map[string]string{"y": lines("a", "fork", "c")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"x": lines("a", "up", "c"), "y": lines("a", "up", "c")})
	onto := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "main")

	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	for _, c := range []struct{ sha, path, ours string }{
		{first, "x", "upstream upstream (" + onto[:12] + ")"},
		{second, "y", "upstream upstream (" + onto[:12] + ") with the carries before " + second[:12]},
	} {
		want := lines("a", "<<<<<<< "+c.ours, "up", "||||||| parent of "+c.sha[:12], "b", "=======", "fork", ">>>>>>> "+c.sha[:12]+" "+r.git("log", "-1", "--format=%s", c.sha), "c")
		if got := r.blob(resultFor(t, rep, c.sha).ReplayedSHA, c.path); got != want {
			t.Errorf("%s in the replay of %s:\n%s\nwant:\n%s", c.path, c.sha[:12], got, want)
		}
	}
}
