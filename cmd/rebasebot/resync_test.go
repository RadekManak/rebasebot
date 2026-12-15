package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// resyncFork lands a sync onto u1, then a second sync onto the same u1,
// which dest already contains. The second sync PR landed its replayed
// carry and one extra commit no original matches.
type resyncFork struct {
	*repo
	u1, dest, resync, landed string
}

func newResyncFork(t *testing.T) *resyncFork {
	r := newRepo(t)
	f := &resyncFork{repo: r}
	r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")})
	r.git("checkout", "-q", "upstream")
	f.u1 = r.commit("upstream u1", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1"})})
	r.git("checkout", "-q", "main")
	s1 := r.syncMerge("main", f.u1)
	r.git("checkout", "-q", "-b", "sync1", s1)
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")})
	r.git("checkout", "-q", "main")
	f.dest = r.mergeNoFF("sync1", "Merge pull request #1 from bot/sync1")

	f.resync = r.syncMerge("main", f.u1)
	r.git("checkout", "-q", "-b", "sync2", f.resync)
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")})
	f.landed = r.commit("hand edit during review", map[string]string{"extra.txt": lines("x")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync2", "Merge pull request #2 from bot/sync2")
	r.git("checkout", "-q", "--detach", f.dest)
	return f
}

// Only sync stops early when dest already contains onto. A historical
// replay of the re-sync gets the verdict its replay earns, and an audit
// keeps its flags.
func TestUpToDateIsOnlyForSync(t *testing.T) {
	t.Parallel()
	f := newResyncFork(t)
	rep, code := f.json("sync", "--onto", f.u1, "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.UpToDate || rep.Session != nil {
		t.Fatalf("sync: exit %d outcome %s session %v", code, rep.Outcome, rep.Session)
	}
	if len(rep.NextActions) != 1 || !strings.Contains(rep.NextActions[0].Command, "--force-rebase") {
		t.Fatalf("sync next actions %v, want the forced replay", rep.NextActions)
	}

	f.git("checkout", "-q", "main")
	rep, code = f.json("replay", "--sync", f.resync)
	if code != 0 || rep.Outcome != report.Ready || len(rep.Results) != 1 || rep.Results[0].Outcome != report.Clean {
		t.Fatalf("replay --sync: exit %d outcome %s (%s) results %+v", code, rep.Outcome, rep.Reason, rep.Results)
	}

	rep, code = f.json("audit", "--sync", f.resync)
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("audit --sync: exit %d outcome %s (%s), want the unmatched commit flagged", code, rep.Outcome, rep.Reason)
	}
	if !slices.ContainsFunc(rep.Results, func(r report.Result) bool { return r.ReplayedSHA == f.landed && r.Outcome == report.Proposed }) {
		t.Fatalf("audit results %+v lack the extra landed commit", rep.Results)
	}
}

// --force-rebase replays an upstream dest already contains, with normal
// verification, and records the choice with the pinned inputs.
func TestForceRebaseReplaysAReachableUpstream(t *testing.T) {
	t.Parallel()
	f := newResyncFork(t)
	rep, code := f.json("sync", "--force-rebase", "--onto", f.u1, "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready || rep.Head == "" || !rep.Inputs.ForceRebase {
		t.Fatalf("exit %d outcome %s (%s) head %q force %v", code, rep.Outcome, rep.Reason, rep.Head, rep.Inputs.ForceRebase)
	}
	if !slices.ContainsFunc(rep.Plan.Explain, func(s string) bool { return strings.Contains(s, "--force-rebase replays") }) {
		t.Fatalf("plan explain %q does not mention --force-rebase", rep.Plan.Explain)
	}
	if got := f.git("show", rep.Head+":fork.txt"); got != "v1" {
		t.Fatalf("replayed fork.txt %q", got)
	}
	if again, _ := f.json("report"); again.Head != rep.Head || !again.Inputs.ForceRebase {
		t.Fatalf("saved session head %s force %v", again.Head, again.Inputs.ForceRebase)
	}
}
