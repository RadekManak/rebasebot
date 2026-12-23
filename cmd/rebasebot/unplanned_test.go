package main

import (
	"encoding/json"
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
