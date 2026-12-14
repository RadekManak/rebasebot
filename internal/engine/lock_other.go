//go:build !unix

package engine

import "github.com/openshift-eng/rebasebot/internal/git"

// lockSessions has no file lock on this platform. Saves stay atomic.
func lockSessions(git.Repo) (func(), error) { return func() {}, nil }
