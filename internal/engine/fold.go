package engine

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// FoldIn opens carry in its repair worktree and applies commit's change
// to it, uncommitted, for continue to save and verify. Git's three-way
// merge computes the change in memory first, so a refusal leaves the
// worktree as it was. A conflict leaves markers and unmerged index
// entries in the worktree. dryRun only says what would happen.
func FoldIn(dir, stateDir, carry, commit string, reset, dryRun bool) (out *report.Report, err error) {
	s, err := open(dir, stateDir, "edit", !dryRun)
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	defer func() { err = s.scopeErr(err) }()
	r := s.r
	if err := s.replayed(); err != nil {
		return nil, err
	}
	i, err := s.pick(carry)
	if err != nil {
		return nil, err
	}
	res := r.Results[i]
	sha := short(res.Carry.SHA)
	fix, subject, err := foldCommit(s.g, commit)
	if err != nil {
		return nil, err
	}
	again := "rebasebot edit " + sha + " --fold-in " + short(fix)
	if classifiedDrop(r, carryOf(r, i)) {
		msg, a := classifyOmitted(r, carryOf(r, i))
		return nil, &AmbiguousError{Msg: msg + "; nothing can be folded into it; nothing changed", Choices: []report.Action{a}}
	}
	switch res.Outcome {
	case report.Dropped:
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s is dropped in this session, so nothing can be folded into it; nothing changed", sha),
			Choices: []report.Action{{Command: "rebasebot drop --undo " + sha, Description: "restore it, then fold the change in"}}}
	case report.Pending:
		if r.Plan.Merge() {
			// A fix pushed on the conflicted merge is its resolution.
			break
		}
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s still has unresolved conflicts; resolve them before folding in another change; nothing changed", sha),
			Choices: []report.Action{
				{Command: "rebasebot next " + sha, Description: "open the conflict, then run rebasebot continue"},
				{Command: again, Description: "fold the change in once the conflict is resolved"},
			}}
	}
	base, err := s.g.Tree(fix + "^")
	if err != nil {
		return nil, err
	}
	theirs, err := s.g.Tree(fix)
	if err != nil {
		return nil, err
	}
	picker, err := replay.NewPicker(s.g)
	if err != nil {
		return nil, err
	}
	pick, err := picker.Pick(base, res.FinalTree, theirs, replay.Labels{Ours: sha + " " + res.Carry.Subject, Base: "parent of " + short(fix), Theirs: short(fix) + " " + subject})
	picker.Close()
	if err != nil {
		return nil, err
	}
	if pick.Tree == res.FinalTree && pick.Clean {
		if k := slices.IndexFunc(openUnmapped(r), func(u report.Unmapped) bool { return u.SHA == fix }); k >= 0 {
			return s.alreadyFolded(res, fix, subject, dryRun)
		}
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s already holds the change of %s; nothing to fold in; nothing changed", sha, short(fix)),
			Choices: []report.Action{{Command: "rebasebot show " + sha, Description: "inspect the carry"}}}
	}
	paths, err := diffPaths(s.g, res.FinalTree, pick.Tree)
	if err != nil {
		return nil, err
	}
	var conflicted []string
	for _, c := range pick.Conflicts {
		conflicted = append(conflicted, c.Path)
	}
	what := fmt.Sprintf("%s · %s into %s · %s", short(fix), subject, sha, res.Carry.Subject)
	if dryRun {
		r.Summary = append(r.Summary, fmt.Sprintf("Would fold %s in its repair worktree, uncommitted. Nothing changed.", what))
		if len(conflicted) > 0 {
			r.Summary = append(r.Summary, fmt.Sprintf("It conflicts with the carry in %s; those files would hold markers to resolve.", strings.Join(limit(conflicted, 5), ", ")))
		} else {
			r.Summary = append(r.Summary, "It applies cleanly.")
		}
		r.Summary = append(r.Summary, "It would change "+strings.Join(limit(paths, 10), ", ")+".")
		r.NextActions = []report.Action{
			{Command: again, Description: "fold it in"},
			{Command: "git show " + short(fix), Description: "inspect the change"},
		}
		return r, nil
	}

	if _, err := s.openCarry(res.Carry.SHA, reset); err != nil {
		return nil, err
	}
	rep := r.Repair
	if rep == nil || rep.Carry != res.Carry.SHA {
		return nil, fmt.Errorf("edit did not open %s", sha)
	}
	wg := git.Repo{Dir: rep.Worktree}
	if op, err := inProgress(wg); err != nil {
		return nil, err
	} else if op != "" {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("a Git operation (%s) is in progress in %s; finish or abort it there; nothing folded", op, rep.Worktree),
			Choices: []report.Action{{Command: again + " --reset", Description: "save the worktree to a backup ref, reopen the carry and fold the change in"}}}
	}
	st, err := state(rep)
	if err != nil {
		return nil, err
	}
	// next leaves conflicts unmerged in the index, and nobody has to stage
	// what they make of them: the files are what continue saves.
	asOpened := !slices.ContainsFunc(st.unmerged, func(p string) bool { return !slices.Contains(rep.Conflicted, p) })
	if st.tree != res.FinalTree || len(st.untracked) > 0 || len(st.staged) > 0 || !asOpened {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s has edits that are not the carry as saved; fold-in starts from the saved carry; nothing folded", rep.Worktree),
			Choices: []report.Action{
				{Command: "rebasebot continue", Description: "save and verify those edits first, then fold the change in"},
				{Command: again + " --reset", Description: "set the edits aside in a backup ref, reopen the carry and fold the change in"},
			}}
	}
	if _, err := wg.Run(nil, []string{"read-tree", "--reset", "-u", pick.Tree}); err != nil {
		return nil, err
	}
	if err := markConflicts(wg, pick.Conflicts); err != nil {
		return nil, err
	}
	rep.FoldedIn = appendNew(rep.FoldedIn, fix)
	rep.FoldTree = pick.Tree
	for _, p := range conflicted {
		rep.Conflicted = appendNew(rep.Conflicted, p)
	}
	if err := save(s.g, r); err != nil {
		return nil, err
	}
	r.Summary = append(r.Summary, fmt.Sprintf("Folded %s in %s, uncommitted. No commit and no branch changed.", what, rep.Worktree))
	if len(conflicted) > 0 {
		r.Summary = append(r.Summary, fmt.Sprintf("It conflicts with the carry in %s. Those files hold markers and unmerged index entries.", strings.Join(limit(conflicted, 5), ", ")),
			"In each conflict, the first side is the carry and the last side is "+short(fix)+". Keep what the carry needs and remove the markers.")
		for _, p := range limit(conflicted, 5) {
			r.Summary = append(r.Summary, "Edit "+quote(filepath.Join(rep.Worktree, p)))
		}
	}
	out, err = s.focusRepair(i)
	if err != nil {
		return nil, err
	}
	diff := report.Action{Command: "git -C " + quote(rep.Worktree) + " diff " + short(res.FinalTree), Description: "see the folded change against the carry as saved"}
	out.NextActions = []report.Action{
		{Command: "rebasebot continue", Description: "save the carry with the folded change, replay the commits after it and verify"},
		diff,
		{Command: "rebasebot show", Description: "inspect the original change and its checks"},
		{Command: "rebasebot edit " + sha + " --reset", Description: "set the fold aside in a backup ref and reopen the carry as saved"},
	}
	s.extra(out)
	return out, nil
}

// alreadyFolded takes fix off the commits that publishing waits for, since
// the carry of res makes the same change already.
func (s *session) alreadyFolded(res report.Result, fix, subject string, dryRun bool) (*report.Report, error) {
	r := s.r
	line := fmt.Sprintf("%s · %s already holds the change of %s · %s, so there is nothing to fold in.", short(res.Carry.SHA), res.Carry.Subject, short(fix), subject)
	if dryRun {
		r.Summary = append(r.Summary, line+" Publishing would no longer wait for it. Nothing changed.")
		return r, nil
	}
	r.Publication.Unmapped = slices.DeleteFunc(slices.Clone(r.Publication.Unmapped), func(u report.Unmapped) bool { return u.SHA == fix })
	if err := save(s.g, r); err != nil {
		return nil, err
	}
	r.Summary = append(r.Summary, line+" Publishing no longer waits for it.")
	r.NextActions = append(publishActions(r), report.Action{Command: "rebasebot status", Description: "see saved progress"})
	return r, nil
}

// foldCommit resolves the commit to fold in. Its change is the diff from
// its only parent, so merges and root commits are refused.
func foldCommit(g git.Repo, rev string) (string, string, error) {
	if strings.TrimSpace(rev) == "" {
		return "", "", fmt.Errorf("--fold-in needs a commit")
	}
	c, err := g.Commit(rev)
	if err != nil {
		return "", "", fmt.Errorf("--fold-in %s is not a commit in this repository; nothing changed", rev)
	}
	f, err := g.Lines("rev-list", "--no-walk", "--parents", "-n1", c)
	if err != nil {
		return "", "", err
	}
	if n := len(strings.Fields(f[0])) - 1; n != 1 {
		kind := "a merge"
		if n == 0 {
			kind = "a root commit"
		}
		return "", "", fmt.Errorf("--fold-in %s is %s; fold in a commit with one parent, whose change is its diff from that parent; nothing changed", short(c), kind)
	}
	subject, err := g.Out("show", "-s", "--format=%s", c)
	return c, subject, err
}

// markConflicts gives each conflicted path Git's unmerged index entries,
// as git merge would leave them.
func markConflicts(wg git.Repo, conflicts []report.Conflict) error {
	var info strings.Builder
	for _, c := range conflicts {
		if len(c.Stages) == 0 {
			continue
		}
		fmt.Fprintf(&info, "0 %s\t%s\x00", strings.Repeat("0", len(c.Stages[0].OID)), c.Path)
		for _, st := range c.Stages {
			fmt.Fprintf(&info, "%s %s %d\t%s\x00", st.Mode, st.OID, st.Stage, c.Path)
		}
	}
	if info.Len() == 0 {
		return nil
	}
	_, err := wg.Run([]byte(info.String()), []string{"update-index", "-z", "--index-info"})
	return err
}
