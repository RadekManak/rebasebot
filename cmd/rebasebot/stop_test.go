package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// sessionCount counts saved session records.
func (r *repo) sessionCount() int {
	r.t.Helper()
	ms, _ := filepath.Glob(filepath.Join(r.dir, ".git", "rebasebot", "*", "report.json"))
	return len(ms)
}

// --stop-at all opens each carry in turn. A clean carry kept as replayed
// records nothing, a conflict is saved and verified as usual, and the
// last continue ends the stop. The main checkout never changes.
func TestStopAtAllStepsThroughEveryCarry(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	before := f.snapshot()

	rep, code := f.json("replay", "--onto", "upstream", "--stop-at", "all")
	if code != 2 || rep.Stop == nil || rep.Stop.Mode != report.StopAll || rep.Stop.At != f.first || rep.Repair == nil || rep.Repair.Carry != f.first {
		t.Fatalf("exit %d stop %+v repair %+v", code, rep.Stop, rep.Repair)
	}
	if rep.Focus == nil || rep.Focus.Carry != f.first || rep.NextActions[0].Command != "rebasebot continue" {
		t.Fatalf("focus %+v actions %v", rep.Focus, rep.NextActions)
	}
	if !strings.Contains(strings.Join(rep.Summary, "\n"), "The replay stopped here (--stop-at all). The 2 commits after it") {
		t.Fatalf("summary %q", rep.Summary)
	}
	f.write(filepath.Join(rep.Repair.Worktree, settings), settingsCorrect)
	rep, code = f.json("continue")
	if code != 2 || rep.Stop == nil || rep.Stop.At != f.second || rep.Repair != nil || len(rep.Decisions) != 1 {
		t.Fatalf("continue after the conflict: exit %d (%s) stop %+v repair %+v", code, rep.Reason, rep.Stop, rep.Repair)
	}
	if rep.NextActions[0].Command != "rebasebot next" || !strings.Contains(rep.Reason, "stopped at "+f.second[:12]) {
		t.Fatalf("actions %v reason %q", rep.NextActions, rep.Reason)
	}
	status, _ := f.json("status")
	if !strings.Contains(strings.Join(status.Summary, "\n"), "stopped at commit 2 of 3") || status.NextActions[0].Command != "rebasebot next" {
		t.Fatalf("status summary %q actions %v", status.Summary, status.NextActions)
	}

	for _, want := range []string{f.second, f.third} {
		opened, opencode := f.json("next")
		if opencode != 0 || opened.Repair == nil || opened.Repair.Carry != want {
			t.Fatalf("next: exit %d repair %+v, want %s", opencode, opened.Repair, want)
		}
		if !strings.Contains(opened.NextActions[0].Description, "keep it as replayed") {
			t.Fatalf("clean stop actions %v", opened.NextActions)
		}
		rep, code = f.json("continue")
		if rep.Repair != nil || len(rep.Decisions) != 1 || !strings.HasPrefix(rep.Summary[0], "Kept "+want[:12]) {
			t.Fatalf("continue at %s: exit %d (%s) repair %+v decisions %d summary %q", want, code, rep.Reason, rep.Repair, len(rep.Decisions), rep.Summary)
		}
		if _, err := os.Stat(opened.Repair.Worktree); !os.IsNotExist(err) {
			t.Fatalf("stepping left %s", opened.Repair.Worktree)
		}
	}
	if code != 0 || rep.Stop != nil || rep.Outcome != report.Ready {
		t.Fatalf("after the last stop: exit %d stop %+v outcome %s (%s)", code, rep.Stop, rep.Outcome, rep.Reason)
	}
	if f.snapshot() != before {
		t.Fatal("stepping changed the main checkout")
	}
	if saved, _ := f.json("report"); saved.Stop != nil {
		t.Fatalf("the saved session still stops at %+v", saved.Stop)
	}
}

// --stop-at conflicts opens the first conflict and stops nowhere else.
// Without a conflict it replays to the end, as replay does.
func TestStopAtConflicts(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	text := f.cli("replay", "--onto", "upstream", "--stop-at", "conflicts")
	if text.code != 2 || !strings.Contains(text.stdout, "The replay stopped here (--stop-at conflicts).") || !strings.Contains(text.stdout, "first side is upstream") && !strings.Contains(text.stdout, "Edit ") {
		t.Fatalf("exit %d:\n%s", text.code, text.stdout)
	}
	rep, _ := f.json("status")
	if rep.Stop == nil || rep.Stop.At != f.first || rep.Repair == nil || rep.Repair.Carry != f.first {
		t.Fatalf("stop %+v repair %+v", rep.Stop, rep.Repair)
	}
	f.write(filepath.Join(rep.Repair.Worktree, settings), settingsCorrect)
	rep, code := f.json("continue")
	if code != 0 || rep.Stop != nil || rep.Outcome != report.Ready {
		t.Fatalf("after the only conflict: exit %d stop %+v (%s)", code, rep.Stop, rep.Reason)
	}

	clean := newRepo(t)
	clean.commit("base", map[string]string{"x": lines("base")})
	clean.git("branch", "upstream")
	clean.commit("carry", map[string]string{"y": lines("fork")})
	clean.git("checkout", "-q", "upstream")
	clean.commit("upstream", map[string]string{"z": lines("up")})
	clean.git("checkout", "-q", "main")
	rep, code = clean.json("replay", "--onto", "upstream", "--stop-at", "conflicts")
	if code != 0 || rep.Stop != nil || rep.Repair != nil || !strings.Contains(strings.Join(rep.Summary, " "), "No carry conflicts") {
		t.Fatalf("clean replay: exit %d stop %+v repair %+v summary %q", code, rep.Stop, rep.Repair, rep.Summary)
	}
}

// --stop-at <carry> opens that carry, even a clean one after a conflict,
// and a drop there ends the stop. A prefix that names no carry, or too
// few characters, is refused before anything is replayed or saved.
func TestStopAtACarry(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	for _, bad := range []string{"ffffffff", "ab"} {
		got, code := f.json("replay", "--onto", "upstream", "--stop-at", bad)
		if code != 1 || got.Outcome != report.Error || f.sessionCount() != 0 {
			t.Fatalf("--stop-at %s: exit %d (%s), %d sessions", bad, code, got.Reason, f.sessionCount())
		}
		if bad == "ffffffff" && len(got.NextActions) != 3 {
			t.Fatalf("an unknown carry must list the candidates: %v", got.NextActions)
		}
	}
	excl, code := f.json("replay", "--onto", "upstream", "--stop-at", f.third[:8], "--exclude-commits", f.third[:8], "--reason", "gone")
	if code != 1 || !strings.Contains(excl.Reason, "omits") || f.sessionCount() != 0 {
		t.Fatalf("stop at an excluded carry: exit %d (%s)", code, excl.Reason)
	}

	rep, code := f.json("replay", "--onto", "upstream", "--stop-at", f.third[:8])
	if code != 2 || rep.Stop == nil || rep.Stop.Mode != report.StopCarry || rep.Stop.Target != f.third || rep.Stop.At != f.third || rep.Repair == nil || rep.Repair.Carry != f.third {
		t.Fatalf("exit %d stop %+v repair %+v", code, rep.Stop, rep.Repair)
	}
	if !strings.Contains(strings.Join(rep.Summary, " "), "It is the last commit.") {
		t.Fatalf("summary %q", rep.Summary)
	}
	rep, code = f.json("drop", "--reason", "Upstream has it")
	if code != 2 || rep.Stop != nil || rep.NextActions[0].Command != "rebasebot next" || rep.NextActions[0].Description == "" {
		t.Fatalf("drop at the stop: exit %d stop %+v actions %v", code, rep.Stop, rep.NextActions)
	}
	// The stop is gone, so next goes to the first conflict.
	if opened, _ := f.json("next"); opened.Repair == nil || opened.Repair.Carry != f.first {
		t.Fatalf("next after the stop opened %+v", opened.Repair)
	}
}

// Plain replay never stops or opens a worktree, and rerunning it ends a
// stopped replay of the same inputs while keeping its decisions and open
// repair. The suggested command does exactly that.
func TestReplayWithoutStopAtIsUnchanged(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	rep, code := f.json("replay", "--onto", "upstream")
	if code != 2 || rep.Stop != nil || rep.Repair != nil || rep.NextActions[0].Command != "rebasebot next" {
		t.Fatalf("plain replay: exit %d stop %+v repair %+v", code, rep.Stop, rep.Repair)
	}
	if _, err := os.Stat(filepath.Join(f.dir, ".rebasebot")); !os.IsNotExist(err) {
		t.Fatal("plain replay opened a worktree")
	}

	rep, _ = f.json("replay", "--onto", "upstream", "--stop-at", "all")
	f.write(filepath.Join(rep.Repair.Worktree, settings), settingsCorrect)
	rep, _ = f.json("continue")
	finish := ""
	for _, a := range rep.NextActions {
		if strings.Contains(a.Command, "rebasebot replay --onto upstream") {
			finish = a.Command
		}
	}
	if finish == "" || rep.Stop == nil {
		t.Fatalf("no finish command in %v", rep.NextActions)
	}
	if out := f.sh(finish + " --json"); out.code != 0 {
		t.Fatalf("%q: exit %d\n%s", finish, out.code, out.stderr)
	}
	done, code := f.json("report")
	if code != 0 || done.Stop != nil || done.Outcome != report.Ready || len(done.Decisions) != 1 || done.Session.ID != rep.Session.ID {
		t.Fatalf("after finishing: stop %+v outcome %s decisions %d", done.Stop, done.Outcome, len(done.Decisions))
	}

	got, code := f.json("replay", "--sync", "HEAD", "--stop-at", "all")
	if code != 1 || !strings.Contains(got.Reason, "--stop-at") {
		t.Fatalf("--sync with --stop-at: exit %d (%s)", code, got.Reason)
	}
}

// A stopped replay whose carry cannot open, because another repair holds
// unsaved edits, still saves the replay and says what to do.
func TestStopAtKeepsUnsavedEditsElsewhere(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("replay", "--onto", "upstream")
	opened, _ := f.json("next")
	f.write(filepath.Join(opened.Repair.Worktree, settings), lines("half done"))
	rep, code := f.json("replay", "--onto", "upstream", "--stop-at", f.third[:8])
	if code != 2 || rep.Stop == nil || rep.Stop.At != f.third || rep.Repair == nil || rep.Repair.Carry != f.first {
		t.Fatalf("exit %d stop %+v repair %+v", code, rep.Stop, rep.Repair)
	}
	if !strings.Contains(strings.Join(rep.Summary, " "), "but it was not opened") || rep.NextActions[0].Command != "rebasebot continue" {
		t.Fatalf("summary %q actions %v", rep.Summary, rep.NextActions)
	}
	if f.read(filepath.Join(opened.Repair.Worktree, settings)) != lines("half done") {
		t.Fatal("the unsaved edit was lost")
	}
}

// stopFork has a repository check that records each run, and two clean
// carries.
func stopFork(t *testing.T) (r *repo, runs, one, two string) {
	r = newRepo(t)
	runs = filepath.Join(t.TempDir(), "runs")
	r.commit("base", map[string]string{"x": lines("x"), ".rebasebot.yaml": policyYAML(fmt.Sprintf("git rev-parse HEAD >> %q", runs))})
	r.git("branch", "upstream")
	one = r.commit("Add one", map[string]string{"one": lines("one")})
	two = r.commit("Add two", map[string]string{"two": lines("two")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"up": lines("up")})
	r.git("checkout", "-q", "main")
	return r, runs, one, two
}

// Repository checks never run on the provisional candidate of a stopped
// replay, from continue or verify. They run once, against the finished
// candidate, when the last stop is passed.
func TestStopAtDefersRepositoryChecks(t *testing.T) {
	t.Parallel()
	r, runs, one, two := stopFork(t)
	rep, code := r.json("replay", "--onto", "upstream", "--stop-at", "all")
	if code != 2 || rep.Stop == nil || rep.Stop.At != one || rep.Repair == nil {
		t.Fatalf("replay exit %d stop %+v", code, rep.Stop)
	}
	r.write(filepath.Join(rep.Repair.Worktree, "one"), lines("one", "more"))
	rep, code = r.json("continue")
	if code != 2 || rep.Stop == nil || rep.Stop.At != one || exists(runs) {
		t.Fatalf("continue exit %d (%s) stop %+v, check ran %v", code, rep.Reason, rep.Stop, exists(runs))
	}
	if rep.Repair != nil {
		args := []string{"accept"}
		for _, c := range resultFor(t, rep, one).Checks {
			if c.Open() {
				args = append(args, "--flag", c.ID)
			}
		}
		if out := r.cli(append(args, "--reason", "one needs more")...); len(args) == 1 || out.code != 2 {
			t.Fatalf("%v exit %d\n%s", args, out.code, out.stderr)
		}
		rep, code = r.json("report")
	}
	if rep.Stop == nil || rep.Stop.At != two || rep.Repair != nil {
		t.Fatalf("after the first stop: exit %d (%s) stop %+v repair %+v", code, rep.Reason, rep.Stop, rep.Repair)
	}
	if exists(runs) {
		t.Fatalf("a repository check ran while the replay was stopped at %s", two[:12])
	}
	cs := repoChecks(rep)
	if len(cs) != 1 || cs[0].Kind != "not-run" || !strings.Contains(cs[0].Evidence, "stopped for review (--stop-at all)") {
		t.Fatalf("checks while stopped %+v", cs)
	}
	if v, code := r.json("verify"); code != 2 || v.Stop == nil || exists(runs) {
		t.Fatalf("verify while stopped: exit %d (%s), check ran %v", code, v.Reason, exists(runs))
	}

	if opened, code := r.json("next"); code != 0 || opened.Repair == nil || opened.Repair.Carry != two {
		t.Fatalf("next exit %d repair %+v", code, opened.Repair)
	}
	rep, code = r.json("continue")
	if code != 0 || rep.Stop != nil || rep.Outcome != report.Ready {
		t.Fatalf("after the last stop: exit %d (%s) stop %+v", code, rep.Reason, rep.Stop)
	}
	if got := r.read(runs); got != lines(rep.Head) {
		t.Fatalf("check runs %q, want one on %s", got, rep.Head)
	}
	if cs := repoChecks(rep); len(cs) != 1 || cs[0].Kind != "passed" {
		t.Fatalf("checks after the stop %+v", cs)
	}
}

// Dropping the carry a replay stops at ends the stop, and the checks then
// run on the candidate without it.
func TestStopAtDropRunsChecksOnceFinished(t *testing.T) {
	t.Parallel()
	r, runs, _, two := stopFork(t)
	if rep, code := r.json("replay", "--onto", "upstream", "--stop-at", two[:8]); code != 2 || rep.Stop == nil || rep.Stop.At != two {
		t.Fatalf("replay exit %d stop %+v", code, rep.Stop)
	}
	rep, code := r.json("drop", two[:8], "--reason", "not needed")
	if code != 0 || rep.Stop != nil || rep.Outcome != report.Ready {
		t.Fatalf("drop exit %d (%s) stop %+v", code, rep.Reason, rep.Stop)
	}
	if got := r.read(runs); got != lines(rep.Head) {
		t.Fatalf("check runs %q, want one on %s", got, rep.Head)
	}
}

// Accepting the last flag on the stopped carry advances the stop even when
// another carry's repair worktree is open, without stepping past or closing
// that other carry.
func TestStopAtAcceptAdvancesWhenAnotherRepairIsOpen(t *testing.T) {
	t.Parallel()
	r, runs, one, two := stopFork(t)
	rep, code := r.json("replay", "--onto", "upstream", "--stop-at", "all")
	if code != 2 || rep.Stop == nil || rep.Stop.At != one || rep.Repair == nil {
		t.Fatalf("replay exit %d stop %+v", code, rep.Stop)
	}
	r.write(filepath.Join(rep.Repair.Worktree, "one"), lines("one", "more"))
	rep, code = r.json("continue")
	if code != 2 || rep.Stop == nil || rep.Stop.At != one {
		t.Fatalf("continue exit %d stop %+v", code, rep.Stop)
	}
	var flags []string
	for _, c := range resultFor(t, rep, one).Checks {
		if c.Open() {
			flags = append(flags, "--flag", c.ID)
		}
	}
	if len(flags) == 0 {
		t.Fatal("expected an open flag on carry one")
	}
	if switched, code := r.json("next", two[:8], "--reset"); code != 0 || switched.Repair == nil || switched.Repair.Carry != two {
		t.Fatalf("next two exit %d repair %+v", code, switched.Repair)
	}
	args := append([]string{"accept"}, flags...)
	args = append(args, "--reason", "one needs more")
	rep, code = r.json(args...)
	if code != 2 || rep.Stop == nil || rep.Stop.At != two {
		t.Fatalf("accept exit %d (%s) stop %+v, want stop at %s", code, rep.Reason, rep.Stop, two[:12])
	}
	if rep.Repair == nil || rep.Repair.Carry != two || !exists(rep.Repair.Worktree) {
		t.Fatalf("carry two repair worktree should stay open: %+v", rep.Repair)
	}
	if exists(runs) {
		t.Fatalf("repository checks ran while still stopped at %s", two[:12])
	}
	rep, code = r.json("continue")
	if code != 0 || rep.Stop != nil || rep.Outcome != report.Ready {
		t.Fatalf("continue on carry two: exit %d (%s) stop %+v", code, rep.Reason, rep.Stop)
	}
	if got := r.read(runs); got != lines(rep.Head) {
		t.Fatalf("check runs %q, want one on %s", got, rep.Head)
	}
}
