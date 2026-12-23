package engine

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// CheckLanding is the check on a merge through which a past sync reached
// its branch, when what it lost cannot be told.
const CheckLanding = "landing-merge"

// landedBy checks the merges through which the sync reached its branch.
// Each of them can lose what the sync kept. One that Git itself makes of
// its parents was nobody's decision and passes. Any other is somebody's
// resolution, so it is checked as a sync's merge is: what came in stands
// where upstream does, and what the branch had gained is the change to
// keep. The policy's rules say how to merge upstream, so they do not
// apply to a merge of the fork's own branches.
func landedBy(g git.Repo, s *pastSync, r *report.Report) error {
	if s.site == nil {
		return nil
	}
	for _, w := range s.site.way {
		m, err := landingMerge(g, w, r)
		if err != nil {
			return err
		}
		r.LandedBy = append(r.LandedBy, *m)
	}
	return nil
}

func landingMerge(g git.Repo, w step, r *report.Report) (*report.LandingMerge, error) {
	m := &report.LandingMerge{SHA: w.merge, Before: w.before, Tip: w.tip}
	unclear := func(why string) (*report.LandingMerge, error) {
		m.Checks = []report.Check{{Name: CheckLanding, Result: report.Flag, Evidence: why + "; compare it with each parent"}}
		return m, nil
	}
	rows, err := parentRows(g, "--no-walk", "-n1", w.merge)
	if err != nil {
		return nil, err
	}
	if n := len(rows[0]) - 1; n != 2 {
		m.Evidence = fmt.Sprintf("it has %d parents", n)
		return unclear(fmt.Sprintf("the merge has %d parents, and only a merge of two can be checked", n))
	}
	g.AttrSource = w.before
	merged, err := g.Tree(w.merge)
	if err != nil {
		return nil, err
	}
	own, clean, err := mergeCommits(g, w.before, w.tip)
	if err != nil {
		return nil, err
	}
	switch {
	case clean && own == merged:
		m.Own, m.Evidence = true, "it is the merge that Git makes of its parents"
		return m, nil
	case clean:
		m.Evidence = "it differs from the merge that Git makes of its parents"
	default:
		m.Evidence = "Git conflicts merging its parents, so it is someone's resolution"
	}
	base, n, err := mergedBase(g, w.before, w.tip)
	if err != nil {
		return nil, err
	}
	if base == "" {
		return unclear(fmt.Sprintf("the merge's parents have %d merge bases, so which side changed a line cannot be told", n))
	}
	had, err := g.Tree(w.before)
	if err != nil {
		return nil, err
	}
	came, err := g.Tree(w.tip)
	if err != nil {
		return nil, err
	}
	v, err := verify.Open(g)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	from, _, _ := strings.Cut(forkRange(r), "..")
	v.ForkRange = from + ".." + w.before
	if m.Checks, err = v.Carry(verify.Change{Base: base, Tree: had}, came, merged); err != nil {
		return nil, err
	}
	m.Checks, err = v.Vendored(m.Checks, had, verify.Side{Name: "the merge", Tree: merged}, verify.Side{Name: "what it brought in", Tree: came},
		verify.Side{Name: "the branch", Tree: had}, verify.Side{Name: "their merge base", Tree: base})
	return m, err
}

// mergeCommits is Git's own merge of two commits, whatever their merge
// bases: its tree, with markers unless the merge is clean.
func mergeCommits(g git.Repo, ours, theirs string) (tree string, clean bool, err error) {
	args := []string{}
	for _, o := range replay.MergeOptions {
		args = append(args, "-c", o)
	}
	out, err := g.Run(nil, append(args, "merge-tree", "--write-tree", "--allow-unrelated-histories", "-z", "--name-only", "--no-messages", ours, theirs), 1)
	if err != nil && git.ExitCode(err) != 1 {
		return "", false, err
	}
	tree, _, _ = strings.Cut(string(out), "\x00")
	return tree, err == nil, nil
}

// mergedBase is the tree that a merge of a and b starts from, and the
// number of their merge bases. Two bases are merged first, as Git does.
// With more there is no tree.
func mergedBase(g git.Repo, a, b string) (string, int, error) {
	bases, err := g.Lines("merge-base", "--all", a, b)
	if err != nil && git.ExitCode(err) != 1 {
		return "", 0, err
	}
	var tree string
	switch len(bases) {
	case 0:
		tree, err = g.EmptyTree()
	case 1:
		tree, err = g.Tree(bases[0])
	case 2:
		tree, _, err = mergeCommits(g, bases[0], bases[1])
	default:
		err = nil
	}
	return tree, len(bases), err
}
