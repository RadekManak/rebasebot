package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// CheckReproducible is the check verify --regenerate adds.
const CheckReproducible = "regenerate-reproducible"

// prepare runs regenerate, then refresh, on a complete candidate, each in
// a fresh checkout of the commit before it, and commits each nonempty
// result as a trailing commit. It leaves a candidate whose commands
// already ran alone, so verify rechecks the saved commits instead of
// rerunning them. While the candidate is incomplete, stopped, or
// replayed only for comparison, it records why the commands wait.
func prepare(g git.Repo, r *report.Report, mode checkMode) error {
	cmds := r.Inputs.Policy.Preparation()
	if len(cmds) == 0 {
		r.Preparation = nil
		return nil
	}
	if slices.ContainsFunc(r.Preparation, func(p report.Prep) bool { return p.Status != report.PrepNotRun }) {
		return nil
	}
	if _, why := held(r, mode); why != "" {
		holdPreparation(r, why)
		return nil
	}
	return runPreparation(g, r, cmds, r.Head)
}

// holdPreparation records that no preparation command runs on this
// candidate, and why.
func holdPreparation(r *report.Report, why string) {
	r.Preparation, r.RegenCommit, r.RefreshCommit = nil, "", ""
	for _, c := range r.Inputs.Policy.Preparation() {
		r.Preparation = append(r.Preparation, report.Prep{Name: c.Name, Command: c.Run, Status: report.PrepNotRun, Evidence: why})
	}
}

// runPreparation runs cmds in order from base and moves r.Head and
// r.FinalTree to the last commit. Each command's scripts must match the
// destination's pins in the tree it runs on. The staging ref holds every
// commit it writes until the checks finish. A command that does not
// complete stops the ones after it.
func runPreparation(g git.Repo, r *report.Report, cmds []policy.NamedCommand, base string) error {
	r.Preparation, r.RegenCommit, r.RefreshCommit = nil, "", ""
	timeout, err := policy.Timeout()
	if err != nil {
		return err
	}
	pinned := pinnedScripts(r.Inputs.Policy)
	head, stopped := base, ""
	for _, c := range cmds {
		pr := report.Prep{Name: c.Name, Command: c.Run, Parent: head}
		if stopped != "" {
			pr.Parent, pr.Status, pr.Evidence = "", report.PrepNotRun, stopped
			r.Preparation = append(r.Preparation, pr)
			continue
		}
		tree, err := g.Tree(head)
		if err != nil {
			return err
		}
		step, why, err := stepFor(g, tree, c.Run, pinned)
		if err != nil {
			return err
		}
		if why != "" {
			pr.Status, pr.Evidence = string(policy.Blocked), "not run: "+why
		} else {
			res, out, err := policy.Prepare(g, head, step, c.Outputs, commandInputs(r), timeout)
			if err != nil {
				return err
			}
			where := " in an isolated checkout of " + short(head)
			switch {
			case res.Status != policy.Passed:
				pr.Status, pr.Evidence, pr.Output = string(res.Status), resultCheck(res, head).Evidence, res.Output
			case out.Tree == tree:
				pr.Status = report.PrepEmpty
				pr.Evidence = fmt.Sprintf("exited 0 after %s%s and changed nothing", res.Duration, where) + ignoredFiles(out)
			default:
				if pr.Subject, err = prepSubject(r, c.Name); err != nil {
					return err
				}
				if pr.Commit, err = prepCommit(g, r.Inputs.Committer, c, pr.Subject, out.Tree, head); err != nil {
					return err
				}
				if err := holdCandidate(g, r, pr.Commit); err != nil {
					return err
				}
				pr.Status = report.PrepCommitted
				pr.Evidence = fmt.Sprintf("exited 0 after %s%s; its changes are commit %s", res.Duration, where, short(pr.Commit)) + ignoredFiles(out)
				head = pr.Commit
				if c.Name == policy.Regenerate {
					r.RegenCommit = pr.Commit
				} else {
					r.RefreshCommit = pr.Commit
				}
			}
		}
		if !pr.Ran() {
			stopped = c.Name + " did not complete, so there is no prepared tree to run it on"
		}
		r.Preparation = append(r.Preparation, pr)
	}
	r.Head = head
	r.FinalTree, err = g.Tree(head)
	return err
}

// ignoredFiles names the files a preparation command wrote that
// .gitignore matches: those its commit has all the same, and those it may
// be missed for not having. Prep.Ignored reads it back from the evidence.
func ignoredFiles(w policy.Written) string {
	var out string
	add := func(why string, paths []string) {
		if len(paths) == 0 {
			return
		}
		var names []string
		for _, p := range limit(paths, 5) {
			names = append(names, quoted(p))
		}
		out += report.IgnoredMark + why + strings.Join(names, ", ")
		if n := len(paths) - len(names); n > 0 {
			out += fmt.Sprintf(" and %d more", n)
		}
	}
	add("Committed because outputs: names them, although .gitignore matches them: ", w.Ignored)
	add("Not committed, because .gitignore matches them and outputs: does not name them: ", w.LeftOut)
	return out
}

func prepSubject(r *report.Report, name string) (string, error) {
	p := r.Inputs.Policy
	if name == policy.Regenerate {
		return p.RegenerateSubject(r.Inputs.Onto, r.Inputs.DestTip)
	}
	return p.RefreshSubject(r.Inputs.Onto, r.Inputs.DestTip)
}

// prepNote opens the body of the commit prepCommit writes for a command.
// audit knows a past sync's commits by it.
func prepNote(name string) string {
	return "Written by rebasebot from the policy's " + name + " command:"
}

// prepCommit writes tree on parent as a preparation commit with the
// pinned committer as author and committer, so the same inputs give the
// same commit.
func prepCommit(g git.Repo, who report.Committer, c policy.NamedCommand, subject, tree, parent string) (string, error) {
	ident := fmt.Sprintf("%s <%s> %s", who.Name, who.Email, who.Date)
	cmd := "    " + strings.ReplaceAll(strings.TrimRight(c.Run, "\n"), "\n", "\n    ")
	msg := fmt.Sprintf("%s\n\n%s\n\n%s\n", subject, prepNote(c.Name), cmd)
	raw := fmt.Sprintf("tree %s\nparent %s\nauthor %s\ncommitter %s\n\n%s", tree, parent, ident, ident, msg)
	out, err := g.Run([]byte(raw), []string{"hash-object", "-t", "commit", "-w", "--stdin"})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// stagingRef holds a candidate until save has written the record that
// names it and moved the session ref.
func stagingRef(r *report.Report) string { return stagingRefs + r.Session.ID }

const (
	stagingRefs = "refs/rebasebot/in-progress/"
	// stagedSteps ends the name of the ref that holds a candidate's steps
	// commit beside the staging ref.
	stagedSteps = "-steps"
)

// stage points the staging refs at the commits r names.
func stage(g git.Repo, r *report.Report) error {
	if r.Session.Ref == "" || r.Head == "" {
		return nil
	}
	updates := fmt.Sprintf("update %s %s\n", stagingRef(r), r.Head)
	if r.StepsCommit != "" {
		updates += fmt.Sprintf("update %s %s\n", stagingRef(r)+stagedSteps, r.StepsCommit)
	}
	_, err := g.Run([]byte(updates), []string{"update-ref", "--no-deref", "--stdin"})
	return err
}

// holdCandidate points the staging ref at head, so an interrupted check
// never leaves the commits it is checking unreachable.
func holdCandidate(g git.Repo, r *report.Report, head string) error {
	if r.Session == nil {
		return nil
	}
	_, err := g.Run(nil, []string{"update-ref", "--no-deref", stagingRef(r), head})
	return err
}

// stepsRef keeps the session's steps commit, so garbage collection
// keeps the trees between folded carries.
func stepsRef(r *report.Report) string {
	return "refs/rebasebot/steps/" + r.Session.ID
}

// promote moves the session ref to the saved head, points the steps
// ref at the steps commit or deletes it when there is none, and deletes
// the staging refs, in one transaction.
func promote(g git.Repo, r *report.Report) error {
	if r.Session == nil || r.Session.Ref == "" || r.Head == "" {
		return nil
	}
	updates := fmt.Sprintf("update %s %s\ndelete %s\ndelete %s\n", r.Session.Ref, r.Head, stagingRef(r), stagingRef(r)+stagedSteps)
	if r.StepsCommit != "" {
		updates += fmt.Sprintf("update %s %s\n", stepsRef(r), r.StepsCommit)
	} else {
		updates += fmt.Sprintf("delete %s\n", stepsRef(r))
	}
	_, err := g.Run([]byte(updates), []string{"update-ref", "--no-deref", "--stdin"})
	return err
}

// settle finishes what an interrupted command left behind. It runs under
// the session lock, so no running command uses what it changes. A staging
// ref at the head its session's record names was waiting for promote. Any
// other holds commits that no record names, and goes, as do the refs of an
// interrupted verify --pr and the rest of a pruned session.
func settle(g git.Repo, root string) error {
	refs, err := g.Lines("for-each-ref", "--format=%(objectname) %(refname)", stagingRefs, verifyPRRefs)
	if err != nil {
		return err
	}
	var gone strings.Builder
	for _, l := range refs {
		sha, ref, _ := strings.Cut(l, " ")
		if name, ok := strings.CutPrefix(ref, stagingRefs); ok {
			r, err := read(filepath.Join(root, strings.TrimSuffix(name, stagedSteps)))
			if err == nil && r.Head == sha {
				if err := promote(g, r); err != nil {
					return fmt.Errorf("session %s is saved, but moving its refs to the saved commits failed: %w", r.Session.ID, err)
				}
				continue
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				continue // A damaged record may still name these commits.
			}
		}
		fmt.Fprintf(&gone, "delete %s\n", ref)
	}
	if gone.Len() > 0 {
		if _, err := g.Run([]byte(gone.String()), []string{"update-ref", "--no-deref", "--stdin"}); err != nil {
			return fmt.Errorf("removing the refs of an interrupted command failed: %w", err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), prunedSuffix) {
			os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
	return nil
}

// dropStaging deletes the staging refs after a run that did not finish.
func dropStaging(g git.Repo, r *report.Report) {
	if r.Session != nil {
		g.Run([]byte(fmt.Sprintf("delete %s\ndelete %s\n", stagingRef(r), stagingRef(r)+stagedSteps)), []string{"update-ref", "--no-deref", "--stdin"})
	}
}

// preparationChecks reports how each preparation command ran and checks
// each commit it wrote against its parent: only declared outputs change,
// and no conflict markers appear.
func preparationChecks(g git.Repo, v *verify.Verifier, r *report.Report, mode checkMode, fork verify.Change, steps func() ([]verify.Change, error)) ([]report.Check, error) {
	var checks []report.Check
	for _, pr := range r.Preparation {
		c := report.Check{Name: "preparation", Command: pr.Command, Kind: pr.Status, Result: report.Fail, Evidence: pr.Name + " " + pr.Evidence, Lines: pr.Output}
		switch {
		case pr.Ran():
			c.Result = report.Pass
		case pr.Status == report.PrepNotRun:
			c.Evidence = pr.Name + " not run: " + pr.Evidence
			if mode == historical {
				c.Result = report.Note
			}
		}
		checks = append(checks, c)
		if pr.Status != report.PrepCommitted {
			continue
		}
		cmd := r.Inputs.Policy.Regenerate
		if pr.Name == policy.Refresh {
			cmd = r.Inputs.Policy.Refresh
		}
		parent, err := g.Tree(pr.Parent)
		if err != nil {
			return nil, err
		}
		tree, err := g.Tree(pr.Commit)
		if err != nil {
			return nil, err
		}
		cs, err := v.Prepared(pr.Name, cmd.Outputs, fork, steps, parent, tree)
		if err != nil {
			return nil, err
		}
		for i := range cs {
			cs[i].Evidence += " " + prepTag(pr)
		}
		checks = append(checks, cs...)
	}
	return checks, nil
}

// prepTag ends the evidence of each finding on a preparation commit and
// names the commit.
func prepTag(pr report.Prep) string { return "(" + pr.Name + " commit " + short(pr.Commit) + ")" }

// refreshOnly runs refresh on a destination that already contains onto.
// An empty refresh leaves the sync up to date. A nonempty one is work: a
// refresh commit on the destination, verified and ready for the caller to
// save or publish.
func refreshOnly(g git.Repo, r *report.Report) error {
	r.Session = sessionFor(r, "")
	root, err := sessionsDir(g)
	if err != nil {
		return err
	}
	r.Session.Dir = filepath.Join(root, r.Session.ID)
	// A retry keeps the decisions saved for the same inputs.
	old, err := savedSession(r.Session.Dir)
	if err != nil {
		return err
	}
	if old != nil {
		r.Decisions = old.Decisions
	}
	r.Head = r.Inputs.DestTip
	cmds := []policy.NamedCommand{{Name: policy.Refresh, Command: *r.Inputs.Policy.Refresh}}
	if err := runPreparation(g, r, cmds, r.Head); err != nil {
		dropStaging(g, r)
		return err
	}
	switch pr := r.Preparation[0]; {
	case pr.Status == report.PrepEmpty:
		r.Head, r.FinalTree, r.Session = "", "", nil
		r.Reason = "the destination already contains onto, and refresh changed nothing"
		return nil
	case !pr.Ran():
		r.Head, r.FinalTree, r.Session = "", "", nil
		r.FinalChecks, err = preparationChecks(g, nil, r, execute, verify.Change{}, nil)
		if err != nil {
			return err
		}
		r.Outcome, r.Reason, r.NextActions = "", "", []report.Action{}
		r.Decide()
		return nil
	}
	r.Outcome, r.Reason = "", ""
	if err := checkAll(g, r, nil); err != nil {
		return err
	}
	r.Decide()
	r.NextActions = syncActions(r)
	return nil
}

// destFork is the fork's delta for a candidate that replays nothing: the
// destination's tree without the commits classify drops, such as earlier
// regenerate and refresh commits, whose changes a new refresh may replace.
// It leaves them out only when the plan from onto reproduces the
// destination; otherwise it compares with the whole destination.
func destFork(g git.Repo, r *report.Report) (forkDelta, error) {
	dest, err := g.Tree(r.Inputs.DestTip)
	if err != nil {
		return forkDelta{}, err
	}
	// The refresh does not need a plan, so one that cannot be built
	// leaves the whole destination as the fork's delta.
	p, err := plan.Build(g, r.Inputs.DestTip, r.Inputs.Onto)
	if err != nil || p.SourceOld != r.Inputs.Onto {
		return forkDelta{tree: dest}, nil
	}
	if p.Reproduction, err = reproduce(g, p); err != nil {
		return forkDelta{}, err
	}
	if p.Reproduction.Result == report.Fail {
		return forkDelta{tree: dest}, nil
	}
	if err := plan.Classify(g, &p, r.Inputs.Policy); err != nil {
		return forkDelta{}, err
	}
	planned := *r
	planned.Plan = p
	return intendedDest(g, &planned)
}

// reproduceRegen reruns regenerate from the saved pre-generation commit in
// a fresh checkout and compares the result with the saved regenerate
// commit, or with no change when regenerate wrote none.
func reproduceRegen(g git.Repo, r *report.Report) (report.Check, error) {
	cmd := r.Inputs.Policy.Regenerate
	c := report.Check{Name: CheckReproducible, Command: cmd.Run, Result: report.Fail}
	i := slices.IndexFunc(r.Preparation, func(p report.Prep) bool { return p.Name == policy.Regenerate })
	switch {
	case i < 0 && r.SyncMerge == "" && r.Head != "":
		c.Result, c.Kind = report.Note, "not-run"
		c.Evidence = "nothing was replayed in this session, so regenerate had no new tree to rebuild"
		return c, nil
	case i < 0:
		c.Kind, c.Evidence = "not-run", "regenerate has no record in this session; rerun the sync"
		return c, nil
	case r.Preparation[i].Status == report.PrepNotRun:
		c.Kind, c.Evidence = "not-run", "not rerun: regenerate has not run in this session: "+r.Preparation[i].Evidence
		return c, nil
	case !r.Preparation[i].Ran():
		c.Kind, c.Evidence = "not-run", fmt.Sprintf("not rerun: regenerate did not complete in this session (%s)", r.Preparation[i].Status)
		return c, nil
	}
	pr := r.Preparation[i]
	base, err := g.Tree(pr.Parent)
	if err != nil {
		return c, err
	}
	step, why, err := stepFor(g, base, cmd.Run, pinnedScripts(r.Inputs.Policy))
	if err != nil {
		return c, err
	}
	if why != "" {
		c.Kind, c.Evidence = "blocked", "not rerun: "+why
		return c, nil
	}
	timeout, err := policy.Timeout()
	if err != nil {
		return c, err
	}
	res, written, err := policy.Prepare(g, pr.Parent, step, cmd.Outputs, commandInputs(r), timeout)
	if err != nil {
		return c, err
	}
	if res.Status != policy.Passed {
		c.Kind, c.Lines = string(res.Status), res.Output
		c.Evidence = "rerunning regenerate from " + short(pr.Parent) + ": " + resultCheck(res, pr.Parent).Evidence
		return c, nil
	}
	got := written.Tree
	want, saved := base, "the saved session, where it changed nothing,"
	if pr.Commit != "" {
		if want, err = g.Tree(pr.Commit); err != nil {
			return c, err
		}
		saved = "the saved regenerate commit " + short(pr.Commit)
	}
	if got == want {
		c.Result, c.Kind = report.Pass, "reproduced"
		c.Evidence = fmt.Sprintf("rerunning regenerate from %s in a fresh checkout reproduces %s", short(pr.Parent), strings.TrimSuffix(saved, ","))
		return c, nil
	}
	paths, err := diffPaths(g, want, got)
	if err != nil {
		return c, err
	}
	patch, err := g.Run(nil, []string{"diff-tree", "-p", "--no-color", "--no-ext-diff", "--no-textconv", want, got})
	if err != nil {
		return c, err
	}
	c.Kind = "differs"
	c.Lines = limit(strings.Split(strings.TrimRight(string(patch), "\n"), "\n"), 60)
	c.Evidence = fmt.Sprintf("rerunning regenerate from %s in a fresh checkout differs from %s in %s: %s",
		short(pr.Parent), saved, plural(len(paths), "path", "paths"), strings.Join(limit(paths, 10), ", "))
	return c, nil
}

// fullID matches a whole object ID.
var fullID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// plain keeps text that the tool did not write on one line of ordinary
// characters. It drops control and formatting characters, which could move
// a terminal's cursor or reorder a line, and folds white space.
func plain(s string) string {
	s = strings.Map(func(c rune) rune {
		switch {
		case unicode.IsSpace(c):
			return ' '
		case unicode.IsControl(c), unicode.Is(unicode.Cf, c):
			return -1
		}
		return c
	}, strings.ToValidUTF8(s, "\uFFFD"))
	return strings.Join(strings.Fields(s), " ")
}

// quoted names a value in a reason, cut short.
func quoted(s string) string {
	s = plain(s)
	if rs := []rune(s); len(rs) > 100 {
		s = string(rs[:100]) + "..."
	}
	if s == "" {
		return "(empty)"
	}
	return s
}
