package convert

import (
	"fmt"
	"regexp"
	"strings"
)

const redacted = "<redacted>"

// secrets match values that are secrets themselves, wherever an input
// holds one in place of the path to its file.
var secrets = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`https://hooks\.slack\.com/[^\s'"]+`),
	regexp.MustCompile(`\b(gh[pousr]_|github_pat_|glpat-|xox[a-z]-)[A-Za-z0-9_-]+`),
	regexp.MustCompile(`(https?://)[^\s/@'"$]+@`),
}

func redact(s string) string {
	for i, re := range secrets {
		with := redacted
		if i == len(secrets)-1 {
			with = "${1}" + redacted + "@"
		}
		s = re.ReplaceAllString(s, with)
	}
	return s
}

func (c *Conversion) redact() {
	for _, s := range []*string{&c.Dest, &c.Policy, &c.Sync, &c.Reason} {
		*s = redact(*s)
	}
	for _, list := range [][]string{c.Setup, c.Suggestions} {
		for i := range list {
			list[i] = redact(list[i])
		}
	}
	for _, items := range [][]Item{c.Exact, c.Different, c.NotConverted} {
		for i := range items {
			it := &items[i]
			for _, s := range []*string{&it.Setting, &it.Value, &it.Now, &it.Differs, &it.Why, &it.Do} {
				*s = redact(*s)
			}
		}
	}
}

// Text renders the conversion for a person.
func (c *Conversion) Text() string {
	var b strings.Builder
	head := c.Source.String()
	if c.Dest != "" {
		head = c.Dest + prefixed(" from ", head)
	}
	fmt.Fprintf(&b, "%s\n", head)
	switch c.Status {
	case Skipped:
		fmt.Fprintf(&b, "Nothing to convert: %s.\n", c.Reason)
		return b.String()
	case NeedsPerson:
		fmt.Fprintf(&b, "Converted, except for %s a person has to settle.\n", count(len(c.NotConverted), "setting"))
	default:
		fmt.Fprintf(&b, "Converted. No setting needs a person.\n")
	}
	fmt.Fprintf(&b, "\nPolicy, to commit as .rebasebot.yaml on %s with the subject %q\n\n%s", c.Dest, c.CommitSubject, indent(c.Policy, "    "))
	fmt.Fprintf(&b, "\nJob\n\n%s", indent(strings.Join(append(c.Setup, c.Sync), "\n"), "    "))
	if len(c.Exact) > 0 {
		b.WriteString("\nConverted exactly\n")
		for _, it := range c.Exact {
			it.write(&b)
		}
	}
	if len(c.Different) > 0 {
		b.WriteString("\nConverted, but it behaves differently\n")
		for _, it := range c.Different {
			it.write(&b)
		}
	}
	if len(c.NotConverted) > 0 {
		b.WriteString("\nNot converted\n")
		for _, it := range c.NotConverted {
			it.write(&b)
		}
	}
	if len(c.Suggestions) > 0 {
		b.WriteString("\nSuggestions\n")
		for _, s := range c.Suggestions {
			b.WriteString(wrap("- "+s, "  ", "    "))
		}
	}
	return b.String()
}

func (s Source) String() string {
	out := s.File
	if s.Line > 0 {
		out += fmt.Sprintf(":%d", s.Line)
	}
	return out + prefixed(", job ", s.Job)
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func (it Item) write(b *strings.Builder) {
	head := it.Setting + prefixed(" ", it.Value)
	if it.Default {
		head += " (Python did this without a flag)"
	}
	b.WriteString(wrap(head, "  ", "      "))
	for _, p := range []struct{ label, text string }{{"Now: ", it.Now}, {"", it.Differs}, {"Why: ", it.Why}, {"Do: ", it.Do}} {
		if p.text != "" {
			t := p.label + p.text
			if !strings.HasSuffix(t, ".") {
				t += "."
			}
			b.WriteString(wrap(t, "      ", "      "))
		}
	}
}

func indent(s, by string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(strings.TrimRight(by+l, " ") + "\n")
	}
	return b.String()
}

const width = 88

// wrap fills text to the report's width. Words are never broken.
func wrap(s, first, rest string) string {
	var b strings.Builder
	line := first
	for i, w := range strings.Fields(s) {
		switch {
		case i == 0:
			line += w
		case len(line)+1+len(w) > width:
			b.WriteString(line + "\n")
			line = rest + w
		default:
			line += " " + w
		}
	}
	return b.String() + line + "\n"
}
