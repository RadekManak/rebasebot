package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// The AWS cloud provider sync f69bf03ad landed carry c89a67e2 as 746d75b3,
// whose conflict resolution dropped upstream's nlbListenerIPProtocol.
const (
	realSync     = "f69bf03ad18c2b713a63028411ff146c0d903fb9"
	realDest     = "278e8c07a72a50e7d3f28fc743c38c64f008f5aa"
	realUpstream = "853eb04fe424c579570906beed15fbb6cb61668d"
	realPrevSync = "375cdad7132ed4daa89ee7201efa718073e2e86c"
	realCarry    = "c89a67e25943b93b811a687c086da10c8c39ec3d"
	realLanded   = "746d75b384d882bee9e57c2065c10332e8f68e4c"
	realLostFunc = "func nlbListenerIPProtocol("
	realConflict = "pkg/providers/v1/aws.go"
)

// TestAWSHistory runs plan, replay --sync and audit --sync on the real
// history. Set REBASEBOT_AWS_REPO to a local clone of
// openshift/cloud-provider-aws; the test works on a shared bare clone and
// never writes to it.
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
		rep, code := r.json("replay", "--sync", realSync)
		if code != 2 || rep.Outcome != report.NeedsResolver {
			t.Fatalf("exit %d, outcome %s", code, rep.Outcome)
		}
		res := resultFor(t, rep, realCarry)
		if res.Outcome != report.Pending || !slices.ContainsFunc(res.Conflicts, func(c report.Conflict) bool { return c.Path == realConflict }) {
			t.Fatalf("%s: %s with conflicts %+v", realCarry, res.Outcome, res.Conflicts)
		}
		blocked := 0
		for _, x := range rep.Results {
			if slices.ContainsFunc(x.BlockedBy, func(s string) bool { return s == realCarry }) {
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
		res := resultFor(t, rep, realCarry)
		if res.Landed == nil || res.Landed.SHA != realLanded {
			t.Fatalf("%s landed as %+v", realCarry, res.Landed)
		}
		lost := slices.ContainsFunc(checksNamed(res.Checks, "upstream-preserved"), func(c report.Check) bool {
			return c.Result == report.Flag && c.Kind == "lost" && c.Path == realConflict &&
				slices.ContainsFunc(c.Lines, func(l string) bool { return strings.Contains(l, realLostFunc) })
		})
		if !lost {
			t.Fatalf("no lost %q flagged on %s: %+v", realLostFunc, realLanded, res.Checks)
		}
	})
}
