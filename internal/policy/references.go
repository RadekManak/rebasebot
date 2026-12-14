package policy

import (
	"path"
	"slices"
	"strings"
)

// References returns the repository paths a shell command runs directly:
// a command word with a slash, such as ./hack/verify.sh, and the script an
// interpreter such as sh or python3 is given. It errs toward finding too
// much, because a quote does not group words here and an operator inside
// one still separates commands. ambiguous lists words that name a local
// script this cannot resolve, such as one with $ or a glob, or any after
// cd. Files a script reads, or a Makefile behind make, are not direct
// references; they come from the candidate.
func References(command string) (paths, ambiguous []string) {
	pos, interp, skip, moved := true, false, 0, false
	add := func(w string) {
		switch {
		case strings.HasPrefix(w, "/") || strings.HasPrefix(w, "~"):
		case strings.ContainsAny(w, "$*?[]{}") || moved:
			ambiguous = append(ambiguous, w)
		default:
			p := path.Clean(w)
			if p != "." && p != ".." && !strings.HasPrefix(p, "../") && !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	words := tokens(command)
	for i := 0; i < len(words); i++ {
		w := words[i]
		switch {
		case isOperator(w):
			pos, interp, skip = true, false, 0
			if w == "<" || w == ">" {
				i++
			}
		case interp:
			if w == "-c" || w == "-m" {
				interp = false
			} else if !strings.HasPrefix(w, "-") {
				add(w)
				interp = false
			}
		case !pos:
		case skip > 0 && !strings.HasPrefix(w, "-"):
			skip--
		case strings.HasPrefix(w, "-") || isAssignment(w) || slices.Contains(keywords, w):
		case slices.Contains(wrappers, w):
			if w == "timeout" {
				skip = 1
			}
		default:
			pos = false
			if w == "cd" || w == "pushd" {
				moved = true
			}
			if strings.Contains(w, "/") {
				add(w)
			}
			interp = slices.Contains(interpreters, path.Base(w))
		}
	}
	return paths, ambiguous
}

var (
	keywords     = []string{"if", "then", "else", "elif", "do", "while", "until", "!", "{", "}", "time"}
	wrappers     = []string{"env", "exec", "command", "builtin", "nice", "nohup", "timeout", "xargs"}
	interpreters = []string{"sh", "bash", "dash", "zsh", "ksh", "python", "python2", "python3", "perl", "ruby", "node", "source", "."}
)

func isOperator(w string) bool {
	return slices.Contains([]string{";", "&", "|", "(", ")", "`", "$(", "\n", "<", ">"}, w)
}

func isAssignment(w string) bool {
	name, _, ok := strings.Cut(w, "=")
	if !ok || name == "" {
		return false
	}
	for i, c := range name {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// tokens splits a command into words and operators. Quotes are removed
// without grouping, and a backslash escapes the next character.
func tokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			if s[i] != '\n' {
				cur.WriteByte(s[i])
			}
		case c == '\'' || c == '"':
		case c == ' ' || c == '\t' || c == '\r':
			flush()
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			flush()
			out = append(out, "$(")
			i++
		case strings.IndexByte(";&|()`<>\n", c) >= 0:
			flush()
			out = append(out, string(c))
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}
