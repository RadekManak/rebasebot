package report

import (
	"fmt"
	"slices"
)

// Advisory reports whether c is a note to review: a
// line-level finding that a rule or generated path makes advisory, a carry
// whose pull request upstream merged in another form, one that upstream has too
// and has worked on since, the commits that a carry folds, or a whole conflict
// that a commit of the fork holds. Other notes record how the tool worked.
func (c Check) Advisory() bool {
	return c.Result == Note && c.Kind != "" && slices.Contains([]string{CheckForkChange, CheckCarryOrigin, CheckFolded, "no-new-markers", "upstream-preserved", "intent-preserved"}, c.Name)
}

// OfMerge reports whether c is about what a merge of the fork decided.
func (c Check) OfMerge() bool { return c.Name == CheckFolded || c.Name == CheckRecovered }

// Shown are the lines that a summary shows below the finding: the commits
// that a carry folds, the files that a merge settled, or what upstream's version of a
// carry does not contain. It has the first of many.
func (c Check) Shown() []string {
	const n = 10
	switch {
	case !c.OfMerge() && c.Name != CheckForkChange:
		return nil
	case len(c.Lines) <= n+1:
		return c.Lines
	}
	where := "rebasebot show"
	switch {
	case c.Kind == ForkChangePartlyMerged && c.Result == Flag:
		where += " " + abbrev(c.Commit)
	case c.Name == CheckForkChange:
		where = "rebasebot report --json --full"
	}
	return append(slices.Clone(c.Lines[:n]), fmt.Sprintf("and %d more, which %s lists", len(c.Lines)-n, where))
}

// ReviewNotes counts the advisory notes on the results and the final tree.
func (r *Report) ReviewNotes() int {
	n := 0
	count := func(cs []Check) {
		for _, c := range cs {
			if c.Advisory() {
				n++
			}
		}
	}
	for _, res := range r.Results {
		count(res.Checks)
	}
	count(r.FinalChecks)
	return n
}
