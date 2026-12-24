package engine

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// foldChecks says what a folded carry stands for. omitted says that the
// policy or a person leaves the carry out, and before are the carries before
// it that they leave out. A carry that stays needs a person once: only its
// merge says what the fork made of commits that conflict. So do one that
// stays although the policy omits some of its commits, and a commit that lost
// to one of before.
func foldChecks(g git.Repo, c report.Carry, pol policy.Policy, omitted bool, before []report.Carry) ([]report.Check, error) {
	if c.Kind != report.KindFolded {
		return nil, nil
	}
	cs := c.FoldedCommits()
	note := report.Check{Name: report.CheckFolded, Result: report.Note, Kind: "commits", Evidence: c.Reason}
	if c.BaseTree == c.Tree {
		note.Evidence += ". The merge kept none of these changes, so the carry is empty"
	}
	var omits []string
	for _, x := range c.Folds {
		l := short(x.SHA) + " " + x.Subject + " (" + x.Author + ")"
		if x.Omitted() {
			l += " [the policy omits it]"
			if x.Kind == report.KindCommit {
				omits = append(omits, short(x.SHA)+" "+x.Subject)
			}
		}
		note.Lines = append(note.Lines, l)
	}
	checks := []report.Check{note}
	if omitted {
		return checks, nil
	}
	lost, err := givenUpCheck(g, c, before)
	if err != nil {
		return nil, err
	}
	checks = append(checks, lost...)
	if len(omits) > 0 && c.BaseTree != c.Tree {
		why := fmt.Sprintf("the policy omits %d of the %d commits in this carry, and they cannot be taken out of it on their own, so their changes stay", len(omits), len(cs))
		if len(omits) == len(cs) {
			why = fmt.Sprintf("the policy omits every commit in this carry, but not what merge %s changed itself, so all of it stays", short(c.SHA))
		}
		checks = append(checks, report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "policy", Lines: omits, Evidence: why + ". Drop the carry, edit its result, or accept it"})
	}
	settled, err := settledCheck(g, c, pol)
	return append(checks, settled), err
}

// givenUpCheck flags what the merge of c gave up for commits in before.
func givenUpCheck(g git.Repo, c report.Carry, before []report.Carry) ([]report.Check, error) {
	if c.Kind != report.KindFolded {
		return nil, nil
	}
	lost, to, err := plan.GivenUp(g, c, before)
	if err != nil {
		return nil, fmt.Errorf("reading what merge %s gave up: %w", short(c.SHA), err)
	}
	if len(lost) == 0 {
		return nil, nil
	}
	ck := report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "given-up", Paths: lost}
	for _, x := range to {
		ck.Lines = append(ck.Lines, short(x.SHA)+" "+x.Subject)
	}
	ck.Evidence = fmt.Sprintf("merge %s gave up a part of these commits in %s for %s, which this sync leaves out, so the fork may have neither; review the result", short(c.SHA), some(lost), plural(len(to), "commit", "commits"))
	return []report.Check{ck}, nil
}

// settledCheck asks a person to review what the merge of c decided, and
// lists what each of its sides lost there. The carry repeats the choice in
// every sync until it lands, and as the fork's change after that.
func settledCheck(g git.Repo, c report.Carry, pol policy.Policy) (report.Check, error) {
	found, rebuilt, err := plan.FindSettled(g, c, pol)
	if err != nil {
		return report.Check{}, fmt.Errorf("reading what merge %s decided: %w", short(c.SHA), err)
	}
	sides, err := g.Lines("show", "-s", "--format=%h %s", "--abbrev=12", c.SHA+"^1", c.SHA+"^2")
	if err != nil {
		return report.Check{}, err
	}
	ck := report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "merge", Lines: sideLines(found)}
	lost, clean, own := 0, 0, 0
	for _, s := range found {
		ck.Paths = appendNew(ck.Paths, s.Path)
		switch {
		case len(s.Parents) == 0:
			own++
		case s.Clean:
			clean++
			lost++
		default:
			lost++
		}
	}
	if len(ck.Paths) == 1 {
		ck.Path, ck.Paths = ck.Paths[0], nil
	}
	are := func(n int) string {
		if n == 1 {
			return "is"
		}
		return "are"
	}
	says := []string{fmt.Sprintf("merge %s settled by hand what its two sides had changed, and this carry keeps that in later syncs. The sides are %s", short(c.SHA), strings.Join(sides, " and "))}
	if lost > 0 {
		s := fmt.Sprintf("%s of one side %s not in the merge", plural(lost, "change", "changes"), are(lost))
		same := ". Both sides had changed the same place there, so look at what the merge has instead"
		switch {
		case clean == lost:
			same = ""
		case clean > 0:
			same = ". Both sides had changed the same place at the others, so look there at what the merge has instead"
		}
		if clean > 0 {
			s += fmt.Sprintf(", %d of them where Git had no conflict", clean)
		}
		says = append(says, s+same+". + is a line that the side had added, and - one that it had taken out")
	} else {
		says = append(says, "The merge has every change of both sides")
	}
	if own > 0 {
		says = append(says, fmt.Sprintf("%s %s in no side", plural(own, "change", "changes"), are(own)))
	}
	if rebuilt > 0 {
		says = append(says, fmt.Sprintf("%s that regenerate writes %s not compared", plural(rebuilt, "file", "files"), are(rebuilt)))
	}
	ck.Evidence = strings.Join(append(says, "Edit the carry to put back what is needed, or accept it as the merge left it"), ". ")
	return ck, nil
}

// sideLines names each of found with the side that lost it.
func sideLines(found []plan.Settled) (out []string) {
	for _, s := range found {
		what := s.What
		if what == "" {
			if what = "+"; s.Back {
				what = "-"
			}
			what += s.Line
		}
		who := "only in merge " + short(s.Merge)
		if len(s.Parents) > 0 {
			who = "lost from " + short(s.Parents[0])
			if len(s.Parents) > 1 {
				who += " or " + short(s.Parents[1])
			}
		}
		out = append(out, s.Path+": "+who+": "+clipTo(what, 160))
	}
	return out
}

// droppedBefore are the carries before c in the plan that r leaves out.
func droppedBefore(r *report.Report, c report.Carry) []report.Carry {
	out := map[string]bool{}
	for _, res := range r.Results {
		out[res.Carry.SHA] = res.Outcome == report.Dropped
	}
	var cs []report.Carry
	for _, x := range r.Plan.Carries {
		if x.SHA == c.SHA {
			break
		}
		if out[x.SHA] {
			cs = append(cs, x)
		}
	}
	return cs
}

// originalOf is the change carry c made on the destination. A merge or a
// commit says so itself. What a folded merge changed depends on the commits
// that replay before it, which the plan knows.
func originalOf(v *verify.Verifier, c report.Carry) (verify.Change, error) {
	name := short(c.SHA) + " " + c.Subject
	if c.Kind != report.KindFolded {
		o, err := v.Original(c.SHA)
		o.Name = name
		return o, err
	}
	o := verify.Change{Base: c.BaseTree, Tree: c.Tree, Name: name, Merges: []string{c.SHA}}
	for _, x := range c.Folds {
		if x.Kind == report.KindCommit {
			o.Commits = append(o.Commits, verify.Change{Base: x.BaseTree, Tree: x.Tree, Name: short(x.SHA) + " " + x.Subject})
		} else if x.SHA != c.SHA {
			o.Merges = append(o.Merges, x.SHA)
		}
	}
	return o, nil
}

// plannedTrees makes the trees that a plan starts carries from and that no
// commit has: Git's own merge for a recovered merge, and the replayed tree
// for a folded one. A clone that resumes a published session lacks them.
func plannedTrees(g git.Repo, r *report.Report) error {
	var ids []string
	for _, c := range r.Plan.Carries {
		if c.Kind == report.KindFolded || c.Kind == report.KindRecovered {
			ids = append(ids, c.BaseTree)
		}
	}
	missing := func() (string, error) {
		if len(ids) == 0 {
			return "", nil
		}
		out, err := g.Run([]byte(strings.Join(ids, "\n")+"\n"), []string{"cat-file", "--batch-check"})
		if err != nil {
			return "", err
		}
		for _, l := range strings.Split(string(out), "\n") {
			if id, ok := strings.CutSuffix(l, " missing"); ok {
				return id, nil
			}
		}
		return "", nil
	}
	if id, err := missing(); err != nil || id == "" {
		return err
	}
	again := *r
	if err := buildPlan(g, &again); err != nil {
		return fmt.Errorf("planning again for the trees that carries start from: %w", err)
	}
	if id, err := missing(); err != nil {
		return err
	} else if id != "" {
		return fmt.Errorf("the session starts a carry from tree %s, which planning %s onto %s again does not give", short(id), short(r.Inputs.DestTip), short(r.Inputs.Onto))
	}
	return nil
}

// some names a few of paths and counts the rest.
func some(paths []string) string {
	const n = 3
	if len(paths) <= n {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:n], ", "), len(paths)-n)
}
