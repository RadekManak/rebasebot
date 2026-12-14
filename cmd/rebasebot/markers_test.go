package main

import (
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
	r, _ := markerFork(t, lines("Title", "=======", "", "text"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s), want ready", code, rep.Outcome, rep.Reason)
	}
}
