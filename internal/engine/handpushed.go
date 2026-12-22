package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// handPushed is how the PR branch differs from what rebasebot published
// there.
type handPushed struct {
	// unmapped are the commits whose change no carry accounts for, oldest
	// first.
	unmapped []report.Unmapped
	// lines say what publishing does with the other commits that people
	// pushed, and with the published ones that they took off the branch.
	lines []string
	// rewritten is set when the published head is no longer on the branch.
	rewritten bool
}

// branchCommit is a commit on the PR branch, now or as published.
type branchCommit struct {
	sha, subject string
	parents      []string
	// base and tree are the trees its change goes from and to.
	base, tree string
	paths      []string
}

func (c branchCommit) String() string { return short(c.sha) + " · " + c.subject }

// branchCommits lists the commits that the first of revs reaches and the
// others do not, oldest first.
func branchCommits(g git.Repo, revs ...string) ([]branchCommit, error) {
	args := []string{"rev-list", "--reverse", "--topo-order", "--parents", revs[0]}
	for _, r := range revs[1:] {
		if r != "" {
			args = append(args, "^"+r)
		}
	}
	lines, err := g.Lines(args...)
	if err != nil {
		return nil, err
	}
	var out []branchCommit
	for _, l := range lines {
		f := strings.Fields(l)
		c := branchCommit{sha: f[0], parents: f[1:]}
		if c.subject, err = g.Out("show", "-s", "--format=%s", c.sha); err != nil {
			return nil, err
		}
		if c.tree, err = g.Tree(c.sha); err != nil {
			return nil, err
		}
		if len(c.parents) == 0 {
			c.base, err = g.EmptyTree()
		} else {
			c.base, err = g.Tree(c.parents[0])
		}
		if err != nil {
			return nil, err
		}
		if c.paths, err = diffPaths(g, c.base, c.tree); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// findHandPushed compares the PR branch, at observed, with published, the
// head that rebasebot left there. base is the tip of the PR's base branch,
// or "" when unknown; a commit that is on it is no change of the PR. carries
// names the carry of each published commit.
func findHandPushed(g git.Repo, r *report.Report, published, observed, base string, carries map[string]string) (handPushed, error) {
	var h handPushed
	if observed == published {
		return h, nil
	}
	onBranch, err := g.IsAncestor(published, observed)
	if err != nil {
		return h, err
	}
	h.rewritten = !onBranch
	pushed, err := branchCommits(g, observed, published, r.Inputs.DestTip, r.Inputs.Onto, base)
	if err != nil {
		return h, err
	}
	gone, err := branchCommits(g, published, observed, r.Inputs.DestTip, r.Inputs.Onto)
	if err != nil {
		return h, err
	}
	picker, err := replay.NewPicker(g)
	if err != nil {
		return h, err
	}
	defer picker.Close()
	for _, c := range pushed {
		idle, err := changesNothing(g, c)
		if err != nil {
			return h, err
		}
		k, line := -1, ""
		for i, p := range gone {
			same, err := sameChange(picker, c, p)
			if err != nil {
				return h, err
			}
			if same {
				k = i
				break
			}
		}
		if k >= 0 {
			if line, err = reworded(g, c, gone[k]); err != nil {
				return h, err
			}
		}
		// Two commits without a change are the same one by their message only.
		if k >= 0 && (line == "" || !idle) {
			if line != "" {
				h.lines = append(h.lines, line)
			}
			gone = slices.Delete(gone, k, k+1)
			continue
		}
		if idle {
			h.lines = append(h.lines, fmt.Sprintf("Someone pushed %s to the PR branch. It makes no change of its own, so publishing leaves it out.", c))
			continue
		}
		u, err := unmapped(g, r, c)
		if err != nil {
			return h, err
		}
		h.unmapped = append(h.unmapped, u)
	}
	tree, err := g.Tree(observed)
	if err != nil {
		return h, err
	}
	for _, p := range gone {
		pick, err := picker.Try(p.base, tree, p.tree)
		if err != nil {
			return h, err
		}
		changed := !pick.Clean && slices.ContainsFunc(h.unmapped, func(u report.Unmapped) bool {
			return slices.ContainsFunc(u.Paths, func(path string) bool { return slices.Contains(p.paths, path) })
		})
		if changed || p.tree != p.base && pick.Clean && pick.Tree == tree {
			// The branch has the change in another commit.
			continue
		}
		carry := carries[p.sha]
		if slices.ContainsFunc(r.Results, func(res report.Result) bool { return res.Carry.SHA == carry && res.Outcome == report.Dropped }) {
			// Undoing the drop would bring back what somebody else took off.
			h.lines = append(h.lines, fmt.Sprintf("Someone removed %s from the PR branch. This session drops its carry, so publishing leaves it out too.", p))
			continue
		}
		line := fmt.Sprintf("Someone removed %s from the PR branch. Publishing puts it back.", p)
		if carry != "" && !r.Plan.Merge() {
			line += " To leave it out, run rebasebot drop " + short(carry) + "."
		}
		h.lines = append(h.lines, line)
	}
	return h, nil
}

// changesNothing reports whether c leaves its parent's files as they are, or
// is a merge that holds just what Git makes of its parents.
func changesNothing(g git.Repo, c branchCommit) (bool, error) {
	if c.tree == c.base || len(c.parents) != 2 {
		return c.tree == c.base, nil
	}
	base, err := g.Out("merge-base", c.parents[0], c.parents[1])
	if err != nil {
		if git.ExitCode(err) == 1 {
			return false, nil
		}
		return false, err
	}
	tree, clean, _, err := mergeTrees(g, base, c.parents[0], c.parents[1])
	return clean && tree == c.tree, err
}

// sameChange reports whether a and b change the same files in the same way,
// each on top of the other's parent, as a commit and a reworded or rebased
// copy of it do.
func sameChange(p *replay.Picker, a, b branchCommit) (bool, error) {
	if len(a.parents) != 1 || len(b.parents) != 1 {
		return slices.Equal(a.parents, b.parents) && a.tree == b.tree, nil
	}
	if !slices.Equal(a.paths, b.paths) {
		return false, nil
	}
	for _, x := range [][2]branchCommit{{a, b}, {b, a}} {
		pick, err := p.Try(x[0].base, x[1].base, x[0].tree)
		if err != nil || !pick.Clean || pick.Tree != x[1].tree {
			return false, err
		}
	}
	return true, nil
}

// reworded says that c replaces p with another message, or "" when it has
// the same one.
func reworded(g git.Repo, c, p branchCommit) (string, error) {
	var msgs [2]string
	for i, sha := range []string{c.sha, p.sha} {
		var err error
		if msgs[i], err = g.Out("show", "-s", "--format=%B", sha); err != nil {
			return "", err
		}
	}
	if msgs[0] == msgs[1] {
		return "", nil
	}
	return fmt.Sprintf("Someone reworded %s on the PR branch as %s. Publishing brings the old message back. To keep the new one, reword the commit with rebasebot arrange.", p, c), nil
}

// unmapped describes c for the person who folds it into a carry, with the
// carries that touch the same paths.
func unmapped(g git.Repo, r *report.Report, c branchCommit) (report.Unmapped, error) {
	u := report.Unmapped{SHA: c.sha, Subject: c.subject, Paths: c.paths, Candidates: []string{}}
	diff, err := g.Run(nil, []string{"show", "--format=", "--no-color", "--no-ext-diff", "--first-parent", c.sha})
	if err != nil {
		return u, err
	}
	if len(diff) > maxUnmappedDiff {
		diff = append(diff[:maxUnmappedDiff], []byte(fmt.Sprintf("\n... cut; run git show %s\n", short(c.sha)))...)
	}
	u.Diff = string(diff)
	if r.Plan.Merge() {
		// Every change on a merge's PR branch folds into the merge.
		u.Candidates = append(u.Candidates, r.Plan.Carries[0].SHA)
		return u, nil
	}
	for i, res := range r.Results {
		if res.Outcome == report.Dropped {
			continue
		}
		carry := carryOf(r, i)
		touched, err := diffPaths(g, carry.BaseTree, carry.Tree)
		if err != nil {
			return u, err
		}
		if slices.ContainsFunc(touched, func(p string) bool { return slices.Contains(c.paths, p) }) {
			u.Candidates = append(u.Candidates, carry.SHA)
		}
	}
	return u, nil
}

// unmappedLine says what a person pushed and where it could belong.
func unmappedLine(u report.Unmapped) string {
	line := fmt.Sprintf("Someone pushed %s · %s to the PR branch. No carry accounts for it. It changes %s.", short(u.SHA), u.Subject, strings.Join(limit(u.Paths, 5), ", "))
	if len(u.Candidates) > 0 {
		line += " Carries touching the same paths: " + shorts(u.Candidates) + "."
	}
	return line
}

// publishedCarries names the carry of each commit that r wrote.
func publishedCarries(r *report.Report) map[string]string {
	carries := map[string]string{}
	for _, res := range r.Results {
		if res.ReplayedSHA != "" && carries[res.ReplayedSHA] == "" {
			carries[res.ReplayedSHA] = res.Carry.SHA
		}
	}
	return carries
}
