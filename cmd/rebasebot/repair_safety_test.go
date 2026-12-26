package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// stage writes content to path in the worktree and stages it.
func (r *repo) stage(wt, path, content string) string {
	r.t.Helper()
	r.write(filepath.Join(wt, path), content)
	r.git("-C", wt, "add", "--", path)
	return r.git("-C", wt, "rev-parse", ":"+path)
}

func hasAction(as []report.Action, prefix string) bool {
	return slices.ContainsFunc(as, func(a report.Action) bool { return strings.HasPrefix(a.Command, prefix) })
}

// A version staged and then edited again on disk exists only in the
// index. next --reset backs it up as the second parent of the backup
// commit and prints the command that recovers it, in text and in JSON.
func TestResetKeepsAStagedVersion(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	blob := f.stage(wt, settings, lines("precious staged version"))
	f.write(filepath.Join(wt, settings), settingsCorrect)

	text := f.cli("next", "--reset")
	if text.code != 0 || !strings.Contains(text.stdout, "^2:"+settings) {
		t.Fatalf("reset exit %d, want the staged recovery command:\n%s", text.code, text.stdout)
	}
	ref := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
	if got := f.git("rev-parse", ref+"^2:"+settings); got != blob {
		t.Fatalf("backup %s^2 holds %s, want the staged blob %s", ref, got, blob)
	}
	if got := f.git("show", ref+":"+settings); got != strings.TrimSpace(settingsCorrect) {
		t.Fatalf("backup %s holds %q, want the file on disk", ref, got)
	}

	f.stage(wt, settings, lines("second staged version"))
	f.write(filepath.Join(wt, settings), settingsCorrect)
	rep, code := f.json("next", "--reset")
	if code != 0 || !hasAction(rep.NextActions, "git show 'refs/rebasebot/backup/") {
		t.Fatalf("reset exit %d, JSON lacks the recovery command: %+v", code, rep.NextActions)
	}
}

// continue saves the files on disk. A different staged version keeps
// the worktree in place, and the output says where to find it.
func TestContinueKeepsAStagedVersion(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	blob := f.stage(wt, settings, lines("precious staged version"))
	f.write(filepath.Join(wt, settings), settingsCorrect)
	done, code := f.json("continue")
	if code != 0 || done.Repair != nil || done.Outcome != report.Ready {
		t.Fatalf("continue exit %d outcome %s", code, done.Outcome)
	}
	if !exists(wt) || f.git("-C", wt, "rev-parse", ":"+settings) != blob {
		t.Fatal("continue removed the only copy of the staged version")
	}
	if !slices.ContainsFunc(done.Summary, func(s string) bool { return strings.Contains(s, "diff --cached") }) {
		t.Fatalf("summary does not say how to see the staged version: %q", done.Summary)
	}
}

// A staged change counts as work even when the file on disk is back to
// what next wrote. Dropping the carry or switching to another refuses
// instead of removing it.
func TestStagedChangeAloneBlocksDropAndSwitch(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	initial := f.read(filepath.Join(wt, settings))
	blob := f.stage(wt, settings, lines("staged only"))
	f.write(filepath.Join(wt, settings), initial)

	before := f.savedRecord(opened)
	for _, args := range [][]string{
		{"drop", f.first[:8], "--reason", "test"},
		{"next", f.third[:8]},
	} {
		if res := f.cli(args...); res.code != 1 || !strings.Contains(res.stderr+res.stdout, "--reset") {
			t.Fatalf("%v exit %d, want a refusal naming next --reset:\n%s%s", args, res.code, res.stdout, res.stderr)
		}
	}
	if f.savedRecord(opened) != before || f.git("-C", wt, "rev-parse", ":"+settings) != blob {
		t.Fatal("a refused command changed the session or the index")
	}
}

// A nested repository would be saved only as a gitlink, so no command
// removes a worktree holding one. The refusal names the move that makes
// it safe, and the command works once that is done.
func TestNestedRepositoryBlocksRemoval(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	nested := filepath.Join(wt, "tools", "vendored")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	f.git("-C", nested, "init", "-q")
	f.write(filepath.Join(nested, "work"), lines("only copy"))
	f.git("-C", nested, "add", "work")
	f.git("-C", nested, "commit", "-q", "-m", "nested work")

	res := f.cli("next", "--reset", "--json")
	if res.code != 1 || !strings.Contains(res.stdout+res.stderr, "mv ") || !strings.Contains(res.stdout+res.stderr, "tools/vendored") {
		t.Fatalf("reset exit %d, want a refusal with the move:\n%s%s", res.code, res.stdout, res.stderr)
	}
	if f.read(filepath.Join(nested, "work")) != lines("only copy") {
		t.Fatal("the nested repository was touched")
	}
	keep := t.TempDir()
	if err := os.Rename(nested, filepath.Join(keep, "vendored")); err != nil {
		t.Fatal(err)
	}
	if res := f.cli("next", "--reset"); res.code != 0 {
		t.Fatalf("reset after moving it out exit %d:\n%s%s", res.code, res.stdout, res.stderr)
	}
}

// rebasebot never removes or replaces a worktree it did not open, even
// at the path its session records.
func TestUnrelatedWorktreeIsLeftAlone(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	f.git("worktree", "remove", "--force", wt)
	f.git("worktree", "add", "-q", "--detach", wt, "main")
	f.write(filepath.Join(wt, "mine"), lines("someone else's work"))

	for _, args := range [][]string{{"next", "--reset"}, {"next", f.third[:8], "--reset"}} {
		if res := f.cli(args...); res.code != 1 || !strings.Contains(res.stdout+res.stderr, "leaves it alone") {
			t.Fatalf("%v exit %d, want a refusal:\n%s%s", args, res.code, res.stdout, res.stderr)
		}
	}
	if !exists(filepath.Join(wt, "mine")) {
		t.Fatal("the unrelated worktree was removed")
	}

	// A stale registration at the path of a carry not yet opened is not
	// reclaimed either.
	other := filepath.Join(filepath.Dir(wt), f.second[:12])
	f.git("worktree", "add", "-q", "--detach", other, "main")
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	f.git("worktree", "remove", "--force", wt)
	if res := f.cli("next", f.second[:8]); res.code != 1 || !strings.Contains(res.stdout+res.stderr, "did not open") {
		t.Fatalf("next over a foreign registration exit %d:\n%s%s", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(f.git("worktree", "list", "--porcelain"), other) {
		t.Fatal("the foreign registration was replaced")
	}
}

// drop --undo --dry-run only previews: the drop stays and nothing is
// written.
func TestUndoDryRunOnlyPreviews(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	dropped, _ := f.json("drop", f.first[:8], "--reason", "test")
	record := f.savedRecord(dropped)
	ref := f.git("rev-parse", dropped.Session.Ref)

	rep, code := f.json("drop", f.first[:8], "--undo", "--dry-run")
	if code != 0 || rep.Results[0].Outcome != report.Dropped || !hasAction(rep.NextActions, "rebasebot drop --undo ") {
		t.Fatalf("preview exit %d outcome %s actions %+v", code, rep.Results[0].Outcome, rep.NextActions)
	}
	if text := f.cli("drop", "--undo", "--dry-run", f.first[:8]); text.code != 0 || !strings.Contains(text.stdout, "Would restore") {
		t.Fatalf("text preview exit %d:\n%s", text.code, text.stdout)
	}
	if f.savedRecord(dropped) != record || f.git("rev-parse", dropped.Session.Ref) != ref {
		t.Fatal("the preview changed the session")
	}
}

// jsonIn runs the CLI with --json --full from dir and decodes the report.
func (r *repo) jsonIn(dir string, args ...string) (report.Report, int) {
	r.t.Helper()
	there := *r
	there.dir = dir
	return there.json(args...)
}

// leaveAction is the command that removes a worktree left in place.
func leaveAction(t *testing.T, rep report.Report, wt string) string {
	t.Helper()
	for _, a := range rep.NextActions {
		if strings.HasPrefix(a.Command, "cd ") && strings.Contains(a.Command, "git worktree remove --force") && strings.Contains(a.Command, wt) {
			return a.Command
		}
	}
	t.Fatalf("no command to leave and remove %s: %+v", wt, rep.NextActions)
	return ""
}

// A person who cds into the printed worktree can finish there. Commands
// that end the repair leave the directory they run in alone, keep the
// session usable and print the command that removes it afterwards.
func TestRepairFromInsideTheWorktree(t *testing.T) {
	t.Parallel()
	open := func(t *testing.T) (*repairFork, string) {
		f := newRepairFork(t)
		f.json("sync", "--onto", "upstream", "--no-publish")
		opened, _ := f.json("next")
		return f, opened.Repair.Worktree
	}
	finish := func(t *testing.T, f *repairFork, rep report.Report, wt string) {
		t.Helper()
		if !exists(wt) {
			t.Fatal("the command removed the directory it ran in")
		}
		if st := f.in(wt, "status"); st.code != 0 {
			t.Fatalf("status inside the kept worktree exit %d", st.code)
		}
		if res := f.sh(leaveAction(t, rep, wt)); res.code != 0 || exists(wt) {
			t.Fatalf("the printed clean-up exit %d:\n%s", res.code, res.stderr)
		}
		if res := f.cli("verify"); res.code != 0 && res.code != 2 {
			t.Fatalf("verify after clean-up exit %d:\n%s%s", res.code, res.stdout, res.stderr)
		}
	}

	t.Run("continue", func(t *testing.T) {
		t.Parallel()
		f, wt := open(t)
		f.write(filepath.Join(wt, settings), settingsCorrect)
		rep, code := f.jsonIn(wt, "continue")
		if code != 0 || rep.Outcome != report.Ready || rep.Repair != nil {
			t.Fatalf("continue inside exit %d outcome %s", code, rep.Outcome)
		}
		finish(t, f, rep, wt)
	})

	t.Run("accept", func(t *testing.T) {
		t.Parallel()
		f, wt := open(t)
		f.write(filepath.Join(wt, settings), settingsCarry)
		wrong, _ := f.jsonIn(wt, "continue")
		args := []string{"accept"}
		for _, c := range openChecks(append(wrong.Results[0].Checks, wrong.FinalChecks...)) {
			args = append(args, "--flag", c.ID)
		}
		rep, code := f.jsonIn(wt, append(args, "--reason", "keep the short timeout")...)
		if code != 0 || rep.Repair != nil {
			t.Fatalf("accept inside exit %d outcome %s", code, rep.Outcome)
		}
		finish(t, f, rep, wt)
	})

	t.Run("drop from a subdirectory", func(t *testing.T) {
		t.Parallel()
		f, wt := open(t)
		sub := filepath.Join(wt, "deeper")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		rep, code := f.jsonIn(sub, "drop", "--reason", "Handle retries centrally")
		if code != 0 || rep.Results[0].Outcome != report.Dropped || !exists(sub) {
			t.Fatalf("drop inside exit %d first %s, subdirectory kept %v", code, rep.Results[0].Outcome, exists(sub))
		}
		finish(t, f, rep, wt)
	})

	t.Run("reset", func(t *testing.T) {
		t.Parallel()
		f, wt := open(t)
		f.write(filepath.Join(wt, settings), lines("half done"))
		res := f.in(wt, "next", "--reset")
		if res.code != 1 || f.read(filepath.Join(wt, settings)) != lines("half done") {
			t.Fatalf("reset inside exit %d, want a refusal that keeps the edit", res.code)
		}
		if res := f.sh("cd " + f.dir + " && rebasebot next --reset"); res.code != 0 {
			t.Fatalf("the suggested reset from main exit %d:\n%s", res.code, res.stderr)
		}
	})
}

// Switching to a carry whose target path is a stale registered worktree
// must refuse before backing up or removing the currently open worktree.
func TestNextRefusesStaleTargetBeforeSettingAside(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	synced, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wtA := opened.Repair.Worktree
	f.write(filepath.Join(wtA, settings), lines("keep me in place"))

	second := synced.Results[1].Carry.SHA
	wtB := filepath.Join(filepath.Dir(wtA), second[:12])
	f.git("worktree", "add", "--detach", wtB, "HEAD")
	if err := os.RemoveAll(wtB); err != nil {
		t.Fatal(err)
	}

	res := f.cli("next", second, "--reset")
	if res.code != 1 || !strings.Contains(res.stderr, "nothing changed") {
		t.Fatalf("next stale target exit %d:\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if !exists(wtA) || f.read(filepath.Join(wtA, settings)) != lines("keep me in place") {
		t.Fatal("failed switch removed or altered the open repair worktree")
	}
	if refs := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"); refs != "" {
		t.Fatalf("failed switch created a backup ref: %s", refs)
	}
}

// With multiple sessions, refusal choices (including cd <main> && rebasebot ...)
// keep --state-dir pinned to the active session.
func TestRefusalChoicesStayScopedAcrossMultipleSessions(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	s1, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	f.upstreamHas("upstream extra", map[string]string{"extra": "1\n"})
	s2, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	if s1.Session.Dir == s2.Session.Dir {
		t.Fatal("expected two distinct sessions")
	}
	opened, _ := f.json("next", "--state-dir", s1.Session.Dir)
	wt := opened.Repair.Worktree
	f.write(filepath.Join(wt, settings), lines("session one edit"))

	rep, code := f.jsonIn(wt, "next", "--reset")
	if code != 1 || len(rep.NextActions) != 1 || !strings.Contains(rep.NextActions[0].Command, "--state-dir") || !strings.Contains(rep.NextActions[0].Command, s1.Session.Dir) {
		t.Fatalf("expected scoped refusal choice for %s, got code=%d actions=%+v", s1.Session.Dir, code, rep.NextActions)
	}
	if res := f.sh(rep.NextActions[0].Command); res.code != 0 {
		t.Fatalf("scoped refusal command failed exit %d:\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if s2Check, _ := f.json("report", "--state-dir", s2.Session.Dir); s2Check.Repair != nil {
		t.Fatalf("reset touched the wrong session: %+v", s2Check.Repair)
	}
}

// Edits continue saved stay saved while flags on them are open: status
// reports the flags, not unsaved edits, and switching to another carry
// neither refuses nor backs anything up.
func TestSavedEditWithOpenFlagsIsNotUnsaved(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"next", "edit"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			f := newRepairFork(t)
			f.json("sync", "--onto", "upstream", "--no-publish")
			opened, _ := f.json("next")
			f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCarry)
			saved, code := f.json("continue")
			if code != 3 || saved.Repair == nil || saved.Focus == nil || len(saved.Focus.Unsaved) != 0 {
				t.Fatalf("continue exit %d, want the repair open with nothing unsaved: repair %+v focus %+v", code, saved.Repair, saved.Focus)
			}

			st, code := f.json("status")
			if code != 0 || st.Focus == nil || len(st.Focus.Unsaved) != 0 {
				t.Fatalf("status exit %d, focus %+v", code, st.Focus)
			}
			if !slices.Contains(st.Summary, "Edits saved; 2 flags unaccepted.") {
				t.Fatalf("status does not report the open flags: %q", st.Summary)
			}
			if !hasAction(st.NextActions, "rebasebot accept --flag ") {
				t.Fatalf("status does not offer accepting the flags: %+v", st.NextActions)
			}
			text := f.cli("status")
			if strings.Contains(text.stdout, "Pre-edit findings") || strings.Contains(text.stdout, "not yet saved") || !strings.Contains(text.stdout, "2 flags unaccepted") {
				t.Fatalf("status text hides the flags behind unsaved edits:\n%s", text.stdout)
			}

			other, code := f.json(verb, f.third[:8])
			if code != 0 || other.Repair == nil || other.Repair.Carry != f.third {
				t.Fatalf("%s %s exit %d (%s)", verb, f.third[:8], code, other.Reason)
			}
			if refs := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"); refs != "" {
				t.Fatalf("switching backed up saved edits: %s", refs)
			}
			if exists(opened.Repair.Worktree) {
				t.Fatal("the saved repair worktree was kept")
			}
		})
	}
}

// close keeps a finished repair worktree that holds an untracked file.
// Opening the carry again names --reset, which backs the worktree up and
// reopens the carry in a fresh one.
func TestResetReclaimsALeftoverWorktree(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	f.write(filepath.Join(wt, settings), settingsCorrect)
	f.write(filepath.Join(wt, "scratch"), lines("only copy"))
	if done, code := f.json("continue"); code != 0 || done.Repair != nil || !exists(filepath.Join(wt, "scratch")) {
		t.Fatalf("continue exit %d, want the worktree kept with its untracked file", code)
	}

	refused, code := f.json("edit", f.first[:8])
	if code != 1 || !hasAction(refused.NextActions, "rebasebot edit "+f.first[:12]+" --reset") ||
		!hasAction(refused.NextActions, "git worktree remove --force ") {
		t.Fatalf("edit over the leftover exit %d, want --reset offered: %s %+v", code, refused.Reason, refused.NextActions)
	}

	reopened, code := f.json("edit", f.first[:8], "--reset")
	if code != 0 || reopened.Repair == nil || reopened.Repair.Worktree != wt {
		t.Fatalf("edit --reset exit %d (%s)", code, reopened.Reason)
	}
	if exists(filepath.Join(wt, "scratch")) {
		t.Fatal("the reopened worktree still holds the leftover file")
	}
	ref := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
	if ref == "" || f.git("show", ref+":scratch") != strings.TrimSpace(lines("only copy")) {
		t.Fatalf("the leftover was not backed up: %q", ref)
	}
	if !hasAction(reopened.NextActions, "git diff ") {
		t.Fatalf("edit --reset does not say how to recover the backup: %+v", reopened.NextActions)
	}
}

// Replaying after editing an earlier carry rewrites SyncMerge and changes
// later carries' parent commits. A leftover worktree from before that
// replay still belongs to this session: if its files are already saved,
// plain next reclaims it without --reset (even without a finished marker,
// as on sessions left by older builds); if it holds an untracked file,
// plain edit refuses and edit --reset backs it up and reopens it. Also,
// a finished worktree left behind by an inside-worktree continue is swept
// automatically once a later command runs outside it.
func TestLeftoverWorktreeReclaimedAfterEarlierReplay(t *testing.T) {
	t.Parallel()
	// Two carries modifying adjacent lines of f so editing a overlaps b
	// and reopens b after b was resolved.
	setup := func(t *testing.T) (*repo, string, string) {
		t.Helper()
		r := newRepo(t)
		r.commit("base", map[string]string{"f": lines("a=1", "b=1")})
		r.git("branch", "upstream")
		a := r.commit("carry: a", map[string]string{"f": lines("a=fork", "b=1")})
		b := r.commit("carry: b", map[string]string{"f": lines("a=fork", "b=fork")})
		r.upstreamHas("upstream: both", map[string]string{"f": lines("a=up", "b=up")})
		return r, a, b
	}
	// replayA edits a so that it overlaps b's resolution and reopens b. It
	// first accepts only one flag, so a stays open. That changes the message
	// of the sync merge, and the second edit replays onto a merge other than
	// was. The rest of the flags then close a.
	replayA := func(t *testing.T, r *repo, a, was string, run func(...string) (report.Report, int)) report.Report {
		t.Helper()
		edit := func(text string) report.Report {
			t.Helper()
			opened, _ := run("edit", a[:8])
			r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("a=up", text, "b=up-adjacent"))
			rep, _ := run("continue")
			return rep
		}
		open := openChecks(resultFor(t, edit("a=fork2"), a).Checks)
		if len(open) == 0 {
			t.Fatal("expected an open flag on a")
		}
		run("accept", "--flag", open[0].ID, "--reason", "Update SyncMerge message")
		again := edit("a=fork3")
		if again.SyncMerge == was {
			t.Fatal("expected replay to write a new SyncMerge commit")
		}
		args := []string{"accept", "--reason", "Close carry a"}
		for _, c := range openChecks(resultFor(t, again, a).Checks) {
			args = append(args, "--flag", c.ID)
		}
		rep, code := run(args...)
		if code == 1 || rep.Repair != nil {
			t.Fatalf("carry a stayed open: %s %+v", rep.Reason, rep.Repair)
		}
		return rep
	}

	t.Run("plain next reclaims saved leftover after replay rewrites SyncMerge", func(t *testing.T) {
		t.Parallel()
		r, a, b := setup(t)
		r.json("sync", "--onto", "upstream", "--no-publish")
		opA, _ := r.json("next")
		r.write(filepath.Join(opA.Repair.Worktree, "f"), lines("a=up", "a=fork", "b=up"))
		r.json("continue")
		opB, _ := r.json("next")
		wtB := opB.Repair.Worktree
		r.write(filepath.Join(wtB, "f"), lines("a=up", "a=fork", "b=up", "b=fork"))
		// Finish b from inside wtB so close leaves wtB on disk.
		doneB, code := r.jsonIn(wtB, "continue")
		if (code != 0 && code != 3) || doneB.Repair != nil || !exists(wtB) {
			t.Fatalf("continue inside wtB: exit %d repair=%+v exists=%v", code, doneB.Repair, exists(wtB))
		}
		// Remove the marker file to simulate a leftover left by an older build.
		gitDir := r.git("-C", wtB, "rev-parse", "--path-format=absolute", "--git-dir")
		if err := os.Remove(filepath.Join(gitDir, "rebasebot-finished")); err != nil {
			t.Fatal(err)
		}

		// Commands run inside wtB leave it in place.
		afterA := replayA(t, r, a, doneB.SyncMerge, func(args ...string) (report.Report, int) { return r.jsonIn(wtB, args...) })
		if resB := resultFor(t, afterA, b); resB.Outcome != report.Pending {
			t.Fatalf("b is %s, want Pending after overlapping edit to a", resB.Outcome)
		}
		if !exists(wtB) {
			t.Fatal("wtB should still exist before next reclaims it")
		}

		// Plain next (without --reset) must reclaim wtB cleanly because its tree is already saved.
		reopened, code := r.json("next")
		if code != 0 || reopened.Repair == nil || reopened.Repair.Carry != b || reopened.Repair.Worktree != wtB {
			t.Fatalf("next over saved leftover after replay: exit %d reason=%q repair=%+v", code, reopened.Reason, reopened.Repair)
		}
		if refs := r.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"); refs != "" {
			t.Fatalf("reclaiming an already-saved leftover should not create a backup ref: %s", refs)
		}
	})

	t.Run("edit --reset reclaims dirty leftover after replay rewrites SyncMerge", func(t *testing.T) {
		t.Parallel()
		r, a, b := setup(t)
		r.json("sync", "--onto", "upstream", "--no-publish")
		opA, _ := r.json("next")
		r.write(filepath.Join(opA.Repair.Worktree, "f"), lines("a=up", "a=fork", "b=up"))
		r.json("continue")

		opB, _ := r.json("next")
		wtB := opB.Repair.Worktree
		r.write(filepath.Join(wtB, "f"), lines("a=up", "a=fork", "b=up", "b=fork"))
		r.write(filepath.Join(wtB, "notes.tmp"), lines("keep me in backup"))
		doneB, code := r.json("continue")
		if (code != 0 && code != 3) || doneB.Repair != nil || !exists(filepath.Join(wtB, "notes.tmp")) {
			t.Fatalf("continue with untracked file: exit %d repair=%+v", code, doneB.Repair)
		}

		replayA(t, r, a, doneB.SyncMerge, r.json)

		// Plain edit must refuse because notes.tmp is untracked.
		if refused, code := r.json("edit", b[:8]); code != 1 || !hasAction(refused.NextActions, "rebasebot edit "+b[:12]+" --reset") {
			t.Fatalf("plain edit over dirty leftover: exit %d actions=%+v", code, refused.NextActions)
		}

		reopened, code := r.json("edit", b[:8], "--reset")
		if code != 0 || reopened.Repair == nil || reopened.Repair.Carry != b || exists(filepath.Join(wtB, "notes.tmp")) {
			t.Fatalf("edit --reset after replay: exit %d reason=%q repair=%+v", code, reopened.Reason, reopened.Repair)
		}
		ref := r.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
		if ref == "" || r.git("show", ref+":notes.tmp") != "keep me in backup" {
			t.Fatalf("dirty leftover was not backed up: %q", ref)
		}
	})

	t.Run("next sweeps finished worktree left by inside-worktree continue", func(t *testing.T) {
		t.Parallel()
		r, _, b := setup(t)
		r.json("sync", "--onto", "upstream", "--no-publish")
		opA, _ := r.json("next")
		wtA := opA.Repair.Worktree
		r.write(filepath.Join(wtA, "f"), lines("a=up", "a=fork", "b=up"))
		// Finish a from inside wtA so wtA stays on disk with the finished marker.
		if _, code := r.jsonIn(wtA, "continue"); code > 3 || !exists(wtA) {
			t.Fatalf("continue inside wtA: exit %d exists=%v", code, exists(wtA))
		}
		opB, code := r.json("next")
		if code != 0 || opB.Repair == nil || opB.Repair.Carry != b {
			t.Fatalf("next from repo root: exit %d repair=%+v", code, opB.Repair)
		}
		if exists(wtA) {
			t.Fatalf("finished worktree %s was not swept when next ran outside it", wtA)
		}
	})
}

// A version staged in a finished repair worktree exists nowhere else. No
// command removes that worktree without a backup.
func TestFinishedWorktreeKeepsAStagedVersion(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	f.write(filepath.Join(wt, settings), settingsCorrect)
	if done, code := f.jsonIn(wt, "continue"); code != 0 || !exists(wt) {
		t.Fatalf("continue inside the worktree: exit %d (%s)", code, done.Reason)
	}
	blob := f.stage(wt, settings, lines("precious staged version"))
	f.write(filepath.Join(wt, settings), settingsCorrect)

	refused, code := f.json("next", f.first[:8])
	if code != 1 || !hasAction(refused.NextActions, "rebasebot next "+f.first[:12]+" --reset") {
		t.Errorf("next on the same carry: exit %d (%s) %+v", code, refused.Reason, refused.NextActions)
	}
	if rep, code := f.json("next", f.third[:8]); code != 0 {
		t.Fatalf("next on another carry: exit %d (%s)", code, rep.Reason)
	}
	if !exists(wt) || f.git("-C", wt, "rev-parse", ":"+settings) != blob {
		t.Fatal("the only copy of the staged version is gone")
	}
	if rep, code := f.json("next", f.first[:8], "--reset"); code != 0 {
		t.Fatalf("next --reset: exit %d (%s)", code, rep.Reason)
	}
	ref := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/")
	if got := f.git("rev-parse", ref+"^2:"+settings); got != blob {
		t.Errorf("backup %s^2 holds %s, want the staged version %s", ref, got, blob)
	}
}

// The index of a repair worktree still has the carry as next wrote it when
// the files on disk are saved. Nobody staged that, so a finished worktree
// is replaced without --reset.
func TestFinishedEditIsReopenedWithoutReset(t *testing.T) {
	t.Parallel()
	r, carry := prepFork(t, lines("strategy: replay"), map[string]string{"f.txt": lines("x")},
		map[string]string{"fork.txt": lines("fork")}, map[string]string{"u.txt": lines("u")})
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("edit", carry)
	wt := opened.Repair.Worktree
	r.write(filepath.Join(wt, "fork.txt"), lines("fork", "more"))
	inside := *r
	inside.dir = wt
	if done, code := settle(&inside, "more of the fork"); code != 0 || done.Repair != nil || !exists(wt) {
		t.Fatalf("continue inside the worktree: exit %d (%s) %+v", code, done.Reason, done.Repair)
	}
	again, code := r.json("edit", carry)
	if code != 0 || again.Repair == nil || again.Repair.Worktree != wt {
		t.Fatalf("edit again: exit %d (%s)", code, again.Reason)
	}
	if refs := r.git("for-each-ref", "refs/rebasebot/backup/"); refs != "" {
		t.Errorf("saved files got a backup: %s", refs)
	}
}
