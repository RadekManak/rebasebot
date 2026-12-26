package engine_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/engine"
)

// Two systems share a checkout, and only one of them has file locks there,
// as a host and its container may. A drop that succeeds must stay.
func TestLockIsOneForEverySystem(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	r := must(t, dir, "sync")
	var ps []process
	for i, res := range r.Results {
		ps = append(ps, start(t, dir, []string{childLocks + "=" + []string{"flock", "file", "nolinks"}[i%3]}, "drop", res.Carry.SHA))
	}
	done := 0
	for _, p := range ps {
		if err := p.Wait(); err != nil {
			t.Errorf("a drop: %v: %s", err, p.out)
		} else {
			done++
		}
	}
	got, err := engine.LoadReport(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Decisions) != done {
		t.Errorf("%d drops succeeded, and the session holds %d", done, len(got.Decisions))
	}
}

// lockFiles lists the lock file of dir and what commands put beside it.
func lockFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, ".git/rebasebot"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".lock.held") {
			names = append(names, e.Name())
		}
	}
	return names
}

// A command can be killed at any point while it takes the lock.
func TestLockOfACommandKilledAsItTakesIt(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	must(t, dir, "sync")
	lock := filepath.Join(dir, ".git/rebasebot/.lock.held")
	for try := range 24 {
		p := start(t, dir, []string{childLocks + "=flock"}, "verify")
		for deadline := time.Now().Add(20 * time.Second); !exists(lock) && time.Now().Before(deadline); {
			if try%4 == 0 && len(lockFiles(t, dir)) > 0 {
				break
			}
		}
		p.Process.Kill()
		p.Wait()
		left := lockFiles(t, dir)
		if len(left) == 0 {
			t.Errorf("kill %d came too late to show anything", try)
		}
		if b, err := os.ReadFile(lock); err == nil && len(b) == 0 {
			t.Errorf("kill %d left a lock file without an owner", try)
		}
		// A git that the killed command was about to run holds the lock until
		// it starts, which takes a while on a busy machine.
		next := start(t, dir, []string{childLocks + "=flock", childWait + "=20s"}, "verify")
		if err := next.Wait(); err != nil {
			t.Fatalf("after kill %d, which left %q, the next command: %v %s", try, left, err, next.out)
		}
		if left := lockFiles(t, dir); len(left) > 0 {
			t.Errorf("the command after kill %d left %q", try, left)
		}
	}
}

// Another build creates the lock file before it writes its name there, so a
// kill leaves it empty. A command with the file lock takes that file over,
// but not from an owner that is only slow.
func TestLockFileWithoutAnOwner(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	must(t, dir, "sync")
	lock := filepath.Join(dir, ".git/rebasebot/.lock.held")
	empty := func() { writeFile(t, lock, "") }
	empty()
	p := start(t, dir, []string{childLocks + "=file", childWait + "=300ms"}, "verify")
	if err := p.Wait(); err == nil || !strings.Contains(p.out.String(), "if that process is gone, delete "+lock) {
		t.Errorf("without file locks: %v %s", err, p.out)
	}
	p = start(t, dir, []string{childLocks + "=flock", childWait + "=300ms"}, "verify")
	if err := p.Wait(); err != nil {
		t.Errorf("with the file lock: %v %s", err, p.out)
	}
	if left := lockFiles(t, dir); len(left) > 0 {
		t.Errorf("left %q", left)
	}

	empty()
	p = start(t, dir, []string{childLocks + "=flock", childWait + "=24s"}, "verify")
	time.Sleep(500 * time.Millisecond)
	if b, err := os.ReadFile(lock); err != nil || len(b) > 0 {
		t.Errorf("half a second after its owner created the lock file, it holds %q: %v", b, err)
	}
	const slow = "process 1 on another-host since 2026-01-02T03:04:05Z\n"
	writeFile(t, lock, slow)
	time.Sleep(3 * time.Second)
	if b, err := os.ReadFile(lock); err != nil || string(b) != slow {
		t.Errorf("the lock of a slow owner holds %q: %v", b, err)
	}
	if got := lockFiles(t, dir); !slices.Equal(got, []string{".lock.held"}) {
		t.Errorf("beside a slow owner: %q", got)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Errorf("once the slow owner is done: %v %s", err, p.out)
	}
}
