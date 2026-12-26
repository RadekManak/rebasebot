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
// first parent all have one tree. The replay branch is then B's first
// parent. When other pull requests landed between B and L, B's second
// parent is an ancestor of L's first parent instead, and L's tree also
// holds their changes. A person can also land a replay branch with no
// bridge: L's second parent is the branch, and L has its tree. The branch
// must hold commits and no merges since its merge base with onto, that base
// must be the only one and the only merge base of dest and onto, and the old
// destination must not contain it. A branch without a commit of its own is
// upstream, which a person merged. Exactly one landing may qualify. Nothing
// here reads a subject.
//
// The carries are the replay branch since the base, then dest's
// first-parent commits since the old destination, except L. The old
// destination's own history is not replayed; the bridge replaced its tree.
// The caller uses this plan only when the usual plan fails and this one
// reproduces dest exactly.
func Bridge(g git.Repo, dest, onto string) (report.Plan, error) {
	p := report.Plan{Strategy: "replay", SourceNew: onto, DestTip: dest, Carries: []report.Carry{}}
	base, err := g.MergeBase(dest, onto)
	if err != nil {
		return p, err
	}
	merges, err := firstParent(g, dest, []string{"^" + onto})
	if err != nil {
		return p, err
	}
	// bridge is empty for a branch landed without one.
	type found struct {
		landing          commit
		bridge, tip, old string
	}
	var fs []found
	for _, l := range merges {
		if len(l.parents) != 2 {
			continue
		}
		bs, err := commits(g, nil, []string{"--no-walk", l.parents[1]})
		if err != nil {
			return p, err
		}
		b := bs[0]
		f := found{landing: l, tip: b.sha, old: l.parents[0]}
		if len(b.parents) == 2 {
			f.bridge, f.tip, f.old = b.sha, b.parents[0], b.parents[1]
			if landed, err := g.IsAncestor(f.old, l.parents[0]); err != nil {
				return p, err
			} else if !landed {
				continue
			}
		} else if b.merge() {
			continue
		}
		if f.old == l.parents[0] && b.tree != l.tree {
			continue
		}
		if t, err := g.Tree(f.tip); err != nil {
			return p, err
		} else if t != b.tree {
			continue
		}
		bb, err := g.MergeBase(f.tip, onto)
		if err != nil || bb != base || f.tip == base {
			continue
		}
		if old, err := g.IsAncestor(base, f.old); err != nil {
			return p, err
		} else if old {
			continue
		}
		fs = append(fs, f)
	}
	switch len(fs) {
	case 0:
		return p, fmt.Errorf("no bridge merge or landed branch on dest's first parent that replays the carries from the merge base %s", short(base))
	case 1:
	default:
		var ls []string
		for _, f := range fs {
			ls = append(ls, short(f.landing.sha))
		}
		return p, fmt.Errorf("%d landing merges fit the bridge shape (%s); refusing to choose", len(fs), strings.Join(ls, ", "))
	}
	f := fs[0]
	l := f.landing
	what := "bridge " + short(f.bridge)
	how := fmt.Sprintf("Bridge %s: a merge of the old destination %s into the replay branch %s that keeps the branch's tree; landing merge %s brought it into dest.", short(f.bridge), short(f.old), short(f.tip), short(l.sha))
	if f.bridge == "" {
		what = "landing merge " + short(l.sha)
		how = fmt.Sprintf("Landing merge %s: a merge of the replay branch %s into the old destination %s that keeps the branch's tree.", short(l.sha), short(f.tip), short(f.old))
	}
	branch, err := commits(g, nil, []string{"--topo-order", "--reverse", f.tip, "^" + base})
	if err != nil {
		return p, err
	}
	p.SourceOld, p.LandingMerge, p.Bridge = base, l.sha, f.bridge
	var phase1, phase2 []report.Carry
	for i, c := range branch {
		if c.merge() {
			return p, fmt.Errorf("%s: its replay branch holds merge %s", what, short(c.sha))
		}
		cr, err := carry(g, c, i, 0, fmt.Sprintf("replay branch commit %d of %s", i+1, what))
		if err != nil {
			return p, err
		}
		cr.Phase = 1
		phase1 = append(phase1, cr)
	}
	merged := 0
	for _, span := range []struct{ from, to string }{{f.old, l.parents[0]}, {l.sha, dest}} {
		neg := []string{"^" + span.from, "^" + onto}
		since, err := firstParent(g, span.to, neg)
		if err != nil {
			return p, err
		}
		for _, c := range since {
			group, err := expand(g, c, merged, neg)
			if err != nil {
				return p, err
			}
			merged++
			for _, cr := range group {
				cr.Phase = 2
				phase2 = append(phase2, cr)
			}
		}
	}
	p.Carries = append(append(p.Carries, phase1...), phase2...)
	dropped, err := g.Out("rev-list", "--count", f.old, "^"+base, "^"+f.tip)
	if err != nil {
		return p, err
	}
	p.Explain = append(p.Explain,
		how,
		fmt.Sprintf("The replay branch starts at %s, the only merge base of dest and onto, and holds no merges.", short(base)),
		fmt.Sprintf("%d carries: %d from the replay branch, then %d merged since. The %s commits only in the old destination are not replayed; the branch replaced its tree.", len(p.Carries), len(phase1), len(phase2), dropped),
		"Order: the replay branch in order, then first-parent order of dest, then topological order within each merge.")
	return p, nil
}
