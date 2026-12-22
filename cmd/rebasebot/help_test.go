package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Every command has examples and appears once in help --all.
func TestHelpListsEveryCommand(t *testing.T) {
	t.Parallel()
	listed := append([]string(nil), commands...)
	sort.Strings(listed)
	var known []string
	for c := range examples {
		known = append(known, c)
	}
	sort.Strings(known)
	if strings.Join(listed, " ") != strings.Join(known, " ") {
		t.Fatalf("help --all lists %v, examples cover %v", listed, known)
	}
	for _, c := range commands {
		if !strings.Contains(usage, "\n  "+c+" ") {
			t.Errorf("the overview does not describe %s", c)
		}
		if exitNotes[c] == "" {
			t.Errorf("%s has no exit code note", c)
		}
	}
	if len(exitNotes) != len(commands) {
		t.Errorf("exit code notes cover %d commands, help lists %d", len(exitNotes), len(commands))
	}
}

func TestHelpAll(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	res := r.cli("help", "--all")
	if res.code != 0 || res.stderr != "" {
		t.Fatalf("help --all = %d, stderr %q", res.code, res.stderr)
	}
	if !strings.HasPrefix(res.stdout, usage) {
		t.Fatal("help --all does not start with the overview")
	}
	for _, c := range commands {
		head := "Usage of rebasebot " + c + ":\n"
		if strings.Count(res.stdout, head) != 1 {
			t.Errorf("help --all shows %q %d times", head, strings.Count(res.stdout, head))
		}
		if !strings.Contains(res.stdout, examples[c]) {
			t.Errorf("help --all lacks the %s examples", c)
		}
		if !strings.Contains(res.stdout, "\nExit codes\n  "+exitNotes[c]+"\n") {
			t.Errorf("help --all lacks the %s exit codes", c)
		}
	}
	for _, want := range []string{
		"rebasebot status --all",
		"rebasebot init --force",
		"-stop-at string",
		"rebasebot replay --onto upstream/main --stop-at <carry>",
		"-fold-in string",
		"rebasebot edit <carry> --fold-in <commit> --dry-run",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("help --all lacks %q", want)
		}
	}
}

func TestHelpForOneCommand(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	res := r.cli("help", "edit")
	if res.code != 0 || res.stderr != "" {
		t.Fatalf("help edit = %d, stderr %q", res.code, res.stderr)
	}
	for _, want := range []string{"Usage of rebasebot edit:", "-fold-in", "-dry-run", examples["edit"], "\nExit codes\n  " + exitNotes["edit"]} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("help edit lacks %q:\n%s", want, res.stdout)
		}
	}
	if strings.Contains(res.stdout, "Usage of rebasebot sync:") {
		t.Error("help edit shows another command")
	}
	// The flag set's own -h prints the same text, on stderr.
	if h := r.cli("edit", "-h"); h.code != 0 || h.stderr != res.stdout {
		t.Errorf("edit -h = %d and differs from help edit:\n%s", h.code, h.stderr)
	}
	for _, args := range [][]string{nil, {"-h"}, {"--help"}} {
		if res := r.cli(args...); res.code != 0 || res.stdout != usage {
			t.Errorf("rebasebot %v = %d without the overview", args, res.code)
		}
	}
}

func TestHelpRefusals(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"help", "frobnicate"}, `unknown command "frobnicate"`},
		{[]string{"help", "sync", "edit"}, "help takes one command or --all"},
	} {
		res := r.cli(tc.args...)
		if res.code != 1 || res.stdout != "" || !strings.Contains(res.stderr, tc.want) {
			t.Errorf("rebasebot %v = %d, stdout %q, stderr %q", tc.args, res.code, res.stdout, res.stderr)
		}
	}
}

// run writes help to the writers it is given, so help can be captured
// without the binary.
func TestHelpWritesToStdout(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	if code := run([]string{"help", "init"}, &out, &errb); code != 0 || errb.Len() != 0 {
		t.Fatalf("help init = %d, stderr %q", code, errb.String())
	}
	if !strings.Contains(out.String(), "Usage of rebasebot init:") || !strings.Contains(out.String(), "-upstream") {
		t.Fatalf("help init printed:\n%s", out.String())
	}
}

// help <cmd> says what the command's exit codes mean, for the session
// commands and for the publishing ones alike.
func TestHelpExitCodes(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string]string{
		"continue": "Exit 2 or 3 means the command succeeded and the session still needs work.",
		"sync":     "0 unless --exit-code is set",
		"publish":  "1 on error or stale lease",
		"status":   "0 once it prints the session",
	} {
		var out, errb bytes.Buffer
		if code := run([]string{"help", cmd}, &out, &errb); code != 0 || errb.Len() != 0 {
			t.Fatalf("help %s = %d, stderr %q", cmd, code, errb.String())
		}
		if !strings.Contains(out.String(), "\nExit codes\n  ") || !strings.Contains(out.String(), want) {
			t.Errorf("help %s lacks the exit code note %q:\n%s", cmd, want, out.String())
		}
	}
}

func TestVersion(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	res := r.cli("version")
	if res.code != 0 || res.stderr != "" || !strings.HasPrefix(res.stdout, "rebasebot ") || !strings.Contains(res.stdout, "\ngo: "+strings.TrimPrefix(runtime.Version(), "go")+" ") {
		t.Fatalf("version = %d, stderr %q:\n%s", res.code, res.stderr, res.stdout)
	}
	if flag := r.cli("--version"); flag != res {
		t.Errorf("--version prints %+v, version %+v", flag, res)
	}
}

// Every command refuses an old Git before it does anything, with --json
// as well. Help and version need no Git.
func TestOldGitIsRefused(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho 'git version 2.47.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := func(args ...string) result {
		cmd := exec.Command(binary, args...)
		cmd.Dir, cmd.Env = r.dir, append(r.env(), "PATH="+bin)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		cmd.Run()
		return result{out.String(), errb.String(), cmd.ProcessState.ExitCode()}
	}
	want := "rebasebot needs Git 2.49 or newer on PATH; " + filepath.Join(bin, "git") + " is 2.47.3"
	for _, c := range commands {
		args := []string{c}
		if c == "edit" || c == "resume" {
			args = append(args, "local:///srv/fork.git/pull/1")
		}
		if res := old(args...); res.code != 1 || res.stdout != "" || res.stderr != "rebasebot "+c+": "+want+"\n" {
			t.Errorf("%s = %d, stdout %q, stderr %q", c, res.code, res.stdout, res.stderr)
		}
	}
	var rep struct{ Outcome, Reason string }
	if res := old("sync", "--json"); res.code != 1 || json.Unmarshal([]byte(res.stdout), &rep) != nil || rep.Outcome != "error" || rep.Reason != want {
		t.Errorf("sync --json = %d:\n%s", res.code, res.stdout)
	}
	for _, args := range [][]string{{"version"}, {"help"}, {"help", "--all"}} {
		if res := old(args...); res.code != 0 || res.stdout == "" {
			t.Errorf("%v = %d, stderr %q", args, res.code, res.stderr)
		}
	}
}
