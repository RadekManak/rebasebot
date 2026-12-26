//go:build !unix

package git

import (
	"os/exec"
	"time"
)

func Group(cmd *exec.Cmd) { cmd.WaitDelay = 5 * time.Second }

func KillGroup(cmd *exec.Cmd) {}
