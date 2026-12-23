package engine

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// leaving reports what the sync takes out of the fork although no carry
// shows it. Commits that only the old upstream had are one note: that is
// what moving to another release line means. A change of the fork's own is a
// flag, since no decision ever dropped it.
func leaving(g git.Repo, r *report.Report) ([]report.Check, error) {
	if r.Plan.SourceOld == "" || r.Plan.Reproduction.Result == report.Fail {
		return nil, nil
	}
	l, err := plan.FindLeaving(g, r.Plan, r.Inputs.Policy, r.FinalTree)
	if err != nil {
		return nil, fmt.Errorf("looking for changes that leave the fork: %w", err)
	}
	var cs []report.Check
	if n := len(l.Commits); n > 0 {
		c := report.Check{Name: report.CheckOldUpstream, Result: report.Note,
			Evidence: fmt.Sprintf("the sync takes out %s that the previous upstream %s had and the new upstream %s lacks", plural(n, "commit", "commits"), short(l.OldUpstream), short(r.Inputs.Onto))}
		for _, x := range l.Commits {
			c.Lines = append(c.Lines, short(x.SHA)+" "+x.Subject)
		}
		cs = append(cs, c)
	}
	if l.Unknown != nil {
		c := report.Check{Name: report.CheckForkChange, Result: report.Note, Evidence: "no plan tells which of the fork's changes the previous sync left out: " + l.Unknown.Error()}
		if up, err := g.IsAncestor(l.OldUpstream, r.Inputs.Onto); err != nil {
			return nil, err
		} else if !up {
			c.Result = report.Flag
		}
		cs = append(cs, c)
	}
	for _, f := range l.Fork {
		why := "an earlier sync left it out because upstream had the change, and the new upstream does not"
		keep := "Cherry-pick it onto the destination to keep it, or accept that it goes"
		switch {
		case r.Plan.Merge():
			why = "the last merged upstream had the change too, the new one does not, and Git's merge takes that for upstream removing it"
			keep = "Cherry-pick it onto the destination after this sync to keep it, or accept that it goes"
		case f.PR != 0:
			why = fmt.Sprintf("an earlier sync left it out because upstream had merged #%d, and the new upstream does not have it", f.PR)
		}
		c := report.Check{Name: report.CheckForkChange, Result: report.Flag,
			Evidence: fmt.Sprintf("%s %s leaves the fork: %s. %s", short(f.Carry.SHA), f.Carry.Subject, why, keep), Paths: f.Paths}
		cs = append(cs, c)
	}
	return cs, nil
}

// prLeaving names the first of the commits that leave with the sync because
// only the previous upstream had them.
func prLeaving(r *report.Report) string {
	c := r.OldUpstream()
	if c == nil {
		return ""
	}
	first, more := report.First(c.Lines)
	var b strings.Builder
	b.WriteString(sentence(capital(c.Evidence)) + ":\n\n")
	for _, l := range first {
		b.WriteString("- " + codeSpan(l) + "\n")
	}
	if more > 0 {
		fmt.Fprintf(&b, "- and %d more, which `rebasebot report --json --full` lists\n", more)
	}
	return b.String() + "\n"
}
