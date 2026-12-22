//go:build !unix

package engine

import "os"

// flock reports that this platform has no file locks to take.
var flock = func(*os.File) error { return errNoLocks }
