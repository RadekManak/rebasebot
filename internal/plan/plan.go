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

// Build plans a replay of dest's carries onto onto. Both are full commit IDs.
func Build(g git.Repo, dest, onto string) (report.Plan, error) {
	p := report.Plan{Strategy: "replay", SourceNew: onto, DestTip: dest, Carries: []report.Carry{}}
	prev, sync, why, err := PreviousSync(g, dest, onto)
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
		if err != nil {
			return p, fmt.Errorf("dest %s and onto %s share no history: %w", short(dest), short(onto), err)
		}
		p.SourceOld = mb
		exclude = []string{mb}
		p.Explain = append(p.Explain, fmt.Sprintf("No previous sync merge found. Carries are the commits since the merge base %s.", short(mb)))
	}
	exclude = append(exclude, onto)
	neg := make([]string, len(exclude))
	for i, e := range exclude {
		neg[i] = "^" + e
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
	return p, nil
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
	return p, nil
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
	if !c.merge() {
		cr, err := carry(g, c, fpIndex, 0, fmt.Sprintf("first-parent commit %d", fpIndex+1))
		return []report.Carry{cr}, err
	}
	args := []string{"--topo-order", "--reverse"}
	args = append(args, c.parents[1:]...)
	args = append(args, "^"+c.parents[0])
	side, err := commits(g, append(args, neg...))
	if err != nil {
		return nil, err
	}
	var out []report.Carry
	topo := 0
	for _, s := range side {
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
			out = append(out, *cr)
			topo++
		}
	}
	cr, err := recovered(g, c, fpIndex, topo)
	if err != nil {
		return nil, err
	}
	if cr != nil {
		out = append(out, *cr)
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
		return nil, fmt.Errorf("merge %s (%s) has %d parents, and replaying the fork's commits supports merges of two; replace it with one merge per branch, or set strategy: merge in %s to merge upstream without replaying them", short(c.sha), c.subject, len(c.parents), policy.File)
	}
	out, err := g.Run(nil, []string{"merge-tree", "--write-tree", "--allow-unrelated-histories", "-z", "--name-only", "--no-messages", c.parents[0], c.parents[1]}, 1)
	if err != nil && git.ExitCode(err) != 1 {
		return nil, err
	}
	auto, _, _ := strings.Cut(string(out), "\x00")
	if auto == c.tree {
		return nil, nil
	}
	how := "differs from"
	if err != nil {
		how = "resolves conflicts in"
	}
	return &report.Carry{SHA: c.sha, Subject: "changes made in merge " + short(c.sha) + ": " + c.subject, Author: c.author,
		Kind: report.KindRecovered, FirstParentIndex: fp, TopoIndex: topo, BaseTree: auto, Tree: c.tree,
		Reason: "the merge's tree " + how + " Git's merge of its parents"}, nil
}

// syncSubject matches the subjects sync merges get: this tool's own
// "Merge upstream <onto> into <dest>" and the older "merge upstream/<ref>".
var syncSubject = regexp.MustCompile(`^(?i:merge upstream/\S)|^Merge upstream [0-9a-f]{7,64} into [0-9a-f]{7,64}$`)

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
// For the second parent, which this tool and the Python rebasebot use, an
// ancestor of onto shows it, or, when upstream moved to another release
// line, the merge's subject being a sync subject. For the first parent,
// which a person gets by merging the fork into upstream with -s ours, only
// an ancestor of onto does. A PR that lands a sync fails both: its second
// parent holds downstream commits, and its subject is the PR's.
func PreviousSync(g git.Repo, dest, onto string) (string, Sync, string, error) {
	out, err := g.Run(nil, []string{"log", "--merges", "--topo-order", "-z", "--format=%H %T %P%x1f%s", dest, "^" + onto})
	if err != nil {
		return "", Sync{}, "", err
	}
	type cand struct{ sha, tree, p1, p2, subject string }
	var cands []cand
	var req strings.Builder
	for _, rec := range strings.Split(string(out), "\x00") {
		head, subject, _ := strings.Cut(rec, "\x1f")
		f := strings.Fields(head)
		if len(f) != 4 {
			continue
		}
		cands = append(cands, cand{f[0], f[1], f[2], f[3], subject})
		req.WriteString(f[2] + "^{tree}\n" + f[3] + "^{tree}\n")
	}
	if len(cands) == 0 {
		return "", Sync{}, "", nil
	}
	trees, err := g.Run([]byte(req.String()), []string{"cat-file", "--batch-check=%(objectname)"})
	if err != nil {
		return "", Sync{}, "", err
	}
	tl := strings.Split(strings.TrimSpace(string(trees)), "\n")
	if len(tl) != 2*len(cands) {
		return "", Sync{}, "", fmt.Errorf("git cat-file returned %d trees for the parents of %d merges", len(tl), len(cands))
	}
	for i, c := range cands {
		for _, s := range []struct {
			tree      string
			sync      Sync
			bySubject bool
		}{
			{tl[2*i+1], Sync{c.p2, c.p1, "second", "first"}, true},
			{tl[2*i], Sync{c.p1, c.p2, "first", "second"}, false},
		} {
			if s.tree != c.tree {
				continue
			}
			why := "its subject is a sync subject"
			if !s.bySubject || !syncSubject.MatchString(c.subject) {
				up, err := g.IsAncestor(s.sync.Upstream, onto)
				if err != nil {
					return "", Sync{}, "", err
				}
				if !up {
					continue
				}
				why = "its " + s.sync.kept + " parent is an ancestor of onto"
			}
			landed, err := g.IsAncestor(s.sync.Dest, s.sync.Upstream)
			if err != nil {
				return "", Sync{}, "", err
			}
			if !landed {
				return c.sha, s.sync, why, nil
			}
		}
	}
	return "", Sync{}, "", nil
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
