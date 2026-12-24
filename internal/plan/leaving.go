package plan

import (
	"errors"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Left is a carry that an earlier sync left out because upstream had merged
// its pull request, which the new upstream lacks.
type Left struct {
	Carry report.Carry
	PR    int
	Paths []string
}

// Leaving is what a sync takes out of the fork that its plan does not show,
// because upstream moved to another release line or was force-moved.
type Leaving struct {
	// OldUpstream is the commit the previous sync took.
	OldUpstream string
	// Commits are those of OldUpstream's commits that the new upstream and
	// the carries lack, newest first.
	Commits []report.CarryRef
	// Fork are the fork's own changes that go.
	Fork []Left
	// Unknown says why nothing can tell which of the fork's changes the
	// previous sync left out, when its destination cannot be planned.
	Unknown error
}

// FindLeaving compares p with the syncs before it, when the new upstream does
// not hold the old one. final is the tree the sync would give the destination.
// A sync that merges takes nothing out then, since Git compares both sides
// with a base that lacks it.
func FindLeaving(g git.Repo, p report.Plan, pol policy.Policy, final string) (Leaving, error) {
	var l Leaving
	if p.Merge() {
		return l, nil
	}
	s, err := lastSync(g, p)
	if err != nil || s == (Sync{}) {
		return l, err
	}
	l.OldUpstream = s.Upstream
	if up, err := g.IsAncestor(s.Upstream, p.SourceNew); err != nil || up {
		return l, err
	}
	planned, err := identities(g, each(p.Carries))
	if err != nil {
		return l, err
	}
	seen := map[string]bool{}
	see := func(id identity) bool {
		was := seen[id.dated()] || seen[id.titled()]
		seen[id.dated()], seen[id.titled()] = true, true
		return was
	}
	for _, id := range planned {
		see(id)
	}
	if l.Commits, err = onlyIn(g, s.Upstream, p.SourceNew, seen); err != nil {
		return l, err
	}
	last, err := (&earlier{}).plan(g, s)
	if errors.As(err, new(Unplannable)) {
		l.Unknown = err
		return l, nil
	} else if err != nil {
		return l, err
	}
	ids, err := identities(g, last.carries)
	if err != nil {
		return l, err
	}
	older, err := olderCommits(g, s, p.SourceNew)
	if err != nil {
		return l, err
	}
	// The new line can have its own copy of a change.
	dates, subjects, err := authored(g, p.SourceNew, "^"+s.Upstream)
	if err != nil {
		return l, err
	}
	var had report.Plan
	add := func(c report.Carry, id identity) {
		if !see(id) && !dates[id.dated()] && !subjects[id.titled()] {
			had.Carries = append(had.Carries, c)
		}
	}
	for _, c := range last.carries {
		if id, ok := ids[c.SHA]; ok {
			add(c, id)
		} else {
			had.Carries = append(had.Carries, c)
		}
	}
	for _, x := range older {
		add(x.carry, x.id)
	}
	l.Fork, err = retired(g, had, pol, s.Upstream, p.SourceNew, final)
	return l, err
}

// retired returns the carries of had for whose pull request old has a merge
// and onto has none, and whose change final lacks.
func retired(g git.Repo, had report.Plan, pol policy.Policy, old, onto, final string) ([]Left, error) {
	if err := Classify(g, &had, pol); err != nil {
		return nil, err
	}
	var prs []int
	for _, c := range had.Carries {
		prs = append(prs, c.PRs...)
	}
	was, _, err := absorbedPRs(g, old, prs)
	if err != nil {
		return nil, err
	}
	is, _, err := absorbedPRs(g, onto, prs)
	if err != nil {
		return nil, err
	}
	var ls []Left
	var cs []report.Carry
	for _, c := range had.Carries {
		i := slices.IndexFunc(c.PRs, func(n int) bool { return was[n] != "" })
		if i < 0 || c.Tag == policy.TagDrop || slices.ContainsFunc(c.PRs, func(n int) bool { return is[n] != "" }) {
			continue
		}
		ls, cs = append(ls, Left{Carry: c, PR: c.PRs[i]}), append(cs, c)
	}
	of, err := changed(g, cs)
	if err != nil {
		return nil, err
	}
	in, err := try(g, of, final)
	if err != nil {
		return nil, err
	}
	var gone []Left
	for i, x := range ls {
		if in[i] == holds {
			continue
		}
		for _, f := range of[i] {
			x.Paths = append(x.Paths, f.path)
		}
		gone = append(gone, x)
	}
	return gone, nil
}

// lastSync is the sync p starts from, or none. A plan from a bridge starts
// from a branch that replaced the destination as a sync does, and a sync
// that merges starts from the last merge of upstream.
func lastSync(g git.Repo, p report.Plan) (Sync, error) {
	switch {
	case p.Merge():
		chain, err := g.Lines("rev-list", "--first-parent", p.DestTip, "^"+p.SourceOld)
		if err != nil || len(chain) == 0 {
			return Sync{}, err
		}
		after, err := g.Lines("rev-list", "--ancestry-path", p.SourceOld+".."+p.DestTip)
		if err != nil {
			return Sync{}, err
		}
		for i := len(chain) - 1; i >= 0; i-- {
			if !slices.Contains(after, chain[i]) {
				continue
			}
			before, err := g.Commit(chain[i] + "^1")
			if err != nil || before == p.SourceOld {
				return Sync{}, err
			}
			return Sync{Upstream: p.SourceOld, Dest: before}, nil
		}
		return Sync{}, nil
	case p.PreviousSync != "":
		ps, err := g.Lines("rev-parse", p.PreviousSync+"^1", p.PreviousSync+"^2")
		if err != nil {
			return Sync{}, err
		}
		switch p.SourceOld {
		case ps[1]:
			return Sync{Upstream: ps[1], Dest: ps[0]}, nil
		case ps[0]:
			return Sync{Upstream: ps[0], Dest: ps[1]}, nil
		}
		// The plan starts from a newer upstream than that sync took.
		_, s, _, err := PreviousSync(g, p.DestTip, p.SourceNew)
		return Sync{Upstream: s.Upstream, Dest: s.Dest}, err
	case p.Bridge != "":
		old, err := g.Commit(p.Bridge + "^2")
		return Sync{Upstream: p.SourceOld, Dest: old}, err
	case p.LandingMerge != "":
		old, err := g.Commit(p.LandingMerge + "^1")
		return Sync{Upstream: p.SourceOld, Dest: old}, err
	}
	return Sync{}, nil
}

// olderCommits lists the commits, newest first, that the destination before
// s held and that neither onto nor the upstream of any sync up to s has. It
// takes a sync subject at its word. That leaves out a branch of the fork
// that landed under one, but not the commits which that branch replayed. In
// a shallow clone upstream's commits can pass for the fork's this far back,
// so it lists none.
func olderCommits(g git.Repo, s Sync, onto string) ([]authoredCarry, error) {
	if cut, err := g.Shallow(); err != nil || len(cut) > 0 {
		return nil, err
	}
	revs, err := withoutSyncs(g, s.Dest, "^"+s.Upstream, "^"+onto)
	if err != nil {
		return nil, err
	}
	return authoredCarries(g, revs...)
}

// withoutSyncs adds to revs what leaves out the upstream of each sync in it.
func withoutSyncs(g git.Repo, revs ...string) ([]string, error) {
	cands, err := candidates(g, revs...)
	if err != nil {
		return nil, err
	}
	in, err := g.Lines(append([]string{"rev-list"}, revs...)...)
	if err != nil {
		return nil, err
	}
	inside := map[string]bool{}
	for _, c := range in {
		inside[c] = true
	}
	for _, c := range cands {
		// The range is already without an upstream that is not inside it.
		if !c.titled || !inside[c.sync.Upstream] {
			continue
		}
		if landed, err := g.IsAncestor(c.sync.Dest, c.sync.Upstream); err != nil {
			return nil, err
		} else if !landed {
			revs = append(revs, "^"+c.sync.Upstream)
		}
	}
	return revs, nil
}

// onlyIn lists the commits of old, newest first, whose change onto lacks
// and that has does not name. Neither an equal patch nor a tree that the
// change leaves as it is lacks it.
func onlyIn(g git.Repo, old, onto string, has map[string]bool) ([]report.CarryRef, error) {
	if up, err := g.IsAncestor(old, onto); err != nil || up {
		return nil, err
	}
	all, err := authoredCarries(g, "--cherry-mark", "--right-only", onto+"..."+old)
	if err != nil {
		return nil, err
	}
	other, err := otherMoves(g, old, onto, all)
	if err != nil {
		return nil, err
	}
	var cs []report.Carry
	for _, x := range all {
		if x.equal && !other[x.carry.SHA] {
			continue
		}
		if !has[x.id.dated()] && !has[x.id.titled()] {
			cs = append(cs, x.carry)
		}
	}
	in, err := applied(g, cs, onto)
	if err != nil {
		return nil, err
	}
	var refs []report.CarryRef
	for i, c := range cs {
		if in[i] != holds && c.BaseTree != c.Tree {
			refs = append(refs, report.CarryRef{SHA: c.SHA, Subject: c.Subject})
		}
	}
	return refs, nil
}

// otherMoves finds those of all, commits of old, that Git calls equal to one
// of onto's although they move a submodule as none of those does. Git
// compares patches by the ignore setting in .gitmodules, whatever its options
// say, and a move of an ignored submodule is not in them.
func otherMoves(g git.Repo, old, onto string, all []authoredCarry) (map[string]bool, error) {
	moves := func(all []authoredCarry) (map[string][]change, error) {
		var cs []report.Carry
		for _, x := range all {
			if x.equal {
				cs = append(cs, x.carry)
			}
		}
		of, err := changed(g, cs)
		if err != nil {
			return nil, err
		}
		m := map[string][]change{}
		for i, c := range cs {
			for _, f := range of[i] {
				if kind(f.from) == "16" || kind(f.to) == "16" {
					m[c.SHA] = append(m[c.SHA], f)
				}
			}
		}
		return m, nil
	}
	ours, err := moves(all)
	if err != nil || len(ours) == 0 {
		return nil, err
	}
	theirs, err := authoredCarries(g, "--cherry-mark", "--left-only", onto+"..."+old)
	if err != nil {
		return nil, err
	}
	made, err := moves(theirs)
	if err != nil {
		return nil, err
	}
	has := map[change]bool{}
	for _, fs := range made {
		for _, f := range fs {
			has[f] = true
		}
	}
	other := map[string]bool{}
	for sha, fs := range ours {
		other[sha] = slices.ContainsFunc(fs, func(f change) bool { return !has[f] })
	}
	return other, nil
}

// authoredCarry is a commit with its identity. equal says that git log
// --cherry-mark found its patch on the other side.
type authoredCarry struct {
	carry report.Carry
	id    identity
	equal bool
}

// authoredCarries reads commits, merges left out, as changes with their
// authors. args are a revision range for git log.
func authoredCarries(g git.Repo, args ...string) ([]authoredCarry, error) {
	out, err := g.Run(nil, append([]string{"log", "-z", "--no-merges", "--format=%H%x1f%T%x1f%P%x1f%m%x1f%an <%ae>%x1f%at%x1f%s"}, args...))
	if err != nil {
		return nil, err
	}
	empty, err := g.EmptyTree()
	if err != nil {
		return nil, err
	}
	var cs []authoredCarry
	var bases []string
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		f := strings.SplitN(rec, "\x1f", 7)
		if len(f) != 7 {
			continue
		}
		id := identity{f[4], f[5], f[6]}
		cs = append(cs, authoredCarry{report.Carry{SHA: f[0], Subject: id.subject, Author: id.author, Kind: report.KindCommit, Tree: f[1]}, id, f[3] == "="})
		if f[2] == "" {
			f[2] = empty
		}
		bases = append(bases, f[2])
	}
	if bases, err = trees(g, bases); err != nil {
		return nil, err
	}
	for i := range cs {
		cs[i].carry.BaseTree = bases[i]
	}
	return cs, nil
}
