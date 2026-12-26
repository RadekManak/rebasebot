package convert

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// How many values a Python flag takes, as argparse declares it.
type arity int

const (
	one      arity = iota // nargs=None
	optional              // nargs="?"
	many                  // nargs="+"
	none                  // store_true
)

// pythonFlags are the flags of the Python rebasebot.
var pythonFlags = map[string]arity{
	"--sync-mode": one, "--source": one, "--source-repo": one, "--source-ref-hook": one, "--dest": one, "--rebase": one,
	"--git-username": one, "--git-email": one, "--working-dir": one, "--github-user-token": one,
	"--github-app-id": one, "--github-app-key": one, "--github-cloner-id": one, "--github-cloner-key": one,
	"--slack-webhook": one, "--slack-notify": one, "--title-prefix": one,
	"--tag-policy": optional, "--conflict-policy": optional,
	"--bot-emails": many, "--exclude-commits": many, "--pre-rebase-hook": many, "--pre-carry-commit-hook": many,
	"--post-rebase-hook": many, "--pre-push-rebase-branch-hook": many, "--pre-create-pr-hook": many,
	"--update-go-modules": none, "--dry-run": none, "--ignore-manual-label": none, "--force-rebase": none, "--always-run-hooks": none,
}

var shortFlags = map[string]string{"-s": "--source", "-d": "--dest"}

// flags is a parsed Python command line.
type flags struct {
	order  []string
	values map[string][]Word
	// conds holds the condition each flag itself is passed under. A value
	// can have one of its own.
	conds map[string]string
	// repeated names flags given more than once; argparse keeps the last.
	repeated map[string]bool
	// unknown holds arguments Python's argparse has no meaning for.
	unknown []unknown
}

func (f flags) has(name string) bool { return slices.Contains(f.order, name) }

// first returns the flag's only value, or an empty word.
func (f flags) first(name string) Word {
	if v := f.values[name]; len(v) > 0 {
		return v[0]
	}
	return Word{}
}

// when returns every condition the flag or one of its values is passed
// under, or an empty string.
func (f flags) when(name string) string {
	conds := []string{f.conds[name]}
	for _, w := range f.values[name] {
		conds = append(conds, w.Cond)
	}
	return strings.Join(slices.DeleteFunc(dedupe(conds), func(c string) bool { return c == "" }), " && ")
}

// parseArgs reads args the way argparse reads the Python CLI's, including
// --flag=value and unambiguous prefixes.
func parseArgs(args []Word) flags {
	f := flags{values: map[string][]Word{}, conds: map[string]string{}, repeated: map[string]bool{}}
	isFlag := func(w Word) bool {
		return len(w.Parts) > 0 && w.Parts[0].Why == "" && strings.HasPrefix(w.Parts[0].Text, "-")
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !isFlag(w) {
			f.unknown = append(f.unknown, unknown{word: w, at: i + 1})
			continue
		}
		head, inline, hasInline := w.Cut("=")
		given, _ := head.Static()
		name, ok := flagName(given)
		if !ok {
			u := unknown{word: w, at: i + 1}
			for i+1 < len(args) && !isFlag(args[i+1]) {
				i++
				u.values++
			}
			f.unknown = append(f.unknown, u)
			continue
		}
		var vals []Word
		switch k := pythonFlags[name]; {
		case hasInline:
			vals = []Word{inline}
		case k == none:
		case k == many:
			for i+1 < len(args) && !isFlag(args[i+1]) {
				i++
				vals = append(vals, args[i])
			}
		case i+1 < len(args) && !isFlag(args[i+1]):
			i++
			vals = []Word{args[i]}
		}
		if f.has(name) {
			f.repeated[name] = true
		} else {
			f.order = append(f.order, name)
		}
		f.values[name], f.conds[name] = vals, w.Cond
	}
	return f
}

func flagName(given string) (string, bool) {
	if long, ok := shortFlags[given]; ok {
		return long, true
	}
	if _, ok := pythonFlags[given]; ok {
		return given, true
	}
	var found []string
	for name := range pythonFlags {
		if strings.HasPrefix(given, "--") && len(given) > 2 && strings.HasPrefix(name, given) {
			found = append(found, name)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

// goCommands are subcommands of the Go CLI, which takes no conversion.
var goCommands = []string{"sync", "plan", "replay", "resume", "publish", "verify", "status", "report", "init", "audit", "show",
	"next", "continue", "edit", "drop", "accept", "arrange", "pr", "push", "help", "version"}

// check refuses a command line the Python CLI refuses for lack of a
// required flag, since there is nothing to convert it to.
func (f flags) check(args []Word) error {
	if len(args) > 0 {
		if s, ok := args[0].Static(); ok && slices.Contains(goCommands, s) {
			return fmt.Errorf("this calls rebasebot %s, a command of the Go CLI, so there is nothing to convert", s)
		}
	}
	var missing []string
	if !f.has("--source") && !f.has("--source-repo") {
		missing = append(missing, "--source or --source-repo")
	}
	for _, name := range []string{"--dest", "--rebase"} {
		if !f.has(name) {
			missing = append(missing, name)
		}
	}
	for _, u := range f.unknown {
		// The word can stand for the flags that seem to be missing.
		if why := u.word.Why(); why != "" && len(missing) > 0 {
			return fmt.Errorf("the Python rebasebot needs %s, and the input does not say whether %s gives it: %s", strings.Join(missing, " and "), u.setting(), why)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the Python rebasebot needs %s, which this command does not pass", strings.Join(missing, " and "))
	}
	if f.has("--source") && f.has("--source-repo") {
		return errors.New("the Python rebasebot takes --source or --source-repo, not both")
	}
	if f.has("--source-repo") != f.has("--source-ref-hook") {
		return errors.New("the Python rebasebot takes --source-repo and --source-ref-hook only together")
	}
	return nil
}
