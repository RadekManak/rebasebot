package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

const settings = "service settings.ini"

var (
	settingsBase     = lines("timeout=5", "log=on", "port=80")
	settingsCarry    = lines("timeout=5", "retries=3", "log=on", "port=80")
	settingsUpstream = lines("timeout=10", "log=on", "port=80")
	settingsCorrect  = lines("timeout=10", "retries=3", "log=on", "port=80")
)

// repairFork is the guided trial: a carry that conflicts with upstream's
// longer timeout, a later carry on the same file, an independent carry,
// and a main checkout with an unstaged edit and an untracked file.
type repairFork struct {
	*repo
	first, second, third string
}

func newRepairFork(t *testing.T) *repairFork {
	r := newRepo(t)
	f := &repairFork{repo: r}
	r.commit("base", map[string]string{settings: settingsBase, "notes": lines("first draft")})
	r.git("branch", "upstream")
	f.first = r.commit("Retry slow requests", map[string]string{settings: settingsCarry})
	f.second = r.commit("Use an unprivileged port", map[string]string{settings: strings.Replace(settingsCarry, "port=80", "port=8080", 1)})
	f.third = r.commit("Keep the independent file", map[string]string{"unrelated": lines("ok")})
	r.upstreamHas("Give slow requests ten seconds", map[string]string{settings: settingsUpstream})
	r.write("notes", lines("local edit before sync"))
	r.write("local", lines("untracked"))
	return f
}

func (r *repo) write(path, content string) {
	r.t.Helper()
	full := path
	if !filepath.IsAbs(path) {
		full = filepath.Join(r.dir, path)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) read(path string) string {
	r.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// snapshot is everything about the main checkout a repair must not touch.
func (r *repo) snapshot() string {
	r.t.Helper()
	local, _ := os.ReadFile(filepath.Join(r.dir, "local")) // Only some forks have it.
	return strings.Join([]string{
		r.git("rev-parse", "HEAD"), r.git("write-tree"), r.git("status", "--porcelain", "-z"), r.git("diff", "--binary"),
		r.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags"), string(local),
	}, "\x00")
}

// in runs the CLI from another directory, such as a repair worktree.
func (r *repo) in(dir string, args ...string) result {
	r.t.Helper()
	there := *r
	there.dir = dir
	return there.cli(args...)
}

func (r *repo) savedRecord(rep report.Report) string {
	r.t.Helper()
	return r.read(filepath.Join(rep.Session.Dir, "report.json"))
}

func decisionFor(rep report.Report, kind, carry string) *report.Decision {
	for i := len(rep.Decisions) - 1; i >= 0; i-- {
		if d := rep.Decisions[i]; d.Kind == kind && d.Carry == carry {
			return &rep.Decisions[i]
		}
	}
	return nil
}

// A person finishes a conflicted sync from the CLI's own output: open the
// conflict, inspect it, preview and undo a drop, stop and come back, get a
// wrong resolution flagged, correct it, and see the dependent carry
// replay. The main checkout, its unstaged edit and its untracked file
// stay exactly as they were throughout.
func TestGuidedRepairFromADirtyCheckout(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	before := f.snapshot()
	same := func(step string) {
		t.Helper()
		if got := f.snapshot(); got != before {
			t.Fatalf("%s changed the main checkout", step)
		}
	}

	out := f.cli("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if out.code != 2 || !strings.Contains(out.stdout, "Next\n  Open "+f.first[:7]) || !strings.Contains(out.stdout, "\n    rebasebot next\n") {
		t.Fatalf("sync exit %d, want 2 and a pointer to next:\n%s", out.code, out.stdout)
	}
	same("sync")

	text := f.cli("next")
	if text.code != 0 || !strings.Contains(text.stdout, settings) || !strings.Contains(text.stdout, "rebasebot continue") {
		t.Fatalf("next exit %d:\n%s", text.code, text.stdout)
	}
	open, _ := f.json("status")
	wt := open.Repair.Worktree
	if !strings.Contains(text.stdout, "first side is upstream") || !strings.Contains(text.stdout, "last side is this carry") ||
		f.git("-C", wt, "show", ":2:"+settings) != strings.TrimSpace(settingsUpstream) ||
		f.git("-C", wt, "show", ":3:"+settings) != strings.TrimSpace(settingsCarry) {
		t.Fatalf("the prompt must identify both sides of the actual conflict:\n%s", text.stdout)
	}
	if !strings.Contains(f.read(filepath.Join(wt, settings)), "<<<<<<<") || f.git("-C", wt, "ls-files", "-u") == "" {
		t.Fatalf("worktree %s has no markers or unmerged entries", wt)
	}
	if n := strings.Count(f.git("worktree", "list", "--porcelain"), "worktree "); n != 2 {
		t.Fatalf("%d worktrees, want the main one and the repair", n)
	}
	same("next")

	if show := f.cli("show"); !strings.Contains(show.stdout, "+retries=3") {
		t.Fatalf("show lacks the original change:\n%s", show.stdout)
	}
	record := f.savedRecord(open)
	if preview := f.cli("drop"); preview.code != 0 || !strings.Contains(preview.stdout, "--reason") || f.savedRecord(open) != record {
		t.Fatalf("drop preview exit %d changed the session or lacks the command:\n%s", preview.code, preview.stdout)
	}

	dropped, code := f.json("drop", "--reason", "Handle retries centrally")
	if code != 0 || dropped.Outcome != report.Ready || dropped.Results[0].Outcome != report.Dropped {
		t.Fatalf("drop exit %d outcome %s (%s)", code, dropped.Outcome, dropped.Reason)
	}
	if strings.Contains(f.git("show", dropped.Head+":"+settings), "retries") {
		t.Fatal("the dropped change is still in the head")
	}
	if d := decisionFor(dropped, report.DecisionDrop, f.first); d == nil || d.Reason != "Handle retries centrally" || d.Actor.Email != "bot@example.com" || !strings.Contains(d.Diff, "+retries=3") {
		t.Fatalf("drop decision %+v", d)
	}
	same("drop")

	undone, code := f.json("drop", "--undo", f.first[:10])
	if code != 2 || undone.Results[0].Outcome != report.Pending {
		t.Fatalf("undo exit %d first %s", code, undone.Results[0].Outcome)
	}

	f.cli("next")
	f.write(filepath.Join(wt, settings), settingsCarry)
	if st := f.in(wt, "status"); !strings.Contains(st.stdout, "rebasebot continue") || !strings.Contains(st.stdout, "unsaved M "+settings) {
		t.Fatalf("status from the worktree:\n%s", st.stdout)
	}
	f.cli("next")
	if f.read(filepath.Join(wt, settings)) != settingsCarry {
		t.Fatal("next replaced an unsaved edit")
	}

	wrong, code := f.json("continue")
	if code != 3 || wrong.Repair == nil || !slices.ContainsFunc(wrong.Results[0].Checks, func(c report.Check) bool {
		return c.Name == "upstream-preserved" && c.Open() && slices.Contains(c.Lines, "timeout=10")
	}) {
		t.Fatalf("wrong resolution: exit %d outcome %s, want the lost timeout flagged", code, wrong.Outcome)
	}

	f.write(filepath.Join(wt, settings), settingsCorrect)
	done, code := f.json("continue")
	if code != 0 || done.Outcome != report.Ready || done.Repair != nil {
		t.Fatalf("continue exit %d outcome %s (%s) repair %v", code, done.Outcome, done.Reason, done.Repair)
	}
	if got, want := f.git("show", done.Head+":"+settings), strings.TrimSpace(strings.Replace(settingsCorrect, "port=80", "port=8080", 1)); got != want {
		t.Fatalf("final settings:\n%s\nwant:\n%s", got, want)
	}
	if f.git("show", done.Head+":unrelated") != "ok" || exists(wt) {
		t.Fatalf("independent carry missing or worktree %s left behind", wt)
	}
	if v, code := f.json("verify"); code != 0 || v.FinalTree != done.FinalTree {
		t.Fatalf("verify exit %d tree %s, want %s", code, v.FinalTree, done.FinalTree)
	}
	same("continue")
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// Repeating the sync keeps every decision: the drop stays, the session
// and its head stay the same, and nothing becomes an unexplained loss.
func TestDecisionsSurviveASyncRetry(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	dropped, _ := f.json("drop", f.first[:8], "--reason", "Handle retries centrally")
	again, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || again.Head != dropped.Head || again.Results[0].Outcome != report.Dropped || len(again.Decisions) != 1 {
		t.Fatalf("retry exit %d head %s want %s, first %s, %d decisions", code, again.Head, dropped.Head, again.Results[0].Outcome, len(again.Decisions))
	}
	for _, c := range openChecks(again.FinalChecks) {
		t.Fatalf("final check %s %s flags the drop: %s", c.Name, c.Result, c.Evidence)
	}
}

// twoConflicts has two carries that each conflict with upstream on their
// own file, so resolving the first changes the second's parent.
func twoConflicts(t *testing.T) (*repo, string, string) {
	r := newRepo(t)
	r.commit("base", map[string]string{"a": lines("a"), "b": lines("b")})
	r.git("branch", "upstream")
	a := r.commit("carry: a", map[string]string{"a": lines("fork a")})
	b := r.commit("carry: b", map[string]string{"b": lines("fork b")})
	r.upstreamHas("upstream: a and b", map[string]string{"a": lines("up a"), "b": lines("up b")})
	return r, a, b
}

// Resolving an earlier carry changes a later resolution's parent only
// on the earlier carry's file. Git merges that change into the saved
// resolution, which stays active and is verified on its new parent.
func TestResolutionCarriesForwardOverDisjointEdits(t *testing.T) {
	t.Parallel()
	r, a, b := twoConflicts(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next", b[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "b"), lines("up b", "fork b"))
	rep, _ := r.json("continue")
	if rep.Results[1].Outcome != report.Proposed || rep.Results[0].Outcome != report.Pending {
		t.Fatalf("after resolving b: %s %s", rep.Results[0].Outcome, rep.Results[1].Outcome)
	}
	resolved := decisionFor(rep, report.DecisionResolve, b)
	opened, _ = r.json("next")
	if opened.Repair.Carry != a {
		t.Fatalf("next opened %s, want %s", opened.Repair.Carry, a)
	}
	r.write(filepath.Join(opened.Repair.Worktree, "a"), lines("up a", "fork a"))
	rep, code := r.json("continue")
	if code != 0 || rep.Outcome != report.Ready || rep.Results[1].Outcome != report.Proposed {
		t.Fatalf("exit %d outcome %s (%s), b is %s, want its resolution carried forward", code, rep.Outcome, rep.Reason, rep.Results[1].Outcome)
	}
	d := decisionFor(rep, report.DecisionResolve, b)
	if d == nil || d.ID != resolved.ID || d.Status != report.DecisionActive || !strings.Contains(d.Note, "carried forward from parent "+resolved.ParentTree[:7]) {
		t.Fatalf("b's resolution %+v, want active and carried forward", d)
	}
	if !strings.Contains(rep.Results[1].Evidence, "carried forward") || strings.Contains(strings.Join(rep.Summary, " "), "Reopened") {
		t.Fatalf("b evidence %q summary %q", rep.Results[1].Evidence, rep.Summary)
	}
	if got := r.git("show", rep.Head+":a"); got != "up a\nfork a" {
		t.Fatalf("final a %q", got)
	}
	if got := r.git("show", rep.Head+":b"); got != "up b\nfork b" {
		t.Fatalf("final b %q", got)
	}
	if v, code := r.json("verify"); code != 0 || v.FinalTree != rep.FinalTree {
		t.Fatalf("verify exit %d tree %s, want %s", code, v.FinalTree, rep.FinalTree)
	}
}

// overlapping has two carries on the same line of one file, both in
// conflict with upstream, so a later resolution cannot survive a change
// to the earlier carry's resolution of that line.
func overlapping(t *testing.T) (*repo, string, string) {
	r := newRepo(t)
	r.commit("base", map[string]string{"f": lines("k1", "v=1", "k3")})
	r.git("branch", "upstream")
	a := r.commit("carry: a", map[string]string{"f": lines("k1", "v=a", "k3")})
	b := r.commit("carry: b", map[string]string{"f": lines("k1", "v=b", "k3")})
	r.upstreamHas("upstream: v", map[string]string{"f": lines("k1", "v=up", "k3")})
	return r, a, b
}

// When an edit to an earlier carry overlaps a later resolution, Git
// cannot carry the resolution forward. It goes stale and keeps its tree,
// its carry is pending again, and continue names the carry and the
// overlapping path.
func TestResolutionGoesStaleWhenEarlierEditsOverlap(t *testing.T) {
	t.Parallel()
	r, a, b := overlapping(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next")
	if opened.Repair.Carry != a {
		t.Fatalf("next opened %s, want %s", opened.Repair.Carry, a)
	}
	r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("k1", "v=up", "v=a", "k3"))
	rep, _ := r.json("continue")
	if rep.Results[0].Outcome != report.Proposed || rep.Results[1].Outcome != report.Pending {
		t.Fatalf("after resolving a: %s %s", rep.Results[0].Outcome, rep.Results[1].Outcome)
	}
	opened, _ = r.json("next")
	r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("k1", "v=up", "v=b", "k3"))
	if rep, code := r.json("continue"); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("after resolving b: exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	opened, _ = r.json("next", a[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("k1", "v=a", "v=up", "k3"))
	rep, code := r.json("continue")
	if code != 2 || rep.Results[0].Outcome != report.Proposed || rep.Results[1].Outcome != report.Pending {
		t.Fatalf("exit %d, a is %s, b is %s, want b pending again", code, rep.Results[0].Outcome, rep.Results[1].Outcome)
	}
	d := decisionFor(rep, report.DecisionResolve, b)
	if d == nil || d.Status != report.DecisionStale || !strings.Contains(d.Note, "overlap decision "+d.ID+" on f") || !strings.Contains(d.Note, d.Saved) {
		t.Fatalf("b's resolution %+v, want stale with the overlap", d)
	}
	if got := r.git("cat-file", "-t", d.Saved); got != "commit" {
		t.Fatalf("stale resolution is not kept: %s", got)
	}
	if r.git("rev-parse", d.Saved+"^{tree}") != d.Tree || r.git("rev-parse", d.Saved+"^1^{tree}") != d.ParentTree {
		t.Fatalf("saved ref %s does not hold the resolution and its parent", d.Saved)
	}
	want := "Reopened " + b[:12] + " · carry: b: changes before this carry overlap decision " + d.ID + " on f"
	if !slices.ContainsFunc(rep.Summary, func(s string) bool { return strings.HasPrefix(s, want) }) {
		t.Fatalf("summary %q lacks %q", rep.Summary, want)
	}
}

// Acceptance clears only flags. A pending conflict or a failed marker
// check is refused, several matching flags must be chosen by ID, a
// preview changes nothing, and an accepted flag records actor and reason.
func TestAcceptClearsOnlyChosenFlags(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	if res := f.cli("accept", "--check", "no-new-markers", "--reason", "fine"); res.code != 1 {
		t.Fatalf("accepting a pending conflict's marker failure exit %d", res.code)
	}
	f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCarry)
	wrong, _ := f.json("continue")
	var ids []string
	for _, c := range openChecks(append(wrong.Results[0].Checks, wrong.FinalChecks...)) {
		ids = append(ids, c.ID)
	}
	if len(ids) != 4 {
		t.Fatalf("open flags %v, want lost and resurrected on the carry and the final tree", ids)
	}
	// continue offers one command that accepts every open flag.
	offered := slices.ContainsFunc(wrong.NextActions, func(a report.Action) bool {
		return strings.HasPrefix(a.Command, "rebasebot accept --flag "+strings.Join(ids, " --flag ")+" ")
	})
	if !offered {
		t.Fatalf("continue does not offer accepting %v: %+v", ids, wrong.NextActions)
	}
	if res := f.cli("accept", "--check", "upstream-preserved", "--reason", "fine"); res.code != 1 {
		t.Fatalf("ambiguous --check exit %d", res.code)
	}
	record := f.savedRecord(wrong)
	if res := f.cli("accept", "--flag", ids[0], "--flag", ids[1], "--flag", ids[2], "--flag", ids[3]); res.code != 0 || f.savedRecord(wrong) != record || !strings.Contains(res.stdout, "--reason") {
		t.Fatalf("preview exit %d changed the session:\n%s", res.code, res.stdout)
	}
	// Accepting the carry's lost line settles the final tree's flag about it.
	part, code := f.json("accept", "--flag", ids[0], "--reason", "This fork keeps the short timeout")
	var left []string
	for _, c := range openChecks(append(part.Results[0].Checks, part.FinalChecks...)) {
		left = append(left, c.ID)
	}
	if code != 3 || !slices.Equal(left, []string{ids[1], ids[3]}) {
		t.Fatalf("partial accept exit %d leaves %v open, want the resurrected line's flags %s and %s", code, left, ids[1], ids[3])
	}
	got, code := f.json("accept", "--flag", ids[1], "--reason", "This fork keeps the short timeout")
	if code != 0 || got.Outcome != report.Ready || got.Repair != nil {
		t.Fatalf("accept exit %d outcome %s (%s) repair %+v", code, got.Outcome, got.Reason, got.Repair)
	}
	for _, c := range append(got.Results[0].Checks, got.FinalChecks...) {
		if c.Result == report.Flag && (c.Accepted == nil || !strings.HasSuffix(c.Accepted.Reason, "This fork keeps the short timeout") || c.Accepted.Actor.Kind != "person") {
			t.Fatalf("flag %s not accepted with actor and reason: %+v", c.ID, c.Accepted)
		}
	}
}

// --exclude-commits records a drop with its reason before replay. An
// unknown carry or a missing reason is refused.
func TestExcludeCommitsRecordsADrop(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	if res := f.cli("sync", "--onto", "upstream", "--no-publish", "--exclude-commits", f.first[:8]); res.code != 1 {
		t.Fatalf("exclusion without a reason exit %d", res.code)
	}
	if rep, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exclude-commits", "deadbeef", "--reason", "x"); code != 1 || len(rep.NextActions) == 0 {
		t.Fatalf("unknown exclusion exit %d, want a refusal listing carries", code)
	}
	rep, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exit-code", "--exclude-commits", f.first[:8], "--reason", "Replaced upstream")
	if code != 0 || rep.Results[0].Outcome != report.Dropped || !slices.Equal(rep.Inputs.ExcludeCommits, []string{f.first}) {
		t.Fatalf("exit %d first %s excluded %v", code, rep.Results[0].Outcome, rep.Inputs.ExcludeCommits)
	}
	if d := decisionFor(rep, report.DecisionDrop, f.first); d == nil || d.Reason != "Replaced upstream" {
		t.Fatalf("decision %+v", d)
	}
}

// A destination that already contains onto replays nothing, so an exclusion
// there is refused. The command that the refusal offers applies it.
func TestExcludeCommitsOnAnUpToDateDestination(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"a": lines("a")})
	r.git("branch", "upstream")
	carry := r.commit("carry: g", map[string]string{"g": lines("g")})
	for _, command := range [][]string{{"sync", "--no-publish"}, {"replay"}} {
		args := append(command, "--onto", "upstream", "--reason", "Replaced upstream", "--exclude-commits", carry)
		r.refuses("--exclude-commits omits nothing", args...)
		_, as := failure(t, r.cli(append(args, "--json")...))
		if len(as) != 1 {
			t.Fatalf("%s offers %+v", command[0], as)
		}
		if res := r.sh(as[0].Command); res.code != 0 {
			t.Fatalf("%s: exit %d\n%s", as[0].Command, res.code, res.stderr)
		}
		rep, _ := r.json("report")
		if d := decisionFor(rep, report.DecisionDrop, carry); d == nil || d.Reason != "Replaced upstream" || r.git("ls-tree", "--name-only", rep.Head) != "a" {
			t.Errorf("after %s: decisions %+v", as[0].Command, rep.Decisions)
		}
	}
}

// drop and arrange close the open repair, but only once the session that no
// longer names it is saved.
func TestRepairStaysOpenWhenTheCommandFails(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	record := f.savedRecord(opened)
	todo := filepath.Join(t.TempDir(), "todo")
	f.write(todo, lines("pick "+f.third, "pick "+f.first, "pick "+f.second))
	f.git("config", "user.useConfigOnly", "true")
	for _, command := range []string{"arrange --file " + todo, "drop " + f.first + " --reason x"} {
		res := f.sh("env -u GIT_COMMITTER_NAME -u GIT_COMMITTER_EMAIL rebasebot " + command)
		if res.code != 1 || !strings.Contains(res.stderr, "no Git identity") {
			t.Fatalf("%s without an identity: exit %d %s", command, res.code, res.stderr)
		}
		if f.savedRecord(opened) != record || !exists(opened.Repair.Worktree) {
			t.Errorf("%s left the worktree %v, or changed the session", command, exists(opened.Repair.Worktree))
		}
	}
	rep, code := f.json("drop", f.first, "--reason", "x")
	if code != 0 || rep.Repair != nil || exists(opened.Repair.Worktree) {
		t.Errorf("drop: exit %d, repair %+v, worktree there %v", code, rep.Repair, exists(opened.Repair.Worktree))
	}
}

// continue never takes or loses work silently. An unchanged worktree is
// refused, an untracked file is left out and kept, a deleted worktree
// is recreated by next, and next --reset saves edits to a backup ref.
func TestContinueAndResetKeepWork(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	if res := f.cli("continue"); res.code != 1 {
		t.Fatalf("unchanged continue exit %d", res.code)
	}

	f.write(filepath.Join(wt, settings), lines("my half-done edit"))
	f.write(filepath.Join(wt, "scratch.txt"), lines("keep me"))
	reset, code := f.json("next", "--reset")
	if code != 0 || len(reset.Summary) == 0 {
		t.Fatalf("reset exit %d", code)
	}
	backup := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
	if backup == "" || f.git("show", backup+":scratch.txt") != "keep me" || f.git("show", backup+":"+settings) != "my half-done edit" {
		t.Fatalf("backup %q lacks the edits", backup)
	}
	if strings.Contains(f.read(filepath.Join(wt, settings)), "half-done") || exists(filepath.Join(wt, "scratch.txt")) {
		t.Fatal("reset did not reopen the carry from the session")
	}

	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if res := f.cli("continue"); res.code != 1 {
		t.Fatalf("continue without a worktree exit %d", res.code)
	}
	f.cli("next")
	f.write(filepath.Join(wt, settings), settingsCorrect)
	f.write(filepath.Join(wt, "scratch.txt"), lines("keep me"))
	done, code := f.json("continue")
	if code != 0 || done.Repair != nil || !exists(filepath.Join(wt, "scratch.txt")) {
		t.Fatalf("continue exit %d, untracked file kept %v", code, exists(filepath.Join(wt, "scratch.txt")))
	}
	if _, err := exec.Command("git", "-C", f.dir, "cat-file", "-e", done.Head+":scratch.txt").Output(); err == nil {
		t.Fatal("an untracked file reached the result")
	}
}

// A person may delete a backup they no longer need. The next one still gets
// a number of its own.
func TestResetAfterABackupWasDeleted(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	prefix := "refs/rebasebot/backup/" + opened.Session.ID + "/"
	for i, edit := range []string{"one", "two", "three"} {
		if i == 2 {
			f.git("update-ref", "-d", prefix+"1")
		}
		f.write(filepath.Join(opened.Repair.Worktree, settings), lines(edit))
		if res := f.cli("next", "--reset"); res.code != 0 {
			t.Fatalf("reset %s: exit %d\n%s", edit, res.code, res.stderr)
		}
	}
	for n, want := range map[string]string{"2": "two", "3": "three"} {
		if got := f.git("show", prefix+n+":"+settings); got != want {
			t.Errorf("backup %s holds %q, want %q", n, got, want)
		}
	}
}

// A repair worktree that a person deleted by hand opens again, whatever the
// session did with that repair in between. A version that was staged there is
// in a backup ref.
func TestDeletedWorktreeOpensAgain(t *testing.T) {
	t.Parallel()
	for name, between := range map[string]func(a, b string) [][]string{
		"next":   func(a, b string) [][]string { return nil },
		"reset":  func(a, b string) [][]string { return [][]string{{"next", "--reset"}} },
		"switch": func(a, b string) [][]string { return [][]string{{"next", b}} },
		"drop":   func(a, b string) [][]string { return [][]string{{"drop", a, "--reason", "x"}, {"drop", "--undo", a}} },
	} {
		for _, staged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, staged %v", name, staged), func(t *testing.T) {
				t.Parallel()
				r, a, b := twoConflicts(t)
				r.json("sync", "--onto", "upstream", "--no-publish")
				opened, _ := r.json("next")
				if staged {
					r.stage(opened.Repair.Worktree, "a", lines("staged"))
				}
				if err := os.RemoveAll(opened.Repair.Worktree); err != nil {
					t.Fatal(err)
				}
				var out string
				for _, args := range append(between(a[:12], b[:12]), []string{"next", a[:12]}) {
					// drop exits 2, as the other conflict is still open.
					res := r.cli(args...)
					if res.code != 0 && (args[0] != "drop" || res.code != 2) {
						t.Fatalf("%v: exit %d\n%s", args, res.code, res.stderr)
					}
					out += res.stdout
				}
				if !exists(opened.Repair.Worktree) {
					t.Error("the worktree is still gone")
				}
				backup := r.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
				if !staged {
					if backup != "" {
						t.Errorf("%s backs up a worktree that held nothing", backup)
					}
					return
				}
				if got := r.git("show", backup+":a"); got != "staged" || !strings.Contains(out, backup) {
					t.Errorf("backup %q holds %q, or no command names it:\n%s", backup, got, out)
				}
			})
		}
	}
}

// A deleted worktree that Git refuses to unregister is not taken for an open
// repair by the next try.
func TestDeletedWorktreeThatIsLockedOpensAfterUnlock(t *testing.T) {
	t.Parallel()
	r, _, _ := twoConflicts(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next")
	wt := opened.Repair.Worktree
	r.stage(wt, "a", lines("staged"))
	r.git("worktree", "lock", wt)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	r.refuses("locked", "next")
	if exists(wt) {
		t.Error("the refused command left a worktree without its files")
	}
	r.git("worktree", "unlock", wt)
	if rep, code := r.json("next"); code != 0 || !exists(filepath.Join(wt, "a")) || !exists(filepath.Join(wt, "b")) {
		t.Errorf("next after the unlock: exit %d %s", code, rep.Reason)
	}
}

// Resuming the PR keeps the open repair, so what was staged in a worktree
// that a person deleted is still backed up.
func TestDeletedWorktreeOpensAgainAfterResume(t *testing.T) {
	t.Parallel()
	for name, onto := range map[string][]string{"same upstream": nil, "newer upstream": {"--onto", "upstream"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPublishFork(t)
			f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
			opened, _ := f.json("next")
			f.stage(opened.Repair.Worktree, settings, lines("staged"))
			if err := os.RemoveAll(opened.Repair.Worktree); err != nil {
				t.Fatal(err)
			}
			if onto != nil {
				f.advanceUpstream()
			}
			resumed, _ := f.json(append([]string{"resume", f.url}, onto...)...)
			for _, line := range resumed.Summary {
				if slices.Contains(opened.Summary, line) {
					t.Errorf("resume repeats what next said: %s", line)
				}
			}
			rep, code := f.json("next")
			if code != 0 || rep.Repair == nil || !exists(filepath.Join(rep.Repair.Worktree, settings)) {
				t.Fatalf("next: exit %d %s", code, rep.Reason)
			}
			if backup := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"); backup == "" || f.git("show", backup+":"+settings) != "staged" {
				t.Errorf("backup %q does not hold the staged version", backup)
			}
		})
	}
}

// Concurrent drops of one carry apply one after another: one decision,
// and the saved record and session ref agree.
func TestConcurrentDropsRecordOneDecision(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			f.cli("drop", f.first[:8], "--reason", "Handle retries centrally")
		})
	}
	wg.Wait()
	rep, _ := f.json("report")
	n := countDecisions(rep, report.DecisionDrop, report.DecisionActive)
	if n != 1 || f.git("rev-parse", rep.Session.Ref) != rep.Head {
		t.Fatalf("%d active drops, ref %s head %s", n, f.git("rev-parse", rep.Session.Ref), rep.Head)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(f.savedRecord(rep)), &raw); err != nil || raw["summary"] != nil || raw["focus"] != nil {
		t.Fatalf("saved record keeps per-command output: %v", err)
	}
}
