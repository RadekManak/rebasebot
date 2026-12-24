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
// policy or a person leaves the carry out. A carry that stays needs a person
// once: only its merge says what the fork made of commits that conflict. So
// does one that stays although the policy omits some of its commits.
func foldChecks(g git.Repo, c report.Carry, omitted bool) ([]report.Check, error) {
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
	if len(omits) > 0 && c.BaseTree != c.Tree {
		why := fmt.Sprintf("the policy omits %d of the %d commits in this carry, and they cannot be taken out of it on their own, so their changes stay", len(omits), len(cs))
		if len(omits) == len(cs) {
			why = fmt.Sprintf("the policy omits every commit in this carry, but not what merge %s changed itself, so all of it stays", short(c.SHA))
		}
		checks = append(checks, report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "policy", Lines: omits, Evidence: why + ". Drop the carry, edit its result, or accept it"})
	}
	settled, err := settledCheck(g, c)
	return append(checks, settled), err
}

// settledCheck asks a person to look once at the files that the merge of c
// settled. The carry repeats the choice in every sync until it lands, and as
// the fork's change after that.
func settledCheck(g git.Repo, c report.Carry) (report.Check, error) {
	paths, err := plan.Settled(g, c)
	if err != nil {
		return report.Check{}, fmt.Errorf("reading what merge %s decided: %w", short(c.SHA), err)
	}
	sides, err := g.Lines("show", "-s", "--format=%h %s", "--abbrev=12", c.SHA+"^1", c.SHA+"^2")
	if err != nil {
		return report.Check{}, err
	}
	return report.Check{Name: report.CheckFolded, Result: report.Flag, Kind: "merge", Lines: paths,
		Evidence: fmt.Sprintf("only merge %s says what the fork made of its two sides, and this carry keeps that in later syncs. The sides are %s. Look in %s for a change of one side that the merge lacks; git show --remerge-diff %[1]s shows what was settled. Edit the carry to put back what is needed, or accept it as the merge left it",
			short(c.SHA), strings.Join(sides, " and "), plural(len(paths), "file", "files"))}, nil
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
