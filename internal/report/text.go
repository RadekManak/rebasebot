package report

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// WriteText renders the report for a terminal. It leads with what happened
// and ends with the commands that work next.
func WriteText(w io.Writer, r *Report, explain bool) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	switch r.Command {
	case "status", "next", "edit", "show", "continue", "drop", "accept":
		writeRepair(w, r)
		return
	case "publish", "push", "resume":
		writePublish(w, r)
		return
	}
	switch {
	case r.Outcome == UpToDate:
		p("Up to date. Upstream %s is already part of %s.", short(r.Inputs.Onto), short(r.Inputs.DestTip))
		writePreparation(w, r)
	case r.SyncMerge == "" && len(r.Results) == 0 && r.Command != "plan" && r.Command != "audit" && len(r.Preparation) > 0 && r.Plan.SourceOld == "":
		p("Upstream %s is already part of %s, so nothing was replayed.", short(r.Inputs.Onto), short(r.Inputs.DestTip))
		writePreparation(w, r)
		writeFindings(w, r)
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
		if r.Command == "replay" {
			// replay --stop-at says where it stopped and what it opened.
			for _, l := range r.Summary {
				p("%s", l)
			}
		} else if r.Stop != nil && r.Stop.At != "" {
			p("The replay is stopped at %s for review (--stop-at %s).", short(r.Stop.At), r.Stop.Arg())
		}
		if len(r.NextActions) > 0 && strings.HasPrefix(r.NextActions[0].Command, "rebasebot next") {
			p("Run %s to %s.", r.NextActions[0].Command, r.NextActions[0].Description)
		}
		writePreparation(w, r)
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
	switch {
	case r.Command == "plan" || r.Command == "audit":
	case r.Publish != nil:
		p("%s", repositoryLine(r))
	default:
		p("%s Nothing pushed.", repositoryLine(r))
	}
	if r.Session != nil && r.Head != "" {
		p("Saved locally in %s. Head %s is at %s.", r.Session.Dir, short(r.Head), r.Session.Ref)
	}
	if r.Publish != nil {
		for _, l := range r.Summary {
			p("%s", l)
		}
		writePublishDetail(w, r)
	}
	if len(r.NextActions) > 0 {
		p("")
		for _, a := range r.NextActions {
			p("To %s, run %s", a.Description, a.Command)
		}
	}
}

// writePreparation says what regenerate and refresh did, or why they did
// not run.
func writePreparation(w io.Writer, r *Report) {
	for _, pr := range r.Preparation {
		name := capitalize(pr.Name)
		switch pr.Status {
		case PrepCommitted:
			fmt.Fprintf(w, "%s committed %s · %s.\n", name, short(pr.Commit), pr.Subject)
		case PrepEmpty:
			fmt.Fprintf(w, "%s changed nothing, so it wrote no commit.\n", name)
		case PrepNotRun:
			fmt.Fprintf(w, "%s did not run: %s.\n", name, pr.Evidence)
		default:
			fmt.Fprintf(w, "%s %s: %s.\n", name, pr.Status, pr.Evidence)
			for _, l := range limit(pr.Output, 10) {
				fmt.Fprintf(w, "  %s\n", l)
			}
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
		switch c.Tag {
		case policy.TagDrop:
			fmt.Fprintf(w, " [drop: omitted after reproduction]")
		case policy.TagUpstreamPR:
			fmt.Fprintf(w, " [%s]", c.Label())
		}
		fmt.Fprintln(w)
		if explain {
			fmt.Fprintf(w, "     phase %d, first-parent %d, topo %d: %s\n", c.Phase, c.FirstParentIndex+1, c.TopoIndex+1, c.Reason)
			if len(r.Inputs.Policy.Classify) > 0 {
				fmt.Fprintf(w, "     tagged %s: %s\n", c.Label(), c.Classified)
			}
		}
	}
	fmt.Fprintf(w, "Reproduction: %s. %s\n", r.Plan.Reproduction.Result, r.Plan.Reproduction.Evidence)
	for _, l := range limit(r.Plan.Reproduction.Lines, 10) {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

func writeFindings(w io.Writer, r *Report) {
	for _, res := range r.Results {
		bad := res.Outcome == Pending || res.Outcome == Dropped || res.Outcome == Rule || len(res.BlockedBy) > 0 || Worst(res.Checks) == Flag || Worst(res.Checks) == Fail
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
		for _, pr := range res.Rules {
			fmt.Fprintf(w, "  rule %s (line %d) on %s: %s\n", pr.Rule, pr.Line, pr.Path, pr.Evidence)
		}
		writeChecks(w, res.Checks)
	}
	if Worst(r.FinalChecks) == Flag || Worst(r.FinalChecks) == Fail {
		fmt.Fprintln(w, finalHeader(r))
		writeChecks(w, r.FinalChecks)
	}
}

// finalHeader heads the final checks with the tree they checked, when
// there is one.
func finalHeader(r *Report) string {
	if r.FinalTree == "" {
		return "Final checks"
	}
	return "Final tree " + short(r.FinalTree)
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
		if c.Command != "" {
			loc = strconv.Quote(c.Command)
		}
		if loc != "" {
			loc = " " + loc
		}
		label := string(c.Result)
		if c.Result == Flag && c.ID != "" {
			label += " " + c.ID
		}
		if c.Accepted != nil {
			label = "accepted " + c.ID
		}
		fmt.Fprintf(w, "  %s %s%s: %s\n", label, kind, loc, c.Evidence)
		if a := c.Accepted; a != nil {
			fmt.Fprintf(w, "    accepted by %s <%s> (%s, decision %s): %s\n", a.Actor.Name, a.Actor.Email, a.Actor.Kind, a.Decision, a.Reason)
		}
		if c.Command != "" {
			if len(c.Lines) > 5 {
				fmt.Fprintf(w, "    | ... %d earlier lines\n", len(c.Lines)-5)
			}
			for _, l := range c.Lines[max(0, len(c.Lines)-5):] {
				fmt.Fprintf(w, "    | %s\n", l)
			}
			continue
		}
		for _, l := range limit(c.Lines, 3) {
			fmt.Fprintf(w, "    | %s\n", strings.TrimSpace(l))
		}
		if len(c.Lines) > 3 {
			fmt.Fprintf(w, "    | ... %d more\n", len(c.Lines)-3)
		}
	}
}

// repositoryLine summarizes the policy's verify commands.
func repositoryLine(r *Report) string {
	want := len(r.Inputs.Policy.Verify)
	if want == 0 {
		return "No repository checks configured."
	}
	passed, failed, skipped := 0, 0, 0
	for _, c := range r.FinalChecks {
		switch {
		case c.Name != "repository-check":
		case c.Result == Pass:
			passed++
		case c.Kind == "not-run" || c.Kind == "blocked":
			skipped++
		default:
			failed++
		}
	}
	if passed+failed+skipped == 0 {
		return capitalize(plural(want, "repository check", "repository checks")) + " did not run."
	}
	var parts []string
	for _, n := range []struct {
		n    int
		what string
	}{{passed, "passed"}, {failed, "failed"}, {skipped, "not run"}} {
		if n.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n.n, n.what))
		}
	}
	return "Repository checks: " + strings.Join(parts, ", ") + "."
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

// writeRepair renders the repair commands. It says what happened, then
// the recommended command, then the evidence, then the alternatives.
func writeRepair(w io.Writer, r *Report) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	for _, l := range r.Summary {
		p("%s", l)
	}
	if (r.Command == "next" || r.Command == "edit") && r.Focus != nil && r.Focus.Outcome == Pending {
		for _, c := range r.Focus.Checks {
			if c.Name == "no-new-markers" && c.Result == Fail {
				p("In each conflict, the first side is upstream plus earlier carries. The last side is this carry.")
				p("Keep the changes you need and remove the markers.")
				break
			}
		}
	}
	if len(r.NextActions) > 0 {
		a := r.NextActions[0]
		p("")
		p("Next, to %s, run", a.Description)
		p("  %s", a.Command)
	}
	if f := r.Focus; f != nil {
		p("")
		writeFocus(w, r, f)
	}
	if r.Command == "status" {
		writeDecisions(w, r.Decisions)
	}
	switch r.Command {
	case "continue", "drop", "accept", "status":
		if r.Outcome != "" {
			p("")
			p("Outcome: %s. %s.", r.Outcome, capitalize(r.Reason))
			if len(r.Inputs.Policy.Verify) > 0 {
				p("%s", repositoryLine(r))
			}
			if Worst(r.FinalChecks) == Flag || Worst(r.FinalChecks) == Fail {
				p("%s", finalHeader(r))
				writeChecks(w, r.FinalChecks)
			}
		}
	}
	if len(r.NextActions) > 1 {
		p("")
		for _, a := range r.NextActions[1:] {
			p("To %s, run %s", a.Description, a.Command)
		}
	}
}

func writeFocus(w io.Writer, r *Report, f *Focus) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	if f.Worktree != "" {
		p("Repair worktree %s", f.Worktree)
		for _, u := range limit(f.Unsaved, 10) {
			p("  unsaved %s", u)
		}
		for _, u := range limit(f.Untracked, 10) {
			p("  untracked %s (continue leaves it out until you git add it)", u)
		}
	}
	if len(f.Checks) > 0 && (Worst(f.Checks) == Flag || Worst(f.Checks) == Fail) {
		p("Findings on %s:", short(f.Carry))
		writeChecks(w, f.Checks)
	}
	if r.Command == "status" || r.Command == "next" || r.Command == "edit" {
		return
	}
	if len(f.Decisions) > 0 {
		writeDecisions(w, f.Decisions)
	}
	if f.Body != "" {
		p("")
		for _, l := range strings.Split(f.Body, "\n") {
			p("    %s", l)
		}
	}
	if f.OriginalDiff != "" {
		p("")
		p("Original change %s:", short(f.Carry))
		ls := strings.Split(strings.TrimRight(f.OriginalDiff, "\n"), "\n")
		for _, l := range limit(ls, 60) {
			p("%s", l)
		}
		if len(ls) > 60 {
			p("... %d more lines; run git show %s", len(ls)-60, short(f.Carry))
		}
	}
}

func writeDecisions(w io.Writer, ds []Decision) {
	if len(ds) == 0 {
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Decisions, all local:")
	for _, d := range ds {
		what := d.Kind
		if d.Flag != nil {
			what += " " + d.Flag.Name + " " + d.Flag.ID
		}
		line := fmt.Sprintf("  %s %s %s · %s · %s by %s", d.ID, what, short(d.Carry), d.Subject, d.Status, d.Actor.Name)
		if d.Reason != "" {
			line += ": " + d.Reason
		}
		if len(d.FoldedIn) > 0 {
			line += " · folds in " + shorts(d.FoldedIn, 5)
		}
		fmt.Fprintln(w, line)
		if d.Note != "" {
			fmt.Fprintf(w, "    %s\n", d.Note)
		}
	}
}
