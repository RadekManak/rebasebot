package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// leaving reports what the sync takes out of the fork although no carry
// shows it. Commits that only the old upstream had are one note: that is
// what moving to another release line means. A change of the fork's own is a
// flag, since no decision ever dropped it. When upstream has worked on a
// part of that change since, the rest is a note to review.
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
		if len(f.Files) > 0 {
			cs = append(cs, takenBackCheck(r, f))
			continue
		}
		why := "an earlier sync left it out because upstream had the change, and the new upstream does not"
		keep := "Cherry-pick it onto the destination after this sync to keep it"
		switch {
		case r.Plan.Merge():
			why = "the last merged upstream had the change too, the new one does not, and Git's merge takes that for upstream removing it"
		case f.Replayed:
			why = "the previous upstream had the change too and the new one does not, and what the replay put there is not in the final tree"
			keep = "Add it to the files that the final tree is made from to keep it"
		case f.Now != "":
			why = fmt.Sprintf("the sync drops it because upstream merged #%d in %s, and upstream has taken the change back since", f.PR, short(f.Now))
			keep = "Classify it as a carry in the policy to keep it"
		case f.Merged:
			// Under its own subject the next sync would drop it again.
			why = fmt.Sprintf("an earlier sync left it out because upstream had merged #%d, and upstream has taken the change back since", f.PR)
			keep = "Commit it on the destination after this sync, under a subject that does not name the pull request, to keep it"
		case f.PR != 0:
			why = fmt.Sprintf("an earlier sync left it out because upstream had merged #%d, and the new upstream does not have it", f.PR)
		}
		c := report.Check{Name: report.CheckForkChange, Result: report.Flag, Paths: f.Paths,
			Evidence: fmt.Sprintf("%s %s leaves the fork: %s. %s, or accept that it goes", short(f.Carry.SHA), f.Carry.Subject, why, keep)}
		if f.Partly || f.Reworked {
			// Upstream mostly went on from the change.
			c.Result, c.Kind = report.Note, "partly"
			on := "the rest of what it changed"
			if f.Reworked {
				on = "what it changed"
			}
			c.Evidence = fmt.Sprintf("%s %s leaves the fork in %s: %s. Upstream has since worked on %s. %s", short(f.Carry.SHA), f.Carry.Subject, plural(len(f.Paths), "file", "files"), why, on, keep)
		}
		cs = append(cs, c)
	}
	for _, f := range l.Back {
		cs = append(cs, report.Check{Name: report.CheckForkChange, Result: report.Note, Kind: "back", Paths: f.Paths,
			Evidence: fmt.Sprintf("the fork had taken upstream's %s %s before this sync, but does not have its change to %s. Git's merge compares only the ends, so it brings that in. Undo it on the destination after this sync to keep it out", short(f.Carry.SHA), f.Carry.Subject, plural(len(f.Paths), "file", "files"))})
	}
	differ, err := mergedDiffers(g, r, r.FinalTree)
	if err != nil {
		return nil, err
	}
	cs = append(cs, differ...)
	decided := map[string]bool{}
	for _, res := range r.Results {
		decided[res.Carry.SHA] = res.Outcome == report.Dropped
	}
	again, err := plan.FindRestored(g, r.Plan, r.Inputs.Policy, r.FinalTree, decided)
	if err != nil {
		return nil, fmt.Errorf("looking for lines that come back with a dropped carry: %w", err)
	}
	// An unresolved file holds both sides of its conflicts.
	unresolved := map[string]bool{}
	for _, res := range r.Results {
		if res.Outcome == report.Pending {
			for _, x := range res.Conflicts {
				unresolved[x.Path] = true
			}
		}
	}
	for _, x := range again {
		x.Files = slices.DeleteFunc(x.Files, func(f plan.LackingFile) bool { return unresolved[f.Path] })
		if len(x.Files) > 0 {
			cs = append(cs, restoredCheck(x, activeDrop(r, x.Carry.SHA) != nil))
		}
	}
	taken, err := plan.FindTaken(g, r.Plan)
	if err != nil {
		return nil, fmt.Errorf("looking for merges that took upstream: %w", err)
	}
	for _, t := range taken {
		cs = append(cs, takenCheck(r, t))
	}
	return cs, nil
}

// mergedDiffers asks about each carry that goes because upstream merged its
// pull request, and each commit that upstream merged itself, when the result
// does not contain all of it. A review can have reworked the change, which only
// a person can tell from a loss, so the flag names the lines and how to let
// them go or keep them. final is the tree the sync gives. While there is only a
// plan it is the new upstream's, which a later carry can still bring the lines
// to, so there it is a note.
func mergedDiffers(g git.Repo, r *report.Report, final string) ([]report.Check, error) {
	decided := map[string]bool{}
	for _, c := range r.Plan.Carries {
		decided[c.SHA] = activeDrop(r, c.SHA) != nil
	}
	ls, err := plan.FindLacking(g, r.Plan, r.Inputs.Policy, final, decided)
	if err != nil {
		return nil, fmt.Errorf("comparing carries with what upstream merged: %w", err)
	}
	var touched [][]string
	if len(ls) > 0 {
		if touched, err = plan.Touched(g, r.Plan.Carries); err != nil {
			return nil, err
		}
	}
	var cs []report.Check
	for _, l := range ls {
		k := report.Check{Name: report.CheckForkChange, Result: report.Flag, Kind: report.ForkChangePartlyMerged, Commit: l.Carry.SHA}
		what := lacks(&k, l.Files, "the carry")
		why, itself := fmt.Sprintf("the sync drops %s %s because upstream merged #%d", short(l.Carry.SHA), l.Carry.Subject, l.Carry.AbsorbedPR), l.Carry.AbsorbedPR == 0
		if itself {
			why = fmt.Sprintf("the sync has no carry for %s %s because upstream merged this commit itself", short(l.Carry.SHA), l.Carry.Subject)
			k.Kind = report.ForkChangeMergedItself
		}
		k.ID = byLinesID(k)
		k.Evidence = fmt.Sprintf("%s in %s, but the result %s, in %s. ", why, short(l.Carry.AbsorbedBy), what, place(k, asWritten))
		switch {
		case r.Command == "plan":
			k.Result = report.Note
			k.Evidence += "The sync asks about what no other carry brings"
		case r.Command == "audit" || r.Comparison != nil:
			k.Evidence += "Put what the fork still needs in a commit of its own"
		default:
			k.Evidence += "To let that go, run rebasebot accept --flag " + k.ID + " --reason <why>. "
			if itself {
				k.Evidence += keepItself
				break
			}
			if into := keepIn(r, k.Paths, touched); into != "" {
				k.Evidence += "To keep it in a carry that stays, run rebasebot edit " + into + " --fold-in " + short(k.Commit) + ", take out what upstream has, run rebasebot continue and accept its findings on that edit. "
			}
			k.Evidence += "To keep the whole carry in every sync, commit " + carryEntry(l.Carry.Subject) + " as the first classify entry in " + policy.File + " on the destination branch and sync again"
		}
		cs = append(cs, k)
	}
	return cs, nil
}

// keepItself says how to keep a commit that upstream merged itself, which no
// plan has a carry for.
const keepItself = "To keep it, accept it as well, and cherry-pick the commit onto the destination once this sync has landed, under a subject that names no pull request"

// lacks lists in k what files lack of a change, and says it in short.
func lacks(k *report.Check, files []plan.LackingFile, change string) string {
	add, del, modes, whole := 0, 0, 0, 0
	for _, f := range files {
		k.Paths = append(k.Paths, f.Path)
		for _, s := range f.Added {
			k.Lines = append(k.Lines, f.Path+": +"+exactly(s))
		}
		for _, s := range f.Removed {
			k.Lines = append(k.Lines, f.Path+": -"+exactly(s))
		}
		if f.Mode != "" {
			modes++
			k.Lines = append(k.Lines, f.Path+": mode "+f.Mode)
		}
		if f.Whole {
			whole++
			k.Lines = append(k.Lines, f.Path+" as a whole")
		}
		add, del = add+len(f.Added), del+len(f.Removed)
	}
	var what []string
	if add > 0 {
		what = append(what, "lacks "+plural(add, "line", "lines")+" that "+change+" adds")
	}
	if del > 0 {
		what = append(what, "still has "+plural(del, "line", "lines")+" that it removes")
	}
	if modes > 0 {
		what = append(what, "lacks the mode it gives "+plural(modes, "file", "files"))
	}
	if whole > 0 {
		what = append(what, "has "+plural(whole, "file", "files")+" in another form")
	}
	return strings.Join(what, " and ")
}

// takenBackCheck asks about a change of the fork that upstream had and has
// taken back since: a commit that it merged itself, or a part of a pull
// request.
func takenBackCheck(r *report.Report, f plan.Left) report.Check {
	k := report.Check{Name: report.CheckForkChange, Result: report.Flag, Kind: report.ForkChangePartTakenBack, Commit: f.Carry.SHA}
	what := lacks(&k, f.Files, "it")
	had, keep := "the previous upstream had this part of it", keepPart
	switch {
	case f.Itself:
		k.Kind, had, keep = report.ForkChangeTakenBack, "upstream merged this commit itself", keepItself
	case f.PR != 0:
		had = fmt.Sprintf("upstream merged this part of it with #%d", f.PR)
	}
	if f.Now != "" {
		had += " in " + short(f.Now)
	}
	back := "the new upstream " + short(r.Inputs.Onto) + " does not have it"
	if len(f.By) > 0 {
		var by []string
		for _, c := range f.By {
			by = append(by, short(c.SHA)+" "+c.Subject)
		}
		back = "upstream has taken the change back since, in " + strings.Join(by, " and ")
	}
	k.ID = byLinesID(k)
	leaves := "leaves the fork"
	if f.Rest {
		leaves = "leaves the fork in part"
	}
	k.Evidence = fmt.Sprintf("%s %s %s: %s, so no carry has it, and %s. The result %s, in %s. ", short(f.Carry.SHA), f.Carry.Subject, leaves, had, back, what, place(k, asWritten))
	switch {
	case !f.Asks():
		k.Result, k.ID = report.Note, ""
		k.Evidence += "Upstream still has the rest of it, or has worked on it since. Cherry-pick what the fork still needs onto the destination after this sync"
	case r.Command == "audit" || r.Comparison != nil:
		k.Evidence += "Put what the fork still needs in a commit of its own"
	default:
		k.Evidence += "To let that go, run rebasebot accept --flag " + k.ID + " --reason <why>. " + keep
	}
	return k
}

// keepPart says how to keep a part of a change that upstream took back.
const keepPart = "To keep it, accept it as well, and commit it to the destination once this sync has landed, under a subject that names no pull request"

// keepIn is the carry to put into what upstream did not merge at paths of
// a dropped one: the first that stays and changes one of them, or else the
// last that stays. touched has the files of each planned carry.
func keepIn(r *report.Report, paths []string, touched [][]string) string {
	into := ""
	for _, res := range r.Results {
		i := slices.IndexFunc(r.Plan.Carries, func(x report.Carry) bool { return x.SHA == res.Carry.SHA })
		if i < 0 || res.Outcome == report.Pending || res.Outcome == report.Dropped {
			continue
		}
		into = short(res.Carry.SHA)
		if slices.ContainsFunc(touched[i], func(p string) bool { return slices.Contains(paths, p) }) {
			break
		}
	}
	return into
}

// carryEntry is the classify entry that makes the commit with this subject
// a carry.
func carryEntry(subject string) string {
	return "- {subject: '^" + strings.ReplaceAll(regexp.QuoteMeta(subject), "'", "''") + "$', as: carry}"
}

// exactly is a line as a finding names it. A long one ends in a digest, so
// that no other line passes for it.
func exactly(l string) string {
	const n = 160
	if utf8.RuneCountInString(l) <= n {
		return l
	}
	sum := sha256.Sum256([]byte(l))
	return clipTo(l, n) + " " + hex.EncodeToString(sum[:4])
}

// restoredCheck asks about lines that the fork had given up and that come
// back, since the carry that took them out goes. A person who dropped a
// folded carry has seen what its merge decided, so that is a note.
func restoredCheck(x plan.Restored, decided bool) report.Check {
	c := x.Carry
	k := report.Check{Name: report.CheckForkChange, Result: report.Flag, Kind: "restored"}
	n, whole := 0, 0
	for _, f := range x.Files {
		k.Paths = append(k.Paths, f.Path)
		for _, l := range f.Removed {
			k.Lines = append(k.Lines, f.Path+": "+clipTo(l, 160))
		}
		if f.Whole {
			whole++
			k.Lines = append(k.Lines, f.Path+" as a whole")
		}
		n += len(f.Removed)
	}
	var what []string
	if n > 0 {
		what = append(what, plural(n, "line", "lines"))
	}
	if whole > 0 {
		what = append(what, plural(whole, "file", "files"))
	}
	them, comes := "them", "they return"
	if n+whole == 1 {
		them, comes = "it", "it returns"
	}
	why, took := "upstream has its pull request", "It"
	if c.Kind == report.KindFolded {
		took = "Its merge"
	}
	if x.Merge {
		why, took = "the policy omits its commits", "None of them, but their merge,"
	}
	do := fmt.Sprintf("Take %s out of the earlier carry's result, or accept that %s", them, comes)
	if x.Merge && decided {
		k.Result = report.Note
		why, took = "of a decision", "Its merge"
		do = fmt.Sprintf("Take %s out of the earlier carry's result if the fork is still not to have %[1]s", them)
	}
	k.Evidence = fmt.Sprintf("the sync drops %s %s because %s. %s had taken out %s of an earlier carry, and without that the replay of the earlier carry writes %[6]s again. Neither the destination nor the new upstream has %[6]s. %[7]s",
		short(c.SHA), c.Subject, why, took, strings.Join(what, " and "), them, do)
	return k
}

// takenCheck asks whose the commits are that a merge took from upstream and
// that the new upstream lacks.
func takenCheck(r *report.Report, t plan.Taken) report.Check {
	n := len(t.Commits)
	how := "the plan replays " + map[bool]string{true: "it", false: "them"}[n == 1] + " as the fork's"
	if r.Plan.Merge() {
		how = "the merge keeps " + map[bool]string{true: "it", false: "them"}[n == 1]
	}
	c := report.Check{Name: report.CheckCarryOrigin, Result: report.Flag, Kind: "upstream-merge",
		Evidence: fmt.Sprintf("by its subject, merge %s (%s) took upstream at %s into the fork. The new upstream lacks %s from there, and %s. Drop what upstream has taken back, or accept that the fork keeps it",
			short(t.Merge), t.Subject, short(t.Upstream), plural(n, "commit", "commits"), how)}
	for _, x := range t.Commits {
		c.Lines = append(c.Lines, short(x.SHA)+" "+x.Subject)
	}
	return c
}

// origins asks, by carry, about the fork's commits that hold upstream's
// changes. A sync that merges takes them all along in its one carry.
func origins(g git.Repo, r *report.Report) (map[string][]report.Check, error) {
	if len(r.Plan.Carries) == 0 || r.Plan.Reproduction.Result == report.Fail {
		return nil, nil
	}
	found, err := plan.FindForeign(g, r.Plan)
	if err != nil {
		return nil, fmt.Errorf("looking for carries that hold upstream's changes: %w", err)
	}
	in := map[string]string{}
	for _, c := range r.Plan.Carries {
		for _, x := range c.Folds {
			in[x.SHA] = c.SHA
		}
	}
	cs := map[string][]report.Check{}
	for _, f := range found {
		at, part := f.Carry.SHA, ""
		if sha := in[at]; sha != "" {
			at, part = sha, "this carry's replay"
		}
		if r.Plan.Merge() {
			at, part = r.Plan.Carries[0].SHA, "the merge"
		}
		cs[at] = append(cs[at], originCheck(f, part))
	}
	return cs, nil
}

// originCheck asks about one of them. part names what takes the commit along
// with others, so that it cannot be dropped, and is empty for a carry of its
// own. What upstream has reworked since is a note, since the conflict there
// already asks for a person.
func originCheck(f plan.Foreign, part string) report.Check {
	c := report.Check{Name: report.CheckCarryOrigin, Result: report.Flag, Kind: string(f.Kind)}
	who, replay, undo := "this carry", "its replay", "Drop it"
	if part != "" {
		who, replay, undo = short(f.Carry.SHA)+" "+f.Carry.Subject, part, "Revert it on the destination"
	}
	switch f.Kind {
	case plan.UndoesMerge:
		c.Evidence = who + " reverts merge " + short(f.Commit) + ", which brought upstream's commits into the fork, so " + replay + " leaves upstream's changes out. " + undo + " to take them with this sync, or accept that the fork stays without them"
	case plan.SquashedSync:
		c.Evidence = who + " is by its subject a sync that landed as one commit, so it holds upstream's changes of that day, and " + replay + " brings back what upstream has removed since. "
		if part != "" {
			c.Evidence += "Take that out on the destination, or accept it"
		} else {
			c.Evidence += "Drop it once each change of the fork's in it has a carry of its own, or accept it"
		}
	case plan.UpstreamCommit:
		if f.Partly {
			c.Result, c.Paths = report.Note, f.Paths
			c.Evidence = "upstream has " + who + " too, as " + short(f.Commit) + ", and has worked on the same lines since"
			if len(f.Paths) > 0 {
				c.Evidence += ". Its change to these files is no longer there, and " + replay + " brings it back"
			}
			break
		}
		c.Evidence = "upstream has " + who + " too, as " + short(f.Commit) + ", and no longer has its change, so " + replay + " brings it back. " + undo + " unless the fork wants to keep the change"
	}
	return c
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
