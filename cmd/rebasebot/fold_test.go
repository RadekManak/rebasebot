package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// foldFork is a clean sync of two carries with a reviewer's fix-up
// pushed on top of its head, the way a fix lands on a replay PR.
type foldFork struct {
	*repo
	one, two, fix string
	sync          report.Report
}

// newFoldFork builds it. second is what the second carry writes to
// file one, or empty for a carry that only adds file three. fixed is
// what the fix-up writes to file one.
func newFoldFork(t *testing.T, second, fixed string) *foldFork {
	r := newRepo(t)
	f := &foldFork{repo: r}
	r.commit("base", map[string]string{"x": lines("base")})
	r.git("branch", "upstream")
	f.one = r.commit("Add one", map[string]string{"one": lines("1", "2", "3")})
	if second != "" {
		f.two = r.commit("Edit one", map[string]string{"one": second})
	} else {
		f.two = r.commit("Add three", map[string]string{"three": lines("three")})
	}
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"up": lines("up")})
	r.git("checkout", "-q", "main")
	var code int
	f.sync, code = r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 {
		t.Fatalf("sync exit %d (%s)", code, f.sync.Reason)
	}
	r.git("checkout", "-q", "--detach", f.sync.Head)
	f.fix = r.commit("Reviewer fix", map[string]string{"one": fixed})
	r.git("checkout", "-q", "main")
	return f
}

// A fix folds into an earlier carry in its repair worktree, uncommitted,
// after a preview that changes nothing. Repeating it is refused while the
// worktree holds the fold. continue saves and verifies it like any edit,
// and the later carry replays on top.
func TestFoldInAppliesAFixToAnEarlierCarry(t *testing.T) {
	t.Parallel()
	f := newFoldFork(t, "", lines("1", "TWO", "3"))
	before := f.snapshot2()

	preview, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8], "--dry-run")
	if code != 0 || preview.Repair != nil || !strings.Contains(strings.Join(preview.Summary, " "), "applies cleanly") ||
		preview.NextActions[0].Command != "rebasebot edit "+f.one[:12]+" --fold-in "+f.fix[:12] {
		t.Fatalf("dry run: exit %d repair %+v summary %q actions %v", code, preview.Repair, preview.Summary, preview.NextActions)
	}
	if _, err := os.Stat(filepath.Join(f.dir, ".rebasebot")); !os.IsNotExist(err) {
		t.Fatal("the dry run opened a worktree")
	}
	if saved, _ := f.json("report"); saved.Repair != nil {
		t.Fatal("the dry run saved a repair")
	}

	rep, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8])
	if code != 0 || rep.Repair == nil || rep.Repair.Carry != f.one || len(rep.Repair.FoldedIn) != 1 || rep.Repair.FoldedIn[0] != f.fix {
		t.Fatalf("fold: exit %d (%s) repair %+v", code, rep.Reason, rep.Repair)
	}
	wt := rep.Repair.Worktree
	if got := f.read(filepath.Join(wt, "one")); got != lines("1", "TWO", "3") {
		t.Fatalf("worktree file %q", got)
	}
	if f.git("-C", wt, "rev-parse", "HEAD") != rep.Repair.Start || f.git("-C", wt, "ls-files", "-u") != "" {
		t.Fatal("the fold committed or left conflicts")
	}
	if rep.Focus == nil || len(rep.Focus.Unsaved) != 1 || rep.Focus.Unsaved[0] != "M one" {
		t.Fatalf("focus %+v", rep.Focus)
	}
	diff := rep.NextActions[1].Command
	if out := f.sh(diff); out.code != 0 || !strings.Contains(out.stdout, "+TWO") || strings.Contains(out.stdout, "three") {
		t.Fatalf("%q: exit %d\n%s", diff, out.code, out.stdout)
	}
	if f.snapshot2() != before {
		t.Fatal("the fold changed the main checkout or a branch")
	}

	again, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8])
	if code != 1 || !strings.Contains(again.Reason, "nothing folded") || !strings.Contains(again.NextActions[1].Command, "--reset") {
		t.Fatalf("repeat: exit %d (%s) %v", code, again.Reason, again.NextActions)
	}
	if f.read(filepath.Join(wt, "one")) != lines("1", "TWO", "3") {
		t.Fatal("the refused repeat changed the worktree")
	}

	rep, code = f.json("continue")
	d := decisionFor(rep, report.DecisionResolve, f.one)
	if code != 3 || d == nil || len(d.FoldedIn) != 1 || d.FoldedIn[0] != f.fix {
		t.Fatalf("continue: exit %d (%s) decision %+v", code, rep.Reason, d)
	}
	text := f.cli("status").stdout
	if !strings.Contains(text, "folds in "+f.fix[:7]) {
		t.Fatalf("status does not show the fold:\n%s", text)
	}
	accept := ""
	for _, a := range rep.NextActions {
		if strings.HasPrefix(a.Command, "rebasebot accept") {
			accept = strings.Replace(a.Command, `"explain why"`, `"Reviewer fix belongs in this carry"`, 1)
		}
	}
	if accept == "" {
		t.Fatalf("no accept in %v", rep.NextActions)
	}
	if out := f.sh(accept + " --json"); out.code != 0 {
		t.Fatalf("%q: exit %d\n%s", accept, out.code, out.stderr)
	}
	done, _ := f.json("report")
	if done.Outcome != report.Ready || f.git("show", done.Head+"~1:one") != "1\nTWO\n3" || f.git("show", done.Head+":three") != "three" {
		t.Fatalf("result %s (%s)", done.Outcome, done.Reason)
	}
}

// A fix that conflicts with the carry leaves markers and unmerged entries
// with both sides named. continue refuses the untouched conflict, and
// edit --reset sets the fold aside and reopens the carry as saved.
func TestFoldInConflictKeepsMarkersAndRecovers(t *testing.T) {
	t.Parallel()
	f := newFoldFork(t, lines("1", "2b", "3"), lines("1", "FIX", "3"))
	preview, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8], "--dry-run")
	if code != 0 || !strings.Contains(strings.Join(preview.Summary, " "), "conflicts with the carry in one") {
		t.Fatalf("dry run: exit %d summary %q", code, preview.Summary)
	}
	text := f.cli("edit", f.one[:8], "--fold-in", f.fix[:8])
	if text.code != 0 || !strings.Contains(text.stdout, "first side is the carry and the last side is "+f.fix[:7]) {
		t.Fatalf("fold: exit %d\n%s%s", text.code, text.stdout, text.stderr)
	}
	rep, _ := f.json("status")
	wt := rep.Repair.Worktree
	if !strings.Contains(f.read(filepath.Join(wt, "one")), "<<<<<<<") || f.git("-C", wt, "ls-files", "-u", "--", "one") == "" ||
		len(rep.Repair.Conflicted) != 1 || rep.Repair.FoldTree == "" {
		t.Fatalf("conflict not marked: repair %+v", rep.Repair)
	}
	refused, code := f.json("continue")
	if code != 1 || !strings.Contains(refused.Reason, "still conflicted") {
		t.Fatalf("continue on the untouched conflict: exit %d (%s)", code, refused.Reason)
	}

	reset, code := f.json("edit", f.one[:8], "--reset")
	if code != 0 || reset.Repair == nil || len(reset.Repair.FoldedIn) != 0 || f.read(filepath.Join(wt, "one")) != lines("1", "2", "3") {
		t.Fatalf("reset: exit %d repair %+v", code, reset.Repair)
	}
	if f.git("for-each-ref", "refs/rebasebot/backup") == "" {
		t.Fatal("reset kept no backup of the fold")
	}
}

// Fold-in refuses what it cannot apply, before touching any worktree:
// an unknown commit, a merge, a root commit, a change the carry already
// holds, a dropped or conflicted carry, and unsaved edits elsewhere.
func TestFoldInRefusals(t *testing.T) {
	t.Parallel()
	f := newFoldFork(t, "", lines("1", "TWO", "3"))
	root := f.git("rev-list", "--max-parents=0", "HEAD")
	f.git("checkout", "-q", "-b", "side", f.one)
	f.commit("side", map[string]string{"side": lines("s")})
	f.git("checkout", "-q", "main")
	merge := f.mergeNoFF("side", "merge side")
	f.git("reset", "-q", "--hard", "HEAD^")
	for _, c := range []struct{ commit, want string }{
		{"nope", "not a commit"},
		{merge, "is a merge"},
		{root, "a root commit"},
		{f.one, "already holds"},
	} {
		got, code := f.json("edit", f.one[:8], "--fold-in", c.commit)
		if code != 1 || !strings.Contains(got.Reason, c.want) {
			t.Fatalf("--fold-in %s: exit %d (%s), want %q", c.commit, code, got.Reason, c.want)
		}
	}
	if got, code := f.json("edit", f.one[:8], "--dry-run"); code != 1 || !strings.Contains(got.Reason, "--dry-run previews --fold-in") {
		t.Fatalf("--dry-run alone: exit %d (%s)", code, got.Reason)
	}

	opened, _ := f.json("next", f.two[:8])
	f.write(filepath.Join(opened.Repair.Worktree, "three"), lines("half done"))
	got, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8])
	if code != 1 || !strings.Contains(got.Reason, "unsaved edits") {
		t.Fatalf("unsaved edits elsewhere: exit %d (%s)", code, got.Reason)
	}
	if f.read(filepath.Join(opened.Repair.Worktree, "three")) != lines("half done") {
		t.Fatal("the refused fold lost an edit")
	}
	f.json("next", f.two[:8], "--reset")
	f.json("drop", f.one[:8], "--reason", "gone")
	if got, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8]); code != 1 || !strings.Contains(got.Reason, "dropped") || got.NextActions[0].Command != "rebasebot drop --undo "+f.one[:12] {
		t.Fatalf("dropped carry: exit %d (%s) %v", code, got.Reason, got.NextActions)
	}

	c, carry := conflictingFork(t, nil)
	c.json("sync", "--onto", "upstream", "--no-publish")
	fix := c.commit("another change", map[string]string{"y": lines("y")})
	if got, code := c.json("edit", carry[:8], "--fold-in", fix); code != 1 || !strings.Contains(got.Reason, "unresolved conflicts") || !strings.HasPrefix(got.NextActions[0].Command, "rebasebot next") {
		t.Fatalf("pending carry: exit %d (%s) %v", code, got.Reason, got.NextActions)
	}
}

// snapshot2 is the main checkout and every branch and tag, for forks
// without the untracked file snapshot reads.
func (r *repo) snapshot2() string {
	r.t.Helper()
	return strings.Join([]string{
		r.git("rev-parse", "HEAD"), r.git("write-tree"), r.git("status", "--porcelain", "-z"),
		r.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags"),
	}, "\x00")
}

// Editing a folded file on disk without staging it is an ordinary edit.
// Once the carry is verified, its worktree is removed rather than kept
// for staged versions nobody made. A version the maintainer stages that
// differs from both the fold and the disk still keeps the worktree.
func TestFoldInThenUnstagedEditClosesCleanly(t *testing.T) {
	t.Parallel()
	for _, staged := range []bool{false, true} {
		f := newFoldFork(t, "", lines("1", "TWO", "3"))
		rep, code := f.json("edit", f.one[:8], "--fold-in", f.fix[:8])
		if code != 0 || rep.Repair == nil {
			t.Fatalf("fold: exit %d (%s)", code, rep.Reason)
		}
		wt := rep.Repair.Worktree
		if staged {
			f.write(filepath.Join(wt, "one"), lines("1", "STAGED", "3"))
			f.git("-C", wt, "add", "one")
		}
		f.write(filepath.Join(wt, "one"), lines("1", "TWO", "3", "4"))
		if st, _ := f.json("status"); st.Focus == nil || len(st.Focus.Unsaved) != 1 {
			t.Fatalf("staged=%v: status focus %+v", staged, st.Focus)
		}
		rep, code = f.json("continue")
		closed := rep.Summary
		if code == 3 {
			accept := ""
			for _, a := range rep.NextActions {
				if strings.HasPrefix(a.Command, "rebasebot accept") {
					accept = strings.Replace(a.Command, `"explain why"`, `"Reviewer fix belongs in this carry"`, 1)
				}
			}
			out := f.sh(accept + " --json")
			if accept == "" || out.code != 0 {
				t.Fatalf("staged=%v: %q exit %d\n%s", staged, accept, out.code, out.stderr)
			}
			closed = []string{out.stdout}
		} else if code != 0 {
			t.Fatalf("staged=%v: continue exit %d (%s)", staged, code, rep.Reason)
		}
		done, _ := f.json("report")
		if done.Repair != nil || done.Outcome != report.Ready || f.git("show", done.Head+"~1:one") != "1\nTWO\n3\n4" {
			t.Fatalf("staged=%v: outcome %s (%s) repair %+v", staged, done.Outcome, done.Reason, done.Repair)
		}
		kept := strings.Contains(strings.Join(closed, "\n"), "staged versions of one")
		if kept != staged || exists(wt) != staged {
			t.Fatalf("staged=%v: kept for staged versions %v, worktree left %v:\n%s", staged, kept, exists(wt), strings.Join(closed, "\n"))
		}
	}
}
