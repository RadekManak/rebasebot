package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// landBy lands branch on main in a merge that holds files, whatever Git's
// own merge would give, and returns it.
func (r *repo) landBy(branch string, files map[string]string) string {
	r.t.Helper()
	return r.mergeTree("main", "Merge branch "+branch, files, "main", branch)
}

func landingFindings(rep report.Report) (paths, lines []string) {
	for _, m := range rep.LandedBy {
		for _, c := range m.Checks {
			if c.Open() {
				paths, lines = append(paths, c.Path), append(lines, c.Lines...)
			}
		}
	}
	return paths, lines
}

// Whoever merged the sync's pull request settled a conflict with another
// one and kept both sides: the audit says so, and has nothing to flag.
func TestAuditPassesALandingMergeThatKeptBothSides(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	m := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "main")
	r.commit("another pull request", map[string]string{"a.go": numbered(20, map[int]string{6: "fork 6"})})
	pr := r.landBy("sync", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5", 6: "fork 6"})})

	rep, code := r.json("audit", "--sync", m, "--onto", "upstream")
	if code != 0 || len(rep.LandedBy) != 1 || rep.LandedBy[0].SHA != pr || rep.LandedBy[0].Own {
		t.Fatalf("exit %d (%s), landed by %+v", code, rep.Reason, rep.LandedBy)
	}
	if text := r.cli("audit", "--sync", m, "--onto", "upstream").stdout; !strings.Contains(text, "Git conflicts merging its parents") {
		t.Errorf("the audit does not say that somebody resolved the landing merge:\n%s", text)
	}
}

// The landing merge lost what the branch had gained from another pull
// request while the sync was in review.
func TestAuditNamesWhatTheBranchLostToTheLandingMerge(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	m := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "main")
	r.commit("another pull request", map[string]string{"a.go": numbered(20, map[int]string{15: "fork 15"})})
	pr := r.landBy("sync", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5"})})

	rep, code := r.json("audit", "--sync", m, "--onto", "upstream")
	if paths, _ := landingFindings(rep); code != 3 || !slices.Contains(paths, "a.go") || !strings.Contains(rep.Reason, "on 1 landing merge") {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, rep.LandedBy)
	}
	next := rep.NextActions[0].Command
	if !strings.Contains(next, pr[:12]) {
		t.Fatalf("the next action is %q, want one about %s", next, pr[:12])
	}
	if out := r.sh(next); out.code != 0 || !strings.Contains(out.stdout, "-fork 15") {
		t.Errorf("%s does not show the lost line:\n%s", next, out.stdout)
	}
	if h, code := r.history("--onto", "upstream"); code != 3 || len(h.Syncs) != 1 || !slices.Equal(h.Syncs[0].Flagged, []string{"a.go"}) {
		t.Errorf("exit %d %+v", code, h.Syncs)
	}
}

// A replay sync's carries can go missing in the merge that lands them.
func TestAuditChecksTheLandingOfAReplaySync(t *testing.T) {
	t.Parallel()
	f := newReplayFork(t)
	f.upstream("upstream", 4, "up 4")
	m := f.sync("upstream", nil)
	f.git("checkout", "-q", "-B", "main", "main^1")
	f.commit("another pull request", map[string]string{"other.txt": lines("other")})
	if rep, code := f.json("audit", "--sync", m, "--onto", "upstream", "--landed", "sync1"); code != 0 {
		t.Fatalf("before it landed: exit %d (%s)", code, rep.Reason)
	}
	f.landBy("sync1", map[string]string{"up.txt": numbered(12, map[int]string{4: "up 4"})})

	rep, code := f.json("audit", "--sync", m, "--onto", "upstream")
	if _, lines := landingFindings(rep); code != 3 || !slices.Contains(lines, "fork 2") {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, rep.LandedBy)
	}
}

// The sync landed on main as Git merged it. The release branch took main
// by hand and lost upstream's line there.
func TestAuditChecksEveryMergeBetweenTheSyncAndTheBranch(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	m := r.git("rev-parse", "HEAD")
	r.git("branch", "release", "main")
	pr := r.land("sync", "Merge pull request #1 from dev/sync")
	r.git("checkout", "-q", "release")
	r.commit("release only", map[string]string{"release.go": lines("release")})
	outer := r.mergeTree("release", "Merge main", map[string]string{"a.go": numbered(20, nil)}, "release", "main")

	rep, code := r.json("audit", "--sync", m, "--onto", "upstream")
	if code != 3 || len(rep.LandedBy) != 2 || rep.LandedBy[0].SHA != outer || rep.LandedBy[1].SHA != pr || !rep.LandedBy[1].Own {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, rep.LandedBy)
	}
	if _, lines := landingFindings(rep); !slices.Contains(lines, "upstream 5") {
		t.Errorf("no finding names the line that %s lost: %+v", outer, rep.LandedBy[0])
	}
}

// A merge of three branches cannot be checked, and the audit says so.
func TestAuditFlagsAnOctopusThatLandedTheSync(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	m := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "-b", "other", "main")
	r.commit("another pull request", map[string]string{"c.go": lines("c")})
	r.git("checkout", "-q", "main")
	r.commit("work", map[string]string{"d.go": lines("d")})
	r.git("merge", "-q", "-m", "Merge both", "sync", "other")

	rep, code := r.json("audit", "--sync", m, "--onto", "upstream")
	if code != 3 || len(rep.LandedBy) != 1 || len(rep.LandedBy[0].Checks) != 1 || !strings.Contains(rep.LandedBy[0].Checks[0].Evidence, "3 parents") {
		t.Fatalf("exit %d (%s): %+v", code, rep.Reason, rep.LandedBy)
	}
}

func otherIDs(h report.History) (byHand, own []string) {
	for _, o := range h.Others {
		if o.Own {
			own = append(own, o.SHA)
		} else {
			byHand = append(byHand, o.SHA)
		}
	}
	return byHand, own
}

// The fork takes a release branch twice, by hand and then with Git's own
// merge, and merges pull requests of its own. Only the merges of the
// release are named, and the command that comes with one finds its loss.
func TestAuditNamesEachMergeOfAnotherUpstreamBranch(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--ff-only", "sync")
	r.git("branch", "feature")
	r.git("checkout", "-q", "-b", "release", "upstream")
	r.commit("release fix", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5", 15: "release 15"})})
	first := r.landBy("release", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5"})})
	r.git("checkout", "-q", "release")
	r.commit("another release fix", map[string]string{"r.go": lines("r")})
	second := r.landBy("release", map[string]string{"r.go": lines("not r")})
	r.git("checkout", "-q", "release")
	r.commit("a third release fix", map[string]string{"s.go": lines("s")})
	third := r.land("release", "Merge upstream's release again")
	r.git("checkout", "-q", "feature")
	r.commit("feature", map[string]string{"b.go": lines("feature")})
	r.landBy("feature", map[string]string{"b.go": lines("feature, reworded")})

	h, code := r.history("--onto", "upstream")
	byHand, own := otherIDs(h)
	if code != 0 || len(h.Syncs) != 1 || !slices.Equal(byHand, []string{second, first}) || !slices.Equal(own, []string{third}) {
		t.Fatalf("exit %d, %d syncs, by hand %v, own %v; want %v and %v", code, len(h.Syncs), byHand, own, []string{second, first}, []string{third})
	}
	if !strings.Contains(h.Reason, "every sync checked passed, and 2 merges of other branches were not checked") {
		t.Errorf("reason %q", h.Reason)
	}
	if out := r.sh(h.Others[2].Command); out.code != 3 || !strings.Contains(out.stdout, "release 15") {
		t.Errorf("%s: exit %d\n%s", h.Others[2].Command, out.code, out.stdout)
	}
}

// A person merged the fork into a branch of upstream's release and landed
// that. What came in is the release, though it is the first parent.
func TestAuditTellsWhichSideAnotherMergeBroughtIn(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--ff-only", "sync")
	r.git("checkout", "-q", "-b", "release", "upstream")
	tip := r.commit("release fix", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5", 15: "release 15"})})
	m := r.mergeTree("sync-release", "Merge main into the release", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5"}), "b.go": lines("fork, reworded")}, "release", "main")
	r.land("sync-release", "Merge pull request #2")

	h, code := r.history("--onto", "upstream")
	if byHand, _ := otherIDs(h); code != 0 || !slices.Equal(byHand, []string{m}) || !strings.HasSuffix(h.Others[0].Command, "--onto "+tip[:12]) {
		t.Fatalf("exit %d, others %+v", code, h.Others)
	}
}
