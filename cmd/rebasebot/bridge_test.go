package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// bridgeFork builds the older sync shape. The old destination carries an
// edit that conflicts with upstream u1. A sync PR replayed the carries
// onto u1 as a linear branch, merged the old destination into it keeping
// the branch's tree, and landed. One carry followed, then upstream moved
// to u2. evil gives the bridge an extra file, so its tree is not the
// branch's. mergedBranch puts a merge on the replay branch.
type bridgeFork struct {
	*repo
	u1, u2, bridge, landing string
	picks                   []string
}

func newBridgeFork(t *testing.T, evil, mergedBranch bool) *bridgeFork {
	r := newRepo(t)
	f := &bridgeFork{repo: r}
	r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	r.commit("carry: fork edit", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork"})})
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")})

	r.git("checkout", "-q", "upstream")
	f.u1 = r.commit("upstream: edit line 2", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1"})})
	r.git("checkout", "-q", "-b", "rebase")
	f.picks = append(f.picks, r.commit("carry: fork edit", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork u1"})}))
	if mergedBranch {
		r.git("checkout", "-q", "-b", "side")
		r.commit("carry: side file", map[string]string{"side.txt": lines("s")})
		r.git("checkout", "-q", "rebase")
		f.picks = append(f.picks, r.mergeNoFF("side", "Merge side"))
	}
	f.picks = append(f.picks, r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")}))

	tree := r.git("rev-parse", "rebase^{tree}")
	if evil {
		r.git("checkout", "-q", "-b", "evil")
		r.commit("extra", map[string]string{"extra.txt": lines("x")})
		tree = r.git("rev-parse", "HEAD^{tree}")
	}
	r.tick++
	f.bridge = r.git("commit-tree", tree, "-p", "rebase", "-p", "main", "-m", "Merge main into rebase")
	r.tick++
	f.landing = r.git("commit-tree", tree, "-p", "main", "-p", f.bridge, "-m", "Merge pull request #2 from bot/rebase")
	r.git("checkout", "-q", "main")
	r.git("reset", "-q", "--hard", f.landing)
	f.picks = append(f.picks, r.commit("carry: new file", map[string]string{"new.txt": lines("n")}))

	r.git("checkout", "-q", "upstream")
	f.u2 = r.commit("upstream: add file", map[string]string{"u2.txt": lines("u2")})
	r.git("checkout", "-q", "main")
	return f
}

// The usual plan replays the old destination's history and conflicts.
// The bridge plan replays the replay branch from u1, then the later
// carry, and reproduces the destination exactly, so sync is ready.
func TestBridgePlanRecoversTheOlderSyncShape(t *testing.T) {
	t.Parallel()
	f := newBridgeFork(t, false, false)
	rep, code := f.json("plan", "--onto", f.u2)
	if code != 0 || rep.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("exit %d reproduction %+v explain %q", code, rep.Plan.Reproduction, rep.Plan.Explain)
	}
	if rep.Plan.SourceOld != f.u1 || rep.Plan.Bridge != f.bridge || rep.Plan.LandingMerge != f.landing || rep.Plan.PreviousSync != "" {
		t.Fatalf("source_old %s bridge %s landing %s previous %s", rep.Plan.SourceOld, rep.Plan.Bridge, rep.Plan.LandingMerge, rep.Plan.PreviousSync)
	}
	var got []string
	for _, c := range rep.Plan.Carries {
		got = append(got, c.SHA)
	}
	if !slices.Equal(got, f.picks) {
		t.Fatalf("carries %v, want %v", got, f.picks)
	}
	if !strings.Contains(rep.Plan.Explain[0], "usual plan did not reproduce") ||
		!slices.ContainsFunc(rep.Plan.Explain, func(s string) bool { return strings.Contains(s, "only in the old destination are not replayed") }) {
		t.Fatalf("explain %q", rep.Plan.Explain)
	}
	sync, code := f.json("sync", "--onto", f.u2, "--no-publish", "--exit-code")
	if code != 0 || sync.Outcome != report.Ready {
		t.Fatalf("sync exit %d outcome %s (%s)", code, sync.Outcome, sync.Reason)
	}
	if got := f.git("show", sync.Head+":up.txt"); !strings.Contains(got, "fork u1") {
		t.Fatalf("up.txt lost the resolved edit:\n%s", got)
	}
}

// A bridge that changed the tree, or a replay branch with a merge, is not
// the shape. The plan says why no bridge applied and folds what the bridge
// settled, and a flag names what only that merge has.
func TestBridgeNearMissesFold(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		evil, merged bool
		why          string
	}{
		"bridge changes the tree": {evil: true, why: "No bridge plan either: no bridge merge"},
		"replay branch has merge": {merged: true, why: "holds merge"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBridgeFork(t, c.evil, c.merged)
			rep, code := f.json("plan", "--onto", f.u2)
			if code != 0 || rep.Plan.Reproduction.Result != report.Pass || rep.Plan.Bridge != "" {
				t.Fatalf("exit %d outcome %s bridge %q reproduction %+v", code, rep.Outcome, rep.Plan.Bridge, rep.Plan.Reproduction)
			}
			if !slices.ContainsFunc(rep.Plan.Explain, func(s string) bool { return strings.Contains(s, c.why) }) {
				t.Errorf("explain %q, want %q", rep.Plan.Explain, c.why)
			}
			if !slices.ContainsFunc(rep.Plan.Carries, func(c report.Carry) bool { return c.SHA == f.bridge && c.Kind == report.KindFolded }) {
				t.Errorf("bridge %s is not a folded carry: %+v", f.bridge, rep.Plan.Carries)
			}
			sync, _ := f.json("sync", "--onto", f.u2, "--no-publish")
			i := slices.IndexFunc(sync.Results, func(r report.Result) bool { return r.Carry.SHA == f.bridge })
			if i < 0 {
				t.Fatalf("no result for bridge %s", f.bridge)
			}
			flags := slices.DeleteFunc(checksNamed(sync.Results[i].Checks, report.CheckFolded), func(k report.Check) bool { return !k.Open() })
			want := []string{"up.txt: lost from " + f.git("rev-parse", f.bridge+"^2")[:12] + ": +fork"}
			if c.evil {
				want = append(want, "extra.txt: only in merge "+f.bridge[:12]+": the file, which no side has")
			}
			if len(flags) != 1 || !slices.Equal(flags[0].Lines, want) {
				t.Errorf("%s (%s), flags %+v, want lines %q", sync.Outcome, sync.Reason, flags, want)
			}
			if want := numbered(10, map[int]string{2: "fork u1"}); f.blob(sync.Head, "up.txt") != want {
				t.Errorf("up.txt:\n%s", f.blob(sync.Head, "up.txt"))
			}
		})
	}
}
