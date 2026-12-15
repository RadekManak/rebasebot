package main

import (
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// releaseFork builds a fork whose upstream moved from release-1 to
// release-2, two lines that diverged from upstream main. The previous
// sync merged release-1 with the given subject, and its PR landed through
// a merge that has the PR head's tree. landingSubject is that merge's
// subject; moveMain puts an unrelated commit on main first, so the
// landing merge's first parent is not an ancestor of its second.
type releaseFork struct {
	*repo
	release1, release2, prevSync, landing string
}

func newReleaseFork(t *testing.T, syncSubject, landingSubject string, moveMain bool) *releaseFork {
	r := newRepo(t)
	f := &releaseFork{repo: r}
	r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")})

	r.git("checkout", "-q", "-b", "release-1", "upstream")
	f.release1 = r.commit("release-1 fix", map[string]string{"up.txt": numbered(10, map[int]string{2: "r1"})})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream main moves", map[string]string{"main.txt": lines("m")})
	r.git("checkout", "-q", "-b", "release-2")
	f.release2 = r.commit("release-2 fix", map[string]string{"up.txt": numbered(10, map[int]string{5: "r2"})})

	r.git("checkout", "-q", "main")
	r.tick++
	f.prevSync = r.git("commit-tree", f.release1+"^{tree}", "-p", "main", "-p", f.release1, "-m", syncSubject)
	r.git("checkout", "-q", "-b", "sync1", f.prevSync)
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("v1")})
	r.git("checkout", "-q", "main")
	if moveMain {
		r.tick++
		r.git("commit", "-q", "--allow-empty", "-m", "unrelated empty commit")
	}
	f.landing = r.mergeNoFF("sync1", landingSubject)
	if got, want := r.git("rev-parse", f.landing+"^{tree}"), r.git("rev-parse", "sync1^{tree}"); got != want {
		t.Fatalf("landing tree %s, want the PR head's %s", got, want)
	}
	r.commit("carry: new fork file", map[string]string{"new.txt": lines("n")})
	return f
}

// A sync onto a new release line finds the previous sync by its subject,
// although its upstream parent is not in the new upstream.
func TestPreviousSyncAcrossReleaseLines(t *testing.T) {
	t.Parallel()
	for name, subject := range map[string]string{
		"legacy": "merge upstream/release-1",
		"ours":   "Merge upstream 0123456789ab into ba9876543210",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newReleaseFork(t, subject, "Merge pull request #1 from bot/rebase\n\nmerge upstream/release-1 into main", true)
			rep, code := f.json("plan", "--onto", f.release2)
			if code != 0 || rep.Plan.PreviousSync != f.prevSync || rep.Plan.SourceOld != f.release1 {
				t.Fatalf("exit %d previous sync %s source_old %s, want %s %s (%s)", code, rep.Plan.PreviousSync, rep.Plan.SourceOld, f.prevSync, f.release1, rep.Reason)
			}
			if rep.Plan.Reproduction.Result != report.Pass {
				t.Fatalf("reproduction %+v", rep.Plan.Reproduction)
			}
			if got := subjects(rep.Plan.Carries); len(got) != 3 || got[0] != "carry: fork file" || got[2] != "carry: new fork file" {
				t.Fatalf("carries %v", got)
			}
		})
	}
}

// Merges that only look like syncs never count. A PR landing whose body
// names the sync has the PR's subject. A landing titled like a sync, made
// when main had not moved, has its first parent inside its second. A
// merge with neither subject nor upstream ancestry is not a sync either,
// so the plan falls back to the merge base.
func TestLookalikeMergesAreNotPreviousSyncs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, syncSubject, landingSubject string
		moveMain, found                   bool
	}{
		{"landing body names the sync", "merge upstream/release-1", "Merge pull request #1 from bot/rebase\n\nmerge upstream/release-1 into main", true, true},
		{"landing titled like a sync", "merge upstream/release-1", "merge upstream/release-1 (#1)", false, true},
		{"no sync subject", "Merge branch 'release-1'", "Merge pull request #1 from bot/rebase\n\nmerge upstream/release-1 into main", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newReleaseFork(t, c.syncSubject, c.landingSubject, c.moveMain)
			rep, _ := f.json("plan", "--onto", f.release2)
			switch {
			case c.found && rep.Plan.PreviousSync != f.prevSync:
				t.Fatalf("previous sync %s, want %s, not the landing %s", rep.Plan.PreviousSync, f.prevSync, f.landing)
			case !c.found && rep.Plan.PreviousSync != "":
				t.Fatalf("previous sync %s, want none", rep.Plan.PreviousSync)
			case !c.found && rep.Plan.SourceOld != f.git("merge-base", "HEAD", f.release2):
				t.Fatalf("source_old %s, want the merge base", rep.Plan.SourceOld)
			}
		})
	}
}
