package convert

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// Word is one command-line argument after static evaluation: known text,
// and parts only the running job can fill in.
type Word struct {
	Parts []Part
	// Cond is the shell condition the argument depends on, if any.
	Cond string
}

// Part is a run of known text, or, when Why is set, shell source whose
// value the input does not give.
type Part struct {
	Text string
	// Var is the variable Text refers to, without $ or braces.
	Var string
	Why string
	// Hidden marks a Text that leaves out part of the shell source.
	Hidden bool
}

func literal(s string) Word { return Word{Parts: []Part{{Text: s}}} }

// Static returns the word's text when all of it is known.
func (w Word) Static() (string, bool) {
	var b strings.Builder
	for _, p := range w.Parts {
		if p.Why != "" {
			return "", false
		}
		b.WriteString(p.Text)
	}
	return b.String(), true
}

// Why explains every part the input does not give.
func (w Word) Why() string {
	var out []string
	for _, p := range w.Parts {
		if p.Why != "" {
			out = append(out, p.Why)
		}
	}
	return strings.Join(dedupe(out), "; ")
}

// String is the word as a person would write it in the old command.
func (w Word) String() string {
	var b strings.Builder
	for i, p := range w.Parts {
		b.WriteString(p.source(w.Parts[i+1:]))
	}
	return b.String()
}

var extendsName = regexp.MustCompile(`^[A-Za-z0-9_\[]`)

// source is the part's text, or for a variable its reference, with braces
// only where the text after it would extend the name.
func (p Part) source(rest []Part) string {
	if p.Var == "" {
		return p.Text
	}
	if len(rest) > 0 && rest[0].Why == "" && extendsName.MatchString(rest[0].Text) {
		return "${" + p.Var + "}"
	}
	return "$" + p.Var
}

// Shell is the word quoted for a command line: known text literally, and
// the rest expanded by the job's shell.
func (w Word) Shell() string {
	if s, ok := w.Static(); ok {
		return policy.ShellWord(s)
	}
	return `"` + w.inDouble() + `"`
}

func (w Word) inDouble() string {
	var b strings.Builder
	for i, p := range w.Parts {
		if p.Why != "" {
			b.WriteString(p.source(w.Parts[i+1:]))
			continue
		}
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(p.Text))
	}
	return b.String()
}

// Cut splits the word around the first sep in its known text.
func (w Word) Cut(sep string) (before, after Word, found bool) {
	for i, p := range w.Parts {
		if j := strings.Index(p.Text, sep); p.Why == "" && j >= 0 {
			before, after = w.split(i, j, len(sep))
			return before, after, true
		}
	}
	return w, Word{}, false
}

// CutLast splits the word around the last sep in its known text.
func (w Word) CutLast(sep string) (before, after Word, found bool) {
	for i := len(w.Parts) - 1; i >= 0; i-- {
		if j := strings.LastIndex(w.Parts[i].Text, sep); w.Parts[i].Why == "" && j >= 0 {
			before, after = w.split(i, j, len(sep))
			return before, after, true
		}
	}
	return w, Word{}, false
}

// split cuts n bytes at offset off of part i out of the word.
func (w Word) split(i, off, n int) (before, after Word) {
	text := w.Parts[i].Text
	before.Parts = append(slices.Clone(w.Parts[:i]), known(text[:off])...)
	after.Parts = append(known(text[off+n:]), w.Parts[i+1:]...)
	return before, after
}

func known(s string) []Part {
	if s == "" {
		return nil
	}
	return []Part{{Text: s}}
}

// TrimPrefix removes prefix from the word's leading known text.
func (w Word) TrimPrefix(prefix string) Word {
	if len(w.Parts) == 0 || w.Parts[0].Why != "" || !strings.HasPrefix(w.Parts[0].Text, prefix) {
		return w
	}
	out := Word{Cond: w.Cond, Parts: known(strings.TrimPrefix(w.Parts[0].Text, prefix))}
	out.Parts = append(out.Parts, w.Parts[1:]...)
	return out
}

func (w Word) empty() bool { return w.String() == "" }

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// marks holds the parts and conditions that stand in expanded strings as
// private-use runes, so the shell expansion rules of quoting, splitting
// and concatenation apply around values the input does not give.
type marks struct {
	parts []Part
	conds []string
}

const (
	partOpen, partClose = "\ue000", "\ue001"
	condOpen, condClose = "\ue002", "\ue003"
)

func (m *marks) part(p Part) string {
	m.parts = append(m.parts, p)
	return fmt.Sprintf("%s%d%s", partOpen, len(m.parts)-1, partClose)
}

func (m *marks) cond(c string) string {
	m.conds = append(m.conds, c)
	return fmt.Sprintf("%s%d%s", condOpen, len(m.conds)-1, condClose)
}

var (
	partMark = regexp.MustCompile(partOpen + `(\d+)` + partClose)
	condMark = regexp.MustCompile(condOpen + `(\d+)` + condClose)
	anyMark  = regexp.MustCompile("[\ue000-\ue003]")
)

func marked(s string) bool { return anyMark.MatchString(s) }

// word decodes an expanded string. An expansion that broke a mark, such as
// ${X%y} on an unknown X, gives no word.
func (m *marks) word(s string) (Word, bool) {
	var w Word
	var conds []string
	for _, c := range condMark.FindAllStringSubmatch(s, -1) {
		i, _ := strconv.Atoi(c[1])
		conds = append(conds, m.conds[i])
	}
	w.Cond = strings.Join(dedupe(conds), " && ")
	s = condMark.ReplaceAllString(s, "")
	last := 0
	for _, loc := range partMark.FindAllStringSubmatchIndex(s, -1) {
		w.Parts = append(w.Parts, known(s[last:loc[0]])...)
		i, _ := strconv.Atoi(s[loc[2]:loc[3]])
		w.Parts = append(w.Parts, m.parts[i])
		last = loc[1]
	}
	w.Parts = append(w.Parts, known(s[last:])...)
	for _, p := range w.Parts {
		if p.Why == "" && marked(p.Text) {
			return Word{}, false
		}
	}
	return w, true
}

// many reports whether s stands for any number of words that the input does
// not give, as "$@" does.
func (m *marks) many(s string) bool {
	w, _ := m.word(s)
	return len(w.Parts) == 1 && (w.Parts[0].Var == "@" || w.Parts[0].Var == "*" || w.Parts[0].Why != "" && strings.HasSuffix(w.Parts[0].Text, "[@]}"))
}

// text decodes a string for a person, with unknown parts as shell source.
func (m *marks) text(s string) string {
	if w, ok := m.word(s); ok {
		return w.String()
	}
	return anyMark.ReplaceAllString(s, "?")
}
