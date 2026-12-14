package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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

// fakeEditor writes a script that records each argument on its own line
// and exits with code.
func fakeEditor(t *testing.T, code int) (script, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "args")
	script = filepath.Join(dir, "fake editor")
	body := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done >> '" + log + "'\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, log
}

// next --edit opens the conflicted file of the repair it opened in the
// editor, then shows the status that leads to continue.
func TestNextEditOpensTheConflictedFile(t *testing.T) {
	f := newRepairFork(t)
	f.cli("sync", "--onto", "upstream", "--no-publish")
	script, log := fakeEditor(t, 0)
	res := f.cliEnv([]string{"VISUAL=" + script}, "next", "--edit")
	if res.code != 0 {
		t.Fatalf("next --edit exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	args := strings.Split(strings.TrimSpace(f.read(log)), "\n")
	if len(args) != 1 || !strings.HasSuffix(args[0], "/"+f.first[:12]+"/"+settings) {
		t.Fatalf("editor args %q, want the conflicted file in the repair worktree", args)
	}
	if _, err := os.Stat(args[0]); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.stdout, "Opening .rebasebot/wt/") || !strings.Contains(res.stdout, "\nNext\n  Save and verify") || !strings.Contains(res.stdout, "\n    rebasebot continue\n") {
		t.Fatalf("stdout:\n%s", res.stdout)
	}
}

// A multi-word editor command runs through the shell and still gets a
// path with spaces as one argument.
func TestEditUsesAMultiWordEditor(t *testing.T) {
	f := newRepairFork(t)
	f.cli("sync", "--onto", "upstream", "--no-publish")
	script, log := fakeEditor(t, 0)
	res := f.cliEnv([]string{"EDITOR='" + script + "' --wait"}, "edit", f.third[:8], "--edit")
	if res.code != 0 {
		t.Fatalf("edit --edit exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	args := strings.Split(strings.TrimSpace(f.read(log)), "\n")
	if len(args) != 2 || args[0] != "--wait" || !strings.HasSuffix(args[1], "/"+f.third[:12]+"/unrelated") {
		t.Fatalf("editor args %q, want --wait and the file the carry touches", args)
	}
}

// A failing or missing editor exits 1 and leaves the opened repair saved.
func TestEditFailuresKeepTheRepair(t *testing.T) {
	f := newRepairFork(t)
	f.cli("sync", "--onto", "upstream", "--no-publish")
	script, _ := fakeEditor(t, 3)
	res := f.cliEnv([]string{"VISUAL=" + script}, "next", "--edit")
	if res.code != 1 || !strings.Contains(res.stderr, "exited with status 3") || !strings.Contains(res.stderr, ".rebasebot/wt/") {
		t.Fatalf("failing editor: exit %d\n%s", res.code, res.stderr)
	}
	rep, _ := f.json("status")
	if rep.Repair == nil || rep.Repair.Carry != f.first {
		t.Fatalf("repair after a failing editor: %+v", rep.Repair)
	}
	if _, err := os.Stat(rep.Repair.Worktree); err != nil {
		t.Fatal(err)
	}

	res = f.cliEnv([]string{"GIT_EDITOR=false"}, "next", "--edit")
	if res.code != 1 || !strings.Contains(res.stderr, "set $VISUAL or $EDITOR") || !strings.Contains(res.stderr, ".rebasebot/wt/") || !strings.Contains(res.stdout, "rebasebot continue") {
		t.Fatalf("no editor: exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}

	res = f.cliEnv([]string{"EDITOR=false", "GIT_EDITOR=false"}, "next", "--edit")
	if res.code != 1 || !strings.Contains(res.stderr, "set $VISUAL or $EDITOR") {
		t.Fatalf("EDITOR=false: exit %d\n%s", res.code, res.stderr)
	}

	res = f.cliEnv([]string{"VISUAL=" + script}, "edit", f.third[:8], "--edit")
	if res.code != 1 || !strings.Contains(res.stderr, "rebasebot edit "+f.third[:12]+" --edit") {
		t.Fatalf("failing edit --edit recovery hint: exit %d\n%s", res.code, res.stderr)
	}

	res = f.cliEnv(nil, "next", "--edit", "--json")
	if res.code != 1 || !strings.Contains(res.stderr, "cannot be combined with --json") || !strings.Contains(res.stdout, `"outcome": "error"`) {
		t.Fatalf("--edit --json: exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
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
