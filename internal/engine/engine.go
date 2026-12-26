// Package engine runs rebasebot's commands. Most return one report.
package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// Plan plans a replay of HEAD's carries onto onto, or without one onto
// the upstream the destination policy's onto: selects.
func Plan(dir, onto string) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	onto, err := ontoFor(g, onto, "rebasebot plan")
	if err != nil {
		return nil, err
	}
	r, err := start(&g, "plan", "HEAD", onto)
	if err != nil {
		return nil, err
	}
	holdPreparation(r, "rebasebot plan never runs repository commands")
	if done, err := upToDate(g, r, false); err != nil || done {
		return r, err
	}
	if err := buildPlan(g, r); err != nil {
		return nil, err
	}
	if r.Plan.Reproduction.Result != report.Fail {
		if r.FinalChecks, err = mergedDiffers(g, r, r.Plan.SourceNew); err != nil {
			return nil, err
		}
	}
	r.Decide()
	if r.Outcome == report.Ready {
		r.Reason = "the plan reproduces the destination branch"
	}
	next := "replay these carries locally and verify the result"
	if r.Plan.Merge() {
		next = "merge upstream locally and verify the result"
	}
	r.NextActions = []report.Action{{Command: "rebasebot sync --onto " + quote(r.Inputs.Onto) + " --no-publish", Description: next}}
	return r, nil
}

// SyncOptions are the choices a sync takes beyond its inputs.
type SyncOptions struct {
	// Force replays even when dest already contains onto.
	Force bool
	// Exclude names carries to omit from this sync, by SHA or prefix,
	// and Reason says why.
	Exclude []string
	Reason  string
	// StopAt is replay's --stop-at: conflicts, all, or a carry SHA or
	// prefix. The replay stops there and opens that carry.
	StopAt string
	// Publish, when set, publishes the verified result (sync --to). With
	// its DryRun the sync saves nothing and leaves every ref as it was.
	Publish *PublishOptions
}

// Sync replays HEAD's carries onto onto, verifies the result and saves a
// local session, then publishes it when o.Publish is set. Without onto it
// replays onto the upstream the destination policy's onto: selects.
// Repeating it with the same inputs keeps the session's decisions and
// open repair. The worktree it runs in is bound to the saved session. One
// that finds nothing to do saves no session and records that for a publish
// that follows. As soon as it starts, that publish no longer takes the
// session from before.
func Sync(dir, onto, command string, o SyncOptions) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	if o.Publish == nil || !o.Publish.DryRun {
		// Whatever stops this sync, neither the last one nor its session
		// speaks for it.
		if err := forgetNothing(g); err != nil {
			return nil, err
		}
		if err := setAside(dir, nil); err != nil {
			return nil, err
		}
	}
	if len(o.Exclude) > 0 && strings.TrimSpace(o.Reason) == "" {
		return nil, fmt.Errorf("--exclude-commits needs --reason \"explain why\"")
	}
	if o.Force && onto == "" {
		// Moving to an older upstream is a deliberate choice of commit.
		return nil, fmt.Errorf("--force-rebase needs an explicit --onto <commit>; it never replays onto what onto: selects")
	}
	cmdLine := "rebasebot " + command
	switch {
	case command != "sync":
	case o.Publish != nil:
		cmdLine += " --to " + quote(o.Publish.To)
	default:
		cmdLine += " --no-publish"
	}
	onto, err := ontoFor(g, onto, cmdLine)
	if err != nil {
		return nil, err
	}
	unlock, err := lockSessions(g)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r, err := start(&g, command, "HEAD", onto)
	if err != nil {
		return nil, err
	}
	if r.Plan.Merge() {
		if err := refuseUnderMerge(o); err != nil {
			return nil, err
		}
	}
	r.Inputs.ForceRebase = o.Force
	if o.Publish != nil && o.Publish.DryRun {
		// Nothing is saved, so no record will claim the new commits.
		defer func() { dropStaging(g, r) }()
	}
	if done, err := upToDate(g, r, o.Force); err != nil || done {
		if err == nil && len(o.Exclude) > 0 {
			return nil, &AmbiguousError{Msg: "the destination already contains onto, so nothing is replayed and --exclude-commits omits nothing; nothing changed",
				Choices: []report.Action{{Command: "rebasebot sync --force-rebase --onto " + quote(r.Inputs.Onto) + " --no-publish --exclude-commits " + quote(strings.Join(o.Exclude, ",")) + " --reason " + quote(o.Reason),
					Description: "replay the carries onto it anyway, without those"}}}
		}
		// Only refresh can find work on a destination that already
		// contains onto, and only a sync runs it.
		if err != nil || command != "sync" {
			return r, err
		}
		if r.Inputs.Policy.Refresh != nil {
			if err := refreshOnly(g, r); err != nil {
				return nil, err
			}
		}
		if r.Head == "" {
			if r.Outcome == report.UpToDate && (o.Publish == nil || !o.Publish.DryRun) {
				return r, foundNothing(g, dir, r)
			}
			return r, nil
		}
	} else {
		r.Stop = parseStop(o.StopAt)
		if err := run(g, r, "", o.Exclude, o.Reason); err != nil {
			return nil, err
		}
		if r.Stop != nil {
			return stopReplay(g, dir, r)
		}
	}
	if o.Publish == nil {
		return r, saveAndBind(g, dir, r)
	}
	if !o.Publish.DryRun {
		if err := saveAndBind(g, dir, r); err != nil {
			return nil, err
		}
	}
	if r.Head == "" {
		// A plan that does not reproduce the destination writes nothing
		// to publish; its report says why.
		return r, nil
	}
	return r, publish(g, dir, r, *o.Publish, true)
}

// refuseUnderMerge refuses the sync options that pick carries one by one,
// which strategy: merge never does.
func refuseUnderMerge(o SyncOptions) error {
	switch {
	case len(o.Exclude) > 0:
		return errors.New("--exclude-commits does not apply under strategy: merge, which merges downstream as one change; revert those commits in an ordinary PR to the destination, then sync")
	case o.Force:
		return errors.New("--force-rebase does not apply under strategy: merge, which never replays carries; to bring back upstream changes the destination reverted, revert that revert in an ordinary PR to the destination")
	}
	return nil
}

// ReplaySync replays a historical sync from its own inputs. It compares
// each carry of a replay sync with the commit that landed, and the merge
// of a merge sync with the landed merge.
func ReplaySync(dir string, o PastOptions) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	s, err := findSync(g, "replay", o)
	if err != nil {
		return nil, err
	}
	var l *report.Landing
	var tip string
	if s.strategy == policy.StrategyMerge {
		if l, err = s.landing(g, o.Landed); err != nil {
			return nil, err
		}
		tip = l.Tip
	} else if tip, err = landingTip(g, s, o.Landed); err != nil {
		return nil, err
	}
	unlock, err := lockSessions(g)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var r *report.Report
	if l != nil {
		r, err = startPast(&g, "replay", s, l)
	} else {
		r, err = start(&g, "replay", s.dest, s.onto)
	}
	if err != nil {
		return nil, err
	}
	r.Comparison = &report.Comparison{SyncMerge: s.merge, LandedTip: tip}
	if err := run(g, r, s.merge, nil, ""); err != nil {
		return nil, err
	}
	return r, save(g, r)
}

// compareLanded updates the historical comparison after each replay,
// including replays caused by a local repair or drop.
func compareLanded(g git.Repo, r *report.Report) error {
	if r.Plan.Merge() {
		return compareMerge(g, r)
	}
	m, tip := r.Comparison.SyncMerge, r.Comparison.LandedTip
	landed, err := landedCommits(g, m, tip)
	if err != nil {
		return err
	}
	cmp := &report.Comparison{SyncMerge: m, LandedTip: tip, UnmatchedOriginal: []string{}, UnmatchedLanded: []report.Result{}}
	pairs, rest, err := pairCarries(g, orderedCarries(r), landed)
	if err != nil {
		return err
	}
	for i, res := range r.Results {
		l, ok := pairs[i]
		if !ok {
			cmp.UnmatchedOriginal = append(cmp.UnmatchedOriginal, res.Carry.SHA)
			continue
		}
		mine := res.FinalTree
		if res.Outcome == report.Empty {
			mine = res.ParentTree
		}
		paths, err := replay.DiffPaths(g, mine, l.tree)
		if err != nil {
			return err
		}
		r.Results[i].Landed = &report.Landed{SHA: l.sha, TreeEqual: len(paths) == 0, DifferingPaths: limit(paths, 20)}
		cmp.Matched++
		if len(paths) == 0 {
			cmp.SameTree++
		}
	}
	for _, l := range rest {
		cmp.UnmatchedLanded = append(cmp.UnmatchedLanded, report.Result{Carry: report.CarryRef{SHA: l.sha, Subject: l.subject},
			Outcome: report.Proposed, ReplayedSHA: l.sha, Evidence: noOriginal,
			Conflicts: []report.Conflict{}, BlockedBy: []string{}, Checks: []report.Check{}})
	}
	r.Comparison = cmp
	return nil
}

// Audit checks a sync that landed. For a merge sync that is its merge
// and the commits that belong to it. For a replay sync it is the carries
// that landed after the sync merge, against the originals they replayed,
// on their actual parents.
func Audit(dir string, o PastOptions) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	s, err := findSync(g, "audit", o)
	if err != nil {
		return nil, err
	}
	return auditSync(g, s, o.Landed)
}

// auditSync audits a sync of either strategy. landed names its last commit
// when history does not show it.
func auditSync(g git.Repo, s *pastSync, landed string) (*report.Report, error) {
	if s.strategy == policy.StrategyMerge {
		l, err := s.landing(g, landed)
		if err != nil {
			return nil, err
		}
		return auditMerge(g, s, l)
	}
	tip, err := landingTip(g, s, landed)
	if err != nil {
		return nil, err
	}
	return auditReplay(g, s, tip)
}

// auditReplay checks each commit from s's merge to tip as the replay of
// the carry it pairs with.
func auditReplay(g git.Repo, s *pastSync, tip string) (*report.Report, error) {
	m := s.merge
	r, err := start(&g, "audit", s.dest, s.onto)
	if err != nil {
		return nil, err
	}
	r.SyncMerge = m
	if err := buildPlan(g, r); err != nil {
		return nil, err
	}
	landed, err := landedCommits(g, m, tip)
	if err != nil {
		return nil, err
	}
	v, err := verify.Open(g)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	v.Rules, v.Regenerate, v.ForkRange = r.Inputs.Policy.Rules, r.Inputs.Policy.Regenerate, forkRange(r)
	pairs, _, err := pairCarries(g, r.Plan.Carries, landed)
	if err != nil {
		return nil, err
	}
	byLanded := map[string]int{}
	for i, l := range pairs {
		byLanded[l.sha] = i
	}
	merger, err := replay.NewPicker(g)
	if err != nil {
		return nil, err
	}
	defer merger.Close()
	foreign, err := origins(g, r)
	if err != nil {
		return nil, err
	}
	for _, l := range landed {
		parent, err := g.Tree(l.sha + "^")
		if err != nil {
			return nil, err
		}
		res := report.Result{ReplayedSHA: l.sha, ParentTree: parent, FinalTree: l.tree, Conflicts: []report.Conflict{}, BlockedBy: []string{}, Landed: &report.Landed{SHA: l.sha}}
		i, ok := byLanded[l.sha]
		if !ok {
			res.Carry = report.CarryRef{SHA: l.sha, Subject: l.subject}
			res.Outcome = report.Proposed
			res.Checks = []report.Check{{Name: report.CheckInventory, Result: report.Flag, Evidence: "no original carry pairs with this landed commit, so its changes are unverified"}}
			r.Results = append(r.Results, res)
			continue
		}
		c := r.Plan.Carries[i]
		res.Carry = report.CarryRef{SHA: c.SHA, Subject: c.Subject}
		pick, err := merger.Try(c.BaseTree, parent, c.Tree)
		if err != nil {
			return nil, err
		}
		res.Landed.TreeEqual = pick.Clean && pick.Tree == l.tree
		switch {
		case res.Landed.TreeEqual:
			res.Outcome = report.Clean
		case pick.Clean:
			res.Outcome = report.Proposed
			res.Evidence = "the landed commit differs from plain Git's clean replay of the original on the same parent"
		default:
			res.Outcome = report.Proposed
			res.Conflicts = pick.Conflicts
			res.Evidence = "plain Git conflicts replaying the original on the landed parent; the landed commit is a resolution"
		}
		orig, err := originalOf(v, c)
		if err != nil {
			return nil, err
		}
		if res.Checks, err = v.Carry(orig, parent, l.tree); err != nil {
			return nil, err
		}
		if res.Checks, err = v.Vendored(res.Checks, orig.Tree, verify.Side{Name: "the landed commit", Tree: l.tree}, verify.Side{Name: "the original", Tree: orig.Tree},
			verify.Side{Name: "the original's parent", Tree: orig.Base}, verify.Side{Name: "the landed commit's parent", Tree: parent}); err != nil {
			return nil, err
		}
		if parent != l.tree {
			res.Checks = append(res.Checks, foreign[c.SHA]...)
		}
		if l.subject != c.Subject {
			res.RewordedSubject = l.subject
		}
		r.Results = append(r.Results, res)
	}
	r.Head = tip
	if r.FinalTree, err = g.Tree(tip); err != nil {
		return nil, err
	}
	// at is the landed tree at the place that a carry has in the plan.
	at, err := g.Tree(m)
	if err != nil {
		return nil, err
	}
	for i, c := range r.Plan.Carries {
		if l, ok := pairs[i]; ok {
			at = l.tree
			continue
		}
		k := report.Check{Name: report.CheckInventory, Result: report.Flag, Evidence: "the original carry has no landed counterpart, so its omission is unexplained"}
		if c.Omitted() {
			k.Result, k.Evidence = report.Note, "the policy omits it: "+c.Classified+", which tags it "+c.Label()
		} else {
			for _, onto := range []string{at, r.FinalTree} {
				pick, err := merger.Try(c.BaseTree, onto, c.Tree)
				if err != nil {
					return nil, err
				}
				if pick.Clean && pick.Tree == onto {
					k.Result, k.Kind, k.Evidence = report.Note, report.InventoryPresent, "no landed commit replays it, and picking it onto what landed changes nothing"
				}
			}
		}
		r.Results = append(r.Results, report.Result{Carry: report.CarryRef{SHA: c.SHA, Subject: c.Subject}, Outcome: report.Dropped,
			Conflicts: []report.Conflict{}, BlockedBy: []string{}, Checks: []report.Check{k}})
	}
	holdPreparation(r, "audits never run repository commands")
	if r.FinalChecks, err = finalChecks(g, v, r, historical); err != nil {
		return nil, err
	}
	gone, err := leaving(g, r)
	if err != nil {
		return nil, err
	}
	r.FinalChecks = append(r.FinalChecks, gone...)
	if err := groupFinal(g, v, r); err != nil {
		return nil, err
	}
	r.Decide()
	r.NextActions = auditActions(r)
	return r, nil
}

// forkRange names the commits that are the fork's own in a past sync.
func forkRange(r *report.Report) string {
	from := r.Plan.SourceOld
	if from == "" {
		from = r.Inputs.Onto
	}
	return from + ".." + r.Inputs.DestTip
}

// groupFinal gathers the final tree's findings on vendored files that
// only a module's version explains.
func groupFinal(g git.Repo, v *verify.Verifier, r *report.Report) error {
	fork, _, err := forkChange(g, v, r)
	if err != nil {
		return err
	}
	onto, err := g.Tree(r.Inputs.Onto)
	if err != nil {
		return err
	}
	base := "the old upstream"
	if r.Plan.Merge() {
		base = "their merge base"
	}
	r.FinalChecks, err = v.Vendored(r.FinalChecks, fork.Tree, verify.Side{Name: "the final tree", Tree: r.FinalTree}, verify.Side{Name: "the new upstream", Tree: onto},
		verify.Side{Name: "the destination", Tree: fork.Tree}, verify.Side{Name: base, Tree: fork.Base})
	return err
}

// start pins the inputs. ontoRev is the --onto that names upstream, or
// the full ref an onto: selector chose, and is recorded as OntoArg. It pins g's attributes to the destination tip, so every later merge reads
// .gitattributes from that commit and never from a working tree.
func start(g *git.Repo, command, destRev, ontoRev string) (*report.Report, error) {
	dest, err := g.Commit(destRev)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve the destination %s: %w", destRev, err)
	}
	onto, err := g.Commit(ontoRev)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve --onto %s: %w", ontoRev, err)
	}
	g.AttrSource = dest
	in, err := inputs(*g, dest, onto)
	if err != nil {
		return nil, err
	}
	in.OntoArg = ontoRev
	strategy := policy.StrategyReplay
	if in.Policy.Merge() {
		strategy = policy.StrategyMerge
		if destRev == "HEAD" {
			in.DestBranch = g.Branch()
		}
	}
	r := &report.Report{Version: report.Version, Command: command, Inputs: in, Results: []report.Result{},
		FinalChecks: []report.Check{}, NextActions: []report.Action{},
		Plan: report.Plan{Strategy: strategy, SourceNew: onto, DestTip: dest, Carries: []report.Carry{}}}
	return r, nil
}

// upToDate decides, for plan and sync only, that there is nothing to do
// because dest already contains onto. A historical replay or audit always
// does its work and gets its verdict from Decide. force asks for a replay
// anyway.
func upToDate(g git.Repo, r *report.Report, force bool) (bool, error) {
	up, err := g.IsAncestor(r.Inputs.Onto, r.Inputs.DestTip)
	if err != nil || !up {
		return false, err
	}
	if force {
		return false, nil
	}
	r.Outcome = report.UpToDate
	r.Reason = "the destination already contains onto"
	if r.Command == "sync" && !r.Plan.Merge() {
		r.NextActions = []report.Action{{Command: "rebasebot sync --force-rebase --onto " + quote(r.Inputs.Onto) + " --no-publish",
			Description: "replay the carries onto it anyway"}}
	}
	return true, nil
}

func inputs(g git.Repo, dest, onto string) (report.Inputs, error) {
	in := report.Inputs{DestTip: dest, Onto: onto, MergeOptions: replay.MergeOptions}
	ident, err := g.Out("var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return in, fmt.Errorf("no committer identity; set user.name and user.email: %w", err)
	}
	name, rest, _ := strings.Cut(ident, " <")
	email, _, _ := strings.Cut(rest, ">")
	date := int64(0)
	for _, c := range []string{dest, onto} {
		s, err := g.Out("show", "-s", "--format=%ct", c)
		if err != nil {
			return in, err
		}
		t, _ := strconv.ParseInt(s, 10, 64)
		date = max(date, t)
	}
	in.Committer = report.Committer{Name: name, Email: email, Date: fmt.Sprintf("%d +0000", date)}
	if in.GitVersion, err = g.Out("version"); err != nil {
		return in, err
	}
	in.Policy, err = loadPolicy(g, dest)
	return in, err
}

// buildPlan plans the carries and checks that replaying them onto the old
// upstream reproduces the destination tree. When that plan does not, a
// branch that replaced the destination and then a newer upstream someone
// merged are tried, and used only if they reproduce exactly.
func buildPlan(g git.Repo, r *report.Report) error {
	if err := refuseShallow(g); err != nil {
		return err
	}
	if r.Plan.Merge() {
		return mergePlan(g, r)
	}
	p, err := plan.Build(g, r.Inputs.DestTip, r.Inputs.Onto)
	if err != nil {
		return err
	}
	if p.Reproduction, err = reproduce(g, p); err != nil {
		return err
	}
	if p.Reproduction.Result == report.Fail {
		if p, err = otherPlan(g, p); err != nil {
			return err
		}
	}
	if err := plan.Classify(g, &p, r.Inputs.Policy); err != nil {
		return err
	}
	r.Plan, r.Version = p, report.VersionOf(p)
	if r.Inputs.ForceRebase {
		if up, err := g.IsAncestor(r.Inputs.Onto, r.Inputs.DestTip); err != nil {
			return err
		} else if up {
			r.Plan.Explain = append(r.Plan.Explain, "The destination already contains onto; --force-rebase replays the carries anyway.")
		}
	}
	return nil
}

// otherPlan looks for another reading of the history that usual, the plan
// that failed, was built from. It returns the first plan that reproduces
// the destination, or usual with why no other does.
func otherPlan(g git.Repo, usual report.Plan) (report.Plan, error) {
	for _, try := range []struct {
		name  string
		build func() (report.Plan, error)
	}{
		{"bridge", func() (report.Plan, error) { return plan.Bridge(g, usual.DestTip, usual.SourceNew) }},
		{"newer upstream", func() (report.Plan, error) { return plan.NewerUpstream(g, usual) }},
		{"folded", func() (report.Plan, error) { return plan.Fold(g, usual) }},
	} {
		p, err := try.build()
		if err != nil {
			usual.Explain = append(usual.Explain, fmt.Sprintf("No %s plan either: %s.", try.name, err))
			continue
		}
		if p.Reproduction, err = reproduce(g, p); err != nil {
			return usual, err
		}
		if p.Reproduction.Result != report.Fail {
			p.Explain = append([]string{"The usual plan did not reproduce the destination: " + usual.Reproduction.Evidence + "."}, p.Explain...)
			return p, nil
		}
		usual.Explain = append(usual.Explain, fmt.Sprintf("A %s plan from %s did not reproduce the destination either: %s.", try.name, short(p.SourceOld), p.Reproduction.Evidence))
	}
	return usual, nil
}

// mergePlan plans strategy: merge as one KindMerge carry: the
// destination's whole delta since its merge base with onto. Replaying it
// onto onto is Git's 3-way merge of the two, so conflicts, rules,
// decisions and checks work as they do for any carry. The plan replays
// nothing onto the old upstream, so it reproduces the destination as it
// is.
func mergePlan(g git.Repo, r *report.Report) error {
	dest, onto := r.Inputs.DestTip, r.Inputs.Onto
	base, err := g.MergeBase(dest, onto)
	if err != nil {
		return fmt.Errorf("strategy: merge needs one merge base of the destination and onto: %w", err)
	}
	baseTree, err := g.Tree(base)
	if err != nil {
		return err
	}
	destTree, err := g.Tree(dest)
	if err != nil {
		return err
	}
	r.Plan = report.Plan{Strategy: policy.StrategyMerge, SourceOld: base, SourceNew: onto, DestTip: dest,
		Carries: []report.Carry{{SHA: dest, Subject: mergeSubject(r.Inputs), Kind: report.KindMerge, Phase: 2,
			BaseTree: baseTree, Tree: destTree, Reason: "strategy: merge merges the destination's delta since merge base " + short(base) + " as one change"}},
		Reproduction: report.Check{Name: "plan-reproduces-dest", Result: report.Pass,
			Evidence: "strategy: merge replays no carries; the merge takes the destination tree as it is"},
		Explain: []string{fmt.Sprintf("strategy: merge merges onto %s into the destination %s in one merge commit, from merge base %s.", short(onto), short(dest), short(base))}}
	return nil
}

// refuseShallow refuses a shallow clone and names the commands that fetch the
// rest of its history. Where history ends early, a commit that both sides
// hold can look like the fork's own.
func refuseShallow(g git.Repo) error {
	if cut, err := g.Shallow(); err != nil || !cut {
		return err
	}
	remotes, rerr := g.Lines("remote")
	if rerr != nil || len(remotes) == 0 {
		remotes = []string{"<remote>"}
	}
	amb := &AmbiguousError{Msg: "this clone is shallow, so upstream's commits could count as the fork's"}
	for _, r := range remotes {
		amb.Choices = append(amb.Choices, report.Action{Command: "git fetch --unshallow " + quote(r), Description: "fetch the rest of the history from " + r + ", then run the command again"})
	}
	return amb
}

// reproduce replays p's carries onto its old upstream and compares the
// result with the destination tree.
func reproduce(g git.Repo, p report.Plan) (report.Check, error) {
	ck := report.Check{Name: "plan-reproduces-dest", Result: report.Fail}
	oldTree, err := g.Tree(p.SourceOld)
	if err != nil {
		return ck, err
	}
	destTree, err := g.Tree(p.DestTip)
	if err != nil {
		return ck, err
	}
	// Plain Git, with no rules: the carries applied on the old upstream
	// once, so a conflict here means the inventory is wrong.
	results, err := replay.Run(g, oldTree, p.Carries, nil, policy.Policy{}, nil, nil)
	if err != nil {
		return ck, err
	}
	final := oldTree
	for _, res := range results {
		if res.Outcome == report.Pending {
			ck.Evidence = fmt.Sprintf("carry %s conflicts when replayed onto the previous upstream in plan order", short(res.Carry.SHA))
			return ck, nil
		}
		final = res.FinalTree
	}
	paths, err := replay.DiffPaths(g, final, destTree)
	if err != nil {
		return ck, err
	}
	if len(paths) > 0 {
		ck.Lines = limit(paths, 50)
		ck.Evidence = fmt.Sprintf("replaying the planned carries onto the previous upstream differs from the destination tree in %d paths", len(paths))
		return ck, nil
	}
	ck.Result = report.Pass
	ck.Evidence = fmt.Sprintf("replaying the %d planned carries onto %s reproduces the destination tree", len(p.Carries), short(p.SourceOld))
	return ck, nil
}

// run plans, replays, writes and verifies. syncMerge is set for replay
// --sync. exclude names carries to drop before replay, for reason. A
// saved session with the same inputs gives its decisions and open repair
// to this run, so a retry keeps them.
func run(g git.Repo, r *report.Report, syncMerge string, exclude []string, reason string) error {
	if err := buildPlan(g, r); err != nil {
		return err
	}
	var excluded []report.Carry
	for _, a := range exclude {
		c, err := findCarry(r.Plan.Carries, a)
		if err != nil {
			return err
		}
		excluded = append(excluded, c)
		r.Inputs.ExcludeCommits = replay.AppendNew(r.Inputs.ExcludeCommits, c.SHA)
	}
	slices.Sort(r.Inputs.ExcludeCommits)
	if err := resolveStop(r); err != nil {
		return err
	}
	var err error
	if r.Session, err = sessionFor(g, r.Inputs, syncMerge); err != nil {
		return err
	}
	var prev []report.Result
	old, err := savedSession(r.Session.Dir)
	if err != nil {
		return err
	}
	if old != nil {
		r.Decisions, r.Repair = old.Decisions, old.Repair
		if old.LocalProvenance != nil {
			p := *old.LocalProvenance
			r.LocalProvenance = &p
			prev = old.Results
		}
	}
	if len(excluded) > 0 {
		who, err := actor(g)
		if err != nil {
			return err
		}
		for _, c := range excluded {
			if activeDrop(r, c.SHA) != nil {
				continue
			}
			diff, err := changeDiff(g, c)
			if err != nil {
				return err
			}
			r.Decisions = append(r.Decisions, report.Decision{ID: nextDecisionID(r), Kind: report.DecisionDrop, Carry: c.SHA, Subject: c.Subject,
				Reason: reason, Actor: who, Diff: diff, Status: report.DecisionActive, Note: "excluded with --exclude-commits before replay"})
		}
	}
	if r.Plan.Reproduction.Result == report.Fail {
		r.Decide()
		r.NextActions = []report.Action{{Command: "rebasebot plan --onto " + quote(r.Inputs.Onto) + " --explain", Description: "show how the carries were chosen and where the plan differs from the destination"}}
		return nil
	}
	return replayAll(g, r, prev)
}

// savedSession reads the session saved in dir, or returns nil when there
// is no record. A record it cannot read is refused rather than overwritten,
// since it may hold decisions.
func savedSession(dir string) (*report.Report, error) {
	old, err := read(dir)
	switch {
	case err == nil:
		return old, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	}
	return nil, fmt.Errorf("%w\nIt may hold decisions, so it was left as is. To start this session again, move it aside first: mv %s %s.damaged\nThe resolutions it recorded stay under refs/rebasebot/saved/%s/.",
		err, quote(dir), quote(dir), filepath.Base(dir))
}

// replayAll applies the saved decisions, prepares the candidate and
// verifies it. The staging ref holds the new commits until save moves the
// session ref to them. An interrupted command or check leaves the previous
// session usable.
func replayAll(g git.Repo, r *report.Report, prev []report.Result) error {
	ontoTree, err := g.Tree(r.Inputs.Onto)
	if err != nil {
		return err
	}
	carries := orderedCarries(r)
	fix, trace := fixer(g, r, carries)
	defer trace.close()
	drv, err := drivers(g, r)
	if err != nil {
		return err
	}
	defer drv.Close()
	curGit, gerr := g.Out("version")
	if gerr != nil {
		curGit = ""
	}
	var prevReplay, prevChecks []report.Result
	if curGit != "" && len(prev) > 0 && r.LocalProvenance != nil {
		if !r.Plan.Merge() && r.Comparison == nil && len(prev) == len(carries) &&
			r.LocalProvenance.ReplayGit == curGit && r.LocalProvenance.ReplayHash == replayDigest(r, prev) {
			prevReplay = prev
		}
		if r.LocalProvenance.ChecksGit == curGit && r.LocalProvenance.ChecksHash == checksDigest(r, prev) {
			prevChecks = prev
		}
	}
	results, err := replay.RunWithPrefix(g, ontoTree, carries, fix, r.Inputs.Policy, drv, func(i int) replay.Labels { return carryLabels(r, carries[i], i) }, prevReplay)
	if err != nil {
		return err
	}
	if trace.err != nil {
		return trace.err
	}
	trace.close()
	drv.Close()
	if r.Plan.SourceOld != r.Inputs.Onto {
		for i := range results {
			if results[i].Outcome != report.Empty || strings.HasPrefix(results[i].Evidence, "upstream commit ") {
				continue
			}
			c := carries[i]
			if src, err := replay.PatchSource(g, c.BaseTree, c.Tree, r.Plan.SourceOld, r.Inputs.Onto); err != nil {
				return err
			} else if src != "" {
				results[i].Evidence = "upstream commit " + src + " has the same patch ID; " + results[i].Evidence
			}
		}
	}
	for i := range results {
		if results[i].Outcome == report.Dropped && classifiedDrop(r, carries[i]) {
			if results[i].Diff, err = changeDiff(g, carries[i]); err != nil {
				return err
			}
		}
	}
	markResolutions(r, results, trace)
	shapes := shapesFor(r, carries)
	for i, sh := range shapes {
		if sh.Op == report.ArrangePick {
			continue
		}
		results[i].ArrangeOp = sh.Op
		if sh.Op == report.ArrangeReword {
			results[i].RewordedSubject, _, _ = strings.Cut(sh.Message, "\n")
		}
	}
	ch := replay.Chain{Ref: stagingRef(r), Dest: r.Inputs.DestTip, Onto: r.Inputs.Onto, Tree: ontoTree, Committer: r.Inputs.Committer, Message: syncMergeMessage(r)}
	var merge, head string
	if r.Plan.Merge() {
		// The merge commit is the whole result, with Git's markers in any
		// path left unresolved, and it stands for the one carry.
		ch.Tree = results[0].FinalTree
		merge, head, err = replay.Write(g, ch, nil, nil, nil)
		results[0].ReplayedSHA = merge
	} else {
		merge, head, err = replay.Write(g, ch, carries, results, shapes)
	}
	if err != nil {
		return err
	}
	verified := false
	defer func() {
		if !verified {
			dropStaging(g, r)
		}
	}()
	// A carry that leads its commit after the carries before it in its
	// group were dropped is not folded into anything.
	for i := range results {
		if op := results[i].ArrangeOp; results[i].SquashedInto == "" && (op == report.ArrangeSquash || op == report.ArrangeFixup) {
			results[i].ArrangeOp = ""
		}
	}
	r.Results, r.SyncMerge, r.Head = results, merge, head
	if r.StepsCommit, err = writeSteps(g, r); err != nil {
		return err
	}
	// A new candidate is prepared afresh.
	r.Preparation, r.RegenCommit, r.RefreshCommit = nil, "", ""
	if r.FinalTree, err = g.Tree(head); err != nil {
		return err
	}
	if r.Comparison != nil {
		if err := compareLanded(g, r); err != nil {
			return err
		}
	}
	if err := checkAll(g, r, prevChecks); err != nil {
		return err
	}
	if curGit != "" {
		r.LocalProvenance = &report.LocalProvenance{
			ReplayGit:  curGit,
			ReplayHash: replayDigest(r, r.Results),
			ChecksGit:  curGit,
			ChecksHash: checksDigest(r, r.Results),
		}
	} else {
		r.LocalProvenance = nil
	}
	verified = true
	r.Decide()
	r.NextActions = syncActions(r)
	return nil
}

// syncMergeMessage is the synthetic merge's message. It names the
// upstream range, links GitHub's compare view, and lists the active manual
// drops and carry acceptances with their actors and reasons, so those
// decisions reach the destination's history even when a dropped carry has
// no commit. It reads only pinned inputs and recorded decisions, so the
// merge stays deterministic. Final-tree acceptances are left out because
// their flag IDs name this merge: listing one would change the merge and
// make the acceptance stale.
func syncMergeMessage(r *report.Report) string {
	var b strings.Builder
	subject := fmt.Sprintf("Merge upstream %s into %s", short(r.Inputs.Onto), short(r.Inputs.DestTip))
	if r.Plan.Merge() {
		subject = mergeSubject(r.Inputs)
	}
	fmt.Fprintf(&b, "%s\n\nUpstream range: %s..%s\n", subject, r.Plan.SourceOld, r.Inputs.Onto)
	if u := compareURL(r.Inputs.Policy.Upstream, r.Plan.SourceOld, r.Inputs.Onto); u != "" {
		fmt.Fprintf(&b, "Compare: %s\n", u)
	}
	var drops, accepts []string
	for _, d := range r.Decisions {
		if d.Status != report.DecisionActive {
			continue
		}
		who := fmt.Sprintf("%s (%s)", quiet(d.Actor.Name), d.Actor.Kind)
		switch {
		case d.Kind == report.DecisionDrop:
			drops = append(drops, fmt.Sprintf("- %s %s, dropped by %s: %s", d.Carry, quiet(d.Subject), who, quiet(d.Reason)))
		case d.Kind == report.DecisionAccept && d.Flag != nil && d.Carry != "final":
			what := d.Flag.Name + " " + d.Flag.ID
			if d.Flag.Path != "" {
				what += " on " + quiet(d.Flag.Path)
			}
			accepts = append(accepts, fmt.Sprintf("- %s in %s %s, accepted by %s: %s", what, d.Carry, quiet(d.Subject), who, quiet(d.Reason)))
		}
	}
	if len(accepts) > 0 {
		b.WriteString("\nAccepted flags:\n" + strings.Join(accepts, "\n") + "\n")
	}
	if len(drops) > 0 {
		b.WriteString("\nDropped carries:\n" + strings.Join(drops, "\n") + "\n")
	}
	return b.String()
}

// compareURL is GitHub's compare view of the upstream range, or empty
// when upstream is not on github.com or a *.ghe.com host. Hosts that only
// GH_HOST or GITHUB_SERVER_URL make GitHub are left out, so the merge
// message does not depend on the environment.
func compareURL(upstream, from, to string) string {
	gh, ok := github.ParseRemote(upstream)
	if !ok || from == "" || gh.Host != "github.com" && !strings.HasSuffix(gh.Host, ".ghe.com") {
		return ""
	}
	return fmt.Sprintf("https://%s/%s/compare/%s...%s", gh.Host, gh.FullName(), from, to)
}

// checkAll reruns the checks from the written commits, reusing a check
// list from prev only for an identical carry, outcome, parent and tree
// (or when only unrelated files were modified in-place in the parent).
// Once the candidate is complete it runs regenerate and refresh, then the
// final checks on the prepared head. It then names each flag and
// applies recorded acceptances. The staging ref holds any commit it writes until
// save moves the session ref; on an error it drops that ref.
func checkAll(g git.Repo, r *report.Report, prev []report.Result) (err error) {
	defer func() {
		if err != nil {
			dropStaging(g, r)
		}
	}()
	curGit, gerr := g.Out("version")
	if gerr != nil {
		curGit = ""
	}
	if len(prev) > 0 {
		if curGit == "" || r.LocalProvenance == nil || r.LocalProvenance.ChecksGit != curGit || r.LocalProvenance.ChecksHash != checksDigest(r, prev) {
			prev = nil
		}
	}
	key := func(res report.Result) string {
		parts := []string{res.Carry.SHA, string(res.Outcome), res.ParentTree, res.FinalTree}
		if ds := driverSettledPaths(res); len(ds) > 0 {
			parts = append(parts, "driver:"+strings.Join(report.SortedKeys(ds), "\x00"))
		}
		return strings.Join(parts, " ")
	}
	carryKey := func(res report.Result) string {
		parts := []string{res.Carry.SHA, string(res.Outcome)}
		if ds := driverSettledPaths(res); len(ds) > 0 {
			parts = append(parts, "driver:"+strings.Join(report.SortedKeys(ds), "\x00"))
		}
		return strings.Join(parts, " ")
	}
	type prevEntry struct {
		parent, tree string
		checks       []report.Check
	}
	cache := map[string][]report.Check{}
	byCarry := map[string]prevEntry{}
	prevBySHA := map[string]report.Result{}
	for _, res := range prev {
		prevBySHA[res.Carry.SHA] = res
		var keep []report.Check
		for _, c := range res.Checks {
			if c.Name == report.CheckRecovered || c.Name == report.CheckFolded || c.Name == "dependencies-resolved" || c.Name == "decision" || c.Name == "classify" || c.Name == "regeneration-required" || c.Name == report.CheckCarryOrigin ||
				c.Name == checkSquashed || c.Kind == checkSquashed {
				continue
			}
			c.ID, c.Accepted = "", nil
			keep = append(keep, c)
		}
		cache[key(res)] = keep
		if !r.Plan.Merge() && len(keep) > 0 && res.Outcome != report.Dropped && res.Outcome != report.Empty && res.ParentTree != "" && res.FinalTree != "" {
			byCarry[carryKey(res)] = prevEntry{parent: res.ParentTree, tree: res.FinalTree, checks: keep}
		}
	}
	// A carry folded with others into one commit is checked on its own
	// replayed trees; the commit is checked against the group's ends.
	folded := map[int][]int{}
	for _, grp := range groupsOf(r) {
		if ks := kept(r, grp); len(ks) > 1 {
			for _, i := range ks {
				folded[i] = ks
			}
		}
	}

	var (
		foreign    map[string][]report.Check
		originsErr error
		originsWG  sync.WaitGroup
	)
	if reused, ok := reuseOrigins(r, prevBySHA); ok {
		foreign = reused
	} else {
		originsWG.Add(1)
		go func() {
			defer originsWG.Done()
			foreign, originsErr = origins(g, r)
		}()
	}

	type carryWork struct {
		checks   []report.Check
		squashed []report.Check
		folded   []report.Check
		settled  []string
		mismatch bool
		err      error
	}
	outs := make([]carryWork, len(r.Results))
	jobs := make(chan int, len(r.Results))
	for i := range r.Results {
		jobs <- i
	}
	close(jobs)

	workers := min(len(r.Results), max(1, min(runtime.NumCPU(), 8)))
	var (
		firstErr atomic.Int64
		wg       sync.WaitGroup
	)
	firstErr.Store(math.MaxInt64)
	recordErr := func(i int, out carryWork, e error) {
		out.err = e
		outs[i] = out
		for cur := firstErr.Load(); int64(i) < cur && !firstErr.CompareAndSwap(cur, int64(i)); cur = firstErr.Load() {
		}
	}

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var v *verify.Verifier
			defer func() {
				if v != nil {
					_ = v.Close()
				}
			}()
			openV := func() (*verify.Verifier, error) {
				if v != nil {
					return v, nil
				}
				var err error
				v, err = verify.Open(g)
				if err != nil {
					return nil, err
				}
				v.Rules, v.Regenerate = r.Inputs.Policy.Rules, r.Inputs.Policy.Regenerate
				return v, nil
			}
			for i := range jobs {
				if int64(i) >= firstErr.Load() {
					return
				}
				res := r.Results[i]
				c := carryOf(r, i)
				var out carryWork
				if cs, ok := cache[key(res)]; ok && res.Outcome != report.Dropped && (res.Outcome != report.Pending || folded[i] == nil || len(cs) > 0) {
					out.checks = slices.Clone(cs)
				} else {
					out.checks = []report.Check{}
					switch {
					case res.Outcome == report.Dropped:
					case res.Outcome == report.Empty:
						if res.FinalTree != res.ParentTree {
							out.mismatch = true
						}
						wv, err := openV()
						if err != nil {
							recordErr(i, out, err)
							return
						}
						orig, err := original(wv, r, c)
						if err != nil {
							recordErr(i, out, err)
							return
						}
						if !r.Plan.Merge() && c.Kind != report.KindFolded && (orig.Base != c.BaseTree || orig.Tree != c.Tree) {
							out.mismatch = true
						}
						if out.checks, err = wv.Empty(orig, res.ParentTree); err != nil {
							recordErr(i, out, err)
							return
						}
					case folded[i] != nil || res.ReplayedSHA != "":
						parent, tree := res.ParentTree, res.FinalTree
						if folded[i] == nil {
							// Check the written commits, not the record's tree IDs.
							// A merge commit's change is onto's tree to its own.
							if !r.Plan.Merge() {
								var err error
								if parent, err = g.Tree(res.ReplayedSHA + "^"); err != nil {
									recordErr(i, out, err)
									return
								}
							}
							var err error
							if tree, err = g.Tree(res.ReplayedSHA); err != nil {
								recordErr(i, out, err)
								return
							}
							if parent != res.ParentTree || tree != res.FinalTree {
								out.mismatch = true
							}
						}
						wv, err := openV()
						if err != nil {
							recordErr(i, out, err)
							return
						}
						orig, err := original(wv, r, c)
						if err != nil {
							recordErr(i, out, err)
							return
						}
						if !r.Plan.Merge() && c.Kind != report.KindFolded && (orig.Base != c.BaseTree || orig.Tree != c.Tree) {
							out.mismatch = true
						}
						reused := false
						if !out.mismatch {
							if pe, ok := byCarry[carryKey(res)]; ok && !checksMentionTree(pe.checks, pe.parent) && canReuseCarryChecks(g, orig.Base, orig.Tree, pe.parent, pe.tree, parent, tree) {
								out.checks = slices.Clone(pe.checks)
								reused = true
							}
						}
						if !reused {
							wv.DriverSettled = driverSettledPaths(res)
							out.checks, err = wv.Carry(orig, parent, tree)
							wv.DriverSettled = nil
							if err != nil {
								recordErr(i, out, err)
								return
							}
						}
					default:
						out.mismatch = true
					}
				}
				if ks := folded[i]; ks != nil && res.ReplayedSHA != "" {
					cs, err := squashedChecks(g, openV, r, ks, res.ReplayedSHA)
					if err != nil {
						recordErr(i, out, err)
						return
					}
					for _, ch := range cs {
						if ch.Name == checkSquashed && ch.Result != report.Pass {
							out.mismatch = true
						}
					}
					out.squashed = cs
				}
				if res.Outcome == report.Dropped {
					if cs, err := foldChecks(g, c, true); err != nil {
						recordErr(i, out, err)
						return
					} else {
						out.folded = cs
					}
				} else {
					if c.Kind == report.KindRecovered {
						paths, err := plan.Settled(g, c)
						if err != nil {
							recordErr(i, out, fmt.Errorf("reading what merge %s decided: %w", short(c.SHA), err))
							return
						}
						out.settled = paths
					}
					if cs, err := foldChecks(g, c, false); err != nil {
						recordErr(i, out, err)
						return
					} else {
						out.folded = cs
					}
				}
				outs[i] = out
			}
		}()
	}
	wg.Wait()
	originsWG.Wait()
	anyMismatch := false
	for _, out := range outs {
		if out.err != nil {
			return out.err
		}
		if out.mismatch {
			anyMismatch = true
		}
	}
	if originsErr != nil {
		return originsErr
	}

	for i := range r.Results {
		res := &r.Results[i]
		out := outs[i]
		res.Checks = out.checks
		if len(out.squashed) > 0 {
			res.Checks = append(res.Checks, out.squashed...)
		}
		c := carryOf(r, i)
		if res.Outcome == report.Dropped {
			name := "decision"
			if classifiedDrop(r, c) {
				name = "classify"
			}
			res.Checks = append(res.Checks, report.Check{Name: name, Result: report.Note, Evidence: res.Evidence})
			res.Checks = append(res.Checks, out.folded...)
			continue
		}
		if c.Tag == policy.TagUpstreamPR {
			why := "none of its PRs is merged in " + short(r.Inputs.Onto)
			if c.Reverted != "" {
				why = c.Reverted
			}
			res.Checks = append(res.Checks, report.Check{Name: "classify", Result: report.Note,
				Evidence: fmt.Sprintf("tagged %s by %s; %s, so it stays in the replay", c.Label(), c.Classified, why)})
		}
		for _, pr := range res.Rules {
			if pr.Rule == policy.RuleGenerated && !pr.Applied && !r.Inputs.Policy.CoversGenerated(pr.Path) {
				res.Checks = append(res.Checks, report.Check{Name: "regeneration-required", Result: report.Fail, Path: pr.Path, Evidence: pr.Evidence})
			}
		}
		if c.Kind == report.KindRecovered {
			res.Checks = append(res.Checks, report.Check{Name: report.CheckRecovered, Result: report.Flag, Lines: out.settled,
				Evidence: "this carry holds changes made in merge " + short(res.Carry.SHA) + " itself, which no commit carries; review them"})
		}
		res.Checks = append(res.Checks, out.folded...)
		if res.Outcome != report.Empty {
			res.Checks = append(res.Checks, foreign[c.SHA]...)
		}
		if len(res.BlockedBy) > 0 {
			res.Checks = append(res.Checks, report.Check{Name: "dependencies-resolved", Result: report.Flag,
				Evidence: "this carry touches paths left unresolved by " + shorts(res.BlockedBy) + "; verify it again after they are resolved"})
		}
	}
	mode := execute
	switch {
	case r.Comparison != nil:
		mode = historical
	case r.Command == "replay":
		mode = deferred
	}
	if err := prepare(g, r, mode); err != nil {
		return err
	}
	var (
		gone       []report.Check
		leavingErr error
		leavingWG  sync.WaitGroup
	)
	leavingWG.Add(1)
	go func() {
		defer leavingWG.Done()
		gone, leavingErr = leaving(g, r)
	}()
	v, err := verify.Open(g)
	if err != nil {
		leavingWG.Wait()
		return err
	}
	defer v.Close()
	v.Rules, v.Regenerate = r.Inputs.Policy.Rules, r.Inputs.Policy.Regenerate
	r.FinalChecks, err = finalChecks(g, v, r, mode)
	leavingWG.Wait()
	if err != nil {
		return err
	}
	if leavingErr != nil {
		return leavingErr
	}
	r.FinalChecks = append(r.FinalChecks, gone...)
	if err := unnamed(r); err != nil {
		return err
	}
	if err := applyAcceptances(g, r); err != nil {
		return err
	}
	if curGit != "" && !anyMismatch && r.Comparison == nil {
		if r.LocalProvenance == nil {
			r.LocalProvenance = &report.LocalProvenance{}
		}
		r.LocalProvenance.ChecksGit = curGit
		r.LocalProvenance.ChecksHash = checksDigest(r, r.Results)
	} else if r.LocalProvenance != nil {
		r.LocalProvenance.ChecksGit = ""
		r.LocalProvenance.ChecksHash = ""
	}
	return nil
}

func checksMentionTree(checks []report.Check, tree string) bool {
	if tree == "" {
		return false
	}
	ab := short(tree)
	has := func(s string) bool {
		return strings.Contains(s, tree) || (len(ab) >= 7 && strings.Contains(s, ab))
	}
	for _, c := range checks {
		if has(c.Evidence) || has(c.Path) {
			return true
		}
		for _, p := range c.Paths {
			if has(p) {
				return true
			}
		}
	}
	return false
}

type carryDigestInput struct {
	SHA        string `json:"sha"`
	Subject    string `json:"subject"`
	Kind       string `json:"kind"`
	BaseTree   string `json:"base_tree"`
	Tree       string `json:"tree"`
	Tag        string `json:"tag,omitempty"`
	AbsorbedBy string `json:"absorbed_by,omitempty"`
}

func carryDigests(cs []report.Carry) []carryDigestInput {
	out := make([]carryDigestInput, len(cs))
	for i, c := range cs {
		out[i] = carryDigestInput{
			SHA:        c.SHA,
			Subject:    c.Subject,
			Kind:       c.Kind,
			BaseTree:   c.BaseTree,
			Tree:       c.Tree,
			Tag:        c.Tag,
			AbsorbedBy: c.AbsorbedBy,
		}
	}
	return out
}

func replayDigest(r *report.Report, results []report.Result) string {
	type resDigest struct {
		Carry      report.CarryRef     `json:"carry"`
		Outcome    report.CarryOutcome `json:"outcome"`
		ParentTree string              `json:"parent_tree"`
		FinalTree  string              `json:"final_tree"`
		GitTree    string              `json:"git_tree,omitempty"`
		Conflicts  []report.Conflict   `json:"conflicts"`
		BlockedBy  []string            `json:"blocked_by"`
		Evidence   string              `json:"evidence,omitempty"`
		Rules      []report.PathRule   `json:"rules,omitempty"`
	}
	rs := make([]resDigest, len(results))
	for i, res := range results {
		rs[i] = resDigest{
			Carry:      res.Carry,
			Outcome:    res.Outcome,
			ParentTree: res.ParentTree,
			FinalTree:  res.FinalTree,
			GitTree:    res.GitTree,
			Conflicts:  res.Conflicts,
			BlockedBy:  res.BlockedBy,
			Evidence:   res.Evidence,
			Rules:      res.Rules,
		}
	}
	b, _ := json.Marshal(struct {
		Onto           string             `json:"onto"`
		DestTip        string             `json:"dest_tip"`
		SourceOld      string             `json:"source_old"`
		Strategy       string             `json:"strategy"`
		ForceRebase    bool               `json:"force_rebase,omitempty"`
		ExcludeCommits []string           `json:"exclude_commits,omitempty"`
		Policy         policy.Policy      `json:"policy"`
		Carries        []carryDigestInput `json:"carries"`
		Results        []resDigest        `json:"results"`
	}{
		Onto:           r.Inputs.Onto,
		DestTip:        r.Inputs.DestTip,
		SourceOld:      r.Plan.SourceOld,
		Strategy:       r.Plan.Strategy,
		ForceRebase:    r.Inputs.ForceRebase,
		ExcludeCommits: r.Inputs.ExcludeCommits,
		Policy:         r.Inputs.Policy,
		Carries:        carryDigests(r.Plan.Carries),
		Results:        rs,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func checksDigest(r *report.Report, results []report.Result) string {
	type resDigest struct {
		Carry        report.CarryRef     `json:"carry"`
		Outcome      report.CarryOutcome `json:"outcome"`
		ReplayedSHA  string              `json:"replayed_sha,omitempty"`
		ParentTree   string              `json:"parent_tree"`
		FinalTree    string              `json:"final_tree"`
		SquashedInto string              `json:"squashed_into,omitempty"`
		ArrangeOp    string              `json:"arrange_op,omitempty"`
		Rules        []report.PathRule   `json:"rules,omitempty"`
		Checks       []report.Check      `json:"checks"`
	}
	rs := make([]resDigest, len(results))
	for i, res := range results {
		cs := make([]report.Check, len(res.Checks))
		for j, c := range res.Checks {
			c.ID, c.Accepted = "", nil
			cs[j] = c
		}
		rs[i] = resDigest{
			Carry:        res.Carry,
			Outcome:      res.Outcome,
			ReplayedSHA:  res.ReplayedSHA,
			ParentTree:   res.ParentTree,
			FinalTree:    res.FinalTree,
			SquashedInto: res.SquashedInto,
			ArrangeOp:    res.ArrangeOp,
			Rules:        res.Rules,
			Checks:       cs,
		}
	}
	b, _ := json.Marshal(struct {
		Onto           string             `json:"onto"`
		DestTip        string             `json:"dest_tip"`
		SourceOld      string             `json:"source_old"`
		Strategy       string             `json:"strategy"`
		ForceRebase    bool               `json:"force_rebase,omitempty"`
		ExcludeCommits []string           `json:"exclude_commits,omitempty"`
		Policy         policy.Policy      `json:"policy"`
		Carries        []carryDigestInput `json:"carries"`
		Results        []resDigest        `json:"results"`
	}{
		Onto:           r.Inputs.Onto,
		DestTip:        r.Inputs.DestTip,
		SourceOld:      r.Plan.SourceOld,
		Strategy:       r.Plan.Strategy,
		ForceRebase:    r.Inputs.ForceRebase,
		ExcludeCommits: r.Inputs.ExcludeCommits,
		Policy:         r.Inputs.Policy,
		Carries:        carryDigests(r.Plan.Carries),
		Results:        rs,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// canReuseCarryChecks reports whether v.Carry(orig, newParent, newTree) is
// guaranteed to produce the exact same checks as v.Carry(orig, oldParent, oldTree).
// It succeeds only when the replay diff is byte-identical, oldParent→newParent
// does not touch .gitattributes, submodules, or any path in orig or the replay
// (nor collide with their file/directory prefixes), and rename detection cannot
// differ between oldParent and newParent:
//   - Case 1: neither orig nor replay adds, deletes, or typechanges files, and
//     every touched path is a non-submodule file of compatible type in orig.Base,
//     newParent and newTree.
//   - Case 2: every path in delta is an in-place mode-preserving modification
//     of a non-submodule file that already exists with compatible file type in
//     orig.Base.
func canReuseCarryChecks(g git.Repo, origBase, origTree, oldParent, oldTree, newParent, newTree string) bool {
	if oldParent == newParent || origBase == "" || origTree == "" {
		return false
	}
	oldRep, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", oldParent, oldTree})
	if err != nil {
		return false
	}
	newRep, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", newParent, newTree})
	if err != nil || !bytes.Equal(oldRep, newRep) {
		return false
	}
	delta, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", oldParent, newParent})
	if err != nil || len(delta) == 0 {
		return false
	}
	deltaPaths := map[string]bool{}
	deltaModes := map[string]string{}
	var deltaList []string
	deltaOnlyM := true
	parts := strings.Split(string(delta), "\x00")
	for k := 0; k+1 < len(parts); k += 2 {
		meta, p := parts[k], parts[k+1]
		if !strings.HasPrefix(meta, ":") || p == "" {
			continue
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			return false
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		if oldMode == "160000" || newMode == "160000" {
			return false
		}
		if p == ".gitattributes" || strings.HasSuffix(p, "/.gitattributes") {
			return false
		}
		if !(status == "M" && oldMode == newMode && isFileMode(oldMode)) {
			deltaOnlyM = false
		}
		deltaPaths[p] = true
		deltaModes[p] = oldMode
		deltaList = append(deltaList, p)
	}
	if len(deltaPaths) == 0 {
		return false
	}
	repHasOther := false
	repModes := map[string]string{}
	var repModPaths, allCarryPaths []string
	repParts := strings.Split(string(newRep), "\x00")
	for k := 0; k+1 < len(repParts); k += 2 {
		meta, p := repParts[k], repParts[k+1]
		if !strings.HasPrefix(meta, ":") || p == "" {
			continue
		}
		if deltaPaths[p] || strings.Contains(p, oldParent) || strings.Contains(p, newParent) {
			return false
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			return false
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		if oldMode == "160000" || newMode == "160000" {
			return false
		}
		if status == "M" && isFileMode(oldMode) && isFileMode(newMode) && sameFileKind(oldMode, newMode) {
			repModPaths = append(repModPaths, p)
			repModes[p] = oldMode
		} else {
			repHasOther = true
		}
		allCarryPaths = append(allCarryPaths, p)
	}
	origRaw, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", origBase, origTree})
	if err != nil {
		return false
	}
	origHasOther := false
	origModes := map[string]string{}
	var origModPaths []string
	origParts := strings.Split(string(origRaw), "\x00")
	for k := 0; k+1 < len(origParts); k += 2 {
		meta, p := origParts[k], origParts[k+1]
		if !strings.HasPrefix(meta, ":") || p == "" {
			continue
		}
		if deltaPaths[p] || strings.Contains(p, oldParent) || strings.Contains(p, newParent) {
			return false
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			return false
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		if oldMode == "160000" || newMode == "160000" {
			return false
		}
		if status == "M" && isFileMode(oldMode) && isFileMode(newMode) && sameFileKind(oldMode, newMode) {
			origModPaths = append(origModPaths, p)
			origModes[p] = oldMode
		} else {
			origHasOther = true
		}
		allCarryPaths = append(allCarryPaths, p)
	}
	if hasPathPrefixCollision(deltaList, allCarryPaths) {
		return false
	}
	if !origHasOther && !repHasOther {
		// Case 1: every touched path is a non-submodule file of compatible
		// kind in orig.Base, newParent and newTree.
		if len(origModPaths) > 0 {
			es, err := g.Entries(newParent, origModPaths)
			if err != nil {
				return false
			}
			for _, p := range origModPaths {
				if !entryMatchesKind(es[p], origModes[p]) {
					return false
				}
			}
			es, err = g.Entries(newTree, origModPaths)
			if err != nil {
				return false
			}
			for _, p := range origModPaths {
				if !entryMatchesKind(es[p], origModes[p]) {
					return false
				}
			}
		}
		if len(repModPaths) > 0 {
			es, err := g.Entries(origBase, repModPaths)
			if err != nil {
				return false
			}
			for _, p := range repModPaths {
				if !entryMatchesKind(es[p], repModes[p]) {
					return false
				}
			}
		}
		return true
	}
	// Case 2: orig or replay adds/deletes/typechanges paths; delta contains
	// only in-place mode-preserving modifications of non-submodule files that
	// already exist with compatible file kind in orig.Base.
	if deltaOnlyM {
		es, err := g.Entries(origBase, deltaList)
		if err != nil {
			return false
		}
		for _, p := range deltaList {
			if !entryMatchesKind(es[p], deltaModes[p]) {
				return false
			}
		}
		return true
	}
	return false
}

func isFileMode(mode string) bool {
	return mode == "100644" || mode == "100755" || mode == "120000"
}

func sameFileKind(a, b string) bool {
	return (a == "120000") == (b == "120000")
}

func entryMatchesKind(meta, wantMode string) bool {
	f := strings.Fields(meta)
	return len(f) == 3 && f[1] == "blob" && isFileMode(f[0]) && sameFileKind(f[0], wantMode)
}

func hasPathPrefixCollision(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	aExact := make(map[string]bool, len(a))
	aDirs := map[string]bool{}
	for _, p := range a {
		aExact[p] = true
		for i := strings.IndexByte(p, '/'); i >= 0; {
			aDirs[p[:i]] = true
			next := strings.IndexByte(p[i+1:], '/')
			if next < 0 {
				break
			}
			i += 1 + next
		}
	}
	for _, p := range b {
		if aDirs[p] {
			return true
		}
		for i := strings.IndexByte(p, '/'); i >= 0; {
			if aExact[p[:i]] {
				return true
			}
			next := strings.IndexByte(p[i+1:], '/')
			if next < 0 {
				break
			}
			i += 1 + next
		}
	}
	return false
}

// reuseOrigins extracts immutable plan-only CheckCarryOrigin checks from prev
// when every carry that needs them was already checked (non-dropped, non-empty)
// in prev, avoiding repeated plan.FindForeign scans across continues.
func reuseOrigins(r *report.Report, prevBySHA map[string]report.Result) (map[string][]report.Check, bool) {
	if len(prevBySHA) == 0 || len(r.Plan.Carries) == 0 || r.Plan.Reproduction.Result == report.Fail {
		return nil, false
	}
	out := map[string][]report.Check{}
	for _, res := range r.Results {
		if res.Outcome == report.Dropped || res.Outcome == report.Empty {
			continue
		}
		pr, ok := prevBySHA[res.Carry.SHA]
		if !ok || pr.Outcome == report.Dropped || pr.Outcome == report.Empty || len(pr.Checks) == 0 {
			return nil, false
		}
		for _, c := range pr.Checks {
			if c.Name == report.CheckCarryOrigin {
				c.ID, c.Accepted = "", nil
				out[res.Carry.SHA] = append(out[res.Carry.SHA], c)
			}
		}
	}
	return out, true
}

// original is the change carry c made: its commit's change, or under
// strategy: merge the destination's whole delta since the merge base.
func original(v *verify.Verifier, r *report.Report, c report.Carry) (verify.Change, error) {
	if r.Plan.Merge() {
		return v.Downstream(r.Inputs.DestTip, r.Inputs.Onto)
	}
	return originalOf(v, c)
}

// checkSquashed names the check that a commit folding several carries
// spans exactly their replayed trees, and kinds the marker check on it.
const checkSquashed = "squashed-commit"

// squashedChecks checks the commit that folds the carries ks: its parent
// and tree must be the first carry's replayed parent and the last one's
// result, so each carry's own checks cover all of it, and it may add no
// conflict markers.
func squashedChecks(g git.Repo, openV func() (*verify.Verifier, error), r *report.Report, ks []int, commit string) ([]report.Check, error) {
	first, last := r.Results[ks[0]], r.Results[ks[len(ks)-1]]
	parent, err := g.Tree(commit + "^")
	if err != nil {
		return nil, err
	}
	tree, err := g.Tree(commit)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, k := range ks {
		names = append(names, short(r.Results[k].Carry.SHA))
	}
	c := report.Check{Name: checkSquashed, Result: report.Pass,
		Evidence: fmt.Sprintf("commit %s spans exactly the replays of %s, each checked on its own trees", short(commit), strings.Join(names, ", "))}
	switch {
	case parent != first.ParentTree:
		c.Result, c.Evidence = report.Fail, fmt.Sprintf("commit %s has parent tree %s, but %s replayed onto %s; its carries' checks do not cover it", short(commit), short(parent), short(first.Carry.SHA), short(first.ParentTree))
	case tree != last.FinalTree:
		c.Result, c.Evidence = report.Fail, fmt.Sprintf("commit %s has tree %s, but %s replayed to %s; its carries' checks do not cover it", short(commit), short(tree), short(last.Carry.SHA), short(last.FinalTree))
	}
	if gap := foldGap(r, ks); c.Result == report.Pass && gap != "" {
		c.Result, c.Evidence = report.Fail, fmt.Sprintf("commit %s folds %s; its carries' checks do not cover the gap", short(commit), gap)
	}
	// A pending carry's markers fail its own check; the commit that
	// holds it would only repeat them.
	if slices.ContainsFunc(ks, func(k int) bool { return r.Results[k].Outcome == report.Pending }) {
		return []report.Check{c}, nil
	}
	v, err := openV()
	if err != nil {
		return nil, err
	}
	var origs []verify.Change
	for _, k := range ks {
		orig, err := original(v, r, carryOf(r, k))
		if err != nil {
			return nil, err
		}
		origs = append(origs, orig)
	}
	ms, err := v.Markers(origs, parent, tree)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		ms[i].Kind = checkSquashed
	}
	return append([]report.Check{c}, ms...), nil
}

// foldGap describes the first pair of adjacent folded carries ks where
// the later one did not replay onto the earlier one's result, or is
// empty when each replayed onto the one before.
func foldGap(r *report.Report, ks []int) string {
	for j := 0; j+1 < len(ks); j++ {
		a, b := r.Results[ks[j]], r.Results[ks[j+1]]
		if b.ParentTree != a.FinalTree {
			return fmt.Sprintf("%s, which replayed onto %s, after %s, which replayed to %s", short(b.Carry.SHA), short(b.ParentTree), short(a.Carry.SHA), short(a.FinalTree))
		}
	}
	return ""
}

// finalChecks checks the final, prepared tree against upstream and the
// fork's delta, then each preparation commit, then runs the repository's
// checks. When nothing was replayed, the fork's delta is the destination
// against onto, less the commits classify drops. Under strategy: merge it
// is the destination against the merge base.
func finalChecks(g git.Repo, v *verify.Verifier, r *report.Report, mode checkMode) ([]report.Check, error) {
	var (
		repo    []report.Check
		repoErr error
		repoWG  sync.WaitGroup
	)
	repoWG.Add(1)
	go func() {
		defer repoWG.Done()
		repo, repoErr = repositoryChecks(g, r, mode)
	}()
	defer repoWG.Wait()
	ontoTree, err := g.Tree(r.Inputs.Onto)
	if err != nil {
		return nil, err
	}
	fork, delta, err := forkChange(g, v, r)
	if err != nil {
		return nil, err
	}
	v.DriverSettled = driverSettledPaths(r.Results...)
	steps := carriedSteps(v, r)
	for _, pr := range r.Preparation {
		if pr.Name == policy.Regenerate && pr.Ran() {
			if v.Replayed, err = g.Tree(pr.Parent); err != nil {
				return nil, err
			}
		}
	}
	checks, err := v.Final(fork, steps, ontoTree, r.FinalTree)
	if err != nil {
		return nil, err
	}
	v.Replayed = ""
	excused, err := v.Upstream(fork, steps, ontoTree, r.FinalTree, delta.overlapPaths())
	if err != nil {
		return nil, err
	}
	checks = delta.account(checks, excused, v.Advisory)
	v.DriverSettled = nil
	prep, err := preparationChecks(g, v, r, mode, fork, steps)
	if err != nil {
		return nil, err
	}
	checks = append(checks, prep...)
	repoWG.Wait()
	if repoErr != nil {
		return nil, repoErr
	}
	return append(checks, repo...), nil
}

// carriedSteps returns the original changes of the carries r keeps, for
// the final checks to explain a carry that rewrote what upstream took
// from an earlier one. An audit reports a carry as dropped too when the landed
// result has its change, and that one still counts. A merge sync has one
// change and no steps.
func carriedSteps(v *verify.Verifier, r *report.Report) func() ([]verify.Change, error) {
	if r.Plan.Merge() {
		return nil
	}
	return func() ([]verify.Change, error) {
		var steps []verify.Change
		for _, c := range r.Plan.Carries {
			if slices.ContainsFunc(r.Results, func(res report.Result) bool {
				return res.Carry.SHA == c.SHA && res.Outcome == report.Dropped &&
					!slices.ContainsFunc(res.Checks, func(k report.Check) bool { return k.Kind == report.InventoryPresent })
			}) {
				continue
			}
			orig, err := originalOf(v, c)
			if err != nil {
				return nil, err
			}
			steps = append(steps, orig)
		}
		return steps, nil
	}
}

// unnamed refuses a report that needs a decision on a path that is not
// UTF-8. The saved record is JSON, so it could not name that path again and
// every later command would miss it. A conflict that a rule settled, or a
// note, asks for nothing.
func unnamed(r *report.Report) error {
	refuse := func(who, p string) error {
		return fmt.Errorf("%s needs a decision on %q, and rebasebot cannot save one for a file name that is not UTF-8; nothing was saved. Rename that file on the destination branch, or on the side that added it, and sync again", who, p)
	}
	check := func(who string, cs []report.Check) error {
		for _, c := range cs {
			for _, p := range about(c) {
				if c.Open() && !utf8.ValidString(p) {
					return refuse(who, p)
				}
			}
		}
		return nil
	}
	for _, res := range r.Results {
		who := "carry " + short(res.Carry.SHA)
		for _, c := range res.Conflicts {
			if res.Outcome == report.Pending && !utf8.ValidString(c.Path) {
				return refuse(who, c.Path)
			}
		}
		if err := check(who, res.Checks); err != nil {
			return err
		}
	}
	return check("the final tree", r.FinalChecks)
}

// forkChange is the fork's whole delta, which the final tree must keep:
// the old upstream to the destination without the carries this sync
// drops. A strategy: merge sync has the merge base in place of the old
// upstream.
func forkChange(g git.Repo, v *verify.Verifier, r *report.Report) (verify.Change, forkDelta, error) {
	var fork verify.Change
	var delta forkDelta
	var err error
	switch {
	case r.Plan.Merge():
		if fork, err = v.Downstream(r.Inputs.DestTip, r.Inputs.Onto); err != nil {
			return fork, delta, err
		}
		if r.Command == "audit" && r.Landing.Base != "" {
			// The branch's newer changes reached the sync's last commit.
			fork.Tree, err = g.Tree(r.Landing.Base)
		}
		return fork, delta, err
	case r.Plan.SourceOld == "":
		if fork.Base, err = g.Tree(r.Inputs.Onto); err != nil {
			return fork, delta, err
		}
		delta, err = destFork(g, r)
	default:
		if fork.Base, err = g.Tree(r.Plan.SourceOld); err != nil {
			return fork, delta, err
		}
		delta, err = intendedDest(g, r)
	}
	fork.Tree = delta.tree
	return fork, delta, err
}

// driverSettledPaths returns the paths settled by a driver rule in any
// surviving carry of results, in the form that verify.DriverSettled has.
func driverSettledPaths(results ...report.Result) map[string]bool {
	m := map[string]bool{}
	for _, res := range results {
		if res.Outcome == report.Dropped {
			continue
		}
		for _, pr := range res.Rules {
			if pr.Rule == policy.RuleDriver && pr.Applied {
				m[git.Text([]byte(pr.Path))] = true
			}
		}
	}
	return m
}

// Verify reruns the checks for a saved session from its commits. It
// rechecks saved preparation commits rather than rerunning their
// commands, unless regenerate is set: then it also reruns regenerate from
// the saved pre-generation commit in a fresh checkout and fails with the
// diff when the result differs.
func Verify(dir, stateDir string, regenerate bool) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	unlock, err := lockSessions(g)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r, err := Load(g, stateDir, "verify")
	if err != nil {
		return nil, err
	}
	r.Command = "verify"
	if regenerate && r.Inputs.Policy.Regenerate == nil {
		return nil, fmt.Errorf("the destination's %s sets no regenerate command, so verify --regenerate has nothing to rerun", policy.File)
	}
	got, refErr := g.Commit(r.Session.Ref)
	if r.Head == "" {
		// Only a plan that fails to reproduce the destination stops
		// before writing commits. Anything else without a head is damaged.
		if r.Plan.Reproduction.Result != report.Fail || refErr == nil {
			return nil, fmt.Errorf("session %s has no saved head, and its plan reproduces the destination; the record is damaged", r.Session.ID)
		}
		r.Decide()
		return r, nil
	}
	if refErr != nil || got != r.Head {
		return nil, fmt.Errorf("session ref %s no longer points to the saved head %s; rerun the sync to write its commits again from the saved decisions", r.Session.Ref, r.Head)
	}
	g.AttrSource = r.Inputs.DestTip
	if r.FinalTree, err = g.Tree(r.Head); err != nil {
		return nil, err
	}
	if err := checkSavedPolicy(g, r); err != nil {
		return nil, err
	}
	r.Outcome, r.Reason = "", ""
	// Nothing is saved before every check, the rerun of regenerate
	// included, has a verdict.
	if err := checkAll(g, r, nil); err != nil {
		return nil, err
	}
	if regenerate {
		c, err := reproduceRegen(g, r)
		if err != nil {
			dropStaging(g, r)
			return nil, err
		}
		r.FinalChecks = append(r.FinalChecks, c)
		if err := applyAcceptances(g, r); err != nil {
			dropStaging(g, r)
			return nil, err
		}
	}
	r.Decide()
	r.NextActions = syncActions(r)
	return r, save(g, r)
}

// sessionFor names the session of these inputs and its directory. Earlier
// builds had the Git version in the ID, so without a session of that ID it
// takes one that was saved for the same inputs.
func sessionFor(g git.Repo, in report.Inputs, syncMerge string) (*report.Session, error) {
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	id := sessionID(in, syncMerge)
	if syncMerge == "" && !hasRecord(filepath.Join(root, id)) {
		dirs, err := sessionDirs(root)
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			// A damaged session stays as it is, and its own commands report it.
			if s, err := read(d); err == nil && s.Comparison == nil && sessionID(s.Inputs, "") == id {
				id = s.Session.ID
				break
			}
		}
	}
	return &report.Session{ID: id, Ref: sessionRefs + id, Dir: filepath.Join(root, id)}, nil
}

// sessionID names what is synced. The Git version is not a part of it: a
// newer Git replays the carries again and keeps the decisions.
func sessionID(in report.Inputs, syncMerge string) string {
	in.GitVersion = ""
	b, _ := json.Marshal(struct {
		Inputs report.Inputs
		Sync   string
	}{in, syncMerge})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// landingTip finds the last commit of the sync s: the head of the PR that
// landed its merge. A branch that merged main has the landing merge further
// in, so landingTip follows the sync merge into each PR in turn. It stops
// where that would leave out carries: a sync merge can enter its own PR by a
// merge too, with the carries on top.
func landingTip(g git.Repo, s *pastSync, explicit string) (string, error) {
	m := s.merge
	if explicit != "" {
		tip, err := g.Commit(explicit)
		if err != nil {
			return "", fmt.Errorf("cannot resolve --landed %s: %w", explicit, err)
		}
		if ok, err := g.IsAncestor(m, tip); err != nil {
			return "", err
		} else if !ok {
			return "", fmt.Errorf("--landed %s does not contain %s", explicit, short(m))
		}
		return tip, nil
	}
	refs, err := g.Lines("for-each-ref", "--contains", m, "--format=%(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return "", err
	}
	for _, ref := range append([]string{"HEAD"}, refs...) {
		_, tip, err := broughtIn(g, m, ref)
		if err != nil {
			return "", err
		}
		if tip == "" {
			continue
		}
		for {
			merge, inner, err := broughtIn(g, m, tip)
			if err != nil {
				return "", err
			}
			if inner == "" {
				return tip, nil
			}
			if on, err := s.carriesOnTop(g, inner, merge, tip); err != nil {
				return "", err
			} else if on {
				return tip, nil
			}
			tip = inner
		}
	}
	return "", fmt.Errorf("no branch merges %s as a pull request; pass the landed PR head with --landed <commit>", short(m))
}

// broughtIn finds the merge on tip's own line that brought in m, and that
// merge's second parent. Both are empty when no merge there did.
func broughtIn(g git.Repo, m, tip string) (merge, head string, err error) {
	merges, err := parentRows(g, "--reverse", "--first-parent", "--merges", m+".."+tip)
	if err != nil {
		return "", "", err
	}
	for _, h := range merges {
		in2, err := g.IsAncestor(m, h[2])
		if err != nil {
			return "", "", err
		}
		in1, err := g.IsAncestor(m, h[1])
		if err != nil {
			return "", "", err
		}
		if in2 && !in1 {
			return h[0], h[2], nil
		}
	}
	return "", "", nil
}

// carriesOnTop reports whether tip is the PR of s, which brought the sync
// merge in by merge, with the carries on top: none landed up to inner, and
// one is on tip's own line after merge. A dropped carry that somebody picks
// onto main once the PR landed is not a part of the sync. When the PR landed
// no carry at all, nothing in Git tells such picks from the carries of a PR.
func (s *pastSync) carriesOnTop(g git.Repo, inner, merge, tip string) (bool, error) {
	own, err := landedCommits(g, s.onto, s.dest)
	if err != nil {
		return false, err
	}
	replays := replaysOf(own)
	if landed, err := landedCommits(g, s.merge, inner); err != nil || slices.ContainsFunc(landed, replays) {
		return false, err
	}
	line, err := g.Lines("rev-list", "--first-parent", merge+".."+tip)
	if err != nil {
		return false, err
	}
	after, err := landedCommits(g, merge, tip)
	return slices.ContainsFunc(after, func(c landedCommit) bool { return replays(c) && slices.Contains(line, c.sha) }), err
}

func limit[T any](xs []T, n int) []T { return xs[:min(n, len(xs))] }

var short = git.Short

func shorts(xs []string) string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = short(x)
	}
	return strings.Join(out, ", ")
}
