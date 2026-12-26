package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// notifyFlag collects repeated --notify commands whole, so a command's
// own commas and spaces stay in it.
type notifyFlag []string

func (n *notifyFlag) String() string { return strings.Join(*n, "; ") }

func (n *notifyFlag) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("--notify needs a shell command")
	}
	*n = append(*n, v)
	return nil
}

const (
	notifyTimeoutEnv     = "REBASEBOT_NOTIFY_TIMEOUT"
	defaultNotifyTimeout = 30 * time.Second
)

// notifyTimeout bounds each notify command: REBASEBOT_NOTIFY_TIMEOUT, a
// Go duration such as 45s, or 30 seconds.
func notifyTimeout() (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(notifyTimeoutEnv))
	if v == "" {
		return defaultNotifyTimeout, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return defaultNotifyTimeout, fmt.Errorf("%s=%q is not a positive duration such as 45s", notifyTimeoutEnv, v)
	}
	return d, nil
}

// notify runs each --notify command once sync has its report, even when
// the sync failed: the command gets the JSON report on stdin, runs with
// sh -c in the job's environment, and writes to stderr so stdout keeps
// one report. A command that fails or times out is a warning; it never
// changes the sync's exit code. Warnings name a command by its position,
// since the command itself may hold a secret.
func notify(cmds []string, cmd string, r *report.Report, runErr error, stderr io.Writer) {
	var v any = r
	if runErr != nil {
		v = errorReport(cmd, runErr)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		say(stderr, "rebasebot %s: warning: no notifications sent: %v\n", cmd, err)
		return
	}
	data = append(data, '\n')
	timeout, err := notifyTimeout()
	if err != nil {
		say(stderr, "rebasebot %s: warning: %v; using %s\n", cmd, err, timeout)
	}
	for i, c := range cmds {
		if err := runNotify(c, data, timeout, stderr); err != nil {
			say(stderr, "rebasebot %s: warning: notify command %d of %d %v; the exit code is unchanged\n", cmd, i+1, len(cmds), err)
		}
	}
}

func runNotify(command string, stdin []byte, timeout time.Duration, out io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", command)
	c.Stdin = bytes.NewReader(stdin)
	c.Stdout, c.Stderr = out, out
	git.Group(c)
	err := c.Run()
	if c.Process != nil {
		git.KillGroup(c)
	}
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return fmt.Errorf("timed out after %s (%s)", timeout, notifyTimeoutEnv)
	case err != nil:
		return fmt.Errorf("failed: %v", err)
	}
	return nil
}
