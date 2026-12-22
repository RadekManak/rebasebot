package engine

import (
	"html"
	"regexp"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Text the tool did not write, such as a subject, a name, a reason, a path
// or a command's answer, reaches a page only through the functions here.
// It shows as it was written, and on GitHub it notifies nobody and links
// nothing.

// joiner is a zero-width joiner. It splits a mark that would act without
// changing how the text looks.
const joiner = "\u200d"

// maxTicks is the longest run of backticks left whole. GitHub reads no
// fence longer than 80 as inline code, or 255 as a block.
const maxTicks = 64

// inert splits the marks of an HTML comment, as rebasebot finds its own
// section and record in the body by them, and runs of backticks too long
// to fence.
func inert(s string) string {
	s = strings.ReplaceAll(s, "<!--", "<!-"+joiner+"-")
	s = strings.ReplaceAll(s, "-->", "-"+joiner+"->")
	run := strings.Repeat("`", maxTicks)
	return strings.ReplaceAll(s, run, run+joiner)
}

// fenceFor is a run of at least n backticks, longer than any in s.
func fenceFor(s string, n int) string {
	fence := strings.Repeat("`", n)
	for strings.Contains(s, fence) {
		fence += "`"
	}
	return fence
}

// codeSpan shows text as inline code, where GitHub renders no Markdown,
// HTML, reference or mention.
func codeSpan(s string) string {
	s = inert(report.OneLine(s))
	if s == "" {
		return ""
	}
	fence := fenceFor(s, 1)
	// GitHub takes one space off each end when both have one.
	if first, last := s[0], s[len(s)-1]; first == '`' || last == '`' || first == ' ' && last == ' ' {
		s = " " + s + " "
	}
	return fence + s + fence
}

// codeCell is codeSpan inside a table, where a pipe ends the cell even in
// code unless it is escaped.
func codeCell(s string) string { return strings.ReplaceAll(codeSpan(s), "|", `\|`) }

// codeHTML is codeSpan inside an HTML block, where GitHub reads no
// Markdown.
func codeHTML(s string) string {
	return "<code>" + html.EscapeString(inert(report.OneLine(s))) + "</code>"
}

// codeBlock shows a diff as a block of code, line breaks and tabs kept.
func codeBlock(diff string) string {
	diff = inert(report.Printable(diff))
	if !strings.HasSuffix(diff, "\n") {
		diff += "\n"
	}
	fence := fenceFor(diff, 3)
	return fence + "diff\n" + diff + fence
}

// words matches prose with nothing in it that GitHub could act on.
var words = regexp.MustCompile(`^[A-Za-z0-9 ,;()-]*$`)

// sentence shows a reason as prose when it is only words, as the tool's
// own are, and as code otherwise.
func sentence(s string) string {
	if words.MatchString(s) && !live.MatchString(s) {
		return s
	}
	return codeSpan(s)
}

// live matches the marks GitHub acts on in a commit message, where text
// has no code: mentions, issue and PR numbers, and links.
var live = regexp.MustCompile(`(?i)(@|#|\bgh-|\bwww\.|/(?:issues|pulls?|discussions|commit)/)([a-z0-9])`)

// quiet is text for a commit message the tool writes, on one line and
// with each mark that would notify, link or close something split.
func quiet(s string) string {
	s = live.ReplaceAllString(report.OneLine(s), "${1}"+joiner+"${2}")
	return strings.ReplaceAll(s, "://", ":"+joiner+"//")
}
