package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// A repair can clear the last conflict and still fail a required test.
// Record the tested HEAD to distinguish a fresh run from a cached result.
func TestRequiredChecksFollowRepairsAndDrops(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	dir := t.TempDir()
	runs, allowed := filepath.Join(dir, "runs"), filepath.Join(dir, "allowed")
	command := fmt.Sprintf("git rev-parse HEAD >> %q && (test -f %q || (echo service-unavailable && exit 42))", runs, allowed)
	r.commit("base", map[string]string{settings: settingsBase, ".rebasebot.yaml": policyYAML(command)})
	r.git("branch", "upstream")
	carry := r.commit("Retry slow requests", map[string]string{settings: settingsCarry})
	r.git("checkout", "-q", "upstream")
	r.commit("Raise the timeout", map[string]string{settings: settingsUpstream})
	r.git("checkout", "-q", "main")

	if pending, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 2 || pending.Outcome != report.NeedsResolver {
		t.Fatalf("sync exit %d: %s", code, pending.Reason)
	}
	next, code := r.json("next")
	if code != 0 || next.Repair == nil || exists(runs) {
		t.Fatalf("next exit %d, repair %v, check ran %v", code, next.Repair, exists(runs))
	}
	r.write(filepath.Join(next.Repair.Worktree, settings), settingsCorrect)
	done := r.cli("continue")
	if done.code != 3 || !strings.Contains(done.stdout, "service-unavailable") || !strings.Contains(done.stdout, "rebasebot verify") {
		t.Fatalf("continue exit %d: %s %s", done.code, done.stdout, done.stderr)
	}
	saved, _ := r.json("report")
	cs := repoChecks(saved)
	if saved.Outcome != report.VerificationFailed || len(cs) != 1 || cs[0].Result != report.Fail || cs[0].ID == "" {
		t.Fatalf("saved outcome %s, checks %+v", saved.Outcome, cs)
	}
	if out := r.cli("accept", "--flag", cs[0].ID, "--reason", "ignore"); out.code != 1 {
		t.Fatalf("accepted a required failure: %+v", out)
	}
	for _, args := range [][]string{{"status"}, {"report"}, {"drop", carry, "--dry-run"}} {
		if out := r.cli(args...); out.code != 0 || !strings.Contains(out.stdout, "service-unavailable") {
			t.Fatalf("%v hid the failure: %+v", args, out)
		}
	}
	if got := r.read(runs); got != lines(saved.Head) {
		t.Fatalf("unexpected check executions: %q", got)
	}

	r.write(allowed, "ok")
	verified, code := r.json("verify")
	if code != 0 || verified.Head != saved.Head || verified.Outcome != report.Ready {
		t.Fatalf("verify exit %d: %s", code, verified.Reason)
	}
	dropped, code := r.json("drop", carry, "--reason", "retry elsewhere")
	if code != 0 || dropped.Head == saved.Head {
		t.Fatalf("drop exit %d: %s", code, dropped.Reason)
	}
	restored, code := r.json("drop", "--undo", carry)
	if code != 0 || restored.FinalTree != saved.FinalTree {
		t.Fatalf("undo exit %d: %s", code, restored.Reason)
	}
	if got := r.read(runs); got != lines(saved.Head, verified.Head, dropped.Head, restored.Head) {
		t.Fatalf("wrong sequence of tested commits: %q", got)
	}
}

func TestInterruptDuringRepairKeepsTheLastSavedHead(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	command := fmt.Sprintf("if test ! -f %q; then touch %q; sleep 60; fi", marker, marker)
	r, _ := conflictingFork(t, map[string]string{".rebasebot.yaml": policyYAML(command)})
	before, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 {
		t.Fatalf("sync exit %d: %s", code, before.Reason)
	}
	next, code := r.json("next")
	if code != 0 || next.Repair == nil {
		t.Fatalf("next exit %d: %s", code, next.Reason)
	}
	edit := filepath.Join(next.Repair.Worktree, "x")
	r.write(edit, lines("fork", "upstream"))
	cmd := exec.Command(binary, "continue")
	cmd.Dir, cmd.Env = r.dir, r.env()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); !exists(marker); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatal("repair never reached the check")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("interrupted continue: %v", err)
	}
	if head := r.git("rev-parse", before.Session.Ref); head != before.Head {
		t.Fatalf("an interrupted check moved the saved head from %s to %s", before.Head, head)
	}
	if v, code := r.json("verify"); code != 2 || v.Head != before.Head || v.Repair == nil || r.read(edit) != lines("fork", "upstream") {
		t.Fatalf("cannot resume after the interrupt: exit %d, %s", code, v.Reason)
	}
	if retry, code := r.json("continue"); code == 1 || code == 2 || retry.Head == before.Head || repoChecks(retry)[0].Result != report.Pass {
		t.Fatalf("retry exit %d: %s", code, retry.Reason)
	}
	if refs := r.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/in-progress/"); refs != "" {
		t.Fatalf("temporary refs remain: %s", refs)
	}
}
