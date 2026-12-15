package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// editRepair runs the editor on the repair next or edit opened, then
// shows the session's status. The worktree and the session are saved
// before the editor starts, so a failed or missing editor loses nothing.
func editRepair(dir, cmd string, r *report.Report, o report.TextOptions, stdout, stderr io.Writer) int {
	if r.Repair == nil {
		report.WriteTextWith(stdout, r, o)
		return 0
	}
	wt := displayPath(dir, r.Repair.Worktree)
	editor, err := editorCommand(dir)
	if err != nil {
		report.WriteTextWith(stdout, r, o)
		fmt.Fprintf(stderr, "rebasebot %s: %v. The repair worktree %s is open and saved; edit it there, then run rebasebot continue.\n", cmd, err, wt)
		return 1
	}
	paths := editPaths(r)
	shown := make([]string, len(paths))
	for i, p := range paths {
		shown[i] = displayPath(dir, p)
	}
	fmt.Fprintf(stdout, "Opening %s in %s. Save and quit the editor to come back here.\n", strings.Join(shown, ", "), displayPath(dir, editor))
	if err := runEditor(editor, dir, paths, stdout, stderr); err != nil {
		reopen := "rebasebot " + cmd + " --edit"
		if cmd == "edit" && len(r.Repair.Carry) >= 12 {
			reopen = "rebasebot edit " + r.Repair.Carry[:12] + " --edit"
		}
		fmt.Fprintf(stderr, "rebasebot %s: the editor %v. The repair worktree %s keeps your edits and the session is saved; reopen it with %s, or check it with rebasebot status.\n", cmd, err, wt, reopen)
		return 1
	}
	st, err := engine.Status(dir, r.Session.Dir)
	if err != nil {
		return fail(stdout, stderr, cmd, false, err)
	}
	engine.ScopeActions(dir, st)
	report.WriteTextWith(stdout, st, o)
	return 0
}

// mergetoolRepair launches git mergetool in the repair worktree opened
// by next or edit, then shows the session's status. Backups (.orig) are
// disabled so continue does not see untracked backup files, and a failed
// mergetool leaves the worktree and session intact.
func mergetoolRepair(dir, cmd, tool string, r *report.Report, o report.TextOptions, stdout, stderr io.Writer) int {
	if r.Repair == nil {
		report.WriteTextWith(stdout, r, o)
		return 0
	}
	wt := displayPath(dir, r.Repair.Worktree)
	unmerged := unmergedPaths(r.Repair.Worktree)
	if len(unmerged) == 0 {
		report.WriteTextWith(stdout, r, o)
		fmt.Fprintf(stderr, "rebasebot %s: --mergetool found no unmerged conflicts in %s; use --edit to open files in your editor, or run rebasebot continue.\n", cmd, wt)
		return 1
	}
	fmt.Fprintf(stdout, "Launching git mergetool on %s in %s.\n", strings.Join(unmerged, ", "), wt)
	if err := runMergetool(r.Repair.Worktree, tool, stdout, stderr); err != nil {
		reopen := "rebasebot " + cmd + " --mergetool"
		if cmd == "edit" && len(r.Repair.Carry) >= 12 {
			reopen = "rebasebot edit " + r.Repair.Carry[:12] + " --mergetool"
		}
		if tool != "" {
			reopen += " --tool=" + tool
		}
		fmt.Fprintf(stderr, "rebasebot %s: git mergetool %v. The repair worktree %s keeps your edits and the session is saved; reopen it with %s, or check it with rebasebot status.\n", cmd, err, wt, reopen)
		return 1
	}
	st, err := engine.Status(dir, r.Session.Dir)
	if err != nil {
		return fail(stdout, stderr, cmd, false, err)
	}
	engine.ScopeActions(dir, st)
	report.WriteTextWith(stdout, st, o)
	return 0
}

// unmergedPaths lists paths with unmerged index entries in a repair worktree.
func unmergedPaths(wt string) []string {
	cmd := exec.Command("git", "ls-files", "-z", "-u")
	cmd.Dir = wt
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var paths []string
	seen := map[string]bool{}
	for _, rec := range strings.Split(string(out), "\x00") {
		if _, p, ok := strings.Cut(rec, "\t"); ok && p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths
}

// runMergetool runs git mergetool in wt with backups disabled so no .orig
// files are left behind as untracked files for continue.
func runMergetool(wt, tool string, stdout, stderr io.Writer) error {
	args := []string{"-c", "mergetool.keepBackup=false", "mergetool", "--no-prompt"}
	if tool != "" {
		args = append(args, "--tool="+tool)
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = wt
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return fmt.Errorf("exited with status %d", ee.ExitCode())
		}
		return fmt.Errorf("did not start: %v", err)
	}
	return nil
}

// editorCommand resolves the editor the way Git does for people: VISUAL,
// then EDITOR, then git var GIT_EDITOR, which reads GIT_EDITOR and
// core.editor. False or a no-op is no editor.
func editorCommand(dir string) (string, error) {
	usable := func(e string) bool { return e != "" && e != "false" && e != ":" }
	for _, v := range []string{"VISUAL", "EDITOR"} {
		if e := strings.TrimSpace(os.Getenv(v)); usable(e) {
			return e, nil
		}
	}
	cmd := exec.Command("git", "var", "GIT_EDITOR")
	cmd.Dir = dir
	out, err := cmd.Output()
	e := strings.TrimSpace(string(out))
	if err != nil || !usable(e) {
		return "", errors.New("--edit found no editor; set $VISUAL or $EDITOR, as in export EDITOR=vim or EDITOR=\"code --wait\"")
	}
	return e, nil
}

// runEditor starts editor on paths attached to this terminal and waits.
// An editor that names an existing file runs as is, so a path with
// spaces works; anything else is a shell command, as in code --wait, that
// gets the paths as separate arguments.
func runEditor(editor, dir string, paths []string, stdout, stderr io.Writer) error {
	var cmd *exec.Cmd
	if st, err := os.Stat(editor); err == nil && !st.IsDir() {
		cmd = exec.Command(editor, paths...)
	} else {
		cmd = exec.Command("sh", append([]string{"-c", editor + ` "$@"`, editor}, paths...)...)
	}
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return fmt.Errorf("%q exited with status %d", editor, ee.ExitCode())
		}
		return fmt.Errorf("%q did not start: %v", editor, err)
	}
	return nil
}

// editPaths picks what --edit opens in the repair worktree: the
// conflicted files, else the files open findings cite, else the files
// the carry touches when there are a few, else the worktree itself.
func editPaths(r *report.Report) []string {
	wt := r.Repair.Worktree
	var res report.Result
	for _, x := range r.Results {
		if x.Carry.SHA == r.Repair.Carry {
			res = x
		}
	}
	existing := func(rels []string) []string {
		var out []string
		seen := map[string]bool{}
		for _, p := range rels {
			full := filepath.Join(wt, p)
			if p == "" || seen[full] {
				continue
			}
			if st, err := os.Stat(full); err == nil && !st.IsDir() {
				seen[full] = true
				out = append(out, full)
			}
		}
		return out
	}
	conflicted := append([]string{}, r.Repair.Conflicted...)
	for _, c := range res.Conflicts {
		conflicted = append(conflicted, c.Path)
	}
	if len(conflicted) > 0 {
		if ps := existing(conflicted); len(ps) > 0 {
			return ps
		}
		return []string{wt}
	}
	var focus []report.Check
	if r.Focus != nil && r.Focus.Carry == r.Repair.Carry {
		focus = r.Focus.Checks
	}
	var cited []string
	for _, cs := range [][]report.Check{res.Checks, focus} {
		for _, c := range cs {
			if c.Open() {
				cited = append(cited, c.Path)
			}
		}
	}
	if ps := existing(cited); len(ps) > 0 {
		return ps
	}
	if r.Focus != nil && r.Focus.Carry == r.Repair.Carry && len(r.Focus.Paths) <= 5 {
		if ps := existing(r.Focus.Paths); len(ps) > 0 {
			return ps
		}
	}
	return []string{wt}
}

// displayPath is p relative to dir when it lies inside it.
func displayPath(dir, p string) string {
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return p
	}
	return rel
}
