package main

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// cliEnv runs the CLI with extra environment, later entries winning.
func (r *repo) cliEnv(env []string, args ...string) result {
	r.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = r.dir
	cmd.Env = append(append(r.env(), "VISUAL=", "EDITOR=", "GIT_EDITOR=", "NO_COLOR=", "TERM=xterm"), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return result{out.String(), errb.String(), code}
}

// Color follows --color and NO_COLOR, and JSON never has it.
func TestColorFlag(t *testing.T) {
	r, _, _ := firstRun(t)
	r.cli("sync", "--onto", "upstream", "--no-publish")
	for _, c := range []struct {
		env  []string
		args []string
		ansi bool
	}{
		{nil, []string{"status"}, false},
		{nil, []string{"status", "--color=always"}, true},
		{[]string{"NO_COLOR=1"}, []string{"status", "--color=always"}, true},
		{nil, []string{"status", "--color=never"}, false},
		{nil, []string{"status", "--color=always", "--json"}, false},
		{nil, []string{"publish", "--dry-run", "--color=always", "--json"}, false},
	} {
		res := r.cliEnv(c.env, c.args...)
		if got := strings.Contains(res.stdout, "\x1b["); got != c.ansi {
			t.Errorf("%v %v: ANSI %v, want %v:\n%s", c.env, c.args, got, c.ansi, res.stdout)
		}
	}
	for _, args := range [][]string{{"status", "--color=sometimes"}, {"resume", "x", "--color=bright"}} {
		if res := r.cliEnv(nil, args...); res.code != 1 || !strings.Contains(res.stderr, "--color takes auto, always or never") {
			t.Errorf("%v: exit %d %s", args, res.code, res.stderr)
		}
	}
}
