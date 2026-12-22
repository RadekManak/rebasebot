//go:build unix

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// lockWait is how long a command waits for another one to finish.
var lockWait = 2 * time.Minute

// lockSessions serializes commands that change sessions in this
// repository and settles what an interrupted one left behind. The kernel
// drops the lock when the process ends, so a crash never leaves it held.
func lockSessions(g git.Repo) (func(), error) {
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(root, ".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			unlock := func() { f.Close() }
			if err := settle(g, root); err != nil {
				unlock()
				return nil, err
			}
			return unlock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("another rebasebot command is changing sessions in this repository (lock %s); wait for it and rerun: %w", path, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
