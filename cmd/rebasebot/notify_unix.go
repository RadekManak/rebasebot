//go:build unix

package main

import (
	"os/exec"
	"syscall"
	"time"
)

// group starts a notify command in its own process group and kills the
// whole group on timeout, so a child cannot outlive the bound.
func group(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
}

// killGroup stops anything a notify command left running after its
// shell exited.
func killGroup(cmd *exec.Cmd) {
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
