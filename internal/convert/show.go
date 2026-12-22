package convert

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

const redacted = "<redacted>"

// The report quotes the old job's shell code, its values and its errors,
// and any of them can hold a credential. Three rules keep one out. The
// value of a flag that names a secret's file is shown only as an absolute
// path or a variable. A command is quoted without its arguments, unless it
// only looks up refs or filters text. And redact, over all output, removes
// what has the form of a secret.

// quotable are the commands whose arguments the report quotes, and for git
// the subcommands. Jobs use them to pick the upstream ref.
var (
	quotable = []string{"grep", "egrep", "sed", "sort", "head", "tail", "cut", "awk", "tr", "uniq", "wc", "jq", "yq", "basename", "dirname", "date", "cat", "ls", "test", "[", "true", "false"}
	gitReads = []string{"ls-remote", "describe", "rev-parse", "tag", "branch", "log", "show", "for-each-ref", "symbolic-ref"}
)

func quotes(args []*syntax.Word) bool {
	name := args[0].Lit()
	if (name == "[" || name == "test") && slices.ContainsFunc(args, readsSecret) {
		return false
	}
	return slices.Contains(quotable, name) || name == "git" && len(args) > 1 && slices.Contains(gitReads, args[1].Lit())
}

// secretName matches a variable that by its name holds a credential.
var secretName = regexp.MustCompile(`(?i)(token|secret|passw|credential|webhook|auth|_key$|^key$)`)

// readsSecret reports whether n reads a variable named for a credential, so
// that what stands beside it can be its value.
func readsSecret[N syntax.Node](n N) bool {
	found := false
	syntax.Walk(n, func(n syntax.Node) bool {
		p, ok := n.(*syntax.ParamExp)
		found = found || ok && p.Param != nil && secretName.MatchString(p.Param.Value)
		return true
	})
	return found
}

// text is n's source as the report quotes it, with ... for what may hold a
// secret: arguments, values set for one command, and here-documents.
func (s *scanner) text(n syntax.Node) string {
	type span struct{ from, to uint }
	var hide []span
	add := func(from, to syntax.Pos) { hide = append(hide, span{from.Offset(), to.Offset()}) }
	assign := func(as *syntax.Assign) {
		if as.Value != nil {
			add(as.Value.Pos(), as.Value.End())
		}
	}
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CallExpr:
			for _, as := range n.Assigns {
				assign(as)
			}
			if len(n.Args) > 1 && !quotes(n.Args) {
				add(n.Args[1].Pos(), n.Args[len(n.Args)-1].End())
			}
		case *syntax.DeclClause:
			for _, as := range n.Args {
				if as.Name != nil {
					assign(as)
				}
			}
		case *syntax.TestClause:
			if readsSecret(n) {
				add(n.X.Pos(), n.X.End())
				return false
			}
		case *syntax.Redirect:
			if n.Hdoc != nil {
				add(n.Hdoc.Pos(), n.Hdoc.End())
			}
			if n.Op == syntax.WordHdoc {
				add(n.Word.Pos(), n.Word.End())
			}
		case *syntax.ParamExp:
			if n.Param != nil && secretName.MatchString(n.Param.Value) && n.Exp != nil && n.Exp.Word != nil {
				add(n.Exp.Word.Pos(), n.Exp.Word.End())
			}
		}
		return true
	})
	slices.SortFunc(hide, func(a, b span) int { return int(a.from) - int(b.from) })
	var b strings.Builder
	at, end := n.Pos().Offset(), n.End().Offset()
	for _, h := range hide {
		if h.from < at || h.to > end {
			continue
		}
		b.WriteString(s.src[at:h.from] + "...")
		at = h.to
	}
	return b.String() + s.src[at:end]
}

// raw is n's source as written. Only code that reads it may use it.
func (s *scanner) raw(n syntax.Node) string {
	return s.src[n.Pos().Offset():n.End().Offset()]
}

var (
	pathText   = regexp.MustCompile(`^[\w./@%:-]*$`)
	encoded    = regexp.MustCompile(`[A-Za-z0-9+=]{24,}`)
	anyUpper   = regexp.MustCompile(`[A-Z]`)
	anyLower   = regexp.MustCompile(`[a-z]`)
	anyDigit   = regexp.MustCompile(`[0-9]`)
	bareExpr   = regexp.MustCompile(`^\$\{\{[^'"]*\}\}$`)
	flagShape  = regexp.MustCompile(`^--[A-Za-z][A-Za-z0-9-]*$`)
	shortShape = regexp.MustCompile(`^-[A-Za-z]`)
)

// looksEncoded reports a run of characters that reads as an encoded value,
// not as a name.
func looksEncoded(s string) bool {
	return slices.ContainsFunc(encoded.FindAllString(s, -1), func(run string) bool {
		return anyUpper.MatchString(run) && anyLower.MatchString(run) && anyDigit.MatchString(run)
	})
}

// namesFile reports whether a word can only name a file: an absolute path,
// or a path that starts with a variable.
func namesFile(w Word) bool {
	for i, p := range w.Parts {
		switch {
		case p.Why != "" && p.Var == "" && !bareExpr.MatchString(p.Text):
			return false
		case p.Why == "" && (i == 0 && !strings.HasPrefix(p.Text, "/") || !pathText.MatchString(p.Text) || looksEncoded(p.Text)):
			return false
		}
	}
	return len(w.Parts) > 0
}

// unknown is an argument the Python CLI does not have.
type unknown struct {
	word Word
	// at is its position after the program's name, and values how many
	// words after an unknown flag may be its values.
	at, values int
}

// setting names the argument without its value.
func (u unknown) setting() string {
	head, _, _ := u.word.Cut("=")
	name, static := head.Static()
	switch {
	case u.word.Why() != "" && !slices.ContainsFunc(u.word.Parts, func(p Part) bool { return p.Why == "" }):
		return u.word.String()
	case static && flagShape.MatchString(name):
		return name
	case static && shortShape.MatchString(name):
		// The value can follow the letter directly.
		return name[:2]
	}
	return fmt.Sprintf("argument %d after rebasebot", u.at)
}

// secrets match text that is a secret by its form.
var secrets = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`), redacted},
	{regexp.MustCompile(`(https?://)?hooks\.slack\.com/[^\s'"]+`), redacted},
	{regexp.MustCompile(`\b(gh[pousr]_|github_pat_|glpat-|xox[a-z]-|xapp-|sk-|dop_v1_|hvs\.)[A-Za-z0-9_-]{8,}|\b(npm_|pypi-)[A-Za-z0-9_-]{30,}`), redacted},
	{regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{12,}|\bAIza[A-Za-z0-9_-]{30,}`), redacted},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]*)?`), redacted},
	{regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|private-token|job-token|x-[a-z-]*(?:key|token|auth))(\s*:\s*)((?:basic|bearer|token|digest)\s+)?[^\s'"$][^\s'"]*`), "${1}${2}${3}" + redacted},
	{regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9+/=._~-]{8,}`), "${1}" + redacted},
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user|--proxy-user)[ =]?['"]?[^\s:'"]+:)[^\s'"$][^\s'"]*`), "${1}" + redacted},
	// NAME=value and "name": value, unless the value is a variable or path.
	{regexp.MustCompile(`(?i)((?:token|secret|password|passwd|api_?key|access_?key|private_?key|credentials?)['"]?=['"]?)[^\s'"$/<][^\s'"&]*`), "${1}" + redacted},
}

var (
	userInfo = regexp.MustCompile(`([a-z][a-z0-9+.-]*://)([^\s/@'"]+)@`)
	varOnly  = regexp.MustCompile(`^(\$\{?\w+\}?:?)+$`)
	longRun  = regexp.MustCompile(`[A-Za-z0-9+=]{32,}`)
)

// Redact replaces what looks like a secret.
func Redact(s string) string {
	for _, p := range secrets {
		s = p.re.ReplaceAllString(s, p.with)
	}
	s = userInfo.ReplaceAllStringFunc(s, func(m string) string {
		p := userInfo.FindStringSubmatch(m)
		if varOnly.MatchString(p[2]) {
			return m
		}
		return p[1] + redacted + "@"
	})
	return longRun.ReplaceAllStringFunc(s, func(m string) string {
		if looksEncoded(m) {
			return redacted
		}
		return m
	})
}

func (c *Conversion) redact() {
	for _, s := range []*string{&c.Dest, &c.Policy, &c.Sync, &c.Reason} {
		*s = Redact(*s)
	}
	for _, list := range [][]string{c.BeforeFirstRun, c.Setup, c.Suggestions} {
		for i := range list {
			list[i] = Redact(list[i])
		}
	}
	for _, items := range [][]Item{c.Exact, c.Different, c.NotConverted} {
		for i := range items {
			it := &items[i]
			for _, s := range []*string{&it.Setting, &it.Value, &it.Now, &it.Differs, &it.Why, &it.Do} {
				*s = Redact(*s)
			}
		}
	}
}
