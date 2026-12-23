// Package plan decides which downstream commits are carries and in which
// order they replay.
package plan

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

type commit struct {
	sha     string
	parents []string
	tree    string
	author  string
	subject string
}

func (c commit) merge() bool { return len(c.parents) > 1 }

// Unplannable is a history that no plan reads.
type Unplannable struct{ error }

// Unwrap returns the reason.
func (u Unplannable) Unwrap() error { return u.error }

// Build plans a replay of dest's carries onto onto. Both are full commit IDs.
func Build(g git.Repo, dest, onto string) (report.Plan, error) {
	return build(g, dest, onto, &earlier{})
}

func build(g git.Repo, dest, onto string, e *earlier) (report.Plan, error) {
	p, err := read(g, dest, onto, e)
	return p, hidden(g, dest, onto, err)
}

func read(g git.Repo, dest, onto string, e *earlier) (report.Plan, error) {
	p := report.Plan{Strategy: "replay", SourceNew: onto, DestTip: dest, Carries: []report.Carry{}}
	prev, sync, why, err := previousSync(g, dest, onto, e)
	if err != nil {
		return p, err
	}
	var exclude []string
	if prev != "" {
		p.PreviousSync = prev
		p.SourceOld = sync.Upstream
		exclude = []string{prev, sync.Dest, sync.Upstream}
		p.Explain = append(p.Explain, fmt.Sprintf("Previous sync %s: a merge whose tree equals its %s parent %s, which does not contain its %s parent; %s.", short(prev), sync.kept, short(p.SourceOld), sync.replaced, why))
	} else {
		mb, err := g.Out("merge-base", dest, onto)
		if git.ExitCode(err) == 1 {
			return p, apart(g, dest, onto)
		} else if err != nil {
			return p, err
		}
		p.SourceOld = mb
		exclude = []string{mb}
		p.Explain = append(p.Explain, fmt.Sprintf("No previous sync merge found. Carries are the commits since the merge base %s.", short(mb)))
	}
	exclude = append(exclude, onto)
	neg := make([]string, len(exclude))
	for i, x := range exclude {
		neg[i] = "^" + x
	}

	fp, err := firstParent(g, dest, neg)
	if err != nil {
		return p, err
	}

	landing := ""
	if prev != "" {
		for _, c := range fp {
			if !c.merge() {
				continue
			}
			// A first parent that holds the sync means it was already in
			// dest, so no merge landed it.
			if had, err := g.IsAncestor(prev, c.parents[0]); err != nil {
				return p, err
			} else if had {
				break
			}
			ok, err := g.IsAncestor(prev, c.parents[1])
			if err != nil {
				return p, err
			}
			if ok {
				landing = c.sha
				break
			}
		}
		p.LandingMerge = landing
	}

	var phase1, phase2 []report.Carry
	for i, c := range fp {
		group, err := expand(g, c, i, neg)
		if err != nil {
			return p, err
		}
		switch {
		case c.sha == landing:
			p.Explain = append(p.Explain, fmt.Sprintf("Landing merge %s brought the previous sync PR into dest. Its %d carries replay first.", short(landing), len(group)))
			phase1 = append(phase1, group...)
		case landing == "" && prev != "" && len(phase2) == 0 && !c.merge():
			phase1 = append(phase1, group...)
		default:
			phase2 = append(phase2, group...)
		}
	}
	for i := range phase1 {
		phase1[i].Phase = 1
	}
	for i := range phase2 {
		phase2[i].Phase = 2
	}
	p.Carries = append(append(p.Carries, phase1...), phase2...)
	if prev != "" {
		p.Explain = append(p.Explain, fmt.Sprintf("%d carries: %d from the previous sync PR first, then %d merged since.", len(p.Carries), len(phase1), len(phase2)))
	}
	p.Explain = append(p.Explain, "Order: first-parent order of dest, then topological order within each merge.")
	return p, Whole(g, p)
}

// NewerUpstream is usual with a later old upstream, for a destination that
// took newer upstream commits after its previous sync, by a merge that is
// not a sync merge. The carries stay the same: they never include onto's
// commits, and a merge's own changes are a carry of their own. Only the
// tree they start from moves, to the merge base of dest and onto. The
// caller uses this plan only when usual fails and this one reproduces
// dest exactly.
func NewerUpstream(g git.Repo, usual report.Plan) (report.Plan, error) {
	base, err := g.MergeBase(usual.DestTip, usual.SourceNew)
	if err != nil {
		return usual, err
	}
	if base == usual.SourceOld {
		return usual, fmt.Errorf("the plan already starts at the merge base %s", short(base))
	}
	if later, err := g.IsAncestor(usual.SourceOld, base); err != nil {
		return usual, err
	} else if !later {
		return usual, fmt.Errorf("the merge base %s is not newer than %s", short(base), short(usual.SourceOld))
	}
	p := usual
	p.SourceOld = base
	p.Explain = append(slices.Clone(usual.Explain), fmt.Sprintf("The destination has taken newer upstream since: the carries replay from %s, its merge base with onto.", short(base)))
	return p, Whole(g, p)
}

// firstParent lists dest's first-parent chain within dest and neg, oldest
// first.
func firstParent(g git.Repo, dest string, neg []string) ([]commit, error) {
	all, err := commits(g, append([]string{dest}, neg...))
	if err != nil {
		return nil, err
	}
	inRange := map[string]commit{}
	for _, c := range all {
		inRange[c.sha] = c
	}
	var fp []commit
	for sha := dest; ; {
		c, ok := inRange[sha]
		if !ok {
			break
		}
		fp = append(fp, c)
		if len(c.parents) == 0 {
			break
		}
		sha = c.parents[0]
	}
	for i, j := 0, len(fp)-1; i < j; i, j = i+1, j-1 {
		fp[i], fp[j] = fp[j], fp[i]
	}
	return fp, nil
}

// expand turns one first-parent commit into carries. A merge contributes
// the commits it brought in, in topological order, then its own changes
// if Git's merge of its parents differs from its tree.
func expand(g git.Repo, c commit, fpIndex int, neg []string) ([]report.Carry, error) {
	steps, err := expandSteps(g, c, fpIndex, neg)
	var out []report.Carry
	for _, s := range steps {
		if s.carry != nil {
			out = append(out, *s.carry)
		}
	}
	return out, err
}

// expandSteps is expand with the merges that changed nothing themselves.
func expandSteps(g git.Repo, c commit, fpIndex int, neg []string) ([]step, error) {
	if !c.merge() {
		cr, err := carry(g, c, fpIndex, 0, fmt.Sprintf("first-parent commit %d", fpIndex+1))
		return []step{{c, &cr}}, err
	}
	args := []string{"--topo-order", "--reverse"}
	args = append(args, c.parents[1:]...)
	args = append(args, "^"+c.parents[0])
	side, err := commits(g, append(args, neg...))
	if err != nil {
		return nil, err
	}
	var out []step
	topo := 0
	for _, s := range append(side, c) {
		var cr *report.Carry
		if s.merge() {
			cr, err = recovered(g, s, fpIndex, topo)
		} else {
			var x report.Carry
			x, err = carry(g, s, fpIndex, topo, fmt.Sprintf("brought in by merge %s (%s)", short(c.sha), c.subject))
			cr = &x
		}
		if err != nil {
			return nil, err
		}
		if cr != nil {
			topo++
		}
		out = append(out, step{s, cr})
	}
	return out, nil
}

func carry(g git.Repo, c commit, fp, topo int, reason string) (report.Carry, error) {
	base := ""
	var err error
	if len(c.parents) == 0 {
		base, err = g.EmptyTree()
	} else {
		base, err = g.Tree(c.parents[0])
	}
	return report.Carry{SHA: c.sha, Subject: c.subject, Author: c.author, Kind: report.KindCommit,
		FirstParentIndex: fp, TopoIndex: topo, BaseTree: base, Tree: c.tree, Reason: reason}, err
}

// recovered returns a synthetic carry holding a merge's own changes, or nil
// when Git's merge of the parents equals the merge's tree.
func recovered(g git.Repo, c commit, fp, topo int) (*report.Carry, error) {
	if len(c.parents) != 2 {
		return nil, Unplannable{fmt.Errorf("merge %s (%s) has %d parents, and replaying the fork's commits supports merges of two; replace it with one merge per branch, or set strategy: merge in %s to merge upstream without replaying them", short(c.sha), c.subject, len(c.parents), policy.File)}
	}
	auto, conflicts, err := autoMerge(g, c.parents[0], c.parents[1])
	if err != nil {
		return nil, err
	}
	if auto == c.tree {
		return nil, nil
	}
	how := "differs from"
	if len(conflicts) > 0 {
		how = "resolves conflicts in"
	}
	return &report.Carry{SHA: c.sha, Subject: "changes made in merge " + short(c.sha) + ": " + c.subject, Author: c.author,
		Kind: report.KindRecovered, FirstParentIndex: fp, TopoIndex: topo, BaseTree: auto, Tree: c.tree,
		Reason: "the merge's tree " + how + " Git's merge of its parents"}, nil
}

// autoMerge is the tree of Git's own merge of a and b, with conflict
// markers where it has conflicts, and the paths of those.
func autoMerge(g git.Repo, a, b string) (tree string, conflicts []string, err error) {
	out, err := g.Run(nil, []string{"merge-tree", "--write-tree", "--allow-unrelated-histories", "-z", "--name-only", "--no-messages", a, b}, 1)
	if err != nil && git.ExitCode(err) != 1 {
		return "", nil, err
	}
	f := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	return f[0], f[1:], nil
}

// syncSubject matches the subjects sync merges get: this tool's own
// "Merge upstream <onto> into <dest>" and the older "merge upstream/<ref>".
var (
	syncSubject = regexp.MustCompile(`^(?i:merge upstream/\S)|^Merge upstream [0-9a-f]{7,64} into [0-9a-f]{7,64}$`)
	bothSides   = regexp.MustCompile(`^Merge upstream ([0-9a-f]{7,64}) into ([0-9a-f]{7,64})$`)
)

// names reports whether subject is this tool's, with s's two sides in it.
func (s Sync) names(subject string) bool {
	m := bothSides.FindStringSubmatch(subject)
	return m != nil && strings.HasPrefix(s.Upstream, m[1]) && strings.HasPrefix(s.Dest, m[2])
}

// Sync is a sync merge's two sides: the upstream commit whose tree it
// took and the destination commit it replaced.
type Sync struct {
	Upstream, Dest string
	// kept and replaced say which parent each side is.
	kept, replaced string
}

// PreviousSync finds the newest previous sync merge in dest's history and
// says why it counts. A candidate is a two-parent merge, not reachable
// from onto, whose tree equals one parent's, where that parent does not
// contain the other: it replaced dest's content with that parent's rather
// than landing a branch built on dest. That parent must also be upstream.
//
// An ancestor of onto is upstream. The merge must then also differ from
// Git's own merge of its parents where that has no conflict, or have a sync
// subject. An ordinary merge gets upstream's tree as well, when upstream has
// the branch's changes too, or when a person took upstream's side in every
// conflict. It replaces nothing, and the plan has to show what they gave up,
// unless all of that is back in dest.
// The same goes for a merge that took upstream's side everywhere when what
// that took out is not back in dest, unless its subject is this tool's: after
// a sync come the carries. A shallow clone can hide what a merge took out,
// and then only a subject can show a sync.
//
// When upstream moved to another release line, or was force-moved, the
// second parent, which this tool and the Python rebasebot use, is no
// ancestor of onto. A sync subject shows it then, unless what the merge took
// out never came back, or the commits show a branch of the fork (forkBranch):
// a person can land a replay of the carries under such a subject. This tool's subject names both parents, so
// it counts as it is, also when the fork had no commit of its own and that
// parent contains the other.
//
// A person who merges the fork into upstream with -s ours keeps the first
// parent, and only an ancestor of onto counts there. A PR that lands a sync
// is no candidate that counts: its second parent holds downstream commits,
// and its subject is the PR's.
func PreviousSync(g git.Repo, dest, onto string) (string, Sync, string, error) {
	return previousSync(g, dest, onto, &earlier{})
}

func previousSync(g git.Repo, dest, onto string, e *earlier) (string, Sync, string, error) {
	cands, err := candidates(g, dest, "^"+onto)
	if err != nil {
		return "", Sync{}, "", err
	}
	for _, c := range cands {
		landed, err := g.IsAncestor(c.sync.Dest, c.sync.Upstream)
		if err != nil {
			return "", Sync{}, "", err
		}
		up, err := g.IsAncestor(c.sync.Upstream, onto)
		if err != nil {
			return "", Sync{}, "", err
		}
		if landed && (up || !c.named) {
			continue
		}
		why := ""
		if (up || c.titled) && !c.named {
			t, err := readThreeWay(g, c.sha)
			if err != nil {
				return "", Sync{}, "", err
			}
			if buried, err := t.buries(g, slices.Index(t.parents[:], c.sync.Dest), dest, c.titled); err != nil {
				return "", Sync{}, "", err
			} else if buried {
				continue
			}
			if !c.titled {
				if err := parted(g, c.sync); err != nil {
					return "", Sync{}, "", err
				}
			}
		}
		switch {
		case c.named && !up:
			why = "its subject names both parents, as this tool writes it"
		case c.titled && up:
			why = "its subject is a sync subject"
		case c.titled:
			fork, err := forkBranch(g, c.sync, onto, e)
			if err != nil {
				return "", Sync{}, "", err
			}
			if fork {
				continue
			}
			why = "its subject is a sync subject, and its second parent does not hold the fork's own changes"
		case up:
			why = "its " + c.sync.kept + " parent is an ancestor of onto"
		default:
			continue
		}
		return c.sha, c.sync, why, nil
	}
	return "", Sync{}, "", nil
}

// candidate is a two-parent merge whose tree equals one parent's.
type candidate struct {
	sha, tree string
	sync      Sync
	// titled says that it keeps its second parent under a sync subject, and
	// named that the subject names both parents.
	titled, named bool
}

// candidates lists those of a range, newest first. A merge of two equal
// trees is there once for each parent.
func candidates(g git.Repo, revs ...string) ([]candidate, error) {
	out, err := g.Run(nil, append([]string{"log", "--merges", "--topo-order", "-z", "--format=%H %T %P%x1f%s"}, revs...))
	if err != nil {
		return nil, err
	}
	var all []candidate
	var parents []string
	for _, rec := range strings.Split(string(out), "\x00") {
		head, subject, _ := strings.Cut(rec, "\x1f")
		f := strings.Fields(head)
		if len(f) != 4 {
			continue
		}
		took := Sync{f[3], f[2], "second", "first"}
		all = append(all,
			candidate{f[0], f[1], took, syncSubject.MatchString(subject), took.names(subject)},
			candidate{f[0], f[1], Sync{f[2], f[3], "first", "second"}, false, false})
		parents = append(parents, f[3], f[2])
	}
	kept, err := trees(g, parents)
	if err != nil {
		return nil, err
	}
	var cs []candidate
	for i, c := range all {
		if kept[i] == c.tree {
			cs = append(cs, c)
		}
	}
	return cs, nil
}

// trees are the trees of revs, which are commits or trees, in one call.
func trees(g git.Repo, revs []string) ([]string, error) {
	if len(revs) == 0 {
		return nil, nil
	}
	out, err := g.Run([]byte(strings.Join(revs, "^{tree}\n")+"^{tree}\n"), []string{"cat-file", "--batch-check=%(objectname)"})
	if err != nil {
		return nil, err
	}
	ts := strings.Fields(string(out))
	if len(ts) != len(revs) {
		return nil, fmt.Errorf("git cat-file named %d trees for %d objects", len(ts), len(revs))
	}
	return ts, nil
}

func commits(g git.Repo, args []string) ([]commit, error) {
	out, err := g.Run(nil, append([]string{"log", "-z", "--format=%H%x1f%P%x1f%T%x1f%an <%ae>%x1f%s"}, args...))
	if err != nil {
		return nil, err
	}
	var cs []commit
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		if rec == "" {
			continue
		}
		f := strings.Split(rec, "\x1f")
		if len(f) != 5 {
			return nil, fmt.Errorf("git log: unexpected record %q", rec)
		}
		cs = append(cs, commit{sha: f[0], parents: strings.Fields(f[1]), tree: f[2], author: f[3], subject: f[4]})
	}
	return cs, nil
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
