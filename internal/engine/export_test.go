package engine

import (
	"errors"
	"os"
	"time"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// CheckRun is the check that publishing r would post on its head.
func CheckRun(r *report.Report) forge.CheckRun { return checkRun(r, r.Head, "") }

// OnWrite calls f before each change to a session's files.
func OnWrite(f func(path string)) { beforeWrite = f }

// NoFileLocks makes this process see a file system without file locks.
func NoFileLocks() { flock = func(*os.File) error { return errNoLocks } }

// WaitForLock sets how long a command waits for another one.
func WaitForLock(d time.Duration) { lockWait = d }

// NoHardLinks makes this process see a file system without hard links.
func NoHardLinks() { link = func(string, string) error { return errors.ErrUnsupported } }

// CarryLabels names the sides of a conflict, for a test of what verify makes
// of them.
var CarryLabels = carryLabels
