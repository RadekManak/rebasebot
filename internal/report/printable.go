package report

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// colours matches the escape sequences that only colour or style text,
// which test logs are full of.
var colours = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// Printable is text that is safe to write to a terminal: it can neither
// move the cursor, rewrite a line, nor reorder what is read. Line breaks
// and tabs stay, colours go, and any other character without a picture of
// its own shows as its escape, as in \x1b.
func Printable(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\r\n", "\n")
	if strings.Contains(s, "\x1b") {
		s = colours.ReplaceAllString(s, "")
	}
	hidden := func(c rune) bool {
		switch c {
		case '\n', '\t':
			return false
		case '\u200c', '\u200d':
			// Joiners shape letters and emoji.
			return false
		}
		return unicode.In(c, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	}
	if !strings.ContainsFunc(s, hidden) {
		return s
	}
	var b strings.Builder
	for _, c := range s {
		switch {
		case !hidden(c):
			b.WriteRune(c)
		case c == '\r':
			b.WriteString(`\r`)
		case c < 0x100:
			fmt.Fprintf(&b, `\x%02x`, c)
		case c < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			fmt.Fprintf(&b, `\U%08x`, c)
		}
	}
	return b.String()
}

// OneLine is Printable text on one line.
func OneLine(s string) string {
	return strings.NewReplacer("\n", " ", "\t", " ").Replace(strings.TrimRight(Printable(s), "\n"))
}
