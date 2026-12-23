package engine

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A publication never takes the last ref from a commit that somebody pushed.
// Before it replaces a head that rebasebot did not publish, it gives that
// head a ref of its own. When every commit on it is in the new publication
// or in the destination, that is one more pinned head of the sync. The rest
// are commits that people pushed to a branch whose PR was over, and that no
// PR has. Those go to a ref under keptPrefix, which names them in the message
// of its tag, so that every later publication can name them in its PR until
// a person deletes the ref.

func keptPrefix(branch string) string { return "refs/rebasebot/kept/" + branch + "/" }

const (
	// maxKept bounds how many commits a kept ref names.
	maxKept = 20
	// maxIdle bounds how many commits are compared with what Git makes of
	// their parents.
	maxIdle = 50
)

// errMoved is a branch that moved since its refs were listed.
var errMoved = errors.New("the branch moved")

// keep says which ref keeps the head of s once a publication of r replaces
// it. It is a pinned head, with no kept commits, or a kept ref with the
// commits that r lacks. It is nil when another ref keeps the head already,
// and errMoved when the head is gone.
func (s branchState) keep(g git.Repo, ep *endpoint, r *report.Report, pub *report.Publication) (*report.RefUpdate, *report.KeptCommits, error) {
	published := s.publishedHead()
	if s.head == "" || s.head == published {
		return nil, nil, nil
	}
	fetch := func(ref string) error {
		_, err := g.RunEnv(ep.env, nil, []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", pub.Remote, ref})
		return err
	}
	if _, err := g.Commit(s.head); err != nil {
		if err := fetch(branchRef(pub.Branch)); err != nil {
			return nil, nil, fmt.Errorf("cannot fetch the commits that people pushed to %s/%s, so nothing replaces them: %w", pub.Remote, pub.Branch, err)
		}
		if _, err := g.Commit(s.head); err != nil {
			return nil, nil, errMoved
		}
	}
	if _, err := g.Commit(published); err != nil && s.session != nil {
		// A person who rewrote the branch took that head off it.
		fetch(syncPrefix(s.session.SyncID) + "heads/" + published)
	}
	if _, err := g.Commit(published); err != nil {
		published = ""
	}
	for _, by := range []string{r.Inputs.DestTip, published} {
		if by == "" {
			continue
		}
		if in, err := g.IsAncestor(s.head, by); in || err != nil {
			return nil, nil, err
		}
	}
	lacks := &report.KeptCommits{Ref: keptPrefix(pub.Branch) + s.head, New: true}
	if (s.over || s.prEnded) && !s.mergedAsIs {
		if err := s.notIn(g, r, published, lacks); err != nil {
			return nil, nil, err
		}
	}
	if lacks.Total == 0 {
		return &report.RefUpdate{Ref: syncPrefix(r.Session.ID) + "heads/" + s.head, New: s.head}, nil, nil
	}
	if s.last != nil {
		lacks.PR, lacks.Number, lacks.State = s.last.URL, s.last.Number, string(s.last.State)
	}
	tag, err := writeKept(g, r, pub, lacks, s.head)
	if err != nil {
		return nil, nil, err
	}
	return &report.RefUpdate{Ref: lacks.Ref, New: tag}, lacks, nil
}

// notIn adds to k the commits on the head of s that neither rebasebot
// published nor r has. A merge counts as one commit. One that makes no change
// of its own, such as an update from the base branch, is left out.
func (s branchState) notIn(g git.Repo, r *report.Report, published string, k *report.KeptCommits) error {
	args := []string{"log", "--first-parent", "--reverse", "--format=%H %P%x00%s", s.head, "^" + r.Inputs.DestTip, "^" + r.Inputs.Onto}
	if published != "" {
		args = append(args, "^"+published)
	}
	lines, err := g.Lines(append(args, "--")...)
	if err != nil {
		return err
	}
	for i, l := range lines {
		ids, subject, _ := strings.Cut(l, "\x00")
		f := strings.Fields(ids)
		if slices.ContainsFunc(r.Decisions, func(d report.Decision) bool {
			return d.Status == report.DecisionActive && slices.Contains(d.FoldedIn, f[0])
		}) {
			continue
		}
		if i < maxIdle && len(f) > 1 {
			c := branchCommit{sha: f[0], parents: f[1:]}
			if c.tree, err = g.Tree(c.sha); err != nil {
				return err
			}
			if c.base, err = g.Tree(c.parents[0]); err != nil {
				return err
			}
			if idle, err := changesNothing(g, c); err != nil {
				return err
			} else if idle {
				continue
			}
		}
		if k.Total++; k.Total <= maxKept {
			k.Commits = append(k.Commits, report.KeptCommit{SHA: f[0], Subject: subject})
		}
	}
	return nil
}

// writeKept writes the tag object that a kept ref points at. It leads to
// head, and its message says what k says.
func writeKept(g git.Repo, r *report.Report, pub *report.Publication, k *report.KeptCommits, head string) (string, error) {
	var b strings.Builder
	c := r.Inputs.Committer
	fmt.Fprintf(&b, "object %s\ntype commit\ntag kept-%s\ntagger %s <%s> %s\n\n", head, head, c.Name, c.Email, c.Date)
	fmt.Fprintf(&b, "Commits that people pushed to %s and that rebasebot did not publish\n\n", pub.Branch)
	if k.PR != "" {
		fmt.Fprintf(&b, "PR: %d %s %s\n", k.Number, k.State, k.PR)
	}
	fmt.Fprintf(&b, "Commits: %d\n\n", k.Total)
	for _, c := range k.Commits {
		fmt.Fprintf(&b, "- %s %s\n", c.SHA, c.Subject)
	}
	out, err := g.Run([]byte(b.String()), []string{"mktag"})
	if err != nil {
		return "", fmt.Errorf("cannot describe the commits that people pushed to %s/%s, so nothing replaces them: %w", pub.Remote, pub.Branch, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// readKept lists the kept refs of pub's branch in refs, the remote's refs.
// One whose commits all landed in the meantime is left out.
func readKept(g git.Repo, ep *endpoint, r *report.Report, pub *report.Publication, refs map[string]string) ([]report.KeptCommits, error) {
	var out []report.KeptCommits
	for _, ref := range report.SortedKeys(refs) {
		name, ok := strings.CutPrefix(ref, keptPrefix(pub.Branch))
		// A branch named <branch>/x keeps its own under <branch>/x/.
		if !ok || strings.Contains(name, "/") {
			continue
		}
		if _, err := g.Commit(refs[ref]); err != nil {
			if _, err := g.RunEnv(ep.env, nil, []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", pub.Remote, ref}); err != nil {
				return nil, fmt.Errorf("cannot read the kept commits at %s on %s: %w", ref, pub.Remote, err)
			}
		}
		head, err := g.Commit(refs[ref])
		if err != nil {
			return nil, fmt.Errorf("%s on %s names no commit: %w", ref, pub.Remote, err)
		}
		if landed, err := g.IsAncestor(head, r.Inputs.DestTip); err != nil {
			return nil, err
		} else if landed {
			continue
		}
		k := report.KeptCommits{Ref: ref, Total: 1, Commits: []report.KeptCommit{{SHA: head}}}
		// Without a tag, a person made the ref.
		if b, err := g.Run(nil, []string{"cat-file", "tag", refs[ref]}); err == nil {
			parseKept(string(b), &k)
		} else if k.Commits[0].Subject, err = g.Out("show", "-s", "--format=%s", head); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// parseKept reads the message that writeKept wrote.
func parseKept(tag string, k *report.KeptCommits) {
	_, msg, _ := strings.Cut(tag, "\n\n")
	var commits []report.KeptCommit
	for _, l := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(l, "- "); ok {
			sha, subject, _ := strings.Cut(v, " ")
			commits = append(commits, report.KeptCommit{SHA: sha, Subject: subject})
		} else if v, ok := strings.CutPrefix(l, "PR: "); ok {
			if f := strings.Fields(v); len(f) == 3 {
				k.Number, _ = strconv.Atoi(f[0])
				k.State, k.PR = f[1], f[2]
			}
		} else if v, ok := strings.CutPrefix(l, "Commits: "); ok {
			k.Total, _ = strconv.Atoi(v)
		}
	}
	if len(commits) > 0 {
		k.Commits = commits
	}
	k.Total = max(k.Total, len(k.Commits))
}

// keptSummary says in r which commits the remote keeps because no PR has
// them, and what a person does with them.
func keptSummary(r *report.Report, pub *report.Publication, res *report.PublishResult) {
	for _, k := range res.Kept {
		var names []string
		for _, c := range limit(k.Commits, maxListed) {
			names = append(names, short(c.SHA)+" · "+c.Subject)
		}
		if more := k.Total - len(names); more > 0 {
			names = append(names, fmt.Sprintf("and %d more", more))
		}
		from, over := "the branch "+res.Target, "What rebasebot published there has landed"
		if k.PR != "" {
			from, over = fmt.Sprintf("the branch of PR #%d (%s)", k.Number, k.PR), "That PR is "+k.State
		}
		line := fmt.Sprintf("People pushed %s to %s, and no PR has %s: %s. ", plural(k.Total, "commit", "commits"), from, them(k.Total), strings.Join(names, "; "))
		switch {
		case !k.New:
			line += fmt.Sprintf("The ref on %s is %s.", pub.Remote, k.Ref)
		case res.DryRun:
			line += fmt.Sprintf("%s, so rebasebot would replace the branch and keep %s on %s as %s.", over, them(k.Total), pub.Remote, k.Ref)
		default:
			line += fmt.Sprintf("%s, so rebasebot replaced the branch and kept %s on %s as %s.", over, them(k.Total), pub.Remote, k.Ref)
		}
		r.Summary = append(r.Summary, line)
		if k.New && res.DryRun {
			continue
		}
		r.NextActions = append(r.NextActions,
			report.Action{Command: "git fetch " + quote(pub.Remote) + " " + quote(k.Ref), Description: "get those commits; bring back what is still needed with a PR of its own, or fold it into its carry with rebasebot edit <carry> --fold-in <commit>"},
			report.Action{Command: "git push " + quote(pub.Remote) + " --delete " + quote(k.Ref), Description: "delete the ref once nobody needs those commits; until then every PR from " + pub.Branch + " names them"})
	}
}

func them(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// prKept tells the reader of a PR which commits people pushed to the branch
// of an earlier one that are in neither.
func prKept(kept []report.KeptCommits) string {
	var b strings.Builder
	for _, k := range kept {
		from := "this branch"
		if k.Number > 0 {
			from = fmt.Sprintf("the branch of #%d, which is %s", k.Number, map[bool]string{true: "merged", false: "closed"}[k.State == string(forge.Merged)])
		}
		fmt.Fprintf(&b, "**Not in this PR:** %s that somebody pushed to %s.\n\n", plural(k.Total, "commit", "commits"), from)
		for _, c := range k.Commits {
			fmt.Fprintf(&b, "- %s · %s\n", short(c.SHA), codeSpan(c.Subject))
		}
		if more := k.Total - len(k.Commits); more > 0 {
			fmt.Fprintf(&b, "- and %d more\n", more)
		}
		fmt.Fprintf(&b, "\nThe head repository keeps %s. To bring back what is still needed, fetch %s, then open a PR of its own or fold each commit into its carry with `rebasebot edit <carry> --fold-in <commit>`. Every PR from this branch says so until someone deletes the ref:\n\n    git fetch <remote> %s\n    git push <remote> --delete %s\n\n", them(k.Total), them(k.Total), k.Ref, k.Ref)
	}
	return b.String()
}
