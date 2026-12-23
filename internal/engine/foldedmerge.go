package engine

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// foldChecks says what a folded carry stands for. omitted says that the
// policy or a person leaves the carry out, and before are the carries before
// it that they leave out. Three things need a person: a carry that stays
// although the policy omits some of its commits, a commit that lost to one
// of before, and changes that only the merge made, as in any other merge.
func foldChecks(g git.Repo, c report.Carry, omitted bool, before []report.Carry) ([]report.Check, error) {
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
	lost, to, err := plan.GivenUp(g, c, before)
	if err != nil {
		return nil, fmt.Errorf("reading what merge %s gave up: %w", short(c.SHA), err)
	}
	if len(lost) > 0 {
		ck := report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "given-up", Paths: lost}
		for _, x := range to {
			ck.Lines = append(ck.Lines, short(x.SHA)+" "+x.Subject)
		}
		ck.Evidence = fmt.Sprintf("merge %s gave up a part of these commits in %s for %s, which this sync leaves out, so the fork may have neither; review the result", short(c.SHA), some(lost), plural(len(to), "commit", "commits"))
		checks = append(checks, ck)
	}
	if c.BaseTree == c.Tree {
		return checks, nil
	}
	if len(omits) > 0 {
		why := fmt.Sprintf("the policy omits %d of the %d commits in this carry, and they cannot be taken out of it on their own, so their changes stay", len(omits), len(cs))
		if len(omits) == len(cs) {
			why = fmt.Sprintf("the policy omits every commit in this carry, but not what merge %s changed itself, so all of it stays", short(c.SHA))
		}
		checks = append(checks, report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "policy", Lines: omits, Evidence: why + ". Drop the carry, edit its result, or accept it"})
	}
	own, err := plan.MergeOnly(g, c)
	if err != nil {
		return nil, fmt.Errorf("reading what merge %s changed itself: %w", short(c.SHA), err)
	}
	if len(own) > 0 {
		ck := report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "merge", Paths: own,
			Evidence: fmt.Sprintf("merge %s itself changed %s, and no commit has those changes; review them", short(c.SHA), some(own))}
		if len(own) == 1 {
			ck.Path, ck.Paths = own[0], nil
		}
		checks = append(checks, ck)
	}
	return checks, nil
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
	if c.Kind == report.KindFolded {
		return verify.Change{Base: c.BaseTree, Tree: c.Tree}, nil
	}
	return v.Original(c.SHA)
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
