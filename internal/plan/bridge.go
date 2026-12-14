package plan

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Bridge plans the older sync shape, where a sync PR replayed the carries
// onto a new upstream as a linear branch, then merged the old destination
// into it keeping the branch's tree, and dest merged that bridge.
//
// A landing merge L on dest's first parent counts when its second parent
// B is a merge whose second parent is L's first parent, and L, B and B's
// first parent all have one tree. B's first parent must hold no merges
// since its merge base with onto, that base must be the only one and the
// only merge base of dest and onto, and the old destination must not
// contain it. Exactly one landing may qualify. Nothing here reads a
// subject.
//
// The carries are B's first-parent branch since the base, then dest's
// first-parent commits after L. The old destination's own history is not
// replayed; the bridge replaced its tree. The caller uses this plan only
// when the usual plan fails and this one reproduces dest exactly.
func Bridge(g git.Repo, dest, onto string) (report.Plan, error) {
	p := report.Plan{Strategy: "replay", SourceNew: onto, DestTip: dest, Carries: []report.Carry{}}
	base, err := onlyBase(g, dest, onto)
	if err != nil {
		return p, err
	}
	merges, err := firstParent(g, dest, []string{"^" + onto})
	if err != nil {
		return p, err
	}
	type found struct{ landing, bridge commit }
	var fs []found
	for _, l := range merges {
		if len(l.parents) != 2 {
			continue
		}
		bs, err := commits(g, []string{"--no-walk", l.parents[1]})
		if err != nil {
			return p, err
		}
		b := bs[0]
		if len(b.parents) != 2 || b.parents[1] != l.parents[0] || b.tree != l.tree {
			continue
		}
		if t, err := g.Tree(b.parents[0]); err != nil {
			return p, err
		} else if t != b.tree {
			continue
		}
		bb, err := onlyBase(g, b.parents[0], onto)
		if err != nil || bb != base {
			continue
		}
		if old, err := g.IsAncestor(base, b.parents[1]); err != nil {
			return p, err
		} else if old {
			continue
		}
		fs = append(fs, found{l, b})
	}
	switch len(fs) {
	case 0:
		return p, fmt.Errorf("no bridge merge on dest's first parent whose replay branch starts at the merge base %s", short(base))
	case 1:
	default:
		var ls []string
		for _, f := range fs {
			ls = append(ls, short(f.landing.sha))
		}
		return p, fmt.Errorf("%d landing merges fit the bridge shape (%s); refusing to choose", len(fs), strings.Join(ls, ", "))
	}
	l, b := fs[0].landing, fs[0].bridge
	branch, err := commits(g, []string{"--topo-order", "--reverse", b.parents[0], "^" + base})
	if err != nil {
		return p, err
	}
	p.SourceOld, p.LandingMerge, p.Bridge = base, l.sha, b.sha
	var phase1, phase2 []report.Carry
	for i, c := range branch {
		if c.merge() {
			return p, fmt.Errorf("bridge %s: its replay branch holds merge %s", short(b.sha), short(c.sha))
		}
		cr, err := carry(g, c, i, 0, fmt.Sprintf("replay branch commit %d of bridge %s", i+1, short(b.sha)))
		if err != nil {
			return p, err
		}
		cr.Phase = 1
		phase1 = append(phase1, cr)
	}
	neg := []string{"^" + l.sha, "^" + onto}
	after, err := firstParent(g, dest, neg)
	if err != nil {
		return p, err
	}
	for i, c := range after {
		group, err := expand(g, c, i, neg)
		if err != nil {
			return p, err
		}
		for _, cr := range group {
			cr.Phase = 2
			phase2 = append(phase2, cr)
		}
	}
	p.Carries = append(append(p.Carries, phase1...), phase2...)
	dropped, err := g.Out("rev-list", "--count", b.parents[1], "^"+base, "^"+b.parents[0])
	if err != nil {
		return p, err
	}
	p.Explain = append(p.Explain,
		fmt.Sprintf("Bridge %s: a merge of the old destination %s into the replay branch %s that keeps the branch's tree; landing merge %s brought it into dest.", short(b.sha), short(b.parents[1]), short(b.parents[0]), short(l.sha)),
		fmt.Sprintf("The replay branch starts at %s, the only merge base of dest and onto, and holds no merges.", short(base)),
		fmt.Sprintf("%d carries: %d from the replay branch, then %d merged since. The %s commits only in the old destination are not replayed; the bridge replaced its tree.", len(p.Carries), len(phase1), len(phase2), dropped),
		"Order: the replay branch in order, then first-parent order of dest, then topological order within each merge.")
	return p, nil
}

// onlyBase returns the merge base of a and b, or an error unless there is
// exactly one.
func onlyBase(g git.Repo, a, b string) (string, error) {
	bs, err := g.Lines("merge-base", "--all", a, b)
	if err != nil {
		return "", fmt.Errorf("%s and %s share no history: %w", short(a), short(b), err)
	}
	if len(bs) != 1 {
		return "", fmt.Errorf("%s and %s have %d merge bases", short(a), short(b), len(bs))
	}
	return bs[0], nil
}
