package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

type syncedFork struct {
	*repo
	prevSync, landing, evilMerge string
	oldCarries                   []string
}

// forkWithPreviousSync builds: old carries o1 and o2 on main; a synthetic
// sync merge onto upstream u1 with replayed copies p1 and p2 on a PR
// branch, landed with a merge; then a feature PR whose merge commit makes
// its own edit; then upstream u2.
func forkWithPreviousSync(t *testing.T) *syncedFork {
	r := newRepo(t)
	f := &syncedFork{repo: r}
	r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	f.oldCarries = []string{
		r.commit("carry o1", map[string]string{"fork.txt": lines("v1")}),
		r.commit("carry o2", map[string]string{"f2.txt": lines("two")}),
	}
	r.git("checkout", "-q", "upstream")
	u1 := r.commit("upstream u1", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1"})})
	r.git("checkout", "-q", "main")
	f.prevSync = r.syncMerge("main", u1)
	r.git("checkout", "-q", "-b", "sync1", f.prevSync)
	r.commit("carry o1", map[string]string{"fork.txt": lines("v1")})
	r.commit("carry o2", map[string]string{"f2.txt": lines("two")})
	r.git("checkout", "-q", "main")
	f.landing = r.mergeNoFF("sync1", "Merge pull request #1 from bot/sync1")
	r.git("checkout", "-q", "-b", "feature")
	r.commit("feature f1", map[string]string{"feat.txt": lines("f")})
	r.commit("feature f2", map[string]string{"feat.txt": lines("f", "g")})
	r.git("checkout", "-q", "main")
	r.tick++
	r.git("merge", "-q", "--no-ff", "--no-commit", "feature")
	os.WriteFile(filepath.Join(r.dir, "up.txt"), []byte(numbered(10, map[int]string{2: "u1", 9: "evil"})), 0o644)
	r.git("add", "up.txt")
	r.git("commit", "-q", "-m", "Merge pull request #2 from dev/feature")
	f.evilMerge = r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream u2", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1", 5: "u2"})})
	r.git("checkout", "-q", "main")
	return f
}

func TestPlanReplaysPreviousSyncInventoryInMergeOrder(t *testing.T) {
	t.Parallel()
	f := forkWithPreviousSync(t)
	rep, code := f.json("plan", "--onto", "upstream", "--explain")
	if code != 0 || rep.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("exit %d reproduction %+v", code, rep.Plan.Reproduction)
	}
	if rep.Plan.PreviousSync != f.prevSync || rep.Plan.LandingMerge != f.landing {
		t.Fatalf("previous sync %s landing %s, want %s %s", rep.Plan.PreviousSync, rep.Plan.LandingMerge, f.prevSync, f.landing)
	}
	want := []string{"carry o1", "carry o2", "feature f1", "feature f2", "changes made in merge " + f.evilMerge[:12] + ": Merge pull request #2 from dev/feature"}
	if got := subjects(rep.Plan.Carries); !slices.Equal(got, want) {
		t.Fatalf("carries %q, want %q", got, want)
	}
	for i, c := range rep.Plan.Carries {
		if slices.Contains(f.oldCarries, c.SHA) {
			t.Fatalf("plan replays the superseded original %s", c.SHA)
		}
		if wantPhase := map[bool]int{true: 1, false: 2}[i < 2]; c.Phase != wantPhase {
			t.Fatalf("carry %d phase %d", i, c.Phase)
		}
	}
	if last := rep.Plan.Carries[4]; last.Kind != report.KindRecovered || last.SHA != f.evilMerge {
		t.Fatalf("recovered carry %+v", last)
	}
	text := f.cli("plan", "--onto", "upstream", "--explain")
	for _, w := range []string{"Previous sync " + f.prevSync[:7], "Landing merge " + f.landing[:7], "[recovered]", "Reproduction: pass"} {
		if !strings.Contains(text.stdout, w) {
			t.Errorf("explain lacks %q:\n%s", w, text.stdout)
		}
	}
}

func TestSyncKeepsAndFlagsMergeOnlyChanges(t *testing.T) {
	t.Parallel()
	f := forkWithPreviousSync(t)
	rep, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
	rec := resultFor(t, rep, f.evilMerge)
	if rec.Outcome != report.Clean || len(checksNamed(rec.Checks, "recovered-merge")) != 1 {
		t.Fatalf("recovered result %+v", rec)
	}
	if got := f.git("show", rep.Head+":up.txt"); got != strings.TrimSpace(numbered(10, map[int]string{2: "u1", 5: "u2", 9: "evil"})) {
		t.Fatalf("final up.txt:\n%s", got)
	}
}

func TestSyncStopsWhenThePlanDoesNotReproduceDest(t *testing.T) {
	t.Parallel()
	f := forkWithPreviousSync(t)
	// dest merges a side branch of upstream that does not hold the last
	// sync's upstream, so no one upstream commit has all dest took.
	f.git("checkout", "-q", "-b", "side", "upstream~2")
	f.commit("upstream mid", map[string]string{"mid.txt": lines("m")})
	f.git("checkout", "-q", "upstream")
	f.mergeNoFF("side", "upstream merges mid")
	f.git("checkout", "-q", "main")
	f.mergeNoFF("side", "merge upstream mid by hand")

	rep, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 || rep.Outcome != report.NeedsResolver || rep.Head != "" || len(rep.Results) != 0 {
		t.Fatalf("exit %d outcome %s head %q results %d", code, rep.Outcome, rep.Head, len(rep.Results))
	}
	if rep.Plan.Reproduction.Result != report.Fail || !slices.Contains(rep.Plan.Reproduction.Lines, "mid.txt") {
		t.Fatalf("reproduction %+v", rep.Plan.Reproduction)
	}
}

const awsBase = `package aws

func a() string {
	return "a"
}

func legacy() string {
	return "old"
}

func listener() string {
	return "tcp"
}

func other(p string) string {
	return p
}
`

// Upstream adds nlb before listener, calls it, and deletes legacy.
const awsUpstream = `package aws

func a() string {
	return "a"
}

func nlb(p string) string {
	if p == "TLS" {
		return "tcp"
	}
	return p
}

func listener() string {
	return nlb("tcp")
}

func other(p string) string {
	return p
}
`

// The carry changes listener's body, which conflicts with upstream.
const awsCarry = `package aws

func a() string {
	return "a"
}

func legacy() string {
	return "old"
}

func listener() string {
	return "dual"
}

func other(p string) string {
	return p
}
`

// awsResolved keeps upstream's nlb but the carry's body of listener.
const awsResolved = `package aws

func a() string {
	return "a"
}

func nlb(p string) string {
	if p == "TLS" {
		return "tcp"
	}
	return p
}

func listener() string {
	return "dual"
}

func other(p string) string {
	return p
}
`

// A carry that adds a line next to upstream's change conflicts, and the
// right resolution keeps both sides.
const awsCarryLog = `package aws

func a() string {
	return "a"
}

func legacy() string {
	return "old"
}

func listener() string {
	log("dual")
	return "tcp"
}

func other(p string) string {
	return p
}
`

const awsResolvedLog = `package aws

func a() string {
	return "a"
}

func nlb(p string) string {
	if p == "TLS" {
		return "tcp"
	}
	return p
}

func listener() string {
	log("dual")
	return nlb("tcp")
}

func other(p string) string {
	return p
}
`

type landedSync struct {
	*repo
	merge, carryY, carryX, landedY, landedX string
}

// tlsFork lands a sync whose copy of carry X is the given aws.go.
func tlsFork(t *testing.T, carryAWS, landedAWS string) *landedSync {
	r := newRepo(t)
	s := &landedSync{repo: r}
	r.commit("base", map[string]string{"aws.go": awsBase})
	r.git("branch", "upstream")
	s.carryY = r.commit("UPSTREAM: <carry>: add y", map[string]string{"y.txt": lines("y")})
	s.carryX = r.commit("UPSTREAM: 1313: dual stack", map[string]string{"aws.go": carryAWS})
	r.git("checkout", "-q", "upstream")
	r.commit("TLS listener uses tcp", map[string]string{"aws.go": awsUpstream})
	r.git("checkout", "-q", "main")
	s.merge = r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", s.merge)
	s.landedY = r.commit("UPSTREAM: <carry>: add y", map[string]string{"y.txt": lines("y")})
	s.landedX = r.commit("UPSTREAM: 1313: dual stack", map[string]string{"aws.go": landedAWS})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "Merge pull request #3 from bot/sync")
	return s
}

func TestAuditFlagsUpstreamLinesLostOnALandedCarry(t *testing.T) {
	t.Parallel()
	s := tlsFork(t, awsCarry, awsCarry)
	rep, code := s.json("audit", "--sync", s.merge)
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d outcome %s", code, rep.Outcome)
	}
	x := resultFor(t, rep, s.carryX)
	if x.Landed == nil || x.Landed.SHA != s.landedX || x.ReplayedSHA != s.landedX || x.Outcome != report.Proposed {
		t.Fatalf("carry X result %+v", x)
	}
	var lost, back *report.Check
	for i, c := range checksNamed(x.Checks, "upstream-preserved") {
		switch c.Kind {
		case "lost":
			lost = &checksNamed(x.Checks, "upstream-preserved")[i]
		case "resurrected":
			back = &checksNamed(x.Checks, "upstream-preserved")[i]
		}
	}
	if lost == nil || lost.Result != report.Flag || lost.Path != "aws.go" || !slices.Contains(lost.Lines, "\treturn nlb(\"tcp\")") ||
		!slices.Contains(lost.Lines, "func nlb(p string) string {") || !slices.Contains(lost.Lines, "\treturn p") {
		t.Fatalf("lost check %+v in %+v", lost, x.Checks)
	}
	if back == nil || !slices.Contains(back.Lines, "func legacy() string {") {
		t.Fatalf("resurrected check %+v", back)
	}
	if y := resultFor(t, rep, s.carryY); y.Outcome != report.Clean || report.Worst(y.Checks) != report.Pass {
		t.Fatalf("carry Y %+v", y)
	}
	if fin := checksNamed(rep.FinalChecks, "upstream-preserved"); len(fin) == 0 || fin[0].Result != report.Flag {
		t.Fatalf("final checks %+v", rep.FinalChecks)
	}
	text := s.cli("audit", "--sync", s.merge)
	if !strings.Contains(text.stdout, "upstream-preserved (lost) aws.go") || !strings.Contains(text.stdout, "func nlb(p string) string {") {
		t.Fatalf("audit text:\n%s", text.stdout)
	}
}

// A resolution of a modify/modify conflict toward the fork drops
// upstream's version of the line. That needs a decision, never a pass.
func TestAuditFlagsAResolutionThatPrefersTheFork(t *testing.T) {
	t.Parallel()
	s := tlsFork(t, awsCarry, awsResolved)
	rep, code := s.json("audit", "--sync", s.merge)
	x := resultFor(t, rep, s.carryX)
	lost := checksNamed(x.Checks, "upstream-preserved")
	if code != 3 || len(lost) != 1 || !slices.Equal(lost[0].Lines, []string{"\treturn nlb(\"tcp\")"}) {
		t.Fatalf("exit %d checks %+v", code, x.Checks)
	}
}

func TestAuditPassesAResolutionThatKeepsBothSides(t *testing.T) {
	t.Parallel()
	s := tlsFork(t, awsCarryLog, awsResolvedLog)
	rep, code := s.json("audit", "--sync", s.merge)
	if x := resultFor(t, rep, s.carryX); x.Outcome != report.Proposed || len(x.Conflicts) == 0 {
		t.Fatalf("the control must be a resolved conflict: %+v", x)
	}
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s: %+v", code, rep.Outcome, rep.Results)
	}
}

func TestReplaySyncComparesEachCarryWithWhatLanded(t *testing.T) {
	t.Parallel()
	s := tlsFork(t, awsCarry, awsCarry)
	rep, code := s.json("replay", "--sync", s.merge)
	if code != 2 || rep.Outcome != report.NeedsResolver || rep.Comparison == nil {
		t.Fatalf("exit %d outcome %s", code, rep.Outcome)
	}
	y, x := resultFor(t, rep, s.carryY), resultFor(t, rep, s.carryX)
	if y.Landed == nil || y.Landed.SHA != s.landedY || !y.Landed.TreeEqual {
		t.Fatalf("carry Y landed %+v", y.Landed)
	}
	if x.Outcome != report.Pending || x.Landed == nil || x.Landed.SHA != s.landedX || x.Landed.TreeEqual {
		t.Fatalf("carry X %+v landed %+v", x, x.Landed)
	}
	cmp := rep.Comparison
	if cmp.SyncMerge != s.merge || cmp.Matched != 2 || cmp.SameTree != 1 || len(cmp.UnmatchedOriginal) != 0 || len(cmp.UnmatchedLanded) != 0 {
		t.Fatalf("comparison %+v", cmp)
	}
	if rep.SyncMerge == s.merge || rep.Head == s.landedX {
		t.Fatalf("replay reused the historical commits instead of writing new ones")
	}
}

func TestAuditFlagsAnEditMovedToAnotherFunction(t *testing.T) {
	t.Parallel()
	base := lines("func a() {", "\tsetup()", "\trun()", "}", "", "func b() {", "\tother()", "\tstop()", "}")
	carry := lines("func a() {", "\tsetup()", "\tlog()", "\trun()", "}", "", "func b() {", "\tother()", "\tstop()", "}")
	up := lines("func a() {", "\tsetup(ctx)", "\trun()", "}", "", "func b() {", "\tother()", "\tstop()", "}")
	moved := lines("func a() {", "\tsetup(ctx)", "\trun()", "}", "", "func b() {", "\tother()", "\tlog()", "\tstop()", "}")
	r := newRepo(t)
	r.commit("base", map[string]string{"x.go": base})
	r.git("branch", "upstream")
	orig := r.commit("carry: log in a", map[string]string{"x.go": carry})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: setup takes ctx", map[string]string{"x.go": up})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	r.commit("carry: log in a", map[string]string{"x.go": moved})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")

	rep, code := r.json("audit", "--sync", m)
	res := resultFor(t, rep, orig)
	var kinds []string
	for _, c := range checksNamed(res.Checks, "intent-preserved") {
		kinds = append(kinds, c.Kind)
	}
	if code != 3 || !slices.Contains(kinds, "moved-edit") {
		t.Fatalf("exit %d intent kinds %v checks %+v", code, kinds, res.Checks)
	}
}

// Both functions end in run(), so the misplaced line still sits next to
// one of its original neighbours. Placement, not a shared neighbour,
// decides: the line in the wrong function is flagged, and the same
// resolution with the line in the right function is ready.
func TestAuditFlagsAnEditMovedNextToASharedLine(t *testing.T) {
	t.Parallel()
	base := lines("func left() {", "\tstart()", "\trun()", "}", "", "func right() {", "\tother()", "\trun()", "}")
	carry := lines("func left() {", "\tstart()", "\tlog()", "\trun()", "}", "", "func right() {", "\tother()", "\trun()", "}")
	up := lines("func left() {", "\tstart(ctx)", "\trun()", "}", "", "func right() {", "\tother()", "\trun()", "}")
	for name, landed := range map[string]string{
		"wrong": lines("func left() {", "\tstart(ctx)", "\trun()", "}", "", "func right() {", "\tother()", "\tlog()", "\trun()", "}"),
		"right": lines("func left() {", "\tstart(ctx)", "\tlog()", "\trun()", "}", "", "func right() {", "\tother()", "\trun()", "}"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"x.go": base})
			r.git("branch", "upstream")
			orig := r.commit("carry: log in left", map[string]string{"x.go": carry})
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: start takes ctx", map[string]string{"x.go": up})
			r.git("checkout", "-q", "main")
			m := r.syncMerge("main", "upstream")
			r.git("checkout", "-q", "-b", "sync", m)
			head := r.commit("carry: log in left", map[string]string{"x.go": landed})
			r.git("checkout", "-q", "main")

			rep, code := r.json("audit", "--sync", m, "--landed", head)
			var kinds []string
			for _, c := range checksNamed(resultFor(t, rep, orig).Checks, "intent-preserved") {
				if c.Result == report.Flag {
					kinds = append(kinds, c.Kind)
				}
			}
			switch name {
			case "wrong":
				if code != 3 || !slices.Contains(kinds, "moved-edit") {
					t.Fatalf("exit %d outcome %s flags %v, want moved-edit", code, rep.Outcome, kinds)
				}
			case "right":
				if code != 0 || rep.Outcome != report.Ready {
					t.Fatalf("exit %d outcome %s (%s) flags %v, want ready", code, rep.Outcome, rep.Reason, kinds)
				}
			}
		})
	}
}

// An audit counts only commits that landed, says how many originals did
// not land, and suggests a diff limited to the flagged path even when
// its name is a wildcard pattern that also matches a sibling.
func TestAuditCountsLandedCommitsAndQuotesWildcardPaths(t *testing.T) {
	t.Parallel()
	odd, sibling := "a*[b].txt", "aXb.txt"
	r := newRepo(t)
	r.commit("base", map[string]string{odd: numbered(10, nil), sibling: lines("s")})
	r.git("branch", "upstream")
	r.commit("carry: fork edits", map[string]string{odd: numbered(10, map[int]string{8: "fork 8"}), sibling: lines("s fork")})
	r.commit("carry: other", map[string]string{"other.txt": lines("o")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: edit line 2", map[string]string{odd: numbered(10, map[int]string{2: "up 2"})})
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	r.commit("carry: fork edits", map[string]string{odd: numbered(10, map[int]string{8: "fork 8"}), sibling: lines("s fork")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "land")

	res := r.cli("audit", "--sync", m)
	if res.code != 3 || !strings.Contains(res.stdout, "Audited 1 landed commit after") || !strings.Contains(res.stdout, "1 original carry has no landed commit of its own: 1 unexplained.") {
		t.Fatalf("exit %d\n%s", res.code, res.stdout)
	}
	rep, _ := r.json("audit", "--sync", m)
	var diff string
	for _, a := range rep.NextActions {
		if strings.HasPrefix(a.Command, "git diff") {
			diff = a.Command
		}
	}
	if diff == "" {
		t.Fatalf("no diff suggested: %v", rep.NextActions)
	}
	out := r.sh(diff)
	if out.code != 0 || !strings.Contains(out.stdout, odd) || strings.Contains(out.stdout, sibling) {
		t.Fatalf("%q: exit %d\n%s%s", diff, out.code, out.stdout, out.stderr)
	}
}
