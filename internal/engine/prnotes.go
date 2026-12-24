package engine

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// maxPRNotes bounds the optional review notes in the PR body, so they
// leave room for the carries and what needs a decision.
const maxPRNotes = 15000

// prAdvice is the line near the top of the PR body that counts the notes.
func prAdvice(r *report.Report) string {
	if n := r.ReviewNotes(); n > 0 {
		return plural(n, "optional review note", "optional review notes") + ". Notes do not affect readiness.\n\n"
	}
	return ""
}

// prNotes lists the advisory notes under their original carry. A note that
// does not fit in maxPRNotes is counted.
func prNotes(r *report.Report) string {
	var b strings.Builder
	left := 0
	group := func(name string, cs []report.Check) {
		wrote := false
		for _, c := range cs {
			if !c.Advisory() {
				continue
			}
			s := prNote(c)
			if !wrote {
				s = "- " + name + "\n" + s
			}
			if b.Len()+len(s) > maxPRNotes {
				left++
				continue
			}
			b.WriteString(s)
			wrote = true
		}
	}
	for _, res := range r.Results {
		group(short(res.Carry.SHA)+" · "+codeSpan(res.Carry.Subject), res.Checks)
	}
	group("Final tree", r.FinalChecks)
	if left > 0 {
		fmt.Fprintf(&b, "\n%s not shown here; rebasebot report --json --full shows every note.\n", plural(left, "more optional review note is", "more optional review notes are"))
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nOptional review notes:\n\n" + b.String()
}

// prNote is one note and its lines.
func prNote(c report.Check) string {
	lead := c.Name
	if c.Path != "" {
		lead += " " + codeSpan(c.Path)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  - %s: %s\n", lead, codeSpan(c.Evidence))
	for _, l := range c.Shown() {
		b.WriteString("    - " + codeSpan(l) + "\n")
	}
	return b.String()
}
