package engine_test

import (
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
)

// Two systems share a checkout, and only one of them has file locks there,
// as a host and its container may. A drop that succeeds must stay.
func TestLockIsOneForEverySystem(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	r := must(t, dir, "sync")
	var ps []process
	for i, res := range r.Results {
		ps = append(ps, start(t, dir, []string{childLocks + "=" + []string{"flock", "file"}[i%2]}, "drop", res.Carry.SHA))
	}
	done := 0
	for _, p := range ps {
		if err := p.Wait(); err != nil {
			t.Logf("%v: %s", err, p.out)
		} else {
			done++
		}
	}
	got, err := engine.LoadReport(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Decisions) != done {
		t.Errorf("%d drops succeeded, and the session holds %d", done, len(got.Decisions))
	}
}
