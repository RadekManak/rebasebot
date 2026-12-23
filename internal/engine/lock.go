package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// lockWait is how long a command waits for another one to finish.
var lockWait = 2 * time.Minute

var (
	// errHeld is flock's answer while another process holds the lock.
	errHeld = errors.New("held by another process")
	// errNoLocks is its answer where the platform or the file system has
	// no file locks.
	errNoLocks = errors.New("no file locks here")
)

// link creates a hard link.
var link = os.Link

// lockSessions serializes commands that change sessions in this
// repository and settles what an interrupted one left behind.
func lockSessions(g git.Repo) (func(), error) {
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	unlock, err := takeLock(filepath.Join(root, ".lock"))
	if err != nil {
		return nil, err
	}
	if err := settle(g, root); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// takeLock waits for the lock on path. A checkout can be shared between a
// system with file locks and one without, as a host and its container may,
// so every command creates a file beside path that both can see. One with a
// file lock takes that first. The kernel drops it when the process ends, so
// a crash there never leaves the lock held.
func takeLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot lock the sessions of this repository: %w", err)
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := flock(f)
		switch {
		case err == nil:
			unlock, err := createLock(path+".held", deadline, true)
			if err != nil {
				f.Close()
				return nil, err
			}
			return func() { unlock(); f.Close() }, nil
		case errors.Is(err, errNoLocks):
			f.Close()
			return createLock(path+".held", deadline, false)
		case !errors.Is(err, errHeld):
			f.Close()
			return nil, fmt.Errorf("cannot lock %s: %w", path, err)
		case time.Now().After(deadline):
			f.Close()
			return nil, fmt.Errorf("another rebasebot command is changing sessions in this repository (lock %s); wait for it and rerun", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// withFileLock ends the lock file of a process that has the file lock too.
const withFileLock = "It also has the file lock on .lock. Whoever gets that next replaces this file.\n"

// createLock takes the lock by creating path, which fails while another
// process has it. A killed command leaves the file behind. With the file
// lock, fileLock, a file that its owner created with it is stale, and this
// process takes it over. The owner of any other file may run on another host
// or in another container, where this one cannot see it, so the error names
// the owner and leaves the file to a person.
//
// Some builds create the file first and write the owner after that. An empty
// file is either from one of those that was killed in between, or from one
// without the file lock that is about to write. So this process takes it
// over once it stayed empty for far longer than that takes.
func createLock(path string, deadline time.Time, fileLock bool) (func(), error) {
	host, _ := os.Hostname()
	owner := fmt.Sprintf("process %d on %s since %s\n", os.Getpid(), host, time.Now().UTC().Format(time.RFC3339Nano))
	if fileLock {
		owner += withFileLock
	}
	locked := func() (func(), error) {
		removeUnusedLocks(path)
		return func() {
			if b, _ := os.ReadFile(path); string(b) == owner {
				os.Remove(path)
			}
		}, nil
	}
	var emptySince time.Time
	for {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			if err = createOwned(path, owner); err == nil {
				return locked()
			}
			if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("cannot lock the sessions of this repository: %w", err)
			}
			// A network file system can create the file and still say that
			// it was there, so look at whose it is.
			b, err = os.ReadFile(path)
		}
		switch {
		case err == nil && string(b) == owner:
			return locked()
		case err != nil || len(b) > 0:
			emptySince = time.Time{}
		case emptySince.IsZero():
			emptySince = time.Now()
		}
		if fileLock && (strings.HasSuffix(string(b), withFileLock) || !emptySince.IsZero() && time.Since(emptySince) > lockWait/12) {
			// One rename, so that the lock is never free in between.
			if err := replaceOwned(path, owner); err == nil {
				return locked()
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("cannot lock the sessions of this repository: %w", err)
			}
		}
		if time.Now().After(deadline) {
			who, _, _ := strings.Cut(string(b), "\n")
			if who == "" {
				who = "it has not written its name into " + path
			}
			return nil, fmt.Errorf("another rebasebot command is changing sessions in this repository: %s; wait for it and rerun. A killed command can leave its lock behind, so if that process is gone, delete %s", who, path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// createOwned creates path with owner in it, in one step, so that a command
// killed at any point leaves no file that does not name its owner. It fails
// if path exists. A file system without hard links needs two steps.
func createOwned(path, owner string) error {
	tmp, err := writeUnused(path, owner)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	err = link(tmp, path)
	if err == nil || errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(owner)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// replaceOwned puts a file with owner in it in the place of path.
func replaceOwned(path, owner string) error {
	tmp, err := writeUnused(path, owner)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// writeUnused writes owner to a file beside path that no other process uses.
func writeUnused(path, owner string) (string, error) {
	tmp := fmt.Sprintf("%s.%d-%d", path, os.Getpid(), time.Now().UnixNano())
	err := os.WriteFile(tmp, []byte(owner), 0o644)
	if err != nil {
		os.Remove(tmp)
	}
	return tmp, err
}

// removeUnusedLocks removes what killed commands left beside the lock file.
// A command that waits for the lock may lose its own file to that, and then
// writes another.
func removeUnusedLocks(path string) {
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(path)+".") {
			os.Remove(filepath.Join(filepath.Dir(path), e.Name()))
		}
	}
}
