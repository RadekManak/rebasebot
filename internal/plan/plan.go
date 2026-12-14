// Package plan decides which downstream commits are carries and in which
// order they replay.
package plan

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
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
	prev, why, err := PreviousSync(g, dest, onto)
	if err != nil {
		return p, err
	}
	var exclude []string
	if prev != "" {
		ps, err := commits(g, []string{"--no-walk", prev})
		if err != nil {
			return p, err
		}
		p.PreviousSync = prev
		p.SourceOld = ps[0].parents[1]
		exclude = []string{prev, ps[0].parents[0], ps[0].parents[1]}
		p.Explain = append(p.Explain, fmt.Sprintf("Previous sync %s: a merge whose tree equals its second parent %s, which does not contain its first parent; %s.", short(prev), short(p.SourceOld), why))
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
		return nil, fmt.Errorf("merge %s has %d parents; octopus merges are not supported", short(c.sha), len(c.parents))
	}
	out, err := g.Run(nil, []string{"merge-tree", "--write-tree", "-z", "--name-only", "--no-messages", c.parents[0], c.parents[1]}, 1)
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

// PreviousSync finds the newest previous sync merge in dest's history and
// says why it counts. A candidate is a two-parent merge, not reachable
// from onto, whose tree equals its second parent's and whose first parent
// is not an ancestor of its second: it replaced dest's content with the
// second parent's rather than landing a branch built on dest. The second
// parent must also be upstream, shown either by being an ancestor of onto
// or, when upstream moved to another release line, by the merge's subject
// being a sync subject. A PR that lands a sync fails both: its second
// parent holds downstream commits, and its subject is the PR's.
func PreviousSync(g git.Repo, dest, onto string) (string, string, error) {
	out, err := g.Run(nil, []string{"log", "--merges", "--topo-order", "-z", "--format=%H %T %P%x1f%s", dest, "^" + onto})
	if err != nil {
		return "", "", err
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
		req.WriteString(f[3] + "^{tree}\n")
	}
	if len(cands) == 0 {
		return "", "", nil
	}
	trees, err := g.Run([]byte(req.String()), []string{"cat-file", "--batch-check=%(objectname)"})
	if err != nil {
		return "", "", err
	}
	tl := strings.Split(strings.TrimSpace(string(trees)), "\n")
	if len(tl) != len(cands) {
		return "", "", fmt.Errorf("git cat-file returned %d trees for %d merges", len(tl), len(cands))
	}
	for i, c := range cands {
		if tl[i] != c.tree {
			continue
		}
		why := "its subject is a sync subject"
		if !syncSubject.MatchString(c.subject) {
			up, err := g.IsAncestor(c.p2, onto)
			if err != nil {
				return "", "", err
			}
			if !up {
				continue
			}
			why = "its second parent is an ancestor of onto"
		}
		landed, err := g.IsAncestor(c.p1, c.p2)
		if err != nil {
			return "", "", err
		}
		if !landed {
			return c.sha, why, nil
		}
	}
	return "", "", nil
}

func commits(g git.Repo, args []string) ([]commit, error) {
	out, err := g.Run(nil, append([]string{"log", "-z", "--format=%H%x1f%P%x1f%T%x1f%an <%ae>%x1f%s"}, args...))
	if err != nil {
		return nil, err
	}
	var cs []commit
	for _, rec := range strings.Split(string(out), "\x00") {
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
