package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// textOptions are the display-only facts the terminal report uses. They
// never reach the report, so they cannot change a session or its JSON.
func textOptions(dir string, r *report.Report, color bool) report.TextOptions {
	o := report.TextOptions{Cwd: dir, Color: color}
	if r == nil {
		return o
	}
	// The branch name stands for the destination only while it still
	// points at the destination tip the session replayed. When invoked
	// inside a detached repair worktree, check the main worktree too.
	if r.Inputs.DestTip != "" {
		o.DestRef = branchAt(dir, r.Inputs.DestTip)
		if o.DestRef == "" {
			if main := mainWorktreeDir(dir); main != "" && main != dir {
				o.DestRef = branchAt(main, r.Inputs.DestTip)
			}
		}
	}
	if r.Outcome == report.Ready && r.Publication == nil {
		o.Remote = publishRemote(gitOut(dir, "remote"))
	}
	return o
}

const colorUsage = "color the terminal report: auto (on a terminal unless NO_COLOR is set or TERM is dumb), always or never; --json never has color"

// colorOn decides --color. Auto colors only a terminal, and never when
// NO_COLOR is set or TERM is dumb. JSON never has color.
func colorOn(mode string, asJSON bool, stdout io.Writer) (bool, error) {
	switch mode {
	case "never":
		return false, nil
	case "always":
		return !asJSON, nil
	case "auto":
	default:
		return false, fmt.Errorf("--color takes auto, always or never, not %q", mode)
	}
	if asJSON || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false, nil
	}
	f, ok := stdout.(*os.File)
	if !ok {
		return false, nil
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0, nil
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

func branchAt(dir, tip string) string {
	if gitOut(dir, "rev-parse", "-q", "--verify", "HEAD") != tip {
		return ""
	}
	return gitOut(dir, "symbolic-ref", "-q", "--short", "HEAD")
}

func mainWorktreeDir(dir string) string {
	cmd := exec.Command("git", "worktree", "list", "--porcelain", "-z")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	for _, f := range strings.Split(string(out), "\x00") {
		if p, ok := strings.CutPrefix(f, "worktree "); ok {
			return p
		}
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
