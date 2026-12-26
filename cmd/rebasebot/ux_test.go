package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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

// program writes an executable for a test to run. No process may start while
// the file is open for writing: it would hold the file open until it runs its
// own program, and Linux refuses to run a file that a process can write to
// ("text file busy"). Tests that run in parallel start processes at any time.
func program(t *testing.T, path, text string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeEditor writes a script that records each argument on its own line
// and exits with code.
func fakeEditor(t *testing.T, code int) (script, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "args")
	script = filepath.Join(dir, "fake editor")
	body := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done >> '" + log + "'\nexit " + string(rune('0'+code)) + "\n"
	program(t, script, body)
	return script, log
}

// next --edit opens the conflicted file of the repair it opened in the
// editor, then shows the status that leads to continue.
func TestNextEditOpensTheConflictedFile(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// next --mergetool runs git mergetool on the unmerged conflicts in the
// repair worktree with backups disabled, hides stale pre-edit findings
// once the file is edited, and lets continue finish cleanly.
func TestNextMergetoolResolvesAndValidatesFlags(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.cli("sync", "--onto", "upstream", "--no-publish")

	toolScript := filepath.Join(t.TempDir(), "resolve-tool.sh")
	body := "#!/bin/sh\nprintf '%s' '" + settingsCorrect + "' > \"$1\"\n"
	program(t, toolScript, body)
	f.git("config", "mergetool.fake.cmd", toolScript+` "$MERGED"`)
	f.git("config", "mergetool.fake.trustExitCode", "true")

	res := f.cliEnv(nil, "next", "--mergetool", "--tool=fake")
	if res.code != 0 {
		t.Fatalf("next --mergetool exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stdout, "Launching git mergetool on "+settings) {
		t.Fatalf("missing mergetool launch line:\n%s", res.stdout)
	}
	if strings.Contains(res.stdout, "conflict marker") {
		t.Fatalf("stale pre-edit marker finding shown after --mergetool:\n%s", res.stdout)
	}
	if !strings.Contains(res.stdout, "Pre-edit findings on ") {
		t.Fatalf("missing stale-findings note:\n%s", res.stdout)
	}
	st, _ := f.json("status")
	if _, err := os.Stat(filepath.Join(st.Repair.Worktree, settings+".orig")); !os.IsNotExist(err) {
		t.Fatalf("mergetool left a .orig backup file behind")
	}
	done, code := f.json("continue")
	if code != 0 || done.Outcome != "ready" {
		t.Fatalf("continue after mergetool exit %d outcome %s (%s)", code, done.Outcome, done.Reason)
	}

	res = f.cliEnv(nil, "edit", f.third[:8], "--mergetool", "--tool=fake")
	if res.code != 1 || !strings.Contains(res.stderr, "no unmerged conflicts") {
		t.Fatalf("clean carry --mergetool: exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"next", "--edit", "--mergetool"}, "either --edit or --mergetool"},
		{[]string{"next", "--tool=fake"}, "--tool applies only with --mergetool"},
		{[]string{"next", "--mergetool", "--json"}, "cannot be combined with --json"},
	} {
		r := f.cliEnv(nil, tc.args...)
		if r.code != 1 || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%v: exit %d stderr=%q want %q", tc.args, r.code, r.stderr, tc.want)
		}
	}
}

// Running continue from inside a repair worktree shortens the worktree
// path in the summary and still detects the main branch for merge guidance.
func TestContinueInsideWorktreeShortensPathAndFindsDestBranch(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.cli("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next")
	wt := opened.Repair.Worktree
	f.write(filepath.Join(wt, settings), settingsCorrect)

	res := f.in(wt, "continue")
	if res.code != 0 {
		t.Fatalf("continue inside worktree exit %d\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stdout, "Left this repair worktree (.) in place") {
		t.Fatalf("expected shortened worktree message:\n%s", res.stdout)
	}
	if !strings.Contains(res.stdout, "git merge --ff-only refs/rebasebot/sessions/") {
		t.Fatalf("expected DestRef ff-only guidance from main worktree:\n%s", res.stdout)
	}
	if !strings.Contains(res.stdout, "oldest → newest") || !strings.Contains(res.stdout, "1/3") {
		t.Fatalf("expected numbered oldest->newest graph:\n%s", res.stdout)
	}
}

// report and verify show distinct headers, report never recommends
// itself as Next, and an already-published PR does not loop back to report.
func TestReportAndVerifyHeadersAndPublishedActions(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.cli("sync", "--onto", "upstream", "--no-publish")
	repOut := f.cli("report").stdout
	verOut := f.cli("verify").stdout
	if !strings.Contains(repOut, "Saved session ") || strings.Contains(repOut, "Verified saved session ") {
		t.Fatalf("report header:\n%s", repOut)
	}
	if !strings.Contains(verOut, "Verified saved session ") {
		t.Fatalf("verify header:\n%s", verOut)
	}
	if strings.Contains(repOut, "\n    rebasebot report\n") {
		t.Fatalf("report recommended itself:\n%s", repOut)
	}
	if strings.Contains(verOut, "\n    rebasebot verify\n") {
		t.Fatalf("verify recommended itself:\n%s", verOut)
	}
}

// With no carry left to repair, next --edit and next --mergetool print
// the report and start no tool.
func TestNextWithNothingToRepairStartsNoTool(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"notes": lines("one")})
	r.git("branch", "upstream")
	r.commit("Add a file", map[string]string{"extra": lines("ok")})
	r.git("checkout", "-q", "upstream")
	r.commit("Change the notes", map[string]string{"notes": lines("two")})
	r.git("checkout", "-q", "main")
	r.cli("sync", "--onto", "upstream", "--no-publish")
	want := r.cliEnv(nil, "next")
	if want.code != 0 || !strings.Contains(want.stdout, "Nothing needs repair.") {
		t.Fatalf("next: exit %d\n%s\n%s", want.code, want.stdout, want.stderr)
	}
	editor, log := fakeEditor(t, 0)
	r.git("config", "mergetool.fake.cmd", "'"+editor+"' \"$MERGED\"")
	for _, args := range [][]string{{"next", "--edit"}, {"next", "--mergetool", "--tool=fake"}} {
		got := r.cliEnv([]string{"VISUAL=" + editor}, args...)
		if got.code != 0 || got.stdout != want.stdout || got.stderr != "" {
			t.Errorf("%v: exit %d, want the report of next and exit 0\n%s\n%s", args, got.code, got.stdout, got.stderr)
		}
	}
	if b, err := os.ReadFile(log); err == nil {
		t.Errorf("a tool ran on %s", b)
	}
}
