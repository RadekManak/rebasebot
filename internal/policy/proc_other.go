//go:build !unix

package policy

import (
	"os/exec"
	"time"
)

func group(cmd *exec.Cmd) { cmd.WaitDelay = 5 * time.Second }

func killGroup(cmd *exec.Cmd) {}
