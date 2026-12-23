package plan

import (
	"errors"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Left is a change of the fork that a sync takes out with no carry to show
// it: an earlier sync left the carry out because the upstream it took had
// the change, and the new upstream does not.
type Left struct {
	Carry report.Carry
	// PR is the pull request that retired the carry, or 0 when upstream
	// had its change.
	PR int
	// Paths are the files whose change goes. Partly says that the carry
	// changed others too, which the new upstream has worked on since.
	Paths  []string
	Partly bool
}

// Leaving is what a plan takes out of the fork that its carries do not
// show.
type Leaving struct {
	// OldUpstream is the commit the previous sync took.
	OldUpstream string
	// Commits are those of OldUpstream's commits that the new upstream and
	// the carries lack, newest first. There are some when upstream moved to
	// another release line or was force-moved.
	Commits []report.CarryRef
	// Fork are the fork's own changes that go.
	Fork []Left
	// Unknown says why nothing can tell which of the fork's changes the
	// previous sync left out, when its destination cannot be planned.
	Unknown error
}

// FindLeaving compares p with the syncs before it. final is the tree the
// sync would give the destination.
//
// It looks at the carries that earlier syncs left out. One leaves the fork
// when the old upstream still has its change, and applying it to the new
// upstream and to final changes them. So the sync whose upstream takes a
// change back reports it, and no later one does. A change that conflicts
// with the new upstream is judged file by file, and only partly goes. A
// file that conflicts says nothing, since upstream has worked on those
// lines again.
//
// A sync that merges replays no carry, and Git's merge takes a change out
// when the old upstream had it and the new one does not. There every commit
// of the fork is asked about.
func FindLeaving(g git.Repo, p report.Plan, pol policy.Policy, final string) (Leaving, error) {
	var l Leaving
	s, err := lastSync(g, p)
	if err != nil || s == (Sync{}) {
		return l, err
	}
	if p.Merge() {
		own, err := authoredCarries(g, p.DestTip, "^"+p.SourceNew)
		if err != nil {
			return l, err
		}
		var out []gone
		for _, x := range own {
			out = append(out, gone{Carry: x.carry, as: x.carry})
		}
		l.Fork, err = left(g, p, pol, out, final)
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
	l.OldUpstream = s.Upstream
	if l.Commits, err = onlyIn(g, s.Upstream, p.SourceNew, seen); err != nil {
		return l, err
	}

	e := &earlier{}
	last, err := e.plan(g, s)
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
	// Upstream's own copy of a carry can differ from it. It says what the
	// old upstream had, and one in the new upstream that nothing left.
	copies := map[string]report.Carry{}
	theirs, err := authoredCarries(g, s.Upstream, "^"+s.Dest)
	if err != nil {
		return l, err
	}
	for _, x := range theirs {
		copies[x.id.dated()], copies[x.id.titled()] = x.carry, x.carry
	}
	dates, subjects, err := authored(g, p.SourceNew, "^"+s.Upstream, "^"+s.Dest)
	if err != nil {
		return l, err
	}
	var out []gone
	for _, c := range last.carries {
		id, ok := ids[c.SHA]
		if ok && see(id) {
			continue
		}
		x := gone{Carry: c, as: c}
		if t, had := copies[id.dated()]; ok && had {
			x.as, x.held = t, true
		} else if t, had := copies[id.titled()]; ok && had {
			x.as, x.held = t, true
		}
		if x.held && (dates[id.dated()] || subjects[id.titled()]) {
			continue
		}
		out = append(out, x)
	}
	older, err := olderCommits(g, s, p.SourceNew)
	if err != nil {
		return l, err
	}
	for _, x := range older {
		if !see(x.id) {
			out = append(out, gone{Carry: x.carry, as: x.carry})
		}
	}
	l.Fork, err = left(g, p, pol, out, final)
	return l, err
}

// gone is a change the fork once had and p has no carry for.
type gone struct {
	report.Carry
	// as is the change as the old upstream had it. held says that this is a
	// commit of upstream's own.
	as   report.Carry
	held bool
}

// left returns those of out whose change the old upstream and the
// destination had, and the new upstream and final lack.
func left(g git.Repo, p report.Plan, pol policy.Policy, out []gone, final string) ([]Left, error) {
	tagged := report.Plan{}
	var as []report.Carry
	for _, c := range out {
		tagged.Carries, as = append(tagged.Carries, c.Carry), append(as, c.as)
	}
	if err := Classify(g, &tagged, pol); err != nil {
		return nil, err
	}
	var prs []int
	for _, c := range tagged.Carries {
		prs = append(prs, c.PRs...)
	}
	was, _, err := absorbedPRs(g, p.SourceOld, prs)
	if err != nil {
		return nil, err
	}
	is, _, err := absorbedPRs(g, p.SourceNew, prs)
	if err != nil {
		return nil, err
	}
	merged := func(in map[int]string, c report.Carry) int {
		for _, n := range c.PRs {
			if in[n] != "" {
				return n
			}
		}
		return 0
	}
	old, err := files(g, p.SourceOld)
	if err != nil {
		return nil, err
	}
	onto, err := files(g, p.SourceNew)
	if err != nil {
		return nil, err
	}
	of, err := changed(g, as)
	if err != nil {
		return nil, err
	}
	var live []part
	for i, c := range tagged.Carries {
		if c.Tag == policy.TagDrop || merged(is, c) != 0 {
			continue
		}
		// Without a difference there it does the same to both upstreams.
		if !slices.ContainsFunc(of[i], func(f change) bool { return old[f.path] != onto[f.path] }) {
			continue
		}
		pr := merged(was, c)
		live = append(live, part{Left{Carry: c, PR: pr}, of[i], out[i].held || pr != 0})
	}
	keep := func(rev string, ok func(x part, e effect) bool) error {
		in, err := effects(g, live, rev)
		if err != nil {
			return err
		}
		n := 0
		for i, x := range live {
			if ok(x, in[i]) {
				live[n] = x
				n++
			}
		}
		live = live[:n]
		return nil
	}
	var split []part
	if err := keep(p.SourceNew, func(x part, e effect) bool {
		if e == conflicts && x.PR == 0 && len(x.files) > 1 {
			for _, f := range x.files {
				split = append(split, part{Left{Carry: x.Carry, Partly: true}, []change{f}, false})
			}
		}
		return e == changes || e == conflicts && x.PR != 0
	}); err != nil {
		return nil, err
	}
	in, err := effects(g, split, p.SourceNew)
	if err != nil {
		return nil, err
	}
	for i, x := range split {
		if in[i] == changes {
			live = append(live, x)
		}
	}
	if err := keep(p.SourceOld, func(x part, e effect) bool {
		return e == holds || x.known && (e == conflicts || x.PR != 0)
	}); err != nil {
		return nil, err
	}
	// The fork may have taken it out itself.
	if err := keep(p.DestTip, func(_ part, e effect) bool { return e != changes }); err != nil {
		return nil, err
	}
	if err := keep(final, func(_ part, e effect) bool { return e != holds }); err != nil {
		return nil, err
	}
	at := map[string]int{}
	var ls []Left
	for _, x := range live {
		// A commit that went back to upstream's text, such as the revert of
		// a carry, made no change that upstream took.
		if base, err := g.Out("merge-base", x.Carry.SHA, p.SourceOld); err == nil {
			had, err := effects(g, []part{x}, base)
			if err != nil {
				return nil, err
			}
			if had[0] == holds {
				continue
			}
		} else if git.ExitCode(err) != 1 {
			return nil, err
		}
		i, ok := at[x.Carry.SHA]
		if !ok {
			i = len(ls)
			at[x.Carry.SHA], ls = i, append(ls, x.Left)
		}
		for _, f := range x.files {
			ls[i].Paths = append(ls[i].Paths, f.path)
		}
	}
	return ls, nil
}

// part is a carry's change to some files: to all of them, or to one when
// the whole conflicts with the new upstream. known says that the old
// upstream took the change, though it may have worked on it since.
type part struct {
	Left
	files []change
	known bool
}

func effects(g git.Repo, parts []part, rev string) ([]effect, error) {
	var of [][]change
	for _, x := range parts {
		of = append(of, x.files)
	}
	return try(g, of, rev)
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
	revs := []string{s.Dest, "^" + s.Upstream, "^" + onto}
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
	return authoredCarries(g, revs...)
}

// onlyIn lists the commits of old, newest first, whose change onto lacks
// and that has does not name. Neither an equal patch nor a tree that the
// change leaves as it is lacks it.
func onlyIn(g git.Repo, old, onto string, has map[string]bool) ([]report.CarryRef, error) {
	if up, err := g.IsAncestor(old, onto); err != nil || up {
		return nil, err
	}
	all, err := authoredCarries(g, "--cherry-pick", "--right-only", onto+"..."+old)
	if err != nil {
		return nil, err
	}
	var cs []report.Carry
	for _, x := range all {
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

type authoredCarry struct {
	carry report.Carry
	id    identity
}

// authoredCarries reads commits, merges left out, as changes with their
// authors. args are a revision range for git log.
func authoredCarries(g git.Repo, args ...string) ([]authoredCarry, error) {
	out, err := g.Run(nil, append([]string{"log", "-z", "--no-merges", "--format=%H%x1f%T%x1f%P%x1f%an <%ae>%x1f%at%x1f%s"}, args...))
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
		f := strings.SplitN(rec, "\x1f", 6)
		if len(f) != 6 {
			continue
		}
		id := identity{f[3], f[4], f[5]}
		cs = append(cs, authoredCarry{report.Carry{SHA: f[0], Subject: id.subject, Author: id.author, Kind: report.KindCommit, Tree: f[1]}, id})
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
