package policy

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// References returns the repository paths a shell command runs directly:
// a command word with a slash, such as ./hack/verify.sh, the script an
// interpreter such as sh or python3 is given, and the file a script is
// sourced from. It parses the command as POSIX sh, the shell that runs it,
// and looks inside sh -c, eval and trap strings. Files a script reads, a
// Makefile behind make and modules a program imports are not direct
// references; they come from the candidate.
//
// It fails closed: an error means the command may run a local script this
// cannot name, such as one built from $VAR, a glob or command output, one
// run after cd, an interpreter given options this does not know or a
// script on standard input.
func References(command string) ([]string, error) {
	refs, err := scan(command)
	return refs.paths, err
}

func scan(command string) (refScan, error) {
	var refs refScan
	refs.code(command, 0)
	if refs.moved && len(refs.paths) > 0 {
		refs.fail("it changes directory, so %s may name other files", strings.Join(refs.paths, ", "))
	}
	return refs, errors.Join(refs.errs...)
}

type refScan struct {
	paths []string
	// inner holds the shell code given to sh -c, eval and trap.
	inner []string
	errs  []error
	moved bool
}

var riskyEnv = []string{"PATH", "BASH_ENV", "ENV"}

func (s *refScan) fail(format string, a ...any) {
	s.errs = append(s.errs, fmt.Errorf(format, a...))
}

// code scans a shell program, such as the command itself or an sh -c
// string.
func (s *refScan) code(src string, depth int) {
	if depth > 4 {
		s.fail("shell code is nested too deeply to scan")
		return
	}
	if depth > 0 {
		s.inner = append(s.inner, src)
	}
	f, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(src), "")
	if err != nil {
		s.fail("cannot parse %q as POSIX sh: %v", src, err)
		return
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		if st, ok := n.(*syntax.Stmt); ok {
			// In POSIX sh, export and the like are ordinary commands.
			if cmd, ok := st.Cmd.(*syntax.CallExpr); ok {
				for _, as := range cmd.Assigns {
					if as.Name != nil && slices.Contains(riskyEnv, as.Name.Value) {
						s.fail("setting %s can redirect what commands run", as.Name.Value)
					}
				}
				if len(cmd.Args) > 0 {
					s.call(cmd.Args, st.Redirs, depth)
				}
			}
		}
		return true
	})
}

func (s *refScan) add(word string) {
	if strings.HasPrefix(word, "/") {
		return
	}
	p := word
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return
	}
	// Only clean paths without ".." so Resolve walks symlinks before
	// stepping up, matching the kernel.
	if !strings.Contains(p, "..") {
		p = path.Clean(p)
	}
	if !slices.Contains(s.paths, p) {
		s.paths = append(s.paths, p)
	}
}

// wrappers run the rest of their arguments as a command. Each lists the
// options it may take, with a trailing = for one that takes a value, and
// how many operands come before the command.
var wrappers = map[string]struct {
	opts     []string
	operands int
}{
	"env":     {opts: []string{"-i", "--ignore-environment", "-"}},
	"exec":    {},
	"command": {opts: []string{"-p"}},
	"builtin": {},
	"nohup":   {},
	"nice":    {opts: []string{"-n="}},
	"setsid":  {opts: []string{"-c", "--ctty", "-f", "--fork", "-w", "--wait"}},
	"stdbuf":  {opts: []string{"-i=", "--input=", "-o=", "--output=", "-e=", "--error="}},
	"time":    {opts: []string{"-p"}},
	"xargs":   {},
	"timeout": {opts: []string{"--foreground", "--preserve-status", "-v", "--verbose", "-s=", "--signal=", "-k=", "--kill-after="}, operands: 1},
}

var (
	shells = []string{"sh", "bash", "dash", "zsh", "ksh", "mksh"}
	python = regexp.MustCompile(`^python[0-9.]*$`)
	// Single-letter flags that take no value.
	shellFlags  = regexp.MustCompile(`^[-+][abefhkmnpuvxBCEHPT]+$`)
	shellCode   = regexp.MustCompile(`^-[abefhkmnpuvxBCEHPT]*c[abefhkmnpuvxBCEHPT]*$`)
	pythonFlags = regexp.MustCompile(`^-[bBdEiIOPqRsSuv]+$`)
	// Redirections that change standard input when they name no descriptor.
	stdin = []syntax.RedirOperator{syntax.RdrIn, syntax.RdrInOut, syntax.DplIn, syntax.Hdoc, syntax.DashHdoc}
)

// call scans one simple command.
func (s *refScan) call(args []*syntax.Word, redirs []*syntax.Redirect, depth int) {
	words := make([]string, len(args))
	known := make([]bool, len(args))
	for i, a := range args {
		words[i], known[i] = literal(a)
	}
	i := 0
	// Where sh is bash, NAME+=value is an assignment and time is a keyword
	// that assignments can follow, unless an option does. In POSIX sh all of
	// them are ordinary words.
	assigns := true
	// xargs adds words of its input to the command it is given.
	xargs, fromInput := false, false
	for i < len(words) {
		if assigns && args[i].Lit() == "!" { // it can follow time
			i++
			continue
		}
		if !known[i] {
			s.fail("its command name %s is not a fixed word", source(args[i]))
			return
		}
		if k, ok := assigned(args[i]); ok && assigns {
			if slices.Contains(riskyEnv, k) {
				s.fail("setting %s can redirect what commands run", k)
				return
			}
			i++
			continue
		}
		name := words[i]
		assigns = assigns && args[i].Lit() == "time" && i+1 < len(words) && !strings.HasPrefix(words[i+1], "-")
		if path.IsAbs(name) {
			name = path.Base(name)
		}
		w, ok := wrappers[name]
		if !ok {
			break
		}
		i++
		fromInput = xargs
		if name == "xargs" {
			xargs, redirs = true, nil
		}
		// Assignments and the - that stands for -i can follow the -- of env.
		ended := false
		for i < len(words) && known[i] && (!ended && strings.HasPrefix(words[i], "-") || name == "env" && (words[i] == "-" || strings.Contains(words[i], "="))) {
			switch {
			case words[i] == "--":
				ended = true
			case name == "env" && (ended || !strings.HasPrefix(words[i], "-")):
				if k, _, ok := strings.Cut(words[i], "="); ok && slices.Contains(riskyEnv, k) {
					s.fail("setting %s can redirect what commands run", k)
					return
				}
			case name == "stdbuf" && len(words[i]) > 2 && words[i][0] == '-' && strings.ContainsRune("ioe", rune(words[i][1])):
			case slices.Contains(w.opts, words[i]):
			case slices.Contains(w.opts, words[i]+"="):
				if i++; i < len(words) && !known[i] {
					s.fail("%s is given %s, which is not a fixed word", name, source(args[i]))
					return
				}
			case name == "command" && (words[i] == "-v" || words[i] == "-V"):
				return
			default:
				s.fail("%s option %s is not supported", name, words[i])
				return
			}
			i++
		}
		for end := min(i+w.operands, len(words)); i < end; i++ {
			if !known[i] {
				s.fail("%s is given %s, which is not a fixed word", name, source(args[i]))
				return
			}
		}
	}
	if i >= len(words) {
		if fromInput {
			s.fail("xargs reads the command to run from standard input")
		}
		return
	}
	cmd, rest := words[i], i+1
	if slices.Contains([]string{"cd", "pushd", "popd"}, cmd) {
		s.moved = true
	}
	if slices.Contains([]string{"export", "readonly", "local", "declare", "typeset"}, cmd) {
		s.checkExport(cmd, args[rest:], words[rest:], known[rest:])
		return
	}
	if strings.Contains(cmd, "/") {
		s.add(cmd)
	}
	base := path.Base(cmd)
	switch {
	case cmd == "eval":
		for j := rest; j < len(words); j++ {
			if !known[j] {
				s.fail("eval runs %s, which is not a fixed word", source(args[j]))
				return
			}
		}
		s.code(strings.Join(words[rest:], " "), depth+1)
	case cmd == "trap":
		j := rest
		if j < len(words) && words[j] == "--" {
			j++
		}
		if j >= len(words) {
			return
		}
		if !known[j] {
			s.fail("trap runs %s, which is not a fixed word", source(args[j]))
			return
		}
		// An option, a signal alone or - names no path either.
		s.code(words[j], depth+1)
	case cmd == "." || cmd == "source":
		s.script(args, words, known, rest, redirs, "source")
	case slices.Contains(shells, base):
		// More options can follow -c. The code is the first word after them.
		code, value := false, false
		j := rest
	options:
		for ; j < len(words); j++ {
			switch {
			case !known[j] && code:
				s.fail("%s -c runs %s, which is not a fixed word", cmd, source(args[j]))
				return
			case !known[j]:
				s.fail("%s is given %s, which is not a fixed word", cmd, source(args[j]))
				return
			case value:
				value = false
			case shellCode.MatchString(words[j]):
				code = true
			case words[j] == "-o" || words[j] == "+o":
				value = true
			case words[j] == "--":
				j++
				break options
			case words[j] == "-s" || !strings.HasPrefix(words[j], "-") && !strings.HasPrefix(words[j], "+"):
				break options
			case !shellFlags.MatchString(words[j]):
				s.fail("%s option %s is not supported", cmd, words[j])
				return
			}
		}
		switch {
		case !code:
			s.script(args, words, known, j, redirs, cmd)
		case j >= len(words):
			s.fail("%s -c has no code", cmd)
		case !known[j]:
			s.fail("%s -c runs %s, which is not a fixed word", cmd, source(args[j]))
		case words[j] == "-s":
			s.fail("%s option -s is not supported with -c", cmd)
		default:
			s.code(words[j], depth+1)
		}
	case python.MatchString(base):
		value := false
		for j := rest; j < len(words); j++ {
			switch {
			case !known[j]:
				s.fail("%s is given %s, which is not a fixed word", cmd, source(args[j]))
				return
			case value:
				value = false
			case words[j] == "-c" || words[j] == "-m":
				if j+1 == len(words) {
					s.fail("%s %s has no value", cmd, words[j])
				}
				return
			case words[j] == "-W" || words[j] == "-X":
				value = true
			case !strings.HasPrefix(words[j], "-") || words[j] == "-":
				s.script(args, words, known, j, redirs, cmd)
				return
			case !pythonFlags.MatchString(words[j]):
				s.fail("%s option %s is not supported", cmd, words[j])
				return
			}
		}
		s.script(args, words, known, len(words), redirs, cmd)
	case slices.Contains([]string{"perl", "ruby", "node"}, base):
		if rest < len(words) && known[rest] && strings.HasPrefix(words[rest], "-") {
			s.fail("%s options are not supported", cmd)
			return
		}
		s.script(args, words, known, rest, redirs, cmd)
	}
}

// checkExport refuses a builtin such as export or local that assigns a
// variable that can redirect command execution, while allowing harmless
// assignments such as export FOO="$BAR".
func (s *refScan) checkExport(cmd string, args []*syntax.Word, words []string, known []bool) {
	for j, a := range args {
		if known[j] {
			if words[j] == "-p" || words[j] == "--" {
				continue
			}
			k, _, _ := strings.Cut(words[j], "=")
			if k = strings.TrimSuffix(k, "+"); slices.Contains(riskyEnv, k) {
				s.fail("setting %s can redirect what commands run", k)
			}
			continue
		}
		if len(a.Parts) > 0 {
			if lit, ok := a.Parts[0].(*syntax.Lit); ok {
				if k, _, hasEq := strings.Cut(lit.Value, "="); hasEq {
					if k = strings.TrimSuffix(k, "+"); slices.Contains(riskyEnv, k) {
						s.fail("setting %s can redirect what commands run", k)
					}
					continue
				}
			}
		}
		s.fail("%s is given %s, which is not a fixed variable name", cmd, source(a))
	}
}

// assigned returns the name that a word such as NAME=value or NAME+=value
// assigns to. One with a quoted name is an ordinary word.
func assigned(w *syntax.Word) (string, bool) {
	lit, ok := w.Parts[0].(*syntax.Lit)
	if !ok {
		return "", false
	}
	k, _, ok := strings.Cut(lit.Value, "=")
	k = strings.TrimSuffix(k, "+")
	return k, ok && syntax.ValidName(k)
}

// script records the script an interpreter runs: the word at j, or the file
// that is redirected to its standard input last. A script piped in cannot be
// named.
func (s *refScan) script(args []*syntax.Word, words []string, known []bool, j int, redirs []*syntax.Redirect, interp string) {
	if j < len(words) && words[j] != "-s" && words[j] != "-" {
		if !known[j] {
			s.fail("%s runs %s, which is not a fixed word", interp, source(args[j]))
			return
		}
		s.add(words[j])
		return
	}
	var in *syntax.Redirect
	for _, r := range redirs {
		if r.N == nil && slices.Contains(stdin, r.Op) || r.N != nil && r.N.Value == "0" {
			in = r
		}
	}
	if in == nil || in.Op != syntax.RdrIn {
		s.fail("%s reads its script from standard input", interp)
		return
	}
	w, ok := literal(in.Word)
	if !ok {
		s.fail("%s reads a script from %s, which is not a fixed word", interp, source(in.Word))
		return
	}
	s.add(w)
}

// literal returns a word's value when it is fixed: only literal text and
// quotes, with no expansion, glob, brace or tilde. A [ alone is the test
// command, not a glob.
func literal(w *syntax.Word) (string, bool) {
	if w.Lit() == "[" {
		return "[", true
	}
	for _, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "*?[{~") {
				return "", false
			}
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for _, q := range p.Parts {
				if _, ok := q.(*syntax.Lit); !ok {
					return "", false
				}
			}
		default:
			return "", false
		}
	}
	// Fields does quote removal, including backslashes; with no expansion
	// or glob it yields the word as sh would pass it.
	v, err := expand.Fields(&expand.Config{}, w)
	if err != nil || len(v) != 1 {
		return "", false
	}
	return v[0], true
}

func source(w *syntax.Word) string {
	var b strings.Builder
	syntax.NewPrinter().Print(&b, w)
	return b.String()
}
