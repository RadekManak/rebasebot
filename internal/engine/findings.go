package engine

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Bounds on the open findings in the PR body and the check. A finding's
// evidence and lines come from the repository, where one can be a whole
// minified file.
const (
	maxFindingsText = 15000
	maxFindingLines = 5
	maxFindingLine  = 300
)

// openFindings lists what still needs a fix or a decision, under its
// carry: every path a finding is about, its evidence and its first lines.
// It is empty when nothing is open. A finding on a carry that only waits
// for another is left out, and so are the final tree's while a carry is
// pending, since both go away once the conflict is settled.
func openFindings(r *report.Report) string {
	var b strings.Builder
	left, pending := 0, false
	group := func(name string, cs []report.Check) {
		wrote := false
		for _, c := range cs {
			if !c.Open() || c.Name == "dependencies-resolved" {
				continue
			}
			s := findingItem(c)
			if !wrote {
				s = "- " + name + "\n" + s
			}
			if left > 0 || b.Len()+len(s) > maxFindingsText {
				left++
				continue
			}
			b.WriteString(s)
			wrote = true
		}
	}
	for _, res := range r.Results {
		group(short(res.Carry.SHA)+" · "+codeSpan(res.Carry.Subject), res.Checks)
		pending = pending || res.Outcome == report.Pending
	}
	if !pending {
		group("Final tree", r.FinalChecks)
	}
	if left > 0 {
		fmt.Fprintf(&b, "\n%s not shown here; rebasebot report --json --full shows every finding.\n", plural(left, "more finding is", "more findings are"))
	}
	if b.Len() == 0 {
		return ""
	}
	return "Findings that need a fix or a decision:\n\n" + b.String()
}

// findingItem is one finding with its paths and lines.
func findingItem(c report.Check) string {
	what := string(c.Result)
	if c.ID != "" {
		what += " " + c.ID
	}
	what += " · " + c.Name
	if c.Kind != "" {
		what += " (" + c.Kind + ")"
	}
	at := place(c, codeSpan)
	if c.Command != "" {
		at = codeSpan(clipTo(c.Command, maxFindingLine))
	}
	if at != "" {
		what += " " + at
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  - %s: %s\n", what, codeSpan(clipTo(c.Evidence, 3*maxFindingLine)))
	for _, l := range shownLines(c) {
		if s := codeSpan(l); s != "" {
			fmt.Fprintf(&b, "    - %s\n", s)
		}
	}
	return b.String()
}

// shownLines are the first lines of a finding, or the last of a command's
// output, each cut short, and a count of the rest. Those that say
// what a merge decided are what a person has to look at, so there are more.
func shownLines(c report.Check) []string {
	if c.OfMerge() {
		out := slices.Clone(c.Shown())
		for i := range out {
			out[i] = clipTo(out[i], maxFindingLine)
		}
		return out
	}
	ls, n := c.Lines, len(c.Lines)-maxFindingLines
	if n > 0 && c.Command != "" {
		ls = ls[n:]
	}
	var out []string
	for _, l := range limit(ls, maxFindingLines) {
		out = append(out, clipTo(l, maxFindingLine))
	}
	switch {
	case n > 0 && c.Command != "":
		out = append([]string{fmt.Sprintf("... %d earlier", n)}, out...)
	case n > 0:
		out = append(out, fmt.Sprintf("... %d more", n))
	}
	return out
}

// place names what a finding is about: its path, or the first of several.
func place(c report.Check, show func(string) string) string {
	var out []string
	ps := about(c)
	for _, p := range limit(ps, maxFindingLines) {
		out = append(out, show(p))
	}
	s := strings.Join(out, ", ")
	if n := len(ps) - len(out); n > 0 {
		s += fmt.Sprintf(" and %d more", n)
	}
	return s
}

// asWritten shows a path in a review note, which is plain text.
func asWritten(p string) string { return p }

func clipTo(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
