package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// tidyFork interleaves two features in five carries: feature A's
// commit, B's commit, a typo fix to A, B's tests and A's docs.
type tidyFork struct {
	*repo
	a1, b1, a2, b2, a3 string
}

func newTidyFork(t *testing.T) *tidyFork {
	r := newRepo(t)
	f := &tidyFork{repo: r}
	r.commit("base", map[string]string{"README": lines("service")})
	r.git("branch", "upstream")
	f.a1 = r.commit("Add feature A", map[string]string{"a.go": lines("package a", "// Fetaure A")})
	f.b1 = r.commit("Add feature B", map[string]string{"b.go": lines("package b")})
	f.a2 = r.commit("fixup typo", map[string]string{"a.go": lines("package a", "// Feature A")})
	f.b2 = r.commit("Test feature B\n\nCovers the happy path.", map[string]string{"b_test.go": lines("package b")})
	f.a3 = r.commit("Document feature A", map[string]string{"a.md": lines("# A")})
	return f
}

// advance adds an upstream commit that conflicts with nothing.
func (f *tidyFork) advance() {
	f.t.Helper()
	f.git("checkout", "-q", "upstream")
	f.commit("Upstream change", map[string]string{"UPSTREAM": lines("new")})
	f.git("checkout", "-q", "main")
}

// todo is the tidy arrangement: feature A reworded with a body, its typo
// fix folded in silently and its docs squashed in, then feature B with
// its tests squashed in.
func (f *tidyFork) todo() string {
	return lines(
		"# feature A",
		"reword "+f.a1[:10]+" Add feature A, documented",
		"| Feature A fetches the thing.",
		"|",
		"|   Indented detail.",
		"fixup "+f.a2[:10],
		"s "+f.a3[:10]+" the subject here is ignored",
		"p "+f.b1[:10],
		"squash "+f.b2[:10],
	)
}

// arrangeFile writes a todo to a file and applies it.
func (r *repo) arrangeFile(todo string, args ...string) (report.Report, int) {
	r.t.Helper()
	path := filepath.Join(r.t.TempDir(), "todo")
	r.write(path, todo)
	return r.json(append([]string{"arrange", "--file", path}, args...)...)
}

// cliStdin runs the CLI with stdin.
func (r *repo) cliStdin(stdin string, args ...string) result {
	r.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = r.dir
	cmd.Env = r.env()
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return result{out.String(), errb.String(), code}
}

// log lists the messages of the commits a session writes after its
// synthetic merge, oldest first.
func (r *repo) log(rep report.Report) []string {
	r.t.Helper()
	out := r.git("log", "--reverse", "--format=%B%x00", rep.SyncMerge+".."+rep.Head)
	var ms []string
	for _, m := range strings.Split(out, "\x00") {
		if m = strings.Trim(m, "\n"); m != "" {
			ms = append(ms, m)
		}
	}
	return ms
}

var tidyMessages = []string{
	"Add feature A, documented\n\nFeature A fetches the thing.\n\n  Indented detail.\n\nDocument feature A",
	"Add feature B\n\nTest feature B\n\nCovers the happy path.",
}

// arrange tidies five interleaved carries into two commits, one per
// feature, with a new message for the first; every carry is still
// replayed and verified on its own, and the final tree does not change.
func TestArrangeTidiesInterleavedFeatures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		sync []string
	}{
		{"onto newer upstream", []string{"sync", "--onto", "upstream", "--no-publish"}},
		{"force-rebase onto the same upstream", []string{"sync", "--force-rebase", "--onto", "upstream", "--no-publish"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newTidyFork(t)
			if tc.name == "onto newer upstream" {
				f.advance()
			}
			plain, code := f.json(tc.sync...)
			if code != 0 || plain.Outcome != report.Ready {
				t.Fatalf("sync exit %d (%s)", code, plain.Reason)
			}
			tree := f.git("rev-parse", plain.Head+"^{tree}")

			rep, code := f.arrangeFile(f.todo())
			if code != 0 || rep.Outcome != report.Ready {
				t.Fatalf("arrange exit %d (%s)\n%+v", code, rep.Reason, rep.Results)
			}
			if got := f.log(rep); !slices.Equal(got, tidyMessages) {
				t.Fatalf("commits:\n%q\nwant\n%q", got, tidyMessages)
			}
			if f.git("rev-parse", rep.Head+"^{tree}") != tree {
				t.Fatal("arranging changed the final tree")
			}
			if n := f.git("rev-list", "--count", rep.SyncMerge+".."+rep.Head); n != "2" {
				t.Fatalf("%s commits, want 2", n)
			}
			var order []string
			for _, res := range rep.Results {
				order = append(order, res.Carry.SHA)
			}
			if !slices.Equal(order, []string{f.a1, f.a2, f.a3, f.b1, f.b2}) {
				t.Fatalf("results in order %v", order)
			}
			a1, a2, a3, b1, b2 := resultFor(t, rep, f.a1), resultFor(t, rep, f.a2), resultFor(t, rep, f.a3), resultFor(t, rep, f.b1), resultFor(t, rep, f.b2)
			if a1.ReplayedSHA == "" || b1.ReplayedSHA == "" || a2.ReplayedSHA != "" || a3.ReplayedSHA != "" || b2.ReplayedSHA != "" {
				t.Fatalf("replayed: %q %q %q %q %q", a1.ReplayedSHA, a2.ReplayedSHA, a3.ReplayedSHA, b1.ReplayedSHA, b2.ReplayedSHA)
			}
			if a2.SquashedInto != f.a1 || a3.SquashedInto != f.a1 || b2.SquashedInto != f.b1 || a1.SquashedInto != "" {
				t.Fatalf("squashed into: %q %q %q %q", a1.SquashedInto, a2.SquashedInto, a3.SquashedInto, b2.SquashedInto)
			}
			if a1.ArrangeOp != report.ArrangeReword || a1.RewordedSubject != "Add feature A, documented" || a2.ArrangeOp != report.ArrangeFixup || b1.ArrangeOp != "" {
				t.Fatalf("shapes: %q %q %q %q", a1.ArrangeOp, a1.RewordedSubject, a2.ArrangeOp, b1.ArrangeOp)
			}
			for _, res := range rep.Results {
				if !slices.ContainsFunc(res.Checks, func(c report.Check) bool { return c.Name == "intent-preserved" && c.Result == report.Pass }) {
					t.Fatalf("%s was not verified on its own: %+v", res.Carry.Subject, res.Checks)
				}
			}
			if cs := checksNamed(a1.Checks, "squashed-commit"); len(cs) != 1 || cs[0].Result != report.Pass {
				t.Fatalf("group check on the head: %+v", a1.Checks)
			}
			d := rep.Decisions[len(rep.Decisions)-1]
			if d.Kind != report.DecisionArrange || d.Status != report.DecisionActive || len(d.Arrangement.Entries) != 5 || d.Subject != "5 carries as 2 commits" {
				t.Fatalf("decision %+v", d)
			}

			// The saved session reads back the same, and verify agrees.
			if st, _ := f.json("status"); st.Head != rep.Head {
				t.Fatalf("status head %s, want %s", st.Head, rep.Head)
			}
			if v, code := f.json("verify"); code != 0 || v.Outcome != report.Ready || v.Head != rep.Head {
				t.Fatalf("verify exit %d (%s)", code, v.Reason)
			}
			text := f.cli("status").stdout
			for _, want := range []string{"5 carries as 2 commits", "↳ fixup typo", "[fixup into " + f.a1[:7] + "]", "Add feature A, documented  [reworded from: Add feature A]", "arrange · 5 carries as 2 commits · active"} {
				if !strings.Contains(text, want) {
					t.Fatalf("status lacks %q:\n%s", want, text)
				}
			}

			// --print shows the arrangement as a todo that reapplies as is.
			printed := f.cli("arrange", "--print")
			want := lines(
				"reword "+f.a1[:12]+" Add feature A, documented",
				"| Feature A fetches the thing.",
				"|",
				"|   Indented detail.",
				"fixup "+f.a2[:12]+" fixup typo",
				"squash "+f.a3[:12]+" Document feature A",
				"pick "+f.b1[:12]+" Add feature B",
				"squash "+f.b2[:12]+" Test feature B",
			)
			if printed.code != 0 || printed.stdout != want {
				t.Fatalf("--print exit %d:\n%s\nwant\n%s", printed.code, printed.stdout, want)
			}
			again, _ := f.arrangeFile(printed.stdout)
			if again.Head != rep.Head || !strings.Contains(strings.Join(again.Summary, " "), "matches the active arrangement") {
				t.Fatalf("reapplying the printed todo: head %s summary %q", again.Head, again.Summary)
			}

			// --reset restores plan order and the original commits.
			preview, _ := f.json("arrange", "--reset", "--dry-run")
			if !strings.Contains(strings.Join(preview.Summary, " "), "Nothing changed.") {
				t.Fatalf("reset preview %q", preview.Summary)
			}
			if st, _ := f.json("status"); st.Head != rep.Head {
				t.Fatal("reset --dry-run changed the session")
			}
			reset, code := f.json("arrange", "--reset")
			if code != 0 || reset.Head != plain.Head || len(f.log(reset)) != 5 {
				t.Fatalf("reset exit %d head %s, want %s", code, reset.Head, plain.Head)
			}
			if d := reset.Decisions[len(reset.Decisions)-1]; d.Status != report.DecisionUndone {
				t.Fatalf("reset left %+v", d)
			}
			if none, _ := f.json("arrange", "--reset"); !strings.Contains(strings.Join(none.Summary, " "), "No arrangement is active") {
				t.Fatalf("second reset %q", none.Summary)
			}
		})
	}
}

// A sync with no arrangement saves the same session as before arrange
// existed: no arrangement fields anywhere.
func TestArrangeLeavesUnarrangedSessionsAlone(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	rep, _ := f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	saved := savedFile(f.repo, rep)
	for _, field := range []string{"arrangement", "squashed_into", "arrange_op", "reworded_subject", "steps_commit"} {
		if strings.Contains(saved, field) {
			t.Fatalf("an unarranged session has %q", field)
		}
	}
	if refs := f.git("for-each-ref", "refs/rebasebot/steps/"); refs != "" {
		t.Fatalf("an unarranged session pins steps: %s", refs)
	}
	plan := f.cli("arrange", "--print").stdout
	if _, code := f.arrangeFile(plan); code != 0 || savedFile(f.repo, rep) != saved {
		t.Fatal("applying plan order changed the session")
	}
}

// An arranged session publishes its two commits with notes and a PR body
// that show the arrangement, pushes the same two commits linear, and
// keeps the arrangement when a fresh clone resumes it and when resume
// moves it onto newer upstream.
func TestArrangePublishLinearAndResume(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	p := attachBareRemote(t, f.repo)
	f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	rep, code := f.arrangeFile(f.todo())
	if code != 0 {
		t.Fatalf("arrange exit %d (%s)", code, rep.Reason)
	}
	tree := f.git("rev-parse", rep.Head+"^{tree}")
	pub, code := f.json("publish", "--to", "origin/rebase-main")
	if code != 0 || pub.Publish.PR == nil {
		t.Fatalf("publish exit %d: %+v", code, pub.Publish)
	}
	body := p.pr(1).Body
	for _, want := range []string{"arrange · `5 carries as 2 commits`", "  - reword " + f.a1[:12] + ": `Add feature A, documented`", "  - fixup " + f.a2[:12], "fixup into " + f.a1[:12], "reworded: `Add feature A, documented`"} {
		if !strings.Contains(body, want) {
			t.Fatalf("PR body lacks %q:\n%s", want, body)
		}
	}
	head := p.bare("rev-parse", "refs/heads/rebase-main")
	if head != rep.Head {
		t.Fatalf("published %s, want %s", head, rep.Head)
	}
	note := p.bare("notes", "--ref", "rebasebot/main", "show", resultFor(t, rep, f.a1).ReplayedSHA)
	for _, want := range []string{"folds in", f.a2[:12], f.a3[:12], "reworded as Add feature A, documented"} {
		if !strings.Contains(note, want) {
			t.Fatalf("group note lacks %q:\n%s", want, note)
		}
	}

	lin, code := f.json("push", "--to", "origin/rebase-linear", "--shape", "linear")
	if code != 0 || lin.Publish.Shape != "linear" {
		t.Fatalf("push linear exit %d: %+v", code, lin.Publish)
	}
	lhead := p.bare("rev-parse", "refs/heads/rebase-linear")
	onto := rep.Inputs.Onto
	if n := p.bare("rev-list", "--count", rep.Inputs.DestTip+".."+lhead, "^"+onto); n != "2" || p.bare("rev-parse", lhead+"^{tree}") != tree {
		t.Fatalf("linear push has %s commits or another tree", n)
	}
	if got := p.bare("log", "--reverse", "--format=%s", onto+".."+lhead); got != "Add feature A, documented\nAdd feature B" {
		t.Fatalf("linear commits:\n%s", got)
	}

	c := p.clone()
	res, code := c.json("resume", p.url)
	if code != 0 || res.Head != rep.Head || activeArrange(res) == nil {
		t.Fatalf("resume exit %d head %s (%s)", code, res.Head, res.Reason)
	}
	if printed := c.cli("arrange", "--print").stdout; printed != f.cli("arrange", "--print").stdout {
		t.Fatalf("the resumed todo differs:\n%s", printed)
	}

	up := p.clone()
	up.git("checkout", "-q", "-b", "up", "origin/upstream")
	up.commit("Upstream change", map[string]string{"UPSTREAM": lines("new")})
	up.git("push", "-q", "origin", "up:upstream")
	d := p.clone()
	moved, code := d.json("resume", p.url, "--onto", "origin/upstream")
	if code != 0 || moved.Outcome != report.Ready || moved.Inputs.Onto == onto || activeArrange(moved) == nil {
		t.Fatalf("resume --onto exit %d (%s)", code, moved.Reason)
	}
	if got := d.log(moved); !slices.Equal(got, tidyMessages) {
		t.Fatalf("moved commits %q", got)
	}
}

func activeArrange(r report.Report) *report.Decision {
	for i := len(r.Decisions) - 1; i >= 0; i-- {
		if d := r.Decisions[i]; d.Kind == report.DecisionArrange && d.Status == report.DecisionActive {
			return &r.Decisions[i]
		}
	}
	return nil
}

// Moving an independent carry ahead of a conflicted one and folding the
// conflicted one into it opens the conflict on the tree it replays onto,
// not on the folded commit; resolving it makes the session ready.
func TestArrangeRepairsAConflictedFollower(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	rep, code := f.arrangeFile(lines("pick "+f.third, "fixup "+f.first, "pick "+f.second))
	if code != 2 || rep.Outcome != report.NeedsResolver {
		t.Fatalf("arrange exit %d (%s)", code, rep.Reason)
	}
	first := resultFor(t, rep, f.first)
	if first.Outcome != report.Pending || first.SquashedInto != f.third {
		t.Fatalf("first: %s squashed into %q", first.Outcome, first.SquashedInto)
	}
	opened, code := f.json("next")
	if code != 0 || opened.Repair == nil || opened.Repair.Carry != f.first {
		t.Fatalf("next exit %d: %+v", code, opened.Repair)
	}
	wt := opened.Repair.Worktree
	if got := f.git("-C", wt, "rev-parse", "HEAD^{tree}"); got != first.ParentTree {
		t.Fatalf("the repair starts on %s, want the tree it replays onto %s", got, first.ParentTree)
	}
	if f.read(filepath.Join(wt, "unrelated")) != lines("ok") {
		t.Fatal("the repair lacks the carry it is folded into")
	}
	f.write(filepath.Join(wt, settings), settingsCorrect)
	done, code := f.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue exit %d (%s)", code, done.Reason)
	}
	if got := f.log(done); len(got) != 2 || got[0] != "Keep the independent file" {
		t.Fatalf("commits %q", got)
	}
	if f.git("show", done.Head+":"+settings) != strings.TrimSpace(strings.Replace(settingsCorrect, "port=80", "port=8080", 1)) {
		t.Fatalf("final settings:\n%s", f.git("show", done.Head+":"+settings))
	}
}

// Editing a folded carry so that it loses its own change is flagged on
// that carry and in the final tree, as without an arrangement.
func TestArrangeFlagsALostChangeInAFoldedCarry(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	f.arrangeFile(f.todo())
	opened, code := f.json("edit", f.a2)
	if code != 0 || opened.Repair == nil {
		t.Fatalf("edit exit %d", code)
	}
	f.write(filepath.Join(opened.Repair.Worktree, "a.go"), lines("package a", "// Fetaure A"))
	done, code := f.json("continue", "--allow-unchanged")
	if code == 0 || done.Outcome == report.Ready {
		t.Fatalf("continue exit %d outcome %s\n%+v", code, done.Outcome, resultFor(t, done, f.a2))
	}
	if cs := checksNamed(resultFor(t, done, f.a2).Checks, "intent-preserved"); len(cs) == 0 || !cs[0].Open() {
		t.Fatalf("the folded carry is not flagged: %+v", resultFor(t, done, f.a2).Checks)
	}
	if cs := checksNamed(done.FinalChecks, "intent-preserved"); !slices.ContainsFunc(cs, func(c report.Check) bool { return c.Open() }) {
		t.Fatalf("the final tree is not flagged: %+v", done.FinalChecks)
	}
}

// A group whose head is already upstream still writes one commit, with
// the change of the carry folded into it.
func TestArrangeEmptyHeadKeepsTheFoldedChange(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"README": lines("service")})
	r.git("branch", "upstream")
	head := r.commit("Add the flag", map[string]string{"flag": lines("on")})
	tail := r.commit("Tune the flag", map[string]string{"tune": lines("fast")})
	r.git("checkout", "-q", "upstream")
	r.commit("Upstream adds the flag", map[string]string{"flag": lines("on")})
	r.git("checkout", "-q", "main")
	r.json("sync", "--onto", "upstream", "--no-publish")
	rep, code := r.arrangeFile(lines("pick "+head, "fixup "+tail))
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("arrange exit %d (%s)", code, rep.Reason)
	}
	if h := resultFor(t, rep, head); h.Outcome != report.Empty {
		t.Fatalf("head is %s", h.Outcome)
	}
	if got := r.log(rep); !slices.Equal(got, []string{"Add the flag"}) {
		t.Fatalf("commits %q", got)
	}
	if r.git("show", rep.Head+":tune") != "fast" {
		t.Fatal("the folded change is missing")
	}
}

// sessionState is the saved session and every rebasebot ref.
func (r *repo) sessionState(rep report.Report) string {
	r.t.Helper()
	return savedFile(r, rep) + r.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/")
}

// arrange refuses flags it cannot honor, todos it cannot read exactly,
// and drops in the todo, and changes nothing on any of them; --dry-run
// and --file - work as the todo says.
func TestArrangeValidatesBeforeChangingAnything(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	base, _ := f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	before := f.sessionState(base)
	for _, args := range [][]string{
		{"arrange", "--print", "--file", "x"},
		{"arrange", "--print", "--reset"},
		{"arrange", "--print", "--dry-run"},
		{"arrange", "--print", "--json"},
		{"arrange", "--file", "x", "--reset"},
		{"arrange", "--json"},
	} {
		if res := f.cli(args...); res.code != 1 || res.stdout != "" && !strings.Contains(res.stdout, `"outcome": "error"`) {
			t.Fatalf("%v: exit %d\n%s\n%s", args, res.code, res.stdout, res.stderr)
		}
	}
	missing := f.cliStdin(lines("pick "+f.a1, "pick "+f.b1), "arrange", "--file", "-")
	if missing.code != 1 || !strings.Contains(missing.stderr, "the todo leaves out 3 carries") || !strings.Contains(missing.stderr, "rebasebot arrange --print") {
		t.Fatalf("missing carries: exit %d\n%s", missing.code, missing.stderr)
	}
	dropped := f.cliStdin(lines("pick "+f.a1, "drop "+f.b1), "arrange", "--file", "-")
	if dropped.code != 1 || !strings.Contains(dropped.stderr, "todo line 2: arrange never drops a carry") || !strings.Contains(dropped.stderr, "rebasebot drop "+f.b1+` --reason "explain why"`) {
		t.Fatalf("drop in the todo: exit %d\n%s", dropped.code, dropped.stderr)
	}
	preview, code := f.arrangeFile(f.todo(), "--dry-run")
	if code != 0 || preview.Head == base.Head || len(f.log(preview)) != 2 || !strings.Contains(strings.Join(preview.Summary, " "), "Would arrange the carries as 2 commits from 5 carries, 3 folded in, 1 reworded. Nothing changed.") {
		t.Fatalf("dry run: exit %d summary %q", code, preview.Summary)
	}
	if f.sessionState(base) != before {
		t.Fatal("a refused todo or a dry run changed the session")
	}
	applied := f.cliStdin(f.todo(), "arrange", "--file", "-")
	if applied.code != 0 || !strings.Contains(applied.stdout, "Arranged the carries as 2 commits from 5 carries, 3 folded in, 1 reworded (decision d1).") {
		t.Fatalf("--file -: exit %d\n%s\n%s", applied.code, applied.stdout, applied.stderr)
	}
	// Picks in plan order undo the arrangement.
	plan := lines("pick "+f.a1, "pick "+f.b1, "pick "+f.a2, "pick "+f.b2, "pick "+f.a3)
	undone, _ := f.arrangeFile(plan)
	if undone.Head != base.Head || activeArrange(undone) != nil {
		t.Fatalf("plan order: head %s, want %s", undone.Head, base.Head)
	}
}

// A repair with unsaved edits stops arrange; a clean one is closed by it.
func TestArrangeRefusesADirtyRepair(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	todo := lines("pick "+f.third, "fixup "+f.first, "pick "+f.second)
	f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	before := f.sessionState(opened)
	res := f.cliStdin(todo, "arrange", "--file", "-", "--dry-run")
	if res.code != 1 || !strings.Contains(res.stderr, "has unsaved edits for "+f.first[:12]) || !strings.Contains(res.stderr, "rebasebot continue") || !strings.Contains(res.stderr, "rebasebot next --reset") {
		t.Fatalf("dirty repair: exit %d\n%s", res.code, res.stderr)
	}
	if f.sessionState(opened) != before || f.read(filepath.Join(opened.Repair.Worktree, settings)) != settingsCorrect {
		t.Fatal("the refusal changed something")
	}
	f.write(filepath.Join(opened.Repair.Worktree, settings), f.git("show", opened.Repair.InitialTree+":"+settings)+"\n")
	rep, code := f.arrangeFile(todo)
	if code != 2 || rep.Repair != nil {
		t.Fatalf("arrange over a clean repair: exit %d repair %+v (%s)", code, rep.Repair, rep.Reason)
	}
	if _, err := os.Stat(opened.Repair.Worktree); !os.IsNotExist(err) {
		t.Fatal("the clean repair worktree is still there")
	}
}

// drop refuses the carry that heads a folded commit, and drops and
// restores a folded carry or a carry of its own.
func TestArrangeAndDrop(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	rep, _ := f.arrangeFile(f.todo())
	refused := f.cli("drop", f.b1, "--reason", "not needed")
	if refused.code != 1 || !strings.Contains(refused.stderr, "heads the commit that the arrangement folds "+f.b2[:12]+" (squash) into") || !strings.Contains(refused.stderr, "rebasebot arrange --reset") {
		t.Fatalf("drop the head: exit %d\n%s", refused.code, refused.stderr)
	}
	for _, sha := range []string{f.a3, f.b2} {
		dropped, code := f.json("drop", sha, "--reason", "not needed")
		if code != 0 || resultFor(t, dropped, sha).Outcome != report.Dropped || len(f.log(dropped)) != 2 {
			t.Fatalf("drop %s: exit %d (%s)", sha[:12], code, dropped.Reason)
		}
		if printed := f.cli("arrange", "--print").stdout; !strings.Contains(printed, "# dropped "+sha[:12]) || strings.Contains(printed, "squash "+sha[:12]) {
			t.Fatalf("todo after dropping %s:\n%s", sha[:12], printed)
		}
		restored, code := f.json("drop", "--undo", sha)
		if code != 0 || restored.Head != rep.Head {
			t.Fatalf("drop --undo %s: exit %d head %s, want %s", sha[:12], code, restored.Head, rep.Head)
		}
	}
	f.arrangeFile(lines("pick "+f.a1, "fixup "+f.a2, "pick "+f.b1, "pick "+f.b2, "pick "+f.a3))
	alone, code := f.json("drop", f.b1, "--reason", "not needed")
	if code != 0 || resultFor(t, alone, f.b1).Outcome != report.Dropped || len(f.log(alone)) != 3 {
		t.Fatalf("drop a carry of its own: exit %d (%s)", code, alone.Reason)
	}
	if back, code := f.json("drop", "--undo", f.b1); code != 0 || len(f.log(back)) != 4 {
		t.Fatalf("drop --undo: exit %d", code)
	}
}

// Without --file, arrange opens the todo in $VISUAL and applies what it
// saves; a todo saved unchanged or emptied changes nothing.
func TestArrangeInTheEditor(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	base, _ := f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	before := f.sessionState(base)
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	unchanged := filepath.Join(dir, "unchanged")
	f.write(unchanged, "#!/bin/sh\ncp \"$1\" '"+seen+"'\n")
	os.Chmod(unchanged, 0o755)
	res := f.cliEnv([]string{"VISUAL=" + unchanged}, "arrange")
	if res.code != 0 || !strings.Contains(res.stdout, "unchanged or empty. Nothing changed.") || f.sessionState(base) != before {
		t.Fatalf("unchanged: exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if todo := f.read(seen); !strings.HasPrefix(todo, "pick "+f.a1[:12]+" Add feature A\n") || !strings.Contains(todo, "# Arrange the commits this session writes") {
		t.Fatalf("the todo:\n%s", todo)
	}

	empty := filepath.Join(dir, "empty")
	f.write(empty, "#!/bin/sh\nsed -i '/^[^#]/d' \"$1\"\n")
	os.Chmod(empty, 0o755)
	if res := f.cliEnv([]string{"VISUAL=" + empty}, "arrange"); res.code != 0 || !strings.Contains(res.stdout, "Nothing changed.") || f.sessionState(base) != before {
		t.Fatalf("emptied: exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}

	tidy := filepath.Join(dir, "tidy")
	f.write(filepath.Join(dir, "todo"), f.todo())
	f.write(tidy, "#!/bin/sh\ncp '"+filepath.Join(dir, "todo")+"' \"$1\"\n")
	os.Chmod(tidy, 0o755)
	res = f.cliEnv([]string{"VISUAL=" + tidy}, "arrange")
	if res.code != 0 || !strings.Contains(res.stdout, "Arranged the carries as 2 commits") || !strings.Contains(res.stdout, "5 carries as 2 commits") {
		t.Fatalf("tidy: exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}

	broken := filepath.Join(dir, "broken")
	f.write(broken, "#!/bin/sh\necho 'bogus line' >> \"$1\"\n")
	os.Chmod(broken, 0o755)
	res = f.cliEnv([]string{"VISUAL=" + broken}, "arrange")
	if res.code != 1 || !strings.Contains(res.stderr, `unknown action "bogus"`) || !strings.Contains(res.stderr, "rebasebot arrange --file ") {
		t.Fatalf("broken: exit %d\n%s", res.code, res.stderr)
	}
	_, kept, _ := strings.Cut(res.stderr, "rebasebot arrange --file ")
	kept, _, _ = strings.Cut(kept, "\n")
	if !strings.Contains(f.read(kept), "bogus line") {
		t.Fatalf("the saved todo %s lacks the edit", kept)
	}
	os.Remove(kept)
}

// The trees between folded carries belong to no commit on the branch.
// Publishing pins them, so a fresh clone that resumes the PR can verify
// it and repair a folded carry, and garbage collection keeps them.
func TestArrangeFoldedStepsSurviveResumeAndGC(t *testing.T) {
	t.Parallel()
	f := newTidyFork(t)
	p := attachBareRemote(t, f.repo)
	f.json("sync", "--onto", "upstream", "--force-rebase", "--no-publish")
	rep, _ := f.arrangeFile(f.todo())
	if rep.StepsCommit == "" || f.git("rev-parse", "refs/rebasebot/steps/"+rep.Session.ID) != rep.StepsCommit {
		t.Fatalf("steps commit %q is not pinned", rep.StepsCommit)
	}
	if pub, code := f.json("publish", "--to", "origin/rebase-main"); code != 0 {
		t.Fatalf("publish exit %d (%s)", code, pub.Reason)
	}

	c := p.clone()
	res, code := c.json("resume", p.url)
	if code != 0 || res.StepsCommit != rep.StepsCommit || c.git("rev-parse", "refs/rebasebot/steps/"+res.Session.ID) != rep.StepsCommit {
		t.Fatalf("resume exit %d (%s) steps %q", code, res.Reason, res.StepsCommit)
	}
	gc := func() {
		c.git("reflog", "expire", "--expire=now", "--all")
		c.git("gc", "-q", "--prune=now")
	}
	gc()
	if v, code := c.json("verify"); code != 0 || v.Outcome != report.Ready {
		t.Fatalf("verify after resume: exit %d (%s)", code, v.Reason)
	}
	opened, code := c.json("edit", f.a2)
	if code != 0 || opened.Repair == nil || c.git("-C", opened.Repair.Worktree, "rev-parse", "HEAD^{tree}") != resultFor(t, res, f.a2).ParentTree {
		t.Fatalf("edit the folded carry: exit %d (%s)", code, opened.Reason)
	}
	if done, code := c.json("continue", "--allow-unchanged"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	gc()
	if v, code := c.json("verify"); code != 0 || v.Outcome != report.Ready {
		t.Fatalf("verify after gc: exit %d (%s)", code, v.Reason)
	}

	// Undoing the arrangement unpins the steps.
	reset, _ := f.json("arrange", "--reset")
	if reset.StepsCommit != "" || f.git("for-each-ref", "refs/rebasebot/steps/") != "" {
		t.Fatalf("steps after reset: %q", reset.StepsCommit)
	}
}
