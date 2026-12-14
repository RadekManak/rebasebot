package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// arrangeFlags are arrange's choices once the flags are checked.
type arrangeFlags struct {
	stateDir, file    string
	print, reset, dry bool
}

// arrangeFlagsErr rejects flag combinations arrange cannot honor.
func arrangeFlagsErr(f arrangeFlags, asJSON bool) error {
	switch {
	case f.print && (f.file != "" || f.reset || f.dry || asJSON):
		return errors.New("--print only prints the todo; it takes no --file, --reset, --dry-run or --json")
	case f.file != "" && f.reset:
		return errors.New("use either --file to apply a todo or --reset to undo the arrangement, not both")
	case f.file == "" && !f.reset && !f.print && asJSON:
		return errors.New("arrange without --file or --reset opens an interactive editor and cannot be combined with --json; pass --file <path>, or --file - for stdin")
	}
	return nil
}

// arrange prints the todo, applies one from a file or stdin, undoes the
// arrangement, or opens the todo in an editor and applies what it saves.
// It returns a nil report when it already said everything, as after
// --print or an editor session that changed nothing.
func arrange(dir string, f arrangeFlags, stdout, stderr io.Writer) (*report.Report, error) {
	switch {
	case f.print:
		t, _, err := engine.ArrangeTodo(dir, f.stateDir, false)
		if err != nil {
			return nil, err
		}
		fmt.Fprint(stdout, t)
		return nil, nil
	case f.reset:
		return engine.Arrange(dir, f.stateDir, engine.ArrangeOptions{Reset: true, DryRun: f.dry})
	case f.file != "":
		todo, err := readTodo(f.file)
		if err != nil {
			return nil, err
		}
		return engine.Arrange(dir, f.stateDir, engine.ArrangeOptions{Todo: &todo, DryRun: f.dry})
	}
	return arrangeInEditor(dir, f, stdout, stderr)
}

func readTodo(path string) (string, error) {
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("read the todo: %w", err)
	}
	return string(b), nil
}

// arrangeInEditor writes the todo with its guide to a file, opens it in
// the editor and applies what the editor saved. A todo saved unchanged
// or emptied changes nothing. A todo that fails to apply stays on disk
// so it can be fixed and applied with --file.
func arrangeInEditor(dir string, f arrangeFlags, stdout, stderr io.Writer) (*report.Report, error) {
	todo, _, err := engine.ArrangeTodo(dir, f.stateDir, true)
	if err != nil {
		return nil, err
	}
	editor, err := editorCommand(dir)
	if err != nil {
		return nil, errors.New("found no editor; set $VISUAL or $EDITOR, or write the todo from rebasebot arrange --print to a file and pass it with --file")
	}
	tmp, err := os.CreateTemp("", "rebasebot-arrange-*.todo")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	_, err = tmp.WriteString(todo)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	if err := runEditor(editor, dir, []string{path}, stdout, stderr); err != nil {
		os.Remove(path)
		return nil, fmt.Errorf("the editor %v; nothing changed", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	saved := string(b)
	if saved == todo || !hasActions(saved) {
		os.Remove(path)
		fmt.Fprintln(stdout, "The todo was saved unchanged or empty. Nothing changed.")
		return nil, nil
	}
	r, err := engine.Arrange(dir, f.stateDir, engine.ArrangeOptions{Todo: &saved, DryRun: f.dry})
	if err != nil {
		var amb *engine.AmbiguousError
		if errors.As(err, &amb) {
			amb.Choices = append(amb.Choices, report.Action{Command: "rebasebot arrange --file " + shellQuote(path), Description: "fix the todo you saved and apply it"})
		}
		return nil, err
	}
	os.Remove(path)
	return r, nil
}

// hasActions reports whether a todo has any line besides comments and
// blank lines.
func hasActions(todo string) bool {
	for _, l := range strings.Split(todo, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
			return true
		}
	}
	return false
}

// shellQuote makes s one shell word, so a printed command with a path
// that holds spaces runs as shown.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./:@%+=,", c))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
