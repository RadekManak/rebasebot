// Package version says what a program was built from, as Go recorded it
// in the binary.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Text describes the running program in one line per fact.
func Text(program string) string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		info = &debug.BuildInfo{GoVersion: runtime.Version()}
	}
	return text(program, info, runtime.GOOS+"/"+runtime.GOARCH)
}

// text takes the release from the module's version: a tag, or the
// pseudo-version Go makes from an untagged commit. Go records a commit
// only when it builds from a clone, not from a linked worktree, and
// neither for go install of a published version, whose name says enough.
func text(program string, info *debug.BuildInfo, platform string) string {
	set := map[string]string{}
	for _, s := range info.Settings {
		set[s.Key] = s.Value
	}
	release := info.Main.Version
	if release == "" || release == "(devel)" {
		release = "development build"
	}
	commit := set["vcs.revision"]
	switch {
	case commit == "":
		commit = "not recorded"
	case set["vcs.modified"] == "true":
		commit += " with uncommitted changes"
	}
	if t := set["vcs.time"]; t != "" {
		commit += ", " + t
	}
	return fmt.Sprintf("%s %s\ncommit: %s\ngo: %s %s\n", program, release, commit, strings.TrimPrefix(info.GoVersion, "go"), platform)
}
