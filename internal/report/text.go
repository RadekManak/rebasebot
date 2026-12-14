package report

import (
	"fmt"
	"io"
	"strings"
)

// WriteText renders the report for a terminal. It leads with what happened
// and ends with the commands that work next.
func WriteText(w io.Writer, r *Report, explain bool) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	switch {
	case r.Outcome == UpToDate:
		p("Up to date. Upstream %s is already part of %s.", short(r.Inputs.Onto), short(r.Inputs.DestTip))
	case r.Command == "plan":
		writePlan(w, r, explain)
	case r.Command == "audit":
		landed, missing := 0, 0
		for _, res := range r.Results {
			if res.Landed != nil {
				landed++
			} else if res.Outcome == Dropped {
				missing++
			}
		}
		p("Audited %s after sync merge %s against their original carries.", plural(landed, "landed commit", "landed commits"), short(r.SyncMerge))
		if missing > 0 {
			p("%s did not land.", capitalize(plural(missing, "original carry", "original carries")))
		}
		writeFindings(w, r)
	default:
		writePlanLine(w, r)
		if r.Plan.Reproduction.Result == Fail {
			p("The plan does not reproduce the destination branch, so nothing was replayed.")
			p("  %s", r.Plan.Reproduction.Evidence)
			for _, l := range limit(r.Plan.Reproduction.Lines, 10) {
				p("  %s", l)
			}
			break
		}
		c := r.Counts()
		p("Replayed %d carries onto %s: %s.", len(r.Results), short(r.Inputs.Onto), counts(c))
		writeFindings(w, r)
		if r.Comparison != nil {
			cmp := r.Comparison
			p("Compared with what landed after %s: %d of %d carries paired, %d with the same tree.", short(cmp.SyncMerge), cmp.Matched, len(r.Results), cmp.SameTree)
			if n := len(cmp.UnmatchedOriginal); n > 0 {
				p("  %d originals have no landed commit: %s", n, shorts(cmp.UnmatchedOriginal, 8))
			}
			if n := len(cmp.UnmatchedLanded); n > 0 {
				var ss []string
				for _, u := range cmp.UnmatchedLanded {
					ss = append(ss, u.Carry.SHA)
				}
				p("  %d landed commits have no original: %s", n, shorts(ss, 8))
			}
		}
	}
	p("")
	p("Outcome: %s. %s.", r.Outcome, capitalize(r.Reason))
	if r.Command != "plan" && r.Command != "audit" {
		if r.Inputs.Policy == "none" {
			p("No repository checks configured. Nothing pushed.")
		} else {
			p("%s was not applied. Nothing pushed.", "Repository policy")
		}
	}
	if r.Session != nil && r.Head != "" {
		p("Saved locally in %s. Head %s is at %s.", r.Session.Dir, short(r.Head), r.Session.Ref)
	}
	if len(r.NextActions) > 0 {
		p("")
		for _, a := range r.NextActions {
			p("To %s, run %s", a.Description, a.Command)
		}
	}
}

func writePlanLine(w io.Writer, r *Report) {
	from := "the merge base " + short(r.Plan.SourceOld)
	if r.Plan.PreviousSync != "" {
		from = "previous sync " + short(r.Plan.PreviousSync)
	}
	fmt.Fprintf(w, "Planned %d carries from %s since %s, onto %s.\n", len(r.Plan.Carries), short(r.Plan.DestTip), from, short(r.Plan.SourceNew))
}

func writePlan(w io.Writer, r *Report, explain bool) {
	writePlanLine(w, r)
	if explain {
		for _, e := range r.Plan.Explain {
			fmt.Fprintf(w, "  %s\n", e)
		}
	}
	for i, c := range r.Plan.Carries {
		fmt.Fprintf(w, "%3d. %s %s", i+1, short(c.SHA), c.Subject)
		if c.Kind == KindRecovered {
			fmt.Fprintf(w, " [recovered]")
		}
		fmt.Fprintln(w)
		if explain {
			fmt.Fprintf(w, "     phase %d, first-parent %d, topo %d: %s\n", c.Phase, c.FirstParentIndex+1, c.TopoIndex+1, c.Reason)
		}
	}
	fmt.Fprintf(w, "Reproduction: %s. %s\n", r.Plan.Reproduction.Result, r.Plan.Reproduction.Evidence)
	for _, l := range limit(r.Plan.Reproduction.Lines, 10) {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

func writeFindings(w io.Writer, r *Report) {
	for _, res := range r.Results {
		bad := res.Outcome == Pending || res.Outcome == Dropped || len(res.BlockedBy) > 0 || Worst(res.Checks) == Flag || Worst(res.Checks) == Fail
		if !bad {
			continue
		}
		fmt.Fprintf(w, "%s %s · %s\n", res.Outcome, short(res.Carry.SHA), res.Carry.Subject)
		if res.Landed != nil && r.Command == "audit" {
			fmt.Fprintf(w, "  landed as %s\n", short(res.Landed.SHA))
		}
		for _, c := range res.Conflicts {
			fmt.Fprintf(w, "  conflict in %s (%s)\n", c.Path, strings.Join(c.Types, ", "))
		}
		if res.Evidence != "" {
			fmt.Fprintf(w, "  %s\n", res.Evidence)
		}
		writeChecks(w, res.Checks)
	}
	if Worst(r.FinalChecks) == Flag || Worst(r.FinalChecks) == Fail {
		fmt.Fprintf(w, "Final tree %s\n", short(r.FinalTree))
		writeChecks(w, r.FinalChecks)
	}
}

func writeChecks(w io.Writer, cs []Check) {
	n, total := 0, 0
	for _, c := range cs {
		if c.Result == Flag || c.Result == Fail {
			total++
		}
	}
	for _, c := range cs {
		if c.Result != Flag && c.Result != Fail {
			continue
		}
		if n++; n > 8 {
			fmt.Fprintf(w, "  ... and %d more; --json lists every finding\n", total-8)
			return
		}
		loc := c.Path
		if c.Line > 0 {
			loc = fmt.Sprintf("%s:%d", c.Path, c.Line)
		}
		kind := c.Name
		if c.Kind != "" {
			kind += " (" + c.Kind + ")"
		}
		if loc != "" {
			loc = " " + loc
		}
		fmt.Fprintf(w, "  %s %s%s: %s\n", c.Result, kind, loc, c.Evidence)
		for _, l := range limit(c.Lines, 3) {
			fmt.Fprintf(w, "    | %s\n", strings.TrimSpace(l))
		}
		if len(c.Lines) > 3 {
			fmt.Fprintf(w, "    | ... %d more\n", len(c.Lines)-3)
		}
	}
}

func counts(c map[CarryOutcome]int) string {
	var parts []string
	for _, o := range []CarryOutcome{Clean, Pending, Empty, Rule, Proposed, Dropped} {
		if c[o] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c[o], strings.ToLower(string(o))))
		}
	}
	if len(parts) == 0 {
		return "nothing to replay"
	}
	return strings.Join(parts, ", ")
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func shorts(xs []string, n int) string {
	var out []string
	for _, x := range limit(xs, n) {
		out = append(out, short(x))
	}
	if len(xs) > n {
		out = append(out, "...")
	}
	return strings.Join(out, " ")
}

func limit(xs []string, n int) []string {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
