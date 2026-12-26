// Package replay replays carries onto a new base without stopping and
// writes the resulting commits.
package replay

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Fix is a recorded decision for one carry on one parent tree. Drop
// omits the carry. Tree replaces Git's result with a saved resolution,
// and Rules keeps the applied path rules whose settled paths Tree left
// unchanged.
type Fix struct {
	Drop     bool
	Tree     string
	Evidence string
	Rules    []report.PathRule
}

// Fixer returns the decision for carry i replayed onto parent, if any.
type Fixer func(i int, parent string) Fix

// Run replays each carry's change onto start, a tree, in order. A
// conflicted carry keeps Git's tree with markers and replay continues.
// A later carry that touches a path some pending carry left unresolved
// records that carry, directly or through another blocked carry, in
// BlockedBy. fix, when not nil, drops carries or applies resolutions.
// pol's path rules settle conflicted paths per path: each path whose
// rule succeeds is written into the carry's tree, keeping Git's own
// merge in GitTree for comparison. A carry whose conflicted paths are
// all settled gets Outcome Rule; one with unsettled paths stays Pending
// with only those unsettled paths in Conflicts and unresolved tracking.
// drv runs driver rules, and is nil where no merge driver may run.
// label, when not nil, names the sides of carry i's conflict markers.
func Run(g git.Repo, start string, carries []report.Carry, fix Fixer, pol policy.Policy, drv *policy.Drivers, label func(i int) Labels) ([]report.Result, error) {
	return RunWithPrefix(g, start, carries, fix, pol, drv, label, nil)
}

// RunWithPrefix is Run, reusing the results in prev whose carry, parent
// tree and fix decision match, with BlockedBy worked out again. A carry
// whose fix decision is still none also keeps its result, moved onto the
// new parent tree, when what changed in the parent cannot interact with
// it. The caller must only pass prev produced locally with the same Git
// version, carry inputs (BaseTree, Tree, Kind), policy, driver
// availability and label function, whose labels do not depend on trees.
func RunWithPrefix(g git.Repo, start string, carries []report.Carry, fix Fixer, pol policy.Policy, drv *policy.Drivers, label func(i int) Labels, prev []report.Result) ([]report.Result, error) {
	results := make([]report.Result, 0, len(carries))
	unresolved := map[string][]string{}
	cur := start
	objs := &objects{g: g}
	cm := &commuter{objs: objs, pol: pol}
	var m *Picker
	done := func() error {
		if m == nil {
			return objs.close()
		}
		err := m.Close()
		m = nil
		return err
	}
	defer done()
	// touches lists the paths c changes, when any of them can be unresolved.
	touches := func(c report.Carry) ([]string, error) {
		if len(unresolved) == 0 {
			return nil, nil
		}
		cs, err := cm.changes(c.BaseTree, c.Tree)
		if err != nil {
			return nil, fmt.Errorf("replaying %s: %w", c.SHA, err)
		}
		return changedPaths(cs), nil
	}
	for i, c := range carries {
		var f Fix
		if fix != nil {
			f = fix(i, cur)
		}
		if f.Drop {
			results = append(results, report.Result{Carry: report.CarryRef{SHA: c.SHA, Subject: c.Subject}, Outcome: report.Dropped,
				ParentTree: cur, FinalTree: cur, Evidence: f.Evidence, Conflicts: []report.Conflict{}, BlockedBy: []string{}, Checks: []report.Check{}})
			continue
		}
		if i < len(prev) && canReuse(prev[i], c, cur, f, pol, drv) {
			if prev[i].FinalTree != cur && git.IsObjectID(prev[i].FinalTree) {
				has, herr := objs.hasTree(prev[i].FinalTree)
				if herr != nil {
					return nil, fmt.Errorf("replaying %s: %w", c.SHA, herr)
				}
				if !has {
					goto replayFresh
				}
			}
			if prev[i].GitTree != "" && git.IsObjectID(prev[i].GitTree) {
				has, herr := objs.hasTree(prev[i].GitTree)
				if herr != nil {
					return nil, fmt.Errorf("replaying %s: %w", c.SHA, herr)
				}
				if !has {
					goto replayFresh
				}
			}
			touched, err := touches(c)
			if err != nil {
				return nil, err
			}
			r := clonePrefixResult(prev[i])
			r.BlockedBy = blockersOf(unresolved, touched)
			markUnresolved(unresolved, r, touched)
			results = append(results, r)
			cur = r.FinalTree
			continue
		}
		if i < len(prev) && f.Tree == "" {
			r, touched, ok, err := cm.reuse(prev[i], c, cur, label != nil, drv)
			if err != nil {
				return nil, fmt.Errorf("replaying %s: %w", c.SHA, err)
			}
			if ok {
				r.BlockedBy = blockersOf(unresolved, touched)
				markUnresolved(unresolved, r, touched)
				results = append(results, r)
				cur = r.FinalTree
				continue
			}
		}
	replayFresh:
		if m == nil {
			var err error
			m, err = newPicker(g, objs)
			if err != nil {
				return nil, err
			}
		}
		res, err := m.Try(c.BaseTree, cur, c.Tree)
		if err == nil && !res.Clean && label != nil {
			res.Tree, err = relabel(m.objs, res.Tree, c.BaseTree, cur, c.Tree, label(i), res.Conflicts)
		}
		if err != nil {
			return nil, fmt.Errorf("replaying %s: %w", c.SHA, err)
		}
		touched, err := touches(c)
		if err != nil {
			return nil, err
		}
		r := report.Result{
			Carry:      report.CarryRef{SHA: c.SHA, Subject: c.Subject},
			ParentTree: cur,
			FinalTree:  res.Tree,
			Conflicts:  res.Conflicts,
			BlockedBy:  blockersOf(unresolved, touched),
			Checks:     []report.Check{},
		}
		if r.Conflicts == nil {
			r.Conflicts = []report.Conflict{}
		}
		ruled := false
		if !res.Clean && f.Tree == "" && len(pol.Rules) > 0 {
			tree, recs, unsettled, err := settle(g, m.objs, pol, drv, cur, res.Tree, res.Conflicts)
			if err != nil {
				return nil, fmt.Errorf("replaying %s: %w", c.SHA, err)
			}
			r.Rules = recs
			if applied := len(res.Conflicts) - len(unsettled); applied > 0 {
				r.GitTree, r.FinalTree = res.Tree, tree
				ruled = len(unsettled) == 0
				if !ruled {
					r.Conflicts = unsettled
				}
				res.Tree = tree
			}
		}
		switch {
		case f.Tree != "":
			r.Outcome = report.Proposed
			r.GitTree = res.Tree
			r.FinalTree = f.Tree
			r.Evidence = f.Evidence
			r.Rules = f.Rules
			res.Tree = f.Tree
		case ruled:
			// Never Empty, even when the rules leave the parent
			// unchanged: intent-preserved must judge that.
			r.Outcome = report.Rule
			r.Evidence = evidence(pol, r, nil)
		case !res.Clean:
			r.Outcome = report.Pending
			tree, kept, err := keepFork(m.objs, res.Tree, r.Conflicts)
			if err != nil {
				return nil, fmt.Errorf("replaying %s: %w", c.SHA, err)
			}
			if tree == res.Tree {
				kept = nil
			} else {
				if r.GitTree == "" {
					r.GitTree = res.Tree
				}
				r.FinalTree = tree
				res.Tree = tree
			}
			r.Evidence = evidence(pol, r, kept)
		case res.Tree == cur:
			r.Outcome = report.Empty
			r.Evidence = "plain Git replays this change cleanly and leaves the parent tree unchanged"
		default:
			r.Outcome = report.Clean
		}
		markUnresolved(unresolved, r, touched)
		results = append(results, r)
		cur = res.Tree
	}
	return results, done()
}

// blockersOf lists the carries that left one of the touched paths
// unresolved.
func blockersOf(unresolved map[string][]string, touched []string) []string {
	blockers := []string{}
	for _, p := range touched {
		blockers = AppendNew(blockers, unresolved[p]...)
	}
	return blockers
}

// markUnresolved records what r, whose carry touched the given paths,
// leaves unresolved for later carries.
func markUnresolved(unresolved map[string][]string, r report.Result, touched []string) {
	if r.Outcome == report.Pending {
		for _, cf := range r.Conflicts {
			unresolved[cf.Path] = AppendNew(unresolved[cf.Path], append(slices.Clone(r.BlockedBy), r.Carry.SHA)...)
		}
	}
	if len(r.BlockedBy) > 0 {
		for _, p := range touched {
			unresolved[p] = AppendNew(unresolved[p], r.BlockedBy...)
		}
	}
}

// evidence says how the rules and Git's merge gave a Rule or Pending
// result r its trees. kept lists the binary paths where r has the carry's
// side instead of Git's.
func evidence(pol policy.Policy, r report.Result, kept []string) string {
	unsettled := 0
	if r.Outcome == report.Pending {
		unsettled = len(r.Conflicts)
	}
	out := ruleEvidence(r.Rules, unsettled, r.GitTree)
	if r.Outcome != report.Pending {
		return out
	}
	if why := regeneration(pol, r.Rules); why != "" {
		out = join(out, why)
	}
	if len(kept) > 0 {
		out = join(out, fmt.Sprintf("Git kept upstream's side of binary %s; this tree has the carry's side, and git_tree %s is Git's merge",
			strings.Join(kept, ", "), short(r.GitTree)))
	}
	return out
}

// ruleEvidence says which paths the rules in recs settled in a carry with
// unsettled conflicted paths left, or "" when they settled none.
func ruleEvidence(recs []report.PathRule, unsettled int, gitTree string) string {
	applied := 0
	for _, r := range recs {
		if r.Applied {
			applied++
		}
	}
	if applied == 0 {
		return ""
	}
	out := fmt.Sprintf("%s rules settled every conflicted path (%s); git_tree %s is Git's own merge, kept for comparison",
		policy.File, ruleList(recs), short(gitTree))
	if unsettled > 0 {
		out = fmt.Sprintf("%s rules settled %s (%s); %s still %s a resolver, and git_tree %s is Git's own merge",
			policy.File, report.Plural(applied, "conflicted path", "conflicted paths"), ruleList(recs), report.Plural(unsettled, "conflicted path", "conflicted paths"),
			map[bool]string{true: "needs", false: "need"}[unsettled == 1], short(gitTree))
	}
	if handed := handedToRegenerate(recs); len(handed) > 0 {
		out += "; upstream's version of generated " + strings.Join(handed, ", ") + " stands until regenerate rebuilds it"
	}
	return out
}

// canReuse reports whether replaying c onto cur with the decision f gives p
// again, apart from BlockedBy.
func canReuse(p report.Result, c report.Carry, cur string, f Fix, pol policy.Policy, drv *policy.Drivers) bool {
	if p.Carry.SHA != c.SHA || p.Carry.Subject != c.Subject || p.ParentTree != cur || p.FinalTree == "" || lossyPaths(p) {
		return false
	}
	if f.Tree != "" {
		return p.Outcome == report.Proposed && p.FinalTree == f.Tree && p.Evidence == f.Evidence && slices.Equal(p.Rules, f.Rules)
	}
	return undecided(p) && !driverDependent(p, pol, drv)
}

// driverDependent reports whether p's outcome depends on running a merge
// driver, including a driver that declined or was skipped in an earlier mode.
// External driver tools can change between runs, so driver-dependent carries
// always replay fresh.
func driverDependent(p report.Result, pol policy.Policy, drv *policy.Drivers) bool {
	if slices.ContainsFunc(p.Rules, func(r report.PathRule) bool { return r.Rule == policy.RuleDriver }) {
		return true
	}
	if drv != nil {
		return slices.ContainsFunc(p.Conflicts, func(c report.Conflict) bool {
			r, ok := pol.RuleFor(c.Path)
			return ok && r.As == policy.RuleDriver
		})
	}
	return false
}

// undecided reports whether p is what replay gives a carry without a fix.
func undecided(p report.Result) bool {
	switch p.Outcome {
	case report.Clean, report.Rule, report.Pending:
		return true
	case report.Empty:
		return p.FinalTree == p.ParentTree
	}
	return false
}

// lossyPaths reports whether p can have lost a path's bytes: a saved report
// cannot hold a path that is not UTF-8.
func lossyPaths(p report.Result) bool {
	lossy := func(path string) bool { return strings.ContainsRune(path, utf8.RuneError) }
	return slices.ContainsFunc(p.Conflicts, func(c report.Conflict) bool { return lossy(c.Path) }) ||
		slices.ContainsFunc(p.Rules, func(r report.PathRule) bool { return lossy(r.Path) })
}

func clonePrefixResult(p report.Result) report.Result {
	conflicts := make([]report.Conflict, len(p.Conflicts))
	for j, cf := range p.Conflicts {
		cf.Types = slices.Clone(cf.Types)
		cf.Stages = slices.Clone(cf.Stages)
		conflicts[j] = cf
	}
	blocked := slices.Clone(p.BlockedBy)
	if blocked == nil {
		blocked = []string{}
	}
	return report.Result{
		Carry:      p.Carry,
		Outcome:    p.Outcome,
		ParentTree: p.ParentTree,
		FinalTree:  p.FinalTree,
		GitTree:    p.GitTree,
		Conflicts:  conflicts,
		BlockedBy:  blocked,
		Checks:     []report.Check{},
		Evidence:   p.Evidence,
		Rules:      slices.Clone(p.Rules),
	}
}

// keepFork puts the carry's blob back at each binary conflict. Git keeps
// upstream's blob there, which makes the pending commit look like the
// carry's change was already dropped. Every stage stays in the conflict
// record.
func keepFork(o *objects, tree string, conflicts []report.Conflict) (string, []string, error) {
	info, paths := carrySides(conflicts)
	if len(paths) == 0 {
		return tree, nil, nil
	}
	tree, err := o.updateTree(tree, info)
	return tree, paths, err
}

// carrySides lists the paths of the binary conflicts that the carry has a
// blob for, with those blobs in the form updateTree takes.
func carrySides(conflicts []report.Conflict) (info []byte, paths []string) {
	for _, c := range conflicts {
		if !slices.Contains(c.Types, binaryType) {
			continue
		}
		for _, st := range c.Stages {
			if st.Stage == 3 {
				info = fmt.Appendf(info, "%s %s\t%s\x00", st.Mode, st.OID, c.Path)
				paths = append(paths, c.Path)
			}
		}
	}
	return info, paths
}

var short = git.Short

// ruleList names each applied rule and its path.
func ruleList(recs []report.PathRule) string {
	var out []string
	for _, r := range recs {
		if r.Applied {
			out = append(out, fmt.Sprintf("%s %s, line %d", r.Rule, r.Path, r.Line))
		}
	}
	return strings.Join(out, "; ")
}

// regeneration says which generated paths need regeneration that no
// regenerate command covers, or "".
func regeneration(pol policy.Policy, recs []report.PathRule) string {
	var paths []string
	for _, r := range recs {
		if r.Rule == policy.RuleGenerated && !pol.CoversGenerated(r.Path) {
			paths = append(paths, r.Path)
		}
	}
	if len(paths) == 0 {
		return ""
	}
	why := "the policy sets no regenerate command"
	if pol.Regenerate != nil {
		why = "regenerate's outputs do not cover them"
	}
	return "regeneration required for generated " + strings.Join(paths, ", ") + "; " + why + ", so the carry's changes stay in the conflict for repair"
}

// handedToRegenerate lists the generated paths a rule settled by taking
// upstream's version for regenerate to rebuild.
func handedToRegenerate(recs []report.PathRule) []string {
	var paths []string
	for _, r := range recs {
		if r.Rule == policy.RuleGenerated && r.Applied {
			paths = append(paths, r.Path)
		}
	}
	return paths
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// AppendNew appends each of ys that xs lacks.
func AppendNew[T comparable](xs []T, ys ...T) []T {
	for _, y := range ys {
		if !slices.Contains(xs, y) {
			xs = append(xs, y)
		}
	}
	return xs
}

// DiffPaths lists the paths that differ between the trees a and b.
func DiffPaths(g git.Repo, a, b string) ([]string, error) {
	if a == b {
		return nil, nil
	}
	out, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--name-only", "--no-renames", a, b})
	if err != nil {
		return nil, err
	}
	var ps []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			ps = append(ps, p)
		}
	}
	return ps, nil
}

// PatchSource finds an upstream commit in from..to whose patch ID equals
// the change base→tree, or returns "".
func PatchSource(g git.Repo, base, tree, from, to string) (string, error) {
	patch, err := g.Run(nil, []string{"diff-tree", "-p", "--no-renames", base, tree})
	if err != nil || len(patch) == 0 {
		return "", err
	}
	want, err := patchIDs(g, patch)
	if err != nil || len(want) == 0 {
		return "", err
	}
	paths, err := DiffPaths(g, base, tree)
	if err != nil {
		return "", err
	}
	// A carry can change more paths than fit in a command's arguments. Git
	// reads one from each line, so a line break in one needs the whole log.
	in := "--\n" + strings.Join(paths, "\n") + "\n"
	if strings.ContainsAny(strings.Join(paths, ""), "\r\n") {
		in = ""
	}
	log, err := g.Run([]byte(in), []string{"log", "-p", "--no-merges", "--no-renames", "--format=commit %H", from + ".." + to, "--stdin"})
	if err != nil {
		return "", err
	}
	ids, err := patchIDs(g, log)
	if err != nil {
		return "", err
	}
	for _, f := range ids {
		if f[0] != want[0][0] {
			continue
		}
		// The log shows only the carry's paths, and the commit can change more.
		whole, err := g.Run(nil, []string{"diff-tree", "-p", "--root", "--no-renames", f[1]})
		if err != nil {
			return "", err
		}
		if got, err := patchIDs(g, whole); err != nil {
			return "", err
		} else if len(got) == 1 && got[0][0] == want[0][0] {
			return f[1], nil
		}
	}
	return "", nil
}

// patchIDs lists the patch ID and the commit of each patch in patches.
func patchIDs(g git.Repo, patches []byte) ([][]string, error) {
	out, err := g.Run(patches, []string{"patch-id", "--stable"})
	if err != nil {
		return nil, err
	}
	var ids [][]string
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) == 2 {
			ids = append(ids, f)
		}
	}
	return ids, nil
}

// Chain describes the commits to write: a merge of dest and onto with
// Tree, then one commit per written result. Tree is onto's for the
// synthetic merge of strategy: replay, and the merged result under
// strategy: merge, which writes no other commit.
type Chain struct {
	Ref       string
	Dest      string
	Onto      string
	Tree      string
	Committer report.Committer
	Message   string
}

// Shape is how Write writes one carry under an arrangement. Op is pick,
// reword, squash or fixup, as in report.ArrangePick. Squash and fixup
// fold the carry into the commit of the group before it; Message is
// reword's whole new message.
type Shape struct {
	Op      string
	Message string
}

// Groups splits n carries into the runs Write gives one commit each: a
// carry starts a group unless its shape is squash or fixup. With no
// shapes every carry is its own group.
func Groups(shapes []Shape, n int) [][]int {
	var gs [][]int
	for i := range n {
		fold := i < len(shapes) && (shapes[i].Op == report.ArrangeSquash || shapes[i].Op == report.ArrangeFixup)
		if fold && len(gs) > 0 {
			gs[len(gs)-1] = append(gs[len(gs)-1], i)
			continue
		}
		gs = append(gs, []int{i})
	}
	return gs
}

// Writable reports whether Write gives a result a tree in a commit.
func Writable(o report.CarryOutcome) bool {
	return o == report.Clean || o == report.Pending || o == report.Proposed || o == report.Rule
}

// Write writes the synthetic merge and a commit for each group of
// Groups(shapes) that holds a Clean, Pending, Rule or Proposed result,
// through one fast-import stream, and points Chain.Ref at the head. A
// group's commit has the tree of its last such result. Its first such
// result gets the commit as ReplayedSHA; each carry after the group's
// first carry that is not dropped names that carry in SquashedInto. With nil shapes
// every carry is its own commit. It returns the synthetic merge and head.
func Write(g git.Repo, ch Chain, carries []report.Carry, results []report.Result, shapes []Shape) (string, string, error) {
	var s bytes.Buffer
	committer := fmt.Sprintf("%s <%s> %s", ch.Committer.Name, ch.Committer.Email, ch.Committer.Date)
	fmt.Fprintf(&s, "commit %s\nmark :1\nauthor %s\ncommitter %s\ndata %d\n%s\nfrom %s\nmerge %s\nM 040000 %s \"\"\n\n",
		ch.Ref, committer, committer, len(ch.Message), ch.Message, ch.Dest, ch.Onto, ch.Tree)
	written := []int{}
	mark := 1
	for _, grp := range Groups(shapes, len(results)) {
		head := ""
		for _, i := range grp {
			switch {
			case results[i].Outcome == report.Dropped:
			case head == "":
				head = results[i].Carry.SHA
			default:
				results[i].SquashedInto = head
			}
		}
		first, last := -1, -1
		for _, i := range grp {
			if Writable(results[i].Outcome) {
				if first < 0 {
					first = i
				}
				last = i
			}
		}
		if first < 0 {
			continue
		}
		author, msg, err := groupMessage(g, carries, results, shapes, grp)
		if err != nil {
			return "", "", err
		}
		mark++
		fmt.Fprintf(&s, "commit %s\nmark :%d\nauthor %s\ncommitter %s\ndata %d\n%s\nfrom :%d\nM 040000 %s \"\"\n\n",
			ch.Ref, mark, author, committer, len(msg), msg, mark-1, results[last].FinalTree)
		written = append(written, first)
	}
	for k := 1; k <= mark; k++ {
		fmt.Fprintf(&s, "get-mark :%d\n", k)
	}
	s.WriteString("done\n")
	p, err := g.Start("fast-import", "--quiet", "--done", "--force")
	if err != nil {
		return "", "", err
	}
	outc := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(p.Out)
		outc <- b
	}()
	if _, err := p.In.Write(s.Bytes()); err != nil {
		p.Close()
		return "", "", fmt.Errorf("git fast-import: %w: %s", err, p.Stderr())
	}
	out := <-outc
	if err := p.Close(); err != nil {
		return "", "", err
	}
	marks := strings.Fields(string(out))
	if len(marks) != mark {
		return "", "", fmt.Errorf("git fast-import returned %d marks for %d commits", len(marks), mark)
	}
	for k, i := range written {
		results[i].ReplayedSHA = marks[k+1]
	}
	return marks[0], marks[len(marks)-1], nil
}

// groupMessage is the author and message of a group's commit. A lone
// pick keeps its carry's message byte for byte. Otherwise the first
// carry that is not dropped gives the author and the message, reworded
// when its shape says so, and each squash after it appends its message
// after a blank line.
func groupMessage(g git.Repo, carries []report.Carry, results []report.Result, shapes []Shape, grp []int) (string, string, error) {
	author, msg := "", ""
	for _, i := range grp {
		if results[i].Outcome == report.Dropped {
			continue
		}
		var sh Shape
		if i < len(shapes) {
			sh = shapes[i]
		}
		if author != "" && sh.Op != report.ArrangeSquash {
			continue
		}
		a, m, err := metadata(g, carries[i])
		if err != nil {
			return "", "", err
		}
		if author == "" {
			author, msg = a, m
			if sh.Op == report.ArrangeReword && sh.Message != "" {
				msg = sh.Message
			}
			continue
		}
		msg = strings.TrimRight(msg, "\n") + "\n\n" + strings.TrimRight(m, "\n") + "\n"
	}
	return author, msg, nil
}

// FoldedFrom is the trailer that names the merge of a folded carry.
const FoldedFrom = "Folded-from-merge"

// foldedMetadata is metadata for a folded carry. A carry with the subject of
// its one commit is that commit, as its merge settled it, and keeps its
// author and message. Another one lists its commits and has the merge's
// author. Either way a trailer names the merge.
func foldedMetadata(g git.Repo, c report.Carry) (string, string, error) {
	cs := c.FoldedCommits()
	from := report.Carry{SHA: c.SHA, Kind: report.KindCommit}
	own := len(cs) == 1 && cs[0].Subject == c.Subject
	if own {
		from = cs[0]
	}
	author, msg, err := metadata(g, from)
	if err != nil {
		return "", "", err
	}
	if !own {
		msg = fmt.Sprintf("%s\n\nThese changes conflict when they are picked one after the other. They are\none commit here, as merge %s settled them.\n\n", c.Subject, c.SHA[:12])
		for _, x := range c.Folds {
			msg += fmt.Sprintf("- %s %s (%s)\n", x.SHA[:12], x.Subject, x.Author)
		}
	}
	out, err := g.Run([]byte(msg), []string{"interpret-trailers", "--if-exists", "addIfDifferent", "--trailer", FoldedFrom + ": " + c.SHA})
	return author, string(out), err
}

// metadata returns the raw author line and message for a carry's commit,
// in UTF-8 when the commit declares another encoding.
func metadata(g git.Repo, c report.Carry) (string, string, error) {
	if c.Kind == report.KindFolded {
		return foldedMetadata(g, c)
	}
	raw, err := g.Run(nil, []string{"cat-file", "commit", c.SHA})
	if err != nil {
		return "", "", err
	}
	head, msg, _ := strings.Cut(string(raw), "\n\n")
	author, encoded := "", false
	for _, l := range strings.Split(head, "\n") {
		if a, ok := strings.CutPrefix(l, "author "); ok {
			author = a
		}
		encoded = encoded || strings.HasPrefix(l, "encoding ")
	}
	if author == "" {
		return "", "", fmt.Errorf("commit %s has no author", c.SHA)
	}
	if encoded {
		out, err := g.Run(nil, []string{"log", "-1", "--encoding=UTF-8", "--date=raw", "--format=%an <%ae> %ad%x00%B", c.SHA})
		if err != nil {
			return "", "", err
		}
		author, msg, _ = strings.Cut(strings.TrimSuffix(string(out), "\n"), "\x00")
	}
	if c.Kind == report.KindRecovered {
		msg = fmt.Sprintf("%s\n\nRecovered by rebasebot from merge %s.\n", c.Subject, c.SHA)
	}
	return author, msg, nil
}
