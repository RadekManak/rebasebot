package engine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

const (
	// childLocks set to "file" gives a child no file locks, and "nolinks"
	// no hard links either.
	childLocks = "REBASEBOT_TEST_LOCKS"
	// childWait is how long a child waits for another command.
	childWait = "REBASEBOT_TEST_LOCK_WAIT"
	// childPause names a file that a child creates before its first session
	// write. It goes on once the file is gone.
	childPause = "REBASEBOT_TEST_PAUSE"
)

func lockAsAsked() {
	switch os.Getenv(childLocks) {
	case "nolinks":
		engine.NoHardLinks()
		fallthrough
	case "file":
		engine.NoFileLocks()
	}
	if d, err := time.ParseDuration(os.Getenv(childWait)); err == nil {
		engine.WaitForLock(d)
	}
}

func pauseWrites() func(string) {
	at := os.Getenv(childPause)
	return func(string) {
		if at == "" {
			return
		}
		if err := os.WriteFile(at, nil, 0o644); err != nil {
			panic(err)
		}
		for exists(at) {
			time.Sleep(5 * time.Millisecond)
		}
		at = ""
	}
}

// reach waits until p stops before its first session write.
func (p process) reach(t *testing.T, pause string) {
	t.Helper()
	t.Cleanup(func() { p.Process.Kill() })
	for deadline := time.Now().Add(time.Minute); !exists(pause); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command never saved a session")
		}
	}
}

// eachLock runs f with file locks and with the lock file that stands in
// for them.
func eachLock(t *testing.T, f func(t *testing.T, env string)) {
	t.Parallel()
	for _, kind := range []string{"flock", "file"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f(t, childLocks+"="+kind)
		})
	}
}

func TestCommandsAtOnceKeepEveryDecision(t *testing.T) {
	eachLock(t, func(t *testing.T, env string) {
		dir := crashFork(t)
		r := must(t, dir, "sync")
		var ps []process
		for _, res := range r.Results {
			ps = append(ps, start(t, dir, []string{env}, "drop", res.Carry.SHA), start(t, dir, []string{env}, "verify"))
		}
		for _, p := range ps {
			if err := p.Wait(); err != nil {
				t.Errorf("%v: %s", err, p.out)
			}
		}
		got := must(t, dir, "verify")
		for _, res := range got.Results {
			if res.Outcome != report.Dropped {
				t.Errorf("%s is %s", res.Carry.Subject, res.Outcome)
			}
		}
		if len(got.Decisions) != len(r.Results) || inProgress(t, dir) != "" {
			t.Errorf("%d decisions, want %d; left %q", len(got.Decisions), len(r.Results), inProgress(t, dir))
		}
	})
}

func TestCommandWaitsForARunningOne(t *testing.T) {
	eachLock(t, func(t *testing.T, env string) {
		dir := crashFork(t)
		saved := must(t, dir, "sync")
		pause := filepath.Join(t.TempDir(), "pause")
		p := start(t, dir, []string{env, childPause + "=" + pause}, "drop", saved.Results[0].Carry.SHA)
		p.reach(t, pause)
		held := inProgress(t, dir)
		if held == "" {
			t.Fatal("no staging ref holds the new commits before the save")
		}
		for _, args := range [][]string{{"sync"}, {"verify"}, {"next"}} {
			second := start(t, dir, []string{env, childWait + "=100ms"}, args...)
			if err := second.Wait(); err == nil || !strings.Contains(second.out.String(), "another rebasebot command is changing sessions in this repository") {
				t.Errorf("%q beside a running command: %v %s", args, err, second.out)
			}
		}
		if now := inProgress(t, dir); now != held {
			t.Errorf("the refs of the running command changed from\n%s\nto\n%s", held, now)
		}
		if got, err := engine.LoadReport(dir, ""); err != nil || digest(got) != digest(saved) {
			t.Errorf("reading beside a running command: %v", err)
		}
		if err := os.Remove(pause); err != nil {
			t.Fatal(err)
		}
		if err := p.Wait(); err != nil {
			t.Errorf("the first command: %v %s", err, p.out)
		}
		if got := must(t, dir, "verify"); len(got.Decisions) != 1 {
			t.Errorf("%d decisions, want 1", len(got.Decisions))
		}
	})
}

func TestLockOfAKilledCommand(t *testing.T) {
	eachLock(t, func(t *testing.T, env string) {
		dir := crashFork(t)
		pause := filepath.Join(t.TempDir(), "pause")
		p := start(t, dir, []string{env, childPause + "=" + pause}, "sync")
		p.reach(t, pause)
		p.Process.Kill()
		p.Wait()
		next := func(env string) (string, error) {
			second := start(t, dir, []string{env, childWait + "=100ms"}, "sync")
			err := second.Wait()
			return second.out.String(), err
		}
		// A system without file locks cannot tell that the owner is gone. One
		// with them can, if the owner had one.
		lock := filepath.Join(dir, ".git/rebasebot/.lock.held")
		out, err := next(childLocks + "=file")
		if err == nil || !strings.Contains(out, "if that process is gone, delete "+lock) {
			t.Fatalf("with the lock of a killed command: %v %s", err, out)
		}
		if out, err = next(childLocks + "=flock"); strings.HasSuffix(env, "=file") {
			if err == nil || !strings.Contains(out, "if that process is gone, delete "+lock) {
				t.Fatalf("with the lock file of a killed command: %v %s", err, out)
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			out, err = next(env)
		}
		if err != nil {
			t.Errorf("after a killed command: %v %s", err, out)
		}
		if out, err := next(childLocks + "=file"); err != nil {
			t.Errorf("once the lock is free again: %v %s", err, out)
		}
		if inProgress(t, dir) != "" {
			t.Errorf("left %s", inProgress(t, dir))
		}
	})
}

func TestContinueKeepsWorktreeEditedBeforeSave(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	must(t, dir, "sync")
	next := must(t, dir, "next")
	if next.Repair == nil {
		t.Fatal("next did not open a repair worktree")
	}
	wt := next.Repair.Worktree
	// Resolve the conflict on a.txt cleanly so continue finishes the repair and runs close().
	write(t, next, map[int]string{5: "upstream five\nfork five"})

	pause := filepath.Join(t.TempDir(), "pause")
	p := start(t, dir, []string{childPause + "=" + pause}, "continue")
	p.reach(t, pause)
	// While continue is paused before saving, write a new untracked note into the worktree.
	note := filepath.Join(wt, "added-during-continue.txt")
	if err := os.WriteFile(note, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("continue: %v\n%s", err, p.out)
	}
	got, err := engine.LoadReport(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Repair != nil {
		t.Fatalf("expected continue to finish the repair and run close, still open: %+v", got.Repair)
	}
	if _, err := os.Stat(note); err != nil {
		t.Fatalf("continue deleted worktree with edits made during verification: %v", err)
	}
}
