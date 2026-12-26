package main

import (
	"os"
	"slices"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// In the AWS cloud provider sync f69bf03ad the conflict resolution of
// carry c89a67e2 dropped upstream code.
const (
	realSync     = "f69bf03ad18c2b713a63028411ff146c0d903fb9"
	realDest     = "278e8c07a72a50e7d3f28fc743c38c64f008f5aa"
	realUpstream = "853eb04fe424c579570906beed15fbb6cb61668d"
	realPrevSync = "375cdad7132ed4daa89ee7201efa718073e2e86c"
	realCarry    = "c89a67e25943b93b811a687c086da10c8c39ec3d"
)

// TestAWSHistory runs plan, replay --sync and audit --sync on the real
// history. Set REBASEBOT_AWS_REPO to a local clone of
// openshift/cloud-provider-aws; the test works on a shared bare clone and
// never writes to it. The aws-tls cases of hack/replay-corpus check the
// conflicts and the lost lines of the same sync.
func TestAWSHistory(t *testing.T) {
	t.Parallel()
	src := os.Getenv("REBASEBOT_AWS_REPO")
	if src == "" {
		t.Skip("set REBASEBOT_AWS_REPO to a local clone of openshift/cloud-provider-aws")
	}
	r := &repo{t: t, dir: t.TempDir(), home: t.TempDir()}
	r.git("clone", "-q", "--bare", "--shared", src, r.dir)
	r.git("update-ref", "--no-deref", "HEAD", realDest)

	t.Run("plan", func(t *testing.T) {
		r.t = t
		rep, code := r.json("plan", "--onto", realUpstream)
		if code != 0 || rep.Plan.Reproduction.Result != report.Pass {
			t.Fatalf("exit %d, reproduction %+v", code, rep.Plan.Reproduction)
		}
		if rep.Plan.PreviousSync != realPrevSync || len(rep.Plan.Carries) != 22 {
			t.Fatalf("previous sync %s, %d carries", rep.Plan.PreviousSync, len(rep.Plan.Carries))
		}
		if rep.Plan.Carries[13].SHA != realCarry {
			t.Fatalf("carry 14 is %s", rep.Plan.Carries[13].SHA)
		}
	})

	t.Run("replay", func(t *testing.T) {
		r.t = t
		rep, _ := r.json("replay", "--sync", realSync)
		blocked := 0
		for _, x := range rep.Results {
			if slices.Contains(x.BlockedBy, realCarry) {
				blocked++
			}
		}
		if blocked != 5 {
			t.Fatalf("%d carries blocked by %s, want 5", blocked, realCarry)
		}
		if rep.Comparison == nil || rep.Comparison.Matched != 22 {
			t.Fatalf("comparison %+v", rep.Comparison)
		}
	})

	t.Run("audit", func(t *testing.T) {
		r.t = t
		rep, code := r.json("audit", "--sync", realSync)
		if code != 3 || rep.Outcome != report.VerificationFailed {
			t.Fatalf("exit %d, outcome %s", code, rep.Outcome)
		}
	})
}
