package engine

import (
	"os"
	"time"
)

// OnWrite calls f before each change to a session's files.
func OnWrite(f func(path string)) { beforeWrite = f }

// NoFileLocks makes this process see a file system without file locks.
func NoFileLocks() { flock = func(*os.File) error { return errNoLocks } }

// WaitForLock sets how long a command waits for another one.
func WaitForLock(d time.Duration) { lockWait = d }
