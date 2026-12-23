package report

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// WriteText renders the report for a terminal with no working directory,
// so every path prints whole, and no color.
func WriteText(w io.Writer, r *Report, explain bool) {
	WriteTextWith(w, r, TextOptions{Explain: explain})
}

// WriteTextWith renders the report for a terminal. It leads with what
// happened and ends with the commands that work next.
func WriteTextWith(w io.Writer, r *Report, o TextOptions) {
	p := newPrinter(w, r, o)
	switch r.Command {
	case "status", "next", "edit", "show", "continue", "drop", "accept", "arrange":
		p.repair()
	case "publish", "push", "resume":
		p.publish()
	default:
		p.sync()
	}
}

func (p *printer) sync() {
	r := p.r
	switch {
	case r.Outcome == UpToDate:
		p.line("Up to date. Upstream %s is already part of %s.", abbrev(r.Inputs.Onto), abbrev(r.Inputs.DestTip))
		p.preparation()
	case r.SyncMerge == "" && len(r.Results) == 0 && r.Command != "plan" && r.Command != "audit" && len(r.Preparation) > 0 && r.Plan.SourceOld == "":
		p.line("Upstream %s is already part of %s, so nothing was replayed.", abbrev(r.Inputs.Onto), abbrev(r.Inputs.DestTip))
		p.preparation()
		p.findings()
	case r.Command == "plan":
		p.plan()
	case r.Command == "audit" && r.Plan.Merge():
		p.line("Audited merge sync %s: upstream %s into %s, since the merge base %s.", abbrev(r.SyncMerge), abbrev(r.Inputs.Onto), abbrev(r.Inputs.DestTip), abbrev(r.Plan.SourceOld))
		p.landing()
		p.gap()
		p.findings()
		p.landedBy()
	case r.Command == "audit":
		landed := 0
		for _, res := range r.Results {
			if res.Landed != nil {
				landed++
			}
		}
		p.line("Audited %s after sync merge %s against their original carries.", plural(landed, "landed commit", "landed commits"), abbrev(r.SyncMerge))
		p.inventory()
		p.findings()
		p.landedBy()
	default:
		switch r.Command {
		case "verify":
			if r.Session != nil {
				verifiedPR := r.Publish != nil && r.Publish.Action == "verified"
				label := "Verified saved session " + r.Session.ID
				if verifiedPR {
					label = "Verified published session " + r.Session.ID
				}
				if len(r.Inputs.Policy.Verify) == 0 {
					p.line("%s (built-in checks only; no repository verify commands configured).", label)
				} else {
					p.line("%s.", label)
				}
			}
		case "report":
			if r.Session != nil {
				p.line("Saved session %s.", r.Session.ID)
			}
		}
		p.planLine()
		if r.Plan.Reproduction.Result == Fail {
			p.line("The plan does not reproduce the destination branch, so nothing was replayed.")
			p.line("  %s", r.Plan.Reproduction.Evidence)
			for _, l := range limit(r.Plan.Reproduction.Lines, 10) {
				p.raw("  " + l)
			}
			break
		}
		p.graph()
		p.gap()
		if r.Command == "replay" {
			// replay --stop-at says where it stopped and what it opened.
			for _, l := range r.Summary {
				p.line("%s", l)
			}
		} else if r.Stop != nil && r.Stop.At != "" {
			p.line("The replay is stopped at %s for review (--stop-at %s).", abbrev(r.Stop.At), r.Stop.Arg())
		}
		p.preparation()
		p.findings()
		if r.Comparison != nil && r.Plan.Merge() {
			p.landedMerge()
			p.landing()
		} else if r.Comparison != nil {
			cmp := r.Comparison
			p.line("Compared with what landed after %s: %d of %d carries paired, %d with the same tree.", abbrev(cmp.SyncMerge), cmp.Matched, len(r.Results), cmp.SameTree)
			if n := len(cmp.UnmatchedOriginal); n > 0 {
				p.line("  %d originals have no landed commit: %s", n, shorts(cmp.UnmatchedOriginal, 8))
			}
			if n := len(cmp.UnmatchedLanded); n > 0 {
				var ss []string
				for _, u := range cmp.UnmatchedLanded {
					ss = append(ss, u.Carry.SHA)
				}
				p.line("  %d landed commits have no original: %s", n, shorts(ss, 8))
			}
		}
	}
	p.gap()
	p.outcome()
	switch {
	case r.Command == "plan" || r.Command == "audit":
	case r.Publish != nil:
		p.line("%s", repositoryLine(r))
	default:
		p.line("%s Nothing pushed.", repositoryLine(r))
	}
	if r.Session != nil && r.Head != "" && !p.pending() && !(r.Publish != nil && r.Publish.Action == "verified") {
		p.line("Saved head %s at %s.", abbrev(r.Head), r.Session.Ref)
	}
	if r.Publish != nil {
		for _, l := range r.Summary {
			p.line("%s", l)
		}
		p.publishDetail()
	} else if r.Publication != nil && r.Publication.PR != "" && (r.Command == "report" || r.Command == "verify") {
		p.line("Published PR #%d (%s), revision %d at %s.", r.Publication.Number, r.Publication.PR, r.Publication.Revision, abbrev(r.Publication.PublishedHead))
	}
	p.next()
	p.reviewNotes()
}

// landedBy shows what the merges that landed a past sync lost.
func (p *printer) landedBy() {
	for _, m := range p.r.LandedBy {
		if w := Worst(m.Checks); w != Flag && w != Fail {
			continue
		}
		p.gap()
		p.line("Landing merge %s: %s.", abbrev(m.SHA), m.Evidence)
		p.line("Here upstream is what the merge brought in, %s, and the original carry is what the branch had gained, %s.", abbrev(m.Tip), abbrev(m.Before))
		p.checks(m.Checks)
	}
}

// landing says how a past merge sync reached its branch and which
// commits after the merge belong to it.
func (p *printer) landing() {
	l := p.r.Landing
	branch := l.Branch
	if branch == "" {
		branch = "a branch"
	}
	p.line("Destination: %s.", l.Destination)
	switch {
	case l.Via != "":
		p.line("Landed by merge %s, which %s got through merge %s.", abbrev(l.Merge), branch, abbrev(l.Via))
	case l.Merge != "" && len(p.r.LandedBy) == 1 && !slices.ContainsFunc(p.r.LandedBy[0].Checks, Check.Open):
		m := p.r.LandedBy[0]
		if m.Own {
			p.line("Landed in %s by merge %s, Git's own merge.", branch, abbrev(l.Merge))
		} else {
			p.line("Landed in %s by merge %s, which kept both sides: %s.", branch, abbrev(l.Merge), m.Evidence)
		}
	case l.Merge != "":
		p.line("Landed in %s by merge %s.", branch, abbrev(l.Merge))
	case l.Branch != "":
		p.line("Made or pushed straight on %s, with no PR merge.", branch)
	}
	if n := len(l.Commits); n == 0 {
		p.line("No commit after the merge belongs to the sync.")
	} else {
		belong := "commits after the merge belong"
		if n == 1 {
			belong = "commit after the merge belongs"
		}
		p.line("%d %s to the sync:", n, belong)
		for i, c := range l.Commits {
			if i == 20 {
				p.line("  ... and %d more; --json lists every commit", n-i)
				break
			}
			p.line("  %s [%s] %s", abbrev(c.SHA), c.Kind, clip(c.Subject))
		}
	}
	if l.NextSync != "" {
		p.line("It ends before %s, a later merge of upstream in the same PR, whose audit checks the landing.", abbrev(l.NextSync))
	}
	if l.Base != "" {
		p.line("Its last commit is checked against %s, the newest destination commit merged into the PR.", abbrev(l.Base))
	}
	if l.Later > 0 {
		s := plural(l.Later, "later commit", "later commits")
		if l.Via == "" {
			s += " on " + branch
		} else {
			s += " on the branch it landed on"
		}
		verb := "are"
		if l.Later == 1 {
			verb = "is"
		}
		p.line("%s %s not part of it.", s, verb)
	}
}

// landedMerge says whether the replayed merge has the landed merge's tree.
func (p *printer) landedMerge() {
	res := p.r.Results[0]
	if res.Landed == nil {
		return
	}
	m, paths := abbrev(res.Landed.SHA), res.Landed.DifferingPaths
	if res.Landed.TreeEqual {
		p.line("The replayed merge has the same tree as %s, the merge that landed.", m)
		return
	}
	s := fmt.Sprintf("The landed merge %s differs from the replayed one in %s: %s", m, plural(len(paths), "path", "paths"), strings.Join(limit(paths, 8), ", "))
	if n := len(paths) - 8; n > 0 {
		s += fmt.Sprintf(" and %d more", n)
	}
	open := 0
	for _, c := range res.Conflicts {
		for _, d := range paths {
			if c.Path == d && res.Outcome == Pending {
				open++
				break
			}
		}
	}
	if open > 0 {
		s += fmt.Sprintf(". %d of them conflict here and hold Git's markers", open)
		if open == 1 {
			s = strings.Replace(s, "1 of them conflict here and hold", "1 of them conflicts here and holds", 1)
		}
	}
	p.line("%s.", s)
}

// outcome writes the verdict line.
func (p *printer) outcome() {
	r := p.r
	st := []style{bold, yellow}
	switch r.Outcome {
	case Ready, UpToDate:
		st = []style{bold, green}
	case VerificationFailed, Error:
		st = []style{bold, red}
	}
	p.write(p.paint("Outcome: "+string(r.Outcome)+".", st...) + " " + p.prose(capitalize(r.Reason)+"."))
	p.advisory()
}

// advisory counts the notes and says what became of the analysis, apart
// from the verdict neither changes.
func (p *printer) advisory() {
	r := p.r
	if r.Command == "audit" || r.Comparison != nil {
		return
	}
	if s := r.leaves(); s != "" {
		p.line("%s.", capitalize(s))
	}
	if n := r.ReviewNotes(); n > 0 {
		p.line("%s.", plural(n, "optional review note", "optional review notes"))
	}
	a := r.Analysis
	if a == nil {
		return
	}
	switch a.Status {
	case AdvisoryDeferred:
		p.line("Analysis deferred: %s.", a.Reason)
	case AdvisoryUnavailable:
		p.line("Analysis unavailable: %s.", a.Reason)
		for _, l := range a.Output[max(0, len(a.Output)-5):] {
			p.raw("  | " + l)
		}
	}
}

// First is the few of lines that a summary shows, and how many it leaves out.
func First(lines []string) ([]string, int) {
	first := lines[:min(3, len(lines))]
	return first, len(lines) - len(first)
}

// leaves is the old-upstream note as one sentence, or nothing.
func (r *Report) leaves() string {
	c := r.OldUpstream()
	if c == nil {
		return ""
	}
	first, more := First(c.Lines)
	s := c.Evidence
	for i, l := range first {
		s += map[bool]string{true: ": ", false: "; "}[i == 0] + clip(l)
	}
	if more > 0 {
		s += fmt.Sprintf("; and %d more", more)
	}
	return s
}

// reviewNotes lists the advisory notes by carry, after the next action,
// each with what triage said unless its findings already show that.
func (p *printer) reviewNotes() {
	r := p.r
	if r.Command == "audit" || r.Comparison != nil || r.ReviewNotes() == 0 {
		return
	}
	p.heading("Optional review notes")
	group := func(name string, cs []Check, groups ...string) bool {
		n, total := 0, 0
		for _, c := range cs {
			if c.Advisory() {
				total++
			}
		}
		if total == 0 {
			return false
		}
		p.line("%s", name)
		for _, c := range cs {
			if !c.Advisory() {
				continue
			}
			if n++; n > 8 {
				p.line("  ... and %d more; --json --full lists every note", total-8)
				break
			}
			from := c.Source()
			if c.Path != "" {
				from += " " + c.Path
			}
			p.line("  %s: %s", from, c.Evidence)
			for _, l := range c.Shown() {
				p.line("    %s", l)
			}
		}
		p.triage(groups...)
		return true
	}
	for _, res := range r.Results {
		if group(abbrev(res.Carry.SHA)+" · "+res.Carry.Subject, res.Checks, r.GroupOf(res)) {
			p.line("  Inspect the evidence with rebasebot show %s", abbrev(res.Carry.SHA))
		}
	}
	final := "Final tree " + abbrev(r.FinalTree)
	if r.FinalTree == "" {
		final = "Plan"
	}
	group(final, r.FinalChecks, GroupRegenerate, GroupRefresh, GroupFinal)
}

// triage writes what triage said about each group, once per report. Its
// lines keep a mark, so none reads as the tool's own.
func (p *printer) triage(groups ...string) {
	for _, g := range groups {
		t := p.r.TriageOf(g)
		if t == nil || p.triaged[g] {
			continue
		}
		p.triaged[g] = true
		about := "Triage"
		if len(groups) > 1 && g != GroupFinal {
			about += " of " + g
		}
		switch {
		case t.Status == AdvisoryUnavailable:
			p.line("  %s unavailable: %s.", about, t.Reason)
		case t.Text != "":
			p.line("  %s:", about)
			for _, l := range strings.Split(t.Text, "\n") {
				p.raw("    | " + l)
			}
		}
	}
}

// next writes the recommended command and then the others. A finished
// local session leads with how to publish or apply it instead.
func (p *printer) next() {
	as := p.r.NextActions
	if p.finish() {
		p.actions("Other actions", as)
		return
	}
	if len(as) == 0 {
		return
	}
	p.actions("Next", as[:1])
	p.actions("Other actions", as[1:])
}

// finish writes how to publish or apply a ready session that has no
// publish target, and reports whether it did.
func (p *printer) finish() bool {
	r := p.r
	if r.Outcome != Ready || r.Publication != nil || r.Session == nil || r.Head == "" || r.Session.Ref == "" {
		return false
	}
	switch r.Command {
	case "sync", "report", "verify", "status", "continue", "drop", "accept", "arrange":
	default:
		return false
	}
	remote := p.o.Remote
	if remote == "" {
		remote = "<remote>"
	}
	branch := "rebase-" + abbrev(r.Inputs.Onto)
	if p.o.DestRef != "" {
		branch = "rebase-" + p.o.DestRef
	}
	dest, where := short(r.Inputs.DestTip), "the destination "+abbrev(r.Inputs.DestTip)
	if p.o.DestRef != "" {
		dest, where = p.o.DestRef, "your branch "+p.o.DestRef
	}
	p.heading("Next")
	p.line("  Publish it for review as a PR; %s is unchanged", where)
	pubCmd := "rebasebot publish --to " + remote + "/" + branch
	if suffix := stateDirSuffix(r.NextActions); suffix != "" {
		pubCmd += suffix
	}
	p.command("    ", pubCmd)
	p.line("  Or review the commits and apply them locally")
	p.command("    ", "git log --oneline "+dest+".."+r.Session.Ref)
	if p.o.DestRef != "" {
		p.command("    ", "git merge --ff-only "+r.Session.Ref)
	} else {
		p.command("    ", "git switch -c "+branch+" "+r.Session.Ref)
	}
	return true
}

// pending reports whether a carry still has unresolved conflicts, which
// makes the final tree's findings and the saved head interim.
func (p *printer) pending() bool {
	for _, res := range p.r.Results {
		if res.Outcome == Pending {
			return true
		}
	}
	return false
}

// preparation says what regenerate and refresh did, or why they did
// not run.
func (p *printer) preparation() {
	for _, pr := range p.r.Preparation {
		name := capitalize(pr.Name)
		switch pr.Status {
		case PrepCommitted:
			p.line("%s committed %s · %s.", name, abbrev(pr.Commit), pr.Subject)
		case PrepEmpty:
			p.line("%s changed nothing, so it wrote no commit.", name)
		case PrepNotRun:
			p.line("%s did not run: %s.", name, pr.Evidence)
		default:
			p.line("%s %s: %s.", name, pr.Status, pr.Evidence)
			for _, l := range limit(pr.Output, 10) {
				p.raw("  " + l)
			}
		}
		if files := pr.Ignored(); files != "" {
			p.line("  %s.", files)
		}
	}
}

func (p *printer) planLine() {
	r := p.r
	if r.Plan.Merge() {
		p.line("Planned the merge of upstream %s into %s, since the merge base %s.", abbrev(r.Plan.SourceNew), abbrev(r.Plan.DestTip), abbrev(r.Plan.SourceOld))
		return
	}
	from := "the merge base " + abbrev(r.Plan.SourceOld)
	if r.Plan.PreviousSync != "" {
		from = "previous sync " + abbrev(r.Plan.PreviousSync)
	}
	p.line("Planned %d carries from %s since %s, onto %s.", len(r.Plan.Carries), abbrev(r.Plan.DestTip), from, abbrev(r.Plan.SourceNew))
}

// planTag says how the policy tagged c, and how it is left out if it is.
func planTag(c Carry, omitted string) string {
	switch {
	case c.Tag == policy.TagDrop:
		return " [drop: " + omitted + "]"
	case c.Absorbed():
		return fmt.Sprintf(" [%s: merged in %s, %s]", c.Label(), abbrev(c.AbsorbedBy), omitted)
	case c.Tag == policy.TagUpstreamPR:
		return " [" + c.Label() + "]"
	}
	return ""
}

func (p *printer) plan() {
	r := p.r
	p.planLine()
	if p.o.Explain {
		for _, e := range r.Plan.Explain {
			p.line("  %s", e)
		}
	}
	for i, c := range r.Plan.Carries {
		s := fmt.Sprintf("%3d. %s %s", i+1, abbrev(c.SHA), c.Subject)
		if c.Kind == KindRecovered {
			s += " [recovered]"
		}
		if c.Kind == KindFolded {
			s += " [folds " + plural(len(c.Folds), "change", "changes") + "]"
		}
		p.line("%s%s", s, planTag(c, "omitted after reproduction"))
		for _, x := range c.Folds {
			p.line("       %s %s (%s)%s", abbrev(x.SHA), x.Subject, x.Author, planTag(x, "the policy omits it"))
		}
		if p.o.Explain {
			p.line("     phase %d, first-parent %d, topo %d: %s", c.Phase, c.FirstParentIndex+1, c.TopoIndex+1, c.Reason)
			if len(r.Inputs.Policy.Classify) > 0 {
				p.line("     tagged %s: %s", c.Label(), c.Classified)
				if c.Absorbed() {
					p.line("     upstream merged #%d in %s, so the sync omits it after reproduction", c.AbsorbedPR, abbrev(c.AbsorbedBy))
				}
			}
		}
	}
	p.line("Reproduction: %s. %s", r.Plan.Reproduction.Result, r.Plan.Reproduction.Evidence)
	for _, l := range limit(r.Plan.Reproduction.Lines, 10) {
		p.raw("  " + l)
	}
}

// inventory counts the commits an audit could not pair, by reason.
func (p *printer) inventory() {
	n := [2]int{}
	kinds := [2]map[string]int{{}, {}}
	for _, res := range p.r.Results {
		for _, c := range res.Checks {
			if c.Name != CheckInventory {
				continue
			}
			side := 0
			if res.Landed != nil {
				if res.Carry.SHA != res.Landed.SHA {
					continue
				}
				side = 1
			}
			n[side]++
			kinds[side][c.Kind]++
		}
	}
	reasons := func(side int, says [][3]string) string {
		var ss []string
		for _, s := range says {
			if k := kinds[side][s[0]]; k > 0 {
				ss = append(ss, plural(k, s[1], s[2]))
			}
		}
		return strings.Join(ss, ", ")
	}
	if n[0] > 0 {
		p.line("%s: %s.", plural(n[0], "original carry has no landed commit of its own", "original carries have no landed commit of their own"), reasons(0, [][3]string{
			{InventoryFolded, "folded into another landed commit", "folded into another landed commit"},
			{InventoryUpstream, "already in the new upstream", "already in the new upstream"},
			{InventoryUndone, "undone before the sync", "undone before the sync"},
			{InventorySuperseded, "superseded before the sync", "superseded before the sync"},
			{InventoryDrop, "dropped by the policy", "dropped by the policy"},
			{InventoryUnexplained, "unexplained", "unexplained"},
		}))
	}
	if n[1] > 0 {
		p.line("%s no original carry: %s.", plural(n[1], "landed commit replays", "landed commits replay"), reasons(1, [][3]string{
			{InventorySquash, "squash", "squashes"},
			{InventoryPick, "pick of an upstream pull request", "picks of upstream pull requests"},
			{InventoryModules, "that changes only Go modules", "that change only Go modules"},
			{InventoryNew, "written during the sync", "written during the sync"},
			{InventoryUnexplained, "unexplained", "unexplained"},
		}))
	}
}

func (p *printer) findings() {
	r := p.r
	for _, res := range r.Results {
		bad := res.Outcome == Pending || res.Outcome == Dropped || res.Outcome == Rule || len(res.BlockedBy) > 0 || Worst(res.Checks) == Flag || Worst(res.Checks) == Fail
		if !bad || onlyBlocked(res) && r.Command != "audit" {
			continue
		}
		p.line("%s %s · %s", res.Outcome, abbrev(res.Carry.SHA), res.Carry.Subject)
		if res.Landed != nil && r.Command == "audit" {
			if res.RewordedSubject != "" {
				p.line("  landed as %s · %s", abbrev(res.Landed.SHA), res.RewordedSubject)
			} else {
				p.line("  landed as %s", abbrev(res.Landed.SHA))
			}
		}
		for _, c := range res.Conflicts {
			p.line("  conflict in %s (%s)", c.Path, strings.Join(c.Types, ", "))
		}
		if res.Evidence != "" {
			p.line("  %s", res.Evidence)
		}
		for _, pr := range res.Rules {
			p.line("  rule %s (line %d) on %s: %s", pr.Rule, pr.Line, pr.Path, pr.Evidence)
		}
		p.checks(res.Checks)
		if w := Worst(res.Checks); w == Flag || w == Fail {
			p.triage(r.GroupOf(res))
		}
	}
	p.finalChecks()
}

// onlyBlocked reports whether a carry's one open finding is that it waits
// on an earlier conflict, which the graph already shows.
func onlyBlocked(res Result) bool {
	if len(res.BlockedBy) == 0 || res.Outcome == Pending || res.Evidence != "" || len(res.Rules) > 0 {
		return false
	}
	for _, c := range res.Checks {
		if c.Open() && c.Name != "dependencies-resolved" {
			return false
		}
	}
	return true
}

// finalChecks writes the final tree's open findings once no carry is
// pending; while one is, they only repeat its conflict markers.
func (p *printer) finalChecks() {
	r := p.r
	if p.pending() || Worst(r.FinalChecks) != Flag && Worst(r.FinalChecks) != Fail {
		return
	}
	if r.FinalTree == "" {
		p.line("Final checks")
	} else {
		p.line("Final tree %s", abbrev(r.FinalTree))
	}
	p.checks(r.FinalChecks)
	p.triage(GroupRegenerate, GroupRefresh, GroupFinal)
}

func (p *printer) checks(cs []Check) {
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
			p.line("  ... and %d more; --json lists every finding", total-8)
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
		st := red
		if c.Result == Flag {
			st = yellow
			if c.ID != "" {
				label += " " + c.ID
			}
		}
		if c.Accepted != nil {
			label, st = "accepted "+c.ID, dim
		}
		p.write("  " + p.paint(label, st) + " " + p.prose(fmt.Sprintf("%s%s: %s", kind, loc, c.Evidence)))
		if c.Commit != "" && p.r.Landing != nil {
			for _, lc := range p.r.Landing.Commits {
				if lc.SHA == c.Commit {
					p.line("    since %s · %s", abbrev(lc.SHA), clip(lc.Subject))
				}
			}
		}
		if a := c.Accepted; a != nil {
			p.line("    accepted by %s <%s> (%s, decision %s): %s", a.Actor.Name, a.Actor.Email, a.Actor.Kind, a.Decision, a.Reason)
		}
		if c.Command != "" {
			if len(c.Lines) > 5 {
				p.raw(fmt.Sprintf("    | ... %d earlier lines", len(c.Lines)-5))
			}
			for _, l := range c.Lines[max(0, len(c.Lines)-5):] {
				p.raw("    | " + l)
			}
			continue
		}
		p.excerpt(c)
	}
}

// excerpt writes the first lines of a finding. Those that say what a merge
// decided are the finding, so there are more of them, and show has them all.
func (p *printer) excerpt(c Check) {
	ls, more := limit(c.Lines, 3), max(0, len(c.Lines)-3)
	if c.OfMerge() {
		if ls, more = c.Shown(), 0; p.r.Command == "show" {
			ls = c.Lines
		}
	}
	for _, l := range ls {
		p.raw("    | " + strings.TrimSpace(l))
	}
	if more > 0 {
		p.raw(fmt.Sprintf("    | ... %d more", more))
	}
}

func hasNotes(cs []Check) bool {
	for _, c := range cs {
		if c.Result == Note {
			return true
		}
	}
	return false
}

func (p *printer) notes(cs []Check) {
	n, total := 0, 0
	for _, c := range cs {
		if c.Result == Note {
			total++
		}
	}
	for _, c := range cs {
		if c.Result != Note {
			continue
		}
		if n++; n > 8 {
			p.line("  ... and %d more; --json lists every note", total-8)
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
		p.write("  " + p.paint("note", dim) + " " + p.prose(fmt.Sprintf("%s%s: %s", kind, loc, c.Evidence)))
		for _, ct := range c.Cites {
			at := fmt.Sprintf("    %s at %s, %s", ct.Where(), abbrev(ct.Commit), ct.Origin(abbrev))
			if h := ct.Head; h != nil && ct.Commit != p.r.Head {
				at += "; " + h.Where() + " in the head"
			}
			p.line("%s", at)
		}
		p.excerpt(c)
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

// short is the twelve-character commit name that saved reasons and
// --stop-at values use.
func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func shorts(xs []string, n int) string {
	var out []string
	for _, x := range limit(xs, n) {
		out = append(out, abbrev(x))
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

// repair renders the repair commands. It says what happened, then the
// recommended command, then the evidence, then the alternatives.
func (p *printer) repair() {
	r := p.r
	for _, l := range r.Summary {
		p.line("%s", l)
	}
	if r.Command == "status" || r.Command == "continue" || r.Command == "arrange" {
		p.graph()
	}
	if (r.Command == "next" || r.Command == "edit") && r.Focus != nil && r.Focus.Outcome == Pending {
		for _, c := range r.Focus.Checks {
			if c.Name == "no-new-markers" && c.Result == Fail {
				if r.Plan.Merge() {
					p.line("In each conflict, the first side is upstream, the middle is the merge base, and the last side is downstream.")
				} else {
					p.line("In each conflict, the first side is upstream plus earlier carries. The last side is this carry.")
				}
				p.line("Keep the changes you need and remove the markers.")
				break
			}
		}
	}
	// next, edit and show lead with the command, before the evidence;
	// the others end with it, after the outcome.
	leads := r.Command == "next" || r.Command == "edit" || r.Command == "show"
	if leads && len(r.NextActions) > 0 {
		p.actions("Next", r.NextActions[:1])
	}
	if f := r.Focus; f != nil {
		p.gap()
		p.focus(f)
	}
	if r.Command == "status" {
		p.decisions(r.Decisions)
	}
	switch r.Command {
	case "continue", "drop", "accept", "arrange", "status":
		if r.Outcome != "" {
			p.gap()
			p.outcome()
			if len(r.Inputs.Policy.Verify) > 0 {
				p.line("%s", repositoryLine(r))
			}
			p.finalChecks()
		}
	}
	if leads {
		if len(r.NextActions) > 1 {
			p.actions("Other actions", r.NextActions[1:])
		}
		return
	}
	p.next()
}

func (p *printer) focus(f *Focus) {
	r := p.r
	if f.Worktree != "" {
		p.line("Repair worktree %s", p.path(f.Worktree))
		if (r.Command == "next" || r.Command == "edit" || r.Command == "status") && len(r.NextActions) > 0 && strings.HasPrefix(r.NextActions[0].Command, "rebasebot continue") {
			p.line("  Edit the files there directly: no cd, git add or git commit needed (git add only brand-new files). Then run rebasebot continue.")
		}
		for _, u := range limit(f.Unsaved, 10) {
			p.line("  unsaved %s", u)
		}
		for _, u := range limit(f.Untracked, 10) {
			p.line("  untracked %s (continue leaves it out until you git add it)", u)
		}
	}
	if len(f.Checks) > 0 && (Worst(f.Checks) == Flag || Worst(f.Checks) == Fail) {
		if r.Command == "status" && len(f.Unsaved) > 0 {
			p.line("Pre-edit findings on %s are omitted while unsaved edits are in the worktree; run rebasebot continue to verify your changes.", abbrev(f.Carry))
		} else {
			p.line("Findings on %s:", abbrev(f.Carry))
			p.checks(f.Checks)
		}
	}
	if r.Command != "status" && hasNotes(f.Checks) {
		p.line("Advisory notes on %s:", abbrev(f.Carry))
		p.notes(f.Checks)
	}
	if t := f.Triage; t != nil && r.Command != "status" {
		p.triage(t.Group)
	}
	if r.Command == "status" || r.Command == "next" || r.Command == "edit" {
		return
	}
	if len(f.Rules) > 0 {
		p.gap()
		p.line("Policy rules on %s:", abbrev(f.Carry))
		for _, pr := range f.Rules {
			p.line("  rule %s (line %d) on %s: %s", pr.Rule, pr.Line, pr.Path, pr.Evidence)
		}
	}
	if len(f.Decisions) > 0 {
		p.decisions(f.Decisions)
	}
	if f.Body != "" {
		p.gap()
		for _, l := range strings.Split(f.Body, "\n") {
			p.raw("    " + l)
		}
	}
	if f.OriginalDiff != "" {
		p.gap()
		p.line("Original change %s:", abbrev(f.Carry))
		ls := strings.Split(strings.TrimRight(f.OriginalDiff, "\n"), "\n")
		for _, l := range limit(ls, 60) {
			p.raw(l)
		}
		if len(ls) > 60 {
			p.line("... %d more lines; run git show %s", len(ls)-60, short(f.Carry))
		}
	}
}

func (p *printer) decisions(ds []Decision) {
	if len(ds) == 0 {
		return
	}
	p.gap()
	p.line("Decisions, all local:")
	var settled []string
	for _, d := range ds {
		if d.Settled() {
			settled = append(settled, d.ID)
		}
	}
	if len(settled) > 1 {
		ds = slices.DeleteFunc(slices.Clone(ds), Decision.Settled)
	}
	for _, d := range ds {
		what := d.Kind
		if d.Flag != nil {
			what += " " + d.Flag.Name + " " + d.Flag.ID
		}
		line := fmt.Sprintf("  %s %s %s · %s · %s by %s", d.ID, what, abbrev(d.Carry), d.Subject, d.Status, d.Actor.Name)
		if d.Arrangement != nil {
			line = fmt.Sprintf("  %s %s · %s · %s by %s", d.ID, what, d.Subject, d.Status, d.Actor.Name)
		}
		if d.Reason != "" {
			line += ": " + d.Reason
		}
		if len(d.FoldedIn) > 0 {
			line += " · folds in " + shorts(d.FoldedIn, 5)
		}
		p.line("%s", line)
		if d.Arrangement != nil {
			var es []string
			for _, e := range d.Arrangement.Entries {
				es = append(es, e.Op+" "+abbrev(e.Carry))
			}
			p.line("    %s", strings.Join(es, ", "))
		}
		if d.Note != "" {
			p.line("    %s", d.Note)
		}
	}
	if len(settled) > 1 {
		p.line("  %d acceptances of findings that are no longer reported, so nothing is needed: %s", len(settled), shorts(settled, 10))
	}
}
