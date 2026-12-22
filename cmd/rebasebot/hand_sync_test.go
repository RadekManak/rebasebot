package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// handSync is a fork whose last bot sync landed on u1. The fork edits line
// 2 of up.txt. Upstream then edits another line in u2, and moves on to u3.
// A person takes u2 by hand before the next sync.
type handSync struct {
	*repo
	line       int
	u1, u2, u3 string
}

func newHandSync(t *testing.T, line int) *handSync {
	t.Helper()
	r := newRepo(t)
	f := &handSync{repo: r, line: line}
	r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	r.commit("carry: fork edit", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork"})})

	r.git("checkout", "-q", "upstream")
	f.u1 = r.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})
	r.git("checkout", "-q", "-b", "bot", r.syncMerge("main", "upstream"))
	r.commit("carry: fork edit", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork"})})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("bot", "Merge pull request #1 from bot")

	r.git("checkout", "-q", "upstream")
	f.u2 = r.commit("upstream: u2", map[string]string{"up.txt": numbered(10, map[int]string{line: "u2"})})
	f.u3 = r.commit("upstream: u3", map[string]string{"u3.txt": lines("u3")})
	r.git("checkout", "-q", "-B", "hand", "main")
	return f
}

// land merges the person's branch, adds a carry that edits u2's line, and
// returns the subjects of the plan's carries for u3.
func (f *handSync) land(t *testing.T) (report.Report, []string) {
	t.Helper()
	f.git("checkout", "-q", "main")
	f.mergeNoFF("hand", "Merge pull request #2 from person/hand")
	f.commit("carry: edit u2's line", map[string]string{"up.txt": strings.Replace(f.blob("HEAD", "up.txt"), "u2\n", "u2 fork\n", 1)})
	rep, code := f.json("sync", "--onto", f.u3, "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s): %+v explain %q", code, rep.Outcome, rep.Reason, rep.Plan.Reproduction, rep.Plan.Explain)
	}
	if rep.Plan.SourceOld != f.u2 {
		t.Errorf("source_old %s, want u2 %s", rep.Plan.SourceOld, f.u2)
	}
	if got, want := f.blob(rep.Head, "up.txt"), numbered(10, map[int]string{2: "fork", f.line: "u2 fork"}); got != want {
		t.Errorf("up.txt is\n%s", got)
	}
	var ss []string
	for _, c := range rep.Plan.Carries {
		ss = append(ss, c.Subject)
	}
	return rep, ss
}

// A person merges newer upstream into the fork between two syncs. The
// destination then holds upstream's newer files, so its carries reproduce
// it on that upstream and not on the last sync's.
func TestPlanStartsAtUpstreamAPersonMerged(t *testing.T) {
	t.Parallel()
	f := newHandSync(t, 9)
	f.mergeNoFF("upstream~1", "Merge remote-tracking branch 'upstream'")
	rep, got := f.land(t)
	if want := []string{"carry: fork edit", "carry: edit u2's line"}; !slices.Equal(got, want) {
		t.Errorf("carries %q, want %q", got, want)
	}
	if !slices.ContainsFunc(rep.Plan.Explain, func(s string) bool { return strings.Contains(s, "newer upstream") }) {
		t.Errorf("explain %q", rep.Plan.Explain)
	}
}

// A person starts the next sync from upstream and merges the fork's
// history into it with -s ours. That is a sync merge with its parents the
// other way round.
func TestPlanFindsASyncMergeWithSwappedParents(t *testing.T) {
	t.Parallel()
	f := newHandSync(t, 3)
	f.git("checkout", "-q", "-B", "hand", f.u2)
	f.tick++
	f.git("merge", "-q", "-s", "ours", "-m", "Merge downstream history onto upstream", "main")
	sync := f.git("rev-parse", "HEAD")
	f.commit("carry: fork edit again", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork", 3: "u2"})})
	rep, got := f.land(t)
	if rep.Plan.PreviousSync != sync {
		t.Errorf("previous sync %s, want %s", rep.Plan.PreviousSync, sync)
	}
	if want := []string{"carry: fork edit again", "carry: edit u2's line"}; !slices.Equal(got, want) {
		t.Errorf("carries %q, want %q", got, want)
	}
}

// A person replays the carries on newer upstream and lands the branch
// with no sync merge, taking its tree. The branch replaced the old
// destination, so only its carries and the later ones count.
func TestPlanFindsALandedReplayBranch(t *testing.T) {
	t.Parallel()
	f := newHandSync(t, 3)
	f.git("checkout", "-q", "-B", "hand", f.u2)
	f.commit("carry: fork edit again", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork", 3: "u2"})})
	tree := f.git("rev-parse", "hand^{tree}")
	f.tick++
	f.git("checkout", "-q", "main")
	landing := f.git("commit-tree", tree, "-p", "main", "-p", "hand", "-m", "Merge pull request #2 from person/hand")
	f.git("reset", "-q", "--hard", landing)
	f.git("branch", "-qf", "hand", "main")
	rep, got := f.land(t)
	if want := []string{"carry: fork edit again", "carry: edit u2's line"}; !slices.Equal(got, want) {
		t.Errorf("carries %q, want %q", got, want)
	}
	if rep.Plan.LandingMerge != landing || rep.Plan.Bridge != "" {
		t.Errorf("landing %s bridge %q, want %s and none", rep.Plan.LandingMerge, rep.Plan.Bridge, landing)
	}
}

// A person replays the carries on newer upstream and merges the fork into
// the branch at the end, keeping the branch's tree. Another pull request
// lands before theirs does. The branch replaced the destination it merged,
// and the later pull request's change is still a carry of its own.
func TestPlanFindsAReplayBranchThatLandedLate(t *testing.T) {
	t.Parallel()
	f := newHandSync(t, 3)
	f.git("checkout", "-q", "-B", "hand", f.u2)
	f.commit("carry: fork edit again", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork", 3: "u2"})})
	f.tick++
	f.git("merge", "-q", "-s", "ours", "-m", "Merge branch 'main' into hand", "main")
	bridge := f.git("rev-parse", "HEAD")

	f.git("checkout", "-q", "-b", "owners", "main")
	f.commit("carry: owners", map[string]string{"OWNERS": lines("a")})
	f.git("checkout", "-q", "main")
	f.mergeNoFF("owners", "Merge pull request #3 from person/owners")

	rep, got := f.land(t)
	if want := []string{"carry: fork edit again", "carry: owners", "carry: edit u2's line"}; !slices.Equal(got, want) {
		t.Errorf("carries %q, want %q", got, want)
	}
	if rep.Plan.Bridge != bridge {
		t.Errorf("bridge %q, want %s", rep.Plan.Bridge, bridge)
	}
	if got := f.blob(rep.Head, "OWNERS"); got != lines("a") {
		t.Errorf("OWNERS is %q", got)
	}
}

// A person pushes the next sync straight to the fork's branch. No pull
// request landed it, so the first one merged later, whose branch holds the
// sync too, keeps its place after the carries it builds on.
func TestPlanFindsNoLandingMergeForAPushedSync(t *testing.T) {
	t.Parallel()
	f := newHandSync(t, 3)
	sync := f.syncMerge("main", "upstream~1")
	f.git("checkout", "-q", "-B", "main", sync)
	f.commit("carry: fork edit", map[string]string{"up.txt": numbered(10, map[int]string{2: "fork", 3: "u2"})})
	f.commit("carry: ci", map[string]string{"ci.yaml": lines("a")})
	f.git("checkout", "-q", "-B", "hand", "main")
	f.git("rm", "-q", "ci.yaml")
	f.commit("carry: remove ci", nil)

	rep, got := f.land(t)
	if want := []string{"carry: fork edit", "carry: ci", "carry: remove ci", "carry: edit u2's line"}; !slices.Equal(got, want) {
		t.Errorf("carries %q, want %q", got, want)
	}
	if rep.Plan.PreviousSync != sync || rep.Plan.LandingMerge != "" {
		t.Errorf("previous sync %s landing merge %q, want %s and none", rep.Plan.PreviousSync, rep.Plan.LandingMerge, sync)
	}
}
