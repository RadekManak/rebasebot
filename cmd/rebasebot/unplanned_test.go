package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// quietSync syncs main onto upstream and returns the report, and whether it
// is ready without naming any of words anywhere.
func (r *repo) quietSync(words ...string) (report.Report, bool) {
	r.t.Helper()
	r.git("checkout", "-q", "main")
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	all, err := json.Marshal(rep)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, w := range words {
		if strings.Contains(string(all), w) {
			return rep, false
		}
	}
	return rep, rep.Outcome == report.Ready
}

// tree is the paths rev holds.
func (r *repo) tree(rev string) []string {
	r.t.Helper()
	return strings.Fields(r.git("ls-tree", "-r", "--name-only", rev))
}

// landTree lands branch on main as a merge that takes the branch's tree.
func (r *repo) landTree(branch, msg string) {
	r.t.Helper()
	r.tick++
	r.git("reset", "-q", "--hard", r.git("commit-tree", branch+"^{tree}", "-p", "main", "-p", branch, "-m", msg))
}

// botSync is the merge a sync of dest onto upstream starts from: upstream's
// tree, under the subject the tool writes.
func (r *repo) botSync(dest, upstream string) string {
	r.t.Helper()
	r.tick++
	d, u := r.git("rev-parse", dest), r.git("rev-parse", upstream)
	return r.git("commit-tree", u+"^{tree}", "-p", d, "-p", u, "-m", "Merge upstream "+u+" into "+d)
}

// A person replays the carries on newer upstream and lands the branch under
// a "Merge upstream/..." subject. The merge's second parent is their branch
// and not upstream, so the carries on it are still the fork's.
func TestReplayBranchLandedAsMergeUpstreamKeepsItsCarries(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": lines("up")})
	r.git("branch", "upstream")
	carry := map[string]string{"fork.txt": lines("fork")}
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})
	r.git("checkout", "-q", "-b", "hand")
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "main")
	r.landTree("hand", "Merge upstream/v1.1 into main (#2)")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u2", map[string]string{"u2.txt": lines("u2")})

	rep, quiet := r.quietSync()
	if got := r.tree(rep.Head); quiet && !slices.Contains(got, "fork.txt") {
		t.Errorf("%s (%s) with carries %q; the candidate has only %v", rep.Outcome, rep.Reason, subjects(rep.Plan.Carries), got)
	}
}

// The same, where the replays needed a person's edits. The branch does not
// hold the carries as they were, but it has their authors and subjects.
func TestResolvedReplayBranchLandedAsMergeUpstreamKeepsItsCarries(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(20, nil)})
	r.git("branch", "upstream")
	r.commit("carry: edit 5", map[string]string{"up.txt": numbered(20, map[int]string{5: "fork"})})
	r.commit("carry: edit 15", map[string]string{"up.txt": numbered(20, map[int]string{5: "fork", 15: "fork"})})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"up.txt": numbered(20, map[int]string{5: "u1", 15: "u1"})})
	r.git("checkout", "-q", "-b", "hand")
	r.commit("carry: edit 5", map[string]string{"up.txt": numbered(20, map[int]string{5: "u1 fork", 15: "u1"})})
	r.commit("carry: edit 15", map[string]string{"up.txt": numbered(20, map[int]string{5: "u1 fork", 15: "u1 fork"})})
	r.git("checkout", "-q", "main")
	r.landTree("hand", "Merge upstream/v1.1 into main (#2)")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u2", map[string]string{"u2.txt": lines("u2")})

	rep, quiet := r.quietSync()
	if got := r.blob(rep.Head, "up.txt"); !quiet || !strings.Contains(got, "u1 fork") {
		t.Errorf("%s (%s) with carries %q; the candidate has %q", rep.Outcome, rep.Reason, subjects(rep.Plan.Carries), got)
	}
}

// A release line that took one of the fork's changes is upstream all the
// same. The new line lacks its commits, so only the subject shows the sync.
func TestReleaseLineWithABackportOfTheForksIsUpstream(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(20, nil)})
	r.git("branch", "upstream")
	fix := r.commit("fix 5", map[string]string{"up.txt": numbered(20, map[int]string{5: "fix"})})
	r.commit("carry: a", map[string]string{"a.txt": lines("a")})
	r.commit("carry: b", map[string]string{"b.txt": lines("b")})
	r.git("checkout", "-q", "-b", "release-1", "upstream")
	r.commit("release-1: start", map[string]string{"VERSION": lines("1")})
	r.git("cherry-pick", fix)
	r.commit("release-1: next", map[string]string{"VERSION": lines("1.1")})
	r.git("checkout", "-q", "main")
	sync := r.botSync("main", "release-1")
	r.git("reset", "-q", "--hard", sync)
	r.commit("carry: a", map[string]string{"a.txt": lines("a")})
	r.commit("carry: b", map[string]string{"b.txt": lines("b")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})
	r.git("checkout", "-q", "main")

	rep, _ := r.json("plan", "--onto", "upstream")
	if got := subjects(rep.Plan.Carries); rep.Plan.PreviousSync != sync || !slices.Equal(got, []string{"carry: a", "carry: b"}) {
		t.Errorf("previous sync %s with carries %q, want %s", rep.Plan.PreviousSync, got, sync)
	}
}

// A fork can move to an older release line. That line has the old Go
// version, as does the carry that lowers it, but took nothing from the fork.
func TestOlderReleaseLineThatHoldsACarryIsUpstream(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"go.txt": lines("go 1.20")})
	r.git("checkout", "-q", "-b", "release-1")
	r.commit("release-1: start", map[string]string{"VERSION": lines("1")})
	r.git("checkout", "-q", "-b", "upstream", "main")
	r.commit("upstream: raise Go", map[string]string{"go.txt": lines("go 1.21")})
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--ff-only", "upstream")
	r.commit("carry: lower Go", map[string]string{"go.txt": lines("go 1.20")})
	sync := r.botSync("main", "release-1")
	r.git("reset", "-q", "--hard", sync)
	r.commit("carry: a", map[string]string{"a.txt": lines("a")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u2", map[string]string{"u2.txt": lines("u2")})
	r.git("checkout", "-q", "main")

	rep, _ := r.json("plan", "--onto", "upstream")
	if got := subjects(rep.Plan.Carries); rep.Plan.PreviousSync != sync || !slices.Equal(got, []string{"carry: a"}) {
		t.Errorf("previous sync %s with carries %q, want %s", rep.Plan.PreviousSync, got, sync)
	}
}

// A merge that leaves Git's own merge of its parents alone replaces
// nothing, so it is no sync even when its tree equals one parent's. When
// upstream takes back a change the fork had made too, the fork's commit is
// still a carry.
func TestMergeThatReplacesNothingIsNotASync(t *testing.T) {
	t.Parallel()
	fix := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix"})}
	for name, land := range map[string]func(r *repo) string{
		// main is upstream's commit, and a pull request brings the same fix.
		"a pull request upstream already has": func(r *repo) string {
			r.git("checkout", "-q", "main")
			r.git("merge", "-q", "--ff-only", "upstream")
			return r.mergeNoFF("fork", "Merge pull request #1 from person/fork")
		},
		// main has the fix first, and a person merges upstream.
		"upstream has all the fork has": func(r *repo) string {
			r.git("checkout", "-q", "-B", "main", "fork")
			return r.mergeNoFF("upstream", "Merge branch 'upstream'")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
			r.git("branch", "upstream")
			r.git("checkout", "-q", "-b", "fork")
			carry := r.commit("carry: fix", fix)
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: fix", fix)
			merge := land(r)
			r.git("checkout", "-q", "upstream")
			r.commit("Revert \"upstream: fix\"", map[string]string{"up.txt": numbered(9, nil)})

			if rep, quiet := r.quietSync(carry[:7]); quiet {
				t.Errorf("%s (%s) with carries %q; previous sync %s, the merge is %s", rep.Outcome, rep.Reason, subjects(rep.Plan.Carries), rep.Plan.PreviousSync, merge)
			}
		})
	}
}

// The last sync took a commit that the new upstream does not hold: a
// release branch's backport, or a commit upstream has force-pushed away.
// Its change leaves the fork with this sync, so the report names it.
func TestSyncNamesWhatOnlyTheOldUpstreamHolds(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": lines("up")})
	r.git("branch", "upstream")
	carry := map[string]string{"fork.txt": lines("fork")}
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "-b", "release-1", "upstream")
	fix := r.commit("release-1: fix a CVE", map[string]string{"cve.txt": lines("fixed")})
	r.commit("release-1: bump the version", map[string]string{"VERSION": lines("1.1")})
	r.git("checkout", "-q", "main")
	r.git("reset", "-q", "--hard", r.botSync("main", "release-1"))
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})

	rep, quiet := r.quietSync(fix[:7], "cve.txt", "fix a CVE")
	if got := r.tree(rep.Head); quiet && !slices.Contains(got, "cve.txt") {
		t.Errorf("%s (%s) and nothing names the fix; the candidate has %v", rep.Outcome, rep.Reason, got)
	}
	c := rep.OldUpstream()
	if rep.Outcome != report.Ready || c == nil || c.Result != report.Note || len(c.Lines) != 2 || c.Lines[1] != fix[:12]+" release-1: fix a CVE" {
		t.Fatalf("%s (%s) with the note %+v", rep.Outcome, rep.Reason, c)
	}
	line := "sync takes out 2 commits that the previous upstream "
	if out := r.cli("report").stdout; !strings.Contains(strings.Join(strings.Fields(out), " "), line) || !strings.Contains(out, "fix a CVE") {
		t.Errorf("no %q in\n%s", line, out)
	}
	if got, _ := r.compactJSON("report"); !strings.Contains(got.Leaving, line) {
		t.Errorf("the compact report has %q, want %q", got.Leaving, line)
	}
}

// finalCheck is the open findings of the final tree with this name.
func finalCheck(r report.Report, name string) []report.Check {
	var cs []report.Check
	for _, c := range r.FinalChecks {
		if c.Name == name {
			cs = append(cs, c)
		}
	}
	return cs
}

// Upstream takes the fork's fix, so the sync leaves the carry out. Upstream
// then reverts it, at once or some syncs later. Only the sync that takes the
// revert says that the fix leaves the fork.
func TestSyncFlagsTheForksChangeThatUpstreamTookBack(t *testing.T) {
	t.Parallel()
	fixed := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix"})}
	for _, between := range []int{0, 2} {
		t.Run(strconv.Itoa(between), func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
			r.git("branch", "upstream")
			fix := r.commit("carry: fix", fixed)
			other := map[string]string{"fork.txt": lines("fork")}
			r.commit("carry: fork file", other)
			sync := func(want int) {
				t.Helper()
				r.git("checkout", "-q", "main")
				rep, _ := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
				cs := finalCheck(rep, report.CheckForkChange)
				if len(cs) != want {
					t.Fatalf("%s (%s), %d flags: %+v", rep.Outcome, rep.Reason, len(cs), cs)
				}
				for _, c := range cs {
					if c.Result != report.Flag || !strings.Contains(c.Evidence, fix[:12]) || !slices.Equal(c.Paths, []string{"up.txt"}) {
						t.Errorf("flag %+v", c)
					}
				}
				r.git("reset", "-q", "--hard", r.botSync("main", "upstream"))
				r.commit("carry: fork file", other)
				r.git("checkout", "-q", "upstream")
			}
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: the same fix", fixed)
			sync(0)
			for i := range between {
				r.commit("upstream: more", map[string]string{"more.txt": lines(strconv.Itoa(i))})
				sync(0)
			}
			r.commit("Revert \"upstream: the same fix\"", map[string]string{"up.txt": numbered(9, nil)})
			sync(1)
			r.commit("upstream: later", map[string]string{"later.txt": lines("later")})
			sync(0)
		})
	}
}

// Upstream takes the fork's change to two files and works on it. Where the
// change is gone, a finding names the file: a flag when upstream took all of
// it back as it was, and a note when it did something else there too. Going on
// from the change is no loss.
func TestSyncTellsWhichPartOfTheForksChangeUpstreamTookBack(t *testing.T) {
	t.Parallel()
	at := func(text string, edits map[int]string) string {
		edits[2] = text
		return numbered(9, edits)
	}
	for name, c := range map[string]struct {
		rework func(r *repo)
		paths  []string // None for no finding.
		note   bool
	}{
		"it dropped one file and went on in the other": {func(r *repo) {
			r.commit("upstream: rework the fix", map[string]string{"up.txt": at("better", map[int]string{}), "helper.txt": ""})
		}, []string{"helper.txt"}, true},
		"it went on in one": {func(r *repo) {
			r.commit("upstream: rework the fix", map[string]string{"up.txt": at("better", map[int]string{})})
		}, nil, false},
		"it took one back and edited the next line": {func(r *repo) {
			r.commit("upstream: undo the fix", map[string]string{"up.txt": numbered(9, map[int]string{3: "near"})})
		}, []string{"up.txt"}, true},
		"it took one back and then rewrote the line": {func(r *repo) {
			r.commit("upstream: undo the fix", map[string]string{"up.txt": numbered(9, nil)})
			r.commit("upstream: something else", map[string]string{"up.txt": at("else", map[int]string{})})
		}, []string{"up.txt"}, true},
		"it went on from a branch without the fix": {func(r *repo) {
			r.git("checkout", "-q", "-b", "side", "upstream~1")
			r.commit("upstream: near", map[string]string{"up.txt": numbered(9, map[int]string{8: "near"})})
			r.git("checkout", "-q", "upstream")
			r.mergeNoFF("side", "upstream: merge near")
			r.commit("upstream: rework the fix", map[string]string{"up.txt": at("better", map[int]string{8: "near"})})
		}, nil, false},
		"it took both back and renamed a file": {func(r *repo) {
			r.commit("upstream: undo the fix", map[string]string{"up.txt": numbered(9, nil), "helper.txt": ""})
			r.git("mv", "up.txt", "down.txt")
			r.commit("upstream: rename", nil)
		}, []string{"helper.txt", "up.txt"}, false},
		"it made a link of one": {func(r *repo) {
			r.git("rm", "-q", "helper.txt")
			if err := os.Symlink("up.txt", filepath.Join(r.dir, "helper.txt")); err != nil {
				t.Fatal(err)
			}
			r.commit("upstream: link the helper", nil)
		}, []string{"helper.txt"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			fix := map[string]string{"up.txt": at("fix", map[int]string{}), "helper.txt": lines("helper")}
			r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
			r.git("branch", "upstream")
			carry := r.commit("carry: fix", fix)
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: the same fix", fix)
			r.git("checkout", "-q", "main")
			r.git("reset", "-q", "--hard", r.botSync("main", "upstream"))
			r.git("checkout", "-q", "upstream")
			c.rework(r)

			rep, quiet := r.quietSync()
			cs := finalCheck(rep, report.CheckForkChange)
			if len(c.paths) == 0 {
				if !quiet || len(cs) > 0 {
					t.Errorf("%s (%s): %+v", rep.Outcome, rep.Reason, cs)
				}
				return
			}
			if quiet != c.note || len(cs) != 1 || cs[0].Advisory() != c.note || !slices.Equal(cs[0].Paths, c.paths) || !strings.Contains(cs[0].Evidence, carry[:12]) {
				t.Errorf("%s (%s): %+v", rep.Outcome, rep.Reason, cs)
			}
		})
	}
}

// Both branches made the same change to a generated file, and the fork merged
// upstream. Upstream then took it back. The replay brings the fork's change
// into the file and regenerate writes it without. The old upstream had it, so
// only a look at the carry itself shows that.
func TestSyncTellsThatAReplayDidNotLast(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"source.txt": numbered(9, nil), "gen.txt": numbered(9, nil), ".rebasebot.yaml": lines(
		"rules:", "  - {paths: [gen.txt], as: generated}", "regenerate: {run: 'cat source.txt > gen.txt', outputs: [gen.txt]}")})
	r.git("branch", "upstream")
	fix := map[string]string{"gen.txt": numbered(9, map[int]string{2: "fix"})}
	carry := r.commit("carry: fix", fix)
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: the same fix", fix)
	r.git("checkout", "-q", "main")
	r.mergeNoFF("upstream", "Merge branch 'upstream'")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: undo the fix", map[string]string{"gen.txt": numbered(9, nil)})

	rep, _ := r.quietSync()
	cs := finalCheck(rep, report.CheckForkChange)
	if len(cs) != 1 || cs[0].Result != report.Flag || !slices.Equal(cs[0].Paths, []string{"gen.txt"}) || !strings.Contains(cs[0].Evidence, carry[:12]) {
		t.Errorf("%s (%s): %+v", rep.Outcome, rep.Reason, cs)
	}
}

// The fork reverts a landed sync. The next sync must not carry that revert
// on without a word, since it takes upstream's own changes out again.
func TestRevertedSyncDoesNotRevertUpstream(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": lines("up")})
	r.git("branch", "upstream")
	carry := map[string]string{"fork.txt": lines("fork")}
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})
	r.git("checkout", "-q", "-b", "bot", r.botSync("main", "upstream"))
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "main")
	r.mergeNoFF("bot", "Merge pull request #1 from bot")
	r.tick++
	r.git("revert", "--no-edit", "-m", "1", "HEAD")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u2", map[string]string{"u2.txt": lines("u2")})

	rep, quiet := r.quietSync()
	if got := r.tree(rep.Head); quiet && !slices.Contains(got, "u1.txt") {
		t.Errorf("%s (%s) with carries %q; the candidate has only %v", rep.Outcome, rep.Reason, subjects(rep.Plan.Carries), got)
	}
}

// A sync pull request lands by squash, or by rebase. Upstream's changes are
// then commits of the fork's branch with no merge behind them. When upstream
// removes a file it added, the next sync must not bring it back as the
// fork's without a word.
func TestSquashedSyncDoesNotReplayUpstreamAsTheFork(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"squash", "rebase", "squash, then upstream merged by hand"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"up.txt": lines("up")})
			r.git("branch", "upstream")
			carry := map[string]string{"fork.txt": lines("fork")}
			r.commit("carry: fork file", carry)
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: add gone.txt", map[string]string{"gone.txt": lines("gone")})
			r.git("checkout", "-q", "-b", "bot", r.botSync("main", "upstream"))
			r.commit("carry: fork file", carry)
			r.git("checkout", "-q", "main")
			r.tick++
			if how == "rebase" {
				r.git("cherry-pick", "upstream")
			} else {
				r.git("merge", "-q", "--squash", "bot")
				r.git("commit", "-q", "-m", "Merge upstream/main into main (#1)")
			}
			if strings.HasSuffix(how, "by hand") {
				r.mergeNoFF("upstream", "Merge branch 'upstream'")
			}
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: remove gone.txt", map[string]string{"gone.txt": ""})

			rep, quiet := r.quietSync()
			if got := r.tree(rep.Head); quiet && slices.Contains(got, "gone.txt") {
				t.Errorf("%s (%s) with carries %q; the candidate has %v", rep.Outcome, rep.Reason, subjects(rep.Plan.Carries), got)
			}
		})
	}
}

// The fork picked a commit that upstream took back, and upstream has worked
// on one of its files since. Whoever settles that conflict hears whose
// commit it is, and that the other file comes back with it.
func TestConflictingCopyOfAnUpstreamCommitNamesIt(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
	r.git("checkout", "-q", "-b", "upstream")
	theirs := r.commit("upstream: use gone.txt", map[string]string{"up.txt": numbered(9, map[int]string{3: "with gone"}), "gone.txt": lines("gone")})
	r.git("checkout", "-q", "main")
	r.tick++
	r.git("cherry-pick", "--no-ff", "upstream")
	r.git("checkout", "-q", "upstream")
	r.tick++
	r.git("revert", "--no-edit", "HEAD")
	r.commit("upstream: another way", map[string]string{"up.txt": numbered(9, map[int]string{3: "another way"})})
	r.git("checkout", "-q", "main")

	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if rep.Outcome != report.NeedsResolver || len(rep.Results) != 1 {
		t.Fatalf("%s (%s) with carries %q", rep.Outcome, rep.Reason, subjects(rep.Plan.Carries))
	}
	i := slices.IndexFunc(rep.Results[0].Checks, func(c report.Check) bool { return c.Name == report.CheckCarryOrigin })
	if i < 0 {
		t.Fatalf("no finding says that upstream has the carry: %+v", rep.Results[0].Checks)
	}
	if c := rep.Results[0].Checks[i]; !c.Advisory() || !slices.Equal(c.Paths, []string{"gone.txt"}) || !strings.Contains(c.Evidence, theirs[:12]) {
		t.Errorf("the finding does not name the commit and what comes back: %+v", c)
	}
}

// A shallow clone ends the history early, so upstream commits the fork
// merged by hand can look like the fork's own. A plan made there must not
// bring back what upstream has removed.
func TestShallowClonePlansNoUpstreamCommitAsTheForks(t *testing.T) {
	t.Parallel()
	full := newRepo(t)
	full.commit("base", map[string]string{"up.txt": lines("up")})
	full.git("branch", "upstream")
	full.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	full.git("checkout", "-q", "upstream")
	full.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})
	full.git("checkout", "-q", "main")
	full.git("reset", "-q", "--hard", full.botSync("main", "upstream"))
	full.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	full.git("checkout", "-q", "upstream")
	full.commit("upstream: add gone.txt", map[string]string{"gone.txt": lines("gone")})
	full.git("checkout", "-q", "main")
	full.mergeNoFF("upstream", "Merge branch 'upstream'")
	full.git("checkout", "-q", "upstream")
	full.commit("upstream: remove gone.txt", map[string]string{"gone.txt": ""})
	for _, u := range []string{"u4", "u5", "u6", "u7"} {
		full.commit("upstream: "+u, map[string]string{u + ".txt": lines(u)})
	}
	full.git("checkout", "-q", "main")

	for _, depth := range []string{"2", "3", "4", "5", "6"} {
		r := &repo{t: t, dir: t.TempDir(), home: full.home, tick: full.tick}
		r.git("clone", "-q", "--no-single-branch", "--depth", depth, "file://"+full.dir, ".")
		r.git("branch", "-q", "upstream", "origin/upstream")
		rep, quiet := r.quietSync()
		if !quiet {
			if as := rep.NextActions; rep.Outcome != report.Error || !strings.Contains(rep.Reason, "shallow") || len(as) != 1 || as[0].Command != "git fetch --unshallow origin" {
				t.Errorf("depth %s: %s (%s) with %+v", depth, rep.Outcome, rep.Reason, as)
			}
			continue
		}
		if got := r.tree(rep.Head); slices.Contains(got, "gone.txt") {
			t.Errorf("depth %s: %s (%s) with carries %q; the candidate has %v", depth, rep.Outcome, rep.Reason, subjects(rep.Plan.Carries), got)
		}
	}
}

// Upstream merged the pull request a carry names and then reverted it. The
// new upstream lacks the change, so the carry is still live.
func TestCarryStaysWhenUpstreamRevertedItsPullRequest(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	fixed := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix"})}
	r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
	r.git("branch", "upstream")
	r.commit("policy", map[string]string{".rebasebot.yaml": lines(
		"classify:",
		`  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}`,
	)})
	r.commit("UPSTREAM: 7: fix a crash", fixed)
	r.git("checkout", "-q", "upstream")
	r.commit("Fix a crash (#7)", fixed)
	r.commit("Revert \"Fix a crash (#7)\" (#9)", map[string]string{"up.txt": numbered(9, nil)})

	rep, quiet := r.quietSync()
	if got := r.blob(rep.Head, "up.txt"); quiet && got != fixed["up.txt"] {
		t.Errorf("%s (%s) with the fix gone: %+v", rep.Outcome, rep.Reason, rep.Plan.Carries)
	}
}

// Upstream merged the pull request a carry names in another form, so the sync
// drops the carry and stops. The plan, the report and the PR name what
// upstream's version does not contain.
func TestDroppedCarryNamesWhatUpstreamsVersionLacks(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(9, nil), "old.txt": lines("old")})
	r.git("branch", "upstream")
	r.commit("policy", map[string]string{".rebasebot.yaml": lines(
		"classify:",
		`  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}`,
	)})
	carry := r.commit("UPSTREAM: 7: fix a crash", map[string]string{
		"up.txt": numbered(9, map[int]string{2: "fix", 5: "same  place", 8: "moved"}), "guard.txt": lines("guard"), "old.txt": ""})
	r.git("checkout", "-q", "upstream")
	merged := r.commit("Fix a crash (#7)", map[string]string{"up.txt": numbered(9, map[int]string{5: "same place"}), "other.txt": lines("moved")})
	r.commit("upstream: later", map[string]string{"later.txt": lines("later")})
	p := attachBareRemote(t, r)

	rep, _ := r.quietSync()
	cs := finalCheck(rep, report.CheckForkChange)
	want := []string{"guard.txt: +guard", "old.txt as a whole", "up.txt: +fix", "up.txt: -line 2", "up.txt: -line 8"}
	if rep.Outcome != report.VerificationFailed || rep.OpenChecks() != 1 || len(cs) != 1 || !cs[0].Open() || !slices.Equal(cs[0].Lines, want) || !strings.Contains(cs[0].Evidence, carry[:12]) || !strings.Contains(cs[0].Evidence, merged[:12]) {
		t.Fatalf("%s (%s): %+v", rep.Outcome, rep.Reason, cs)
	}
	for _, args := range [][]string{{"plan", "--onto", "upstream"}, {"report"}} {
		if out := r.cli(args...).stdout; !strings.Contains(out, "guard.txt: +guard") || !strings.Contains(out, carry[:7]) {
			t.Errorf("rebasebot %s does not name what goes:\n%s", args[0], out)
		}
	}
	if pub, _ := r.json("publish", "--to", "origin/rebase-main"); pub.Publish.PR == nil {
		t.Fatalf("not published: %+v", pub.Publish)
	}
	if body := p.pr(1).Body; !strings.Contains(body, "guard.txt: +guard") || !strings.Contains(body, carry[:12]) {
		t.Errorf("the PR does not name what goes:\n%s", body)
	}
	planned, _ := r.json("plan", "--onto", "upstream")
	if got := finalCheck(planned, report.CheckForkChange); planned.Outcome != report.Ready || len(got) != 1 || !got[0].Advisory() || !slices.Equal(got[0].Lines, want) {
		t.Errorf("the plan is %s with %+v", planned.Outcome, got)
	}
}

// Upstream merged the pull request that had moved a file of the fork's own.
// The sync drops that carry, and the earlier one adds the file under its old
// name again, beside upstream's.
func TestDroppedCarryNamesAFileThatComesBack(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": lines("up")})
	r.git("branch", "upstream")
	r.commit("policy", map[string]string{".rebasebot.yaml": lines(
		"classify:",
		`  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}`,
	)})
	r.commit("UPSTREAM: <carry>: add a tool", map[string]string{"old/tool.txt": lines("tool")})
	moved := map[string]string{"old/tool.txt": "", "new/tool.txt": lines("tool")}
	carry := r.commit("UPSTREAM: 7: move the tool", moved)
	r.git("checkout", "-q", "upstream")
	r.commit("Move the tool (#7)", moved)

	rep, quiet := r.quietSync()
	cs := finalCheck(rep, report.CheckForkChange)
	if quiet || len(cs) != 1 || !cs[0].Open() || !slices.Equal(cs[0].Lines, []string{"old/tool.txt as a whole"}) ||
		!strings.Contains(cs[0].Evidence, carry[:12]) || !strings.Contains(cs[0].Evidence, "had taken out 1 file of an earlier carry") {
		t.Fatalf("%s (%s): %+v", rep.Outcome, rep.Reason, cs)
	}
}

// The fork can have renamed a file before the carry that goes, or after it.
// Upstream has it under the old name. What upstream's version lacks is named
// all the same, and upstream's own line that comes back with it is no line
// that only the fork had given up.
func TestDroppedCarryInAFileThatTheForkRenamed(t *testing.T) {
	t.Parallel()
	for name, before := range map[string]bool{"before the carry": true, "after the carry": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"up.txt": numbered(9, nil), "more.txt": lines("more")})
			r.git("branch", "upstream")
			r.commit("policy", map[string]string{".rebasebot.yaml": lines(
				"classify:",
				`  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}`,
			)})
			rename := func() {
				r.git("mv", "up.txt", "ours.txt")
				r.commit("UPSTREAM: <carry>: rename", nil)
			}
			file := "up.txt"
			if before {
				rename()
				file = "ours.txt"
			}
			r.commit("UPSTREAM: 7: fix a crash", map[string]string{file: numbered(9, map[int]string{2: "fix"}), "more.txt": lines("more", "fix")})
			if !before {
				rename()
			}
			r.git("checkout", "-q", "upstream")
			r.commit("Fix a crash (#7)", map[string]string{"more.txt": lines("more", "fixed")})

			rep, _ := r.quietSync()
			if got := r.blob(rep.Head, "ours.txt"); got != numbered(9, nil) {
				t.Fatalf("ours.txt is\n%s", got)
			}
			cs := finalCheck(rep, report.CheckForkChange)
			want := []string{"more.txt: +fix", file + ": +fix", file + ": -line 2"}
			slices.Sort(want)
			if rep.Outcome != report.VerificationFailed || rep.OpenChecks() != 1 || len(cs) != 1 || !cs[0].Open() || !slices.Equal(cs[0].Lines, want) {
				t.Fatalf("%s (%s): %+v, want one question with %q", rep.Outcome, rep.Reason, cs, want)
			}
		})
	}
}

// The fork's name for a file need not be upstream's, nor the one it had when
// the fix was made. A fix that an earlier sync left out goes with upstream's
// revert, whoever renamed the file and when. While upstream has the fix, or
// where the fork has made it again, nothing goes. A person who does what the
// flag says keeps the fix.
func TestSyncFlagsWhatUpstreamTookBackInARenamedFile(t *testing.T) {
	t.Parallel()
	plain, fixed := numbered(9, nil), numbered(9, map[int]string{2: "fix"})
	type shape struct {
		renamed                  string
		merges, samePatch, stays bool
	}
	var shapes []shape
	for _, renamed := range []string{"", "fork, before the fix", "fork, after the sync", "fork, and it made the fix again", "upstream, before the fix", "upstream, in a sync between", "upstream, with the revert"} {
		for _, stays := range []bool{false, true} {
			shapes = append(shapes, shape{renamed, false, false, stays}, shape{renamed, false, true, stays}, shape{renamed, true, true, stays})
		}
	}
	for _, s := range shapes {
		t.Run(fmt.Sprintf("%+v", s), func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"up.txt": plain, "more.txt": lines("more")})
			r.git("branch", "upstream")
			policy := lines("classify:", `  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}`)
			if s.merges {
				policy = lines("strategy: merge")
			}
			r.commit("policy", map[string]string{".rebasebot.yaml": policy})
			// Each side has its own name for the file.
			file := map[string]string{"main": "up.txt", "upstream": "up.txt"}
			on := func(branch, message, text string) string {
				r.git("checkout", "-q", branch)
				return r.commit(message, map[string]string{file[branch]: text})
			}
			rename := func(branch, when string) {
				if s.renamed == when {
					r.git("checkout", "-q", branch)
					r.git("mv", "up.txt", "new.txt")
					r.commit("UPSTREAM: <carry>: rename", nil)
					file[branch] = "new.txt"
				}
			}
			sync := func() report.Report {
				r.git("checkout", "-q", "main")
				rep, _ := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
				return rep
			}
			land := func() {
				t.Helper()
				rep := sync()
				if rep.Outcome != report.Ready || len(finalCheck(rep, report.CheckForkChange)) > 0 {
					t.Fatalf("an earlier sync is %s (%s): %+v", rep.Outcome, rep.Reason, rep.FinalChecks)
				}
				r.git("reset", "-q", "--hard", rep.Head)
				file["main"] = "up.txt"
				if slices.Contains(r.tree("main"), "new.txt") {
					file["main"] = "new.txt"
				}
			}
			rename("main", "fork, before the fix")
			rename("upstream", "upstream, before the fix")
			subject := "UPSTREAM: 7: fix a crash"
			fix := on("main", subject, fixed)
			if !s.samePatch {
				subject = "Fix a crash (#7)"
			}
			on("upstream", subject, fixed)
			land()
			rename("main", "fork, after the sync")
			rename("main", "fork, and it made the fix again")
			if s.renamed == "fork, and it made the fix again" {
				on("main", "UPSTREAM: <carry>: back out the fix", plain)
				on("main", "UPSTREAM: <carry>: fix it again", fixed)
			}
			if s.renamed == "upstream, in a sync between" {
				rename("upstream", s.renamed)
				land()
			}
			rename("upstream", "upstream, with the revert")
			if !s.stays {
				on("upstream", "Revert the fix", plain)
			}
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: more", map[string]string{"more.txt": lines("more", "and more")})

			rep := sync()
			name := "up.txt"
			if s.renamed != "" {
				name = "new.txt"
			}
			goes := r.blob(rep.Head, name) == plain
			if want := !s.stays && (s.renamed != "fork, and it made the fix again" || s.merges); goes != want {
				t.Fatalf("%s (%s): the fix goes: %t, want %t", rep.Outcome, rep.Reason, goes, want)
			}
			cs := finalCheck(rep, report.CheckForkChange)
			if !goes && len(cs) != 0 {
				t.Errorf("%s (%s): %+v, want no finding", rep.Outcome, rep.Reason, cs)
			}
			if goes && (len(cs) == 0 || cs[0].Result != report.Flag || !slices.ContainsFunc(cs, func(c report.Check) bool { return strings.Contains(c.Evidence, fix[:12]) })) {
				t.Fatalf("%s (%s): %+v, want a flag for %s", rep.Outcome, rep.Reason, cs, fix[:12])
			}
			if !goes {
				return
			}
			r.git("reset", "-q", "--hard", rep.Head)
			file["main"] = name
			if strings.Contains(cs[0].Evidence, "under a subject that does not name the pull request") {
				on("main", "UPSTREAM: <carry>: fix a crash", fixed)
			} else {
				on("main", "UPSTREAM: 7: fix a crash", fixed)
			}
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: later", map[string]string{"later.txt": lines("later")})
			rep = sync()
			if got := r.blob(rep.Head, name); rep.Outcome != report.Ready || got != fixed || len(finalCheck(rep, report.CheckForkChange)) != 0 {
				t.Errorf("the next sync is %s (%s) with %+v and\n%s", rep.Outcome, rep.Reason, rep.FinalChecks, got)
			}
		})
	}
}

// Upstream merged the fork's pull request and took it back in the same sync,
// under a subject that does not say so. The carry goes for the merge, so a
// flag names it. An entry in the policy keeps it. Where upstream has worked on
// the change, its version stands.
func TestSyncFlagsAMergedPullRequestThatUpstreamTookBack(t *testing.T) {
	t.Parallel()
	plain, fixed := numbered(9, nil), numbered(9, map[int]string{2: "fix"})
	for name, c := range map[string]struct {
		then map[string]string
		flag bool
	}{
		"it took it back":        {map[string]string{"up.txt": plain}, true},
		"it took back one file":  {map[string]string{"more.txt": lines("more")}, true},
		"it went on from it":     {map[string]string{"up.txt": numbered(9, map[int]string{2: "better"})}, false},
		"it changed other lines": {map[string]string{"up.txt": numbered(9, map[int]string{2: "fix", 8: "other"})}, false},
	} {
		for _, merged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, in a folded merge: %t", name, merged), func(t *testing.T) {
				t.Parallel()
				r := newRepo(t)
				r.commit("base", map[string]string{"up.txt": plain, "more.txt": lines("more")})
				r.git("branch", "upstream")
				policy := func(first string) map[string]string {
					return map[string]string{".rebasebot.yaml": "classify:\n" + first + lines(`  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}`)}
				}
				r.commit("policy", policy(""))
				change := map[string]string{"up.txt": fixed, "more.txt": lines("more", "fix")}
				var fix string
				if merged {
					// Both branches change the line, so the merge is one carry.
					r.git("checkout", "-q", "-b", "topic")
					fix = r.commit("UPSTREAM: 7: fix a crash", change)
					r.git("checkout", "-q", "main")
					r.commit("UPSTREAM: 7: try to fix it", map[string]string{"up.txt": numbered(9, map[int]string{2: "try"})})
					r.tick++
					r.git("merge", "-q", "--no-ff", "-X", "theirs", "-m", "Merge pull request #3 from dev/topic", "topic")
				} else {
					fix = r.commit("UPSTREAM: 7: fix a crash", change)
				}
				r.git("checkout", "-q", "upstream")
				r.commit("Fix a crash (#7)", change)
				r.commit("Tidy up", c.then)

				sync := func() (report.Report, []report.Check) {
					r.git("checkout", "-q", "main")
					rep, _ := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
					cs := finalCheck(rep, report.CheckForkChange)
					return rep, slices.DeleteFunc(cs, func(c report.Check) bool { return c.Result != report.Flag })
				}
				rep, cs := sync()
				if len(cs) > 0 != c.flag || c.flag && !slices.ContainsFunc(cs, func(k report.Check) bool { return strings.Contains(k.Evidence, fix[:12]) }) || !c.flag && rep.Outcome != report.Ready {
					t.Fatalf("%s (%s): %+v, want a flag: %t", rep.Outcome, rep.Reason, cs, c.flag)
				}
				if !c.flag {
					return
				}
				r.commit("policy: keep the fix", policy(lines(`  - {subject: '^UPSTREAM: 7: ', as: carry}`)))
				rep, cs = sync()
				// The folded merge can conflict, and then a person settles it.
				if got := r.blob(rep.Head, "up.txt") + r.blob(rep.Head, "more.txt"); len(cs) != 0 || got != fixed+change["more.txt"] && !(merged && rep.Outcome == report.NeedsResolver) {
					t.Errorf("with the entry: %s (%s) with %+v and\n%s", rep.Outcome, rep.Reason, cs, got)
				}
			})
		}
	}
}

// A CI clone need not hold the whole history. One that reaches back past
// the last sync, or that leaves out file contents, plans what a full clone
// does. A person who follows the refusal's advice gets there too.
func TestCloneThatReachesTheLastSyncPlansLikeAFullOne(t *testing.T) {
	t.Parallel()
	full := newRepo(t)
	full.git("config", "uploadpack.allowFilter", "true")
	full.commit("base", map[string]string{"up.txt": lines("up")})
	full.git("branch", "upstream")
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		full.git("checkout", "-q", "main")
		full.commit("carry: old "+n, map[string]string{"old" + n + ".txt": lines(n)})
		full.git("checkout", "-q", "upstream")
		full.commit("upstream: old "+n, map[string]string{"u" + n + ".txt": lines(n)})
	}
	full.git("checkout", "-q", "main")
	full.git("reset", "-q", "--hard", full.botSync("main", "upstream"))
	full.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	full.git("checkout", "-q", "upstream")
	full.commit("upstream: new", map[string]string{"new.txt": lines("new")})
	full.git("checkout", "-q", "main")
	want, _ := full.quietSync()
	if want.Outcome != report.Ready || len(want.Plan.Carries) != 1 {
		t.Fatalf("%s (%s) with carries %q", want.Outcome, want.Reason, subjects(want.Plan.Carries))
	}

	for name, args := range map[string][]string{
		"depth 4":              {"--depth", "4"},
		"no blobs":             {"--filter=blob:none"},
		"depth 1, unshallowed": {"--depth", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := &repo{t: t, dir: t.TempDir(), home: full.home, tick: full.tick}
			r.git(append([]string{"clone", "-q", "--no-single-branch", "file://" + full.dir, "."}, args...)...)
			r.git("branch", "-q", "upstream", "origin/upstream")
			got, _ := r.quietSync()
			if strings.HasSuffix(name, "unshallowed") {
				if got.Outcome != report.Error || len(got.NextActions) != 1 {
					t.Fatalf("%s (%s) with %+v", got.Outcome, got.Reason, got.NextActions)
				}
				r.git(strings.Fields(got.NextActions[0].Command)[1:]...)
				got, _ = r.quietSync()
			}
			if got.Outcome != report.Ready || got.FinalTree != want.FinalTree || !slices.Equal(subjects(got.Plan.Carries), subjects(want.Plan.Carries)) {
				t.Errorf("%s (%s) with carries %q", got.Outcome, got.Reason, subjects(got.Plan.Carries))
			}
		})
	}
}

// A sync that merges replays no carry, and Git's merge has the same blind
// spots: it takes out what the last upstream had and the new one lacks, and
// keeps what the fork's own history did to upstream's text. Each is one
// finding that names the commit, in the sync that does it and in no other.
// What it brings in that the fork had left out of a commit is only a note.
func TestMergeSyncTellsWhatItTakesOutOrBringsBack(t *testing.T) {
	t.Parallel()
	fixed := map[string]string{"up.txt": numbered(9, map[int]string{2: "fix"})}
	for name, c := range map[string]struct {
		check, kind string
		// do changes both branches and returns the commit to name.
		do func(r *repo) string
	}{
		"upstream took the fork's change back": {report.CheckForkChange, "", func(r *repo) string {
			fix := r.commit("fork: fix", fixed)
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: the same fix", fixed)
			r.git("checkout", "-q", "main")
			r.mergeNoFF("upstream", "Merge upstream/main into main (#1)")
			r.git("checkout", "-q", "upstream")
			r.commit("Revert \"upstream: the same fix\"", map[string]string{"up.txt": numbered(9, nil)})
			return fix
		}},
		"the fork reverted the last sync": {report.CheckCarryOrigin, "undoes-merge", func(r *repo) string {
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: u1", map[string]string{"u1.txt": lines("u1")})
			r.git("checkout", "-q", "main")
			r.mergeNoFF("upstream", "Merge upstream/main into main (#1)")
			r.tick++
			r.git("revert", "--no-edit", "-m", "1", "HEAD")
			return r.git("rev-parse", "HEAD")
		}},
		"the last sync landed as one commit": {report.CheckCarryOrigin, "squashed-sync", func(r *repo) string {
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: add gone.txt", map[string]string{"gone.txt": lines("gone")})
			r.git("checkout", "-q", "main")
			r.git("merge", "-q", "--squash", "upstream")
			r.tick++
			r.git("commit", "-q", "-m", "Merge upstream/main into main (#1)")
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: remove gone.txt", map[string]string{"gone.txt": ""})
			return r.git("rev-parse", "main")
		}},
		"the fork picked a part of a commit": {report.CheckForkChange, "back", func(r *repo) string {
			r.git("checkout", "-q", "upstream")
			theirs := r.commit("upstream: two files", map[string]string{"one.txt": lines("one"), "two.txt": lines("two")})
			r.git("checkout", "-q", "main")
			r.tick++
			r.git("cherry-pick", "upstream")
			r.git("rm", "-q", "two.txt")
			r.git("commit", "-q", "--amend", "--no-edit")
			return theirs
		}},
		"the fork picked a part and had renamed the other file": {report.CheckForkChange, "back", func(r *repo) string {
			r.git("mv", "up.txt", "ours.txt")
			r.commit("fork: rename", nil)
			r.git("checkout", "-q", "upstream")
			theirs := r.commit("upstream: two files", map[string]string{"one.txt": lines("one"), "up.txt": fixed["up.txt"]})
			r.git("checkout", "-q", "main")
			r.tick++
			r.git("cherry-pick", "upstream")
			r.git("checkout", "-q", "HEAD^", "--", "ours.txt")
			r.git("commit", "-q", "--amend", "--no-edit")
			return theirs
		}},
		"the fork picked a commit that upstream took back": {report.CheckCarryOrigin, "upstream-commit", func(r *repo) string {
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: add gone.txt", map[string]string{"gone.txt": lines("gone")})
			r.git("checkout", "-q", "main")
			r.tick++
			r.git("cherry-pick", "upstream")
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: remove gone.txt", map[string]string{"gone.txt": ""})
			return r.git("rev-parse", "main")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
			r.git("branch", "upstream")
			r.commit("fork: policy", map[string]string{".rebasebot.yaml": lines("strategy: merge")})
			named := c.do(r)
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: later", map[string]string{"later.txt": lines("later")})
			for _, want := range []int{1, 0} {
				r.git("checkout", "-q", "main")
				rep, _ := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
				if len(rep.Results) != 1 {
					t.Fatalf("%s (%s)", rep.Outcome, rep.Reason)
				}
				var cs []report.Check
				for _, k := range slices.Concat(rep.FinalChecks, rep.Results[0].Checks) {
					if k.Name == report.CheckForkChange || k.Name == report.CheckCarryOrigin {
						cs = append(cs, k)
					}
				}
				result := map[bool]report.Level{true: report.Note, false: report.Flag}[c.kind == "back"]
				if len(cs) != want || (rep.Outcome == report.Ready) != (want == 0 || result == report.Note) {
					t.Fatalf("%s (%s) with %d findings, want %d: %+v", rep.Outcome, rep.Reason, len(cs), want, cs)
				}
				for _, k := range cs {
					if k.Name != c.check || k.Kind != c.kind || k.Result != result || !strings.Contains(k.Evidence, named[:12]) {
						t.Errorf("want %s %s naming %s: %+v", c.check, c.kind, named[:12], k)
					}
				}
				r.git("reset", "-q", "--hard", rep.Head)
				r.git("checkout", "-q", "upstream")
				r.commit("upstream: even later", map[string]string{"even.txt": lines("later")})
			}
		})
	}
}
