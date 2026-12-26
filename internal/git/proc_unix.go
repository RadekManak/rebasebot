//go:build unix

package git

import (
	"os/exec"
	"syscall"
	"time"
)

// Group runs the command in its own process group and kills the whole
// group on cancel, so a merge driver or other child cannot outlive it.
func Group(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
}

// KillGroup stops anything the command left running in the background
// after it exited.
func KillGroup(cmd *exec.Cmd) {
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
