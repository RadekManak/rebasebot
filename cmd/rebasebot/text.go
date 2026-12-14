package main

import (
	"os/exec"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// textOptions are the display-only facts the terminal report uses. They
// never reach the report, so they cannot change a session or its JSON.
func textOptions(dir string, r *report.Report) report.TextOptions {
	o := report.TextOptions{Cwd: dir}
	if r == nil {
		return o
	}
	// The branch name stands for the destination only while it still
	// points at the destination tip the session replayed.
	if r.Inputs.DestTip != "" && gitOut(dir, "rev-parse", "-q", "--verify", "HEAD") == r.Inputs.DestTip {
		o.DestRef = gitOut(dir, "symbolic-ref", "-q", "--short", "HEAD")
	}
	if r.Outcome == report.Ready && r.Publication == nil {
		o.Remote = publishRemote(gitOut(dir, "remote"))
	}
	return o
}

// publishRemote picks origin, or the only remote, from git remote's
// output.
func publishRemote(remotes string) string {
	rs := strings.Fields(remotes)
	for _, r := range rs {
		if r == "origin" {
			return r
		}
	}
	if len(rs) == 1 {
		return rs[0]
	}
	return ""
}

func gitOut(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
