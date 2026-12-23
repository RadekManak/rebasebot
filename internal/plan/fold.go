package plan

import (
	"fmt"
	"maps"
	"math/big"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Fold is usual with the commits that cannot be picked one after the other
// made one carry each time, together with the merge that settled them. Two
// branches that changed the same lines have no order that picks cleanly;
// only the merge says what the fork made of both.
//
// It replays the commits in plan order and sets aside each one that
// conflicts. The first merge whose history is exactly the commits seen so
// far has the tree they were to give. The folded carry goes from the tree
// of the commits that did pick to that tree, so it holds what the others
// changed and what a person resolved, and nothing else has to be folded.
// The commits of the merge's two sides are also tried in the other order,
// and the order that folds the fewest is taken, which can be none. What is
// chosen for a merge depends only on the commits before it, so later work
// on the destination does not change the carry.
//
// Commits can also pick without a conflict and still not give the merge's
// tree. Then the last commit that changed such a path is set aside as well.
//
// The caller uses this plan only when the usual one fails and this one
// reproduces dest exactly.
func Fold(g git.Repo, usual report.Plan) (_ report.Plan, err error) {
	p := usual
	if took, err := tookUpstream(g, usual); err != nil {
		return usual, err
	} else if took {
		if p, err = NewerUpstream(g, usual); err != nil {
			return usual, fmt.Errorf("the destination has commits of upstream after %s, and %w", short(usual.SourceOld), err)
		}
	}
	f := &folder{g: g, p: p, tried: map[[3]string]replay.Pick{}, whole: map[string]bool{}}
	if err := f.load(); err != nil {
		return usual, err
	}
	if f.pk, err = replay.NewPicker(g); err != nil {
		return usual, err
	}
	defer func() {
		if cerr := f.pk.Close(); err == nil {
			err = cerr
		}
	}()
	done, err := f.fold()
	if err != nil {
		return usual, err
	}
	if err := done.left(); err != nil {
		return usual, err
	}
	phase := map[string]int{}
	for _, c := range usual.Carries {
		phase[c.SHA] = c.Phase
	}
	p.Explain = slices.Clone(p.Explain)
	for _, s := range done.swaps {
		p.Explain = append(p.Explain, fmt.Sprintf("Merge %s (%s): the commits of its %s parent replay first, since more commits conflict in the usual order.", short(s.sha), s.subject, []string{"first", "second"}[min(s.parent, 1)]))
	}
	for i := range done.carries {
		c := &done.carries[i]
		if c.Phase = phase[c.SHA]; c.Phase == 0 {
			c.Phase = 2
		}
		if c.Kind == report.KindFolded {
			p.Explain = append(p.Explain, "Folded into merge "+short(c.SHA)+": "+c.Reason+".")
		}
	}
	p.Carries = done.carries
	return p, nil
}

// tookUpstream reports whether the destination merged commits of onto that
// p does not start with. Its trees have their changes, so a tree cannot
// stand for the fork's commits then. Those behind the previous sync are in
// no tree since.
func tookUpstream(g git.Repo, p report.Plan) (bool, error) {
	args := []string{"rev-list", "--count", p.DestTip, "^" + p.SourceOld}
	if p.PreviousSync != "" {
		args = append(args, "^"+p.PreviousSync)
	}
	all, err := g.Lines(args...)
	if err != nil {
		return false, err
	}
	own, err := g.Lines(append(args, "^"+p.SourceNew)...)
	return !slices.Equal(all, own), err
}

// each is carries with a folded one replaced by the changes it stands for.
func each(carries []report.Carry) []report.Carry {
	var cs []report.Carry
	for _, c := range carries {
		if c.Kind == report.KindFolded {
			cs = append(cs, c.Folds...)
		} else {
			cs = append(cs, c)
		}
	}
	return cs
}

// step is a commit of the destination in the order it replays. A merge
// with no changes of its own has no carry.
type step struct {
	commit
	carry *report.Carry
}

type folder struct {
	g  git.Repo
	p  report.Plan
	pk *replay.Picker
	// steps are in the order of the first parents. past has, by commit,
	// which steps are in its history, itself included.
	steps []step
	past  map[string]*big.Int
	at    map[string]int
	tried map[[3]string]replay.Pick
	whole map[string]bool
	// touches are the paths that each step changes.
	touches map[string]pathSet
}

// load reads the plan's range of the destination.
func (f *folder) load() error {
	neg := []string{"^" + f.p.SourceNew, "^" + f.p.SourceOld}
	if f.p.PreviousSync != "" {
		neg = append(neg, "^"+f.p.PreviousSync)
	}
	all, err := commits(f.g, append([]string{"--topo-order", "--reverse", f.p.DestTip}, neg...))
	if err != nil {
		return err
	}
	f.past, f.at = map[string]*big.Int{}, map[string]int{}
	for i, c := range all {
		f.at[c.sha] = i
		b := new(big.Int)
		for _, p := range c.parents {
			if q := f.past[p]; q != nil {
				b.Or(b, q)
			}
		}
		f.past[c.sha] = b.SetBit(b, i, 1)
	}
	fp, err := firstParent(f.g, f.p.DestTip, neg)
	if err != nil {
		return err
	}
	for i, c := range fp {
		group, err := expandSteps(f.g, c, i, neg)
		if err != nil {
			return err
		}
		f.steps = append(f.steps, group...)
	}
	return nil
}

// folding is a replay up to some step.
type folding struct {
	order   []step
	seen    *big.Int
	tree    string
	carries []report.Carry
	// aside are the steps that conflicted and that no merge has settled.
	// forced are those that pick cleanly but not to what their merge has.
	aside  []step
	forced map[string]bool
	// commits and folds count what the folded carries stand for: commits,
	// and those and the changes that merges made themselves.
	commits, folds int
	// refused says why this order cannot be folded.
	refused error
	// swaps are the merges where another order than the usual was better.
	swaps []swap
}

// swap is a merge and the place of the parent whose commits go first.
type swap struct {
	commit
	parent int
}

// clone is d with room of its own for more steps.
func (d *folding) clone() *folding {
	c := *d
	c.order, c.carries, c.aside = slices.Clip(c.order), slices.Clip(c.carries), slices.Clip(c.aside)
	return &c
}

// cost orders the ways to replay the same steps.
func (d *folding) cost() []int {
	refused := 0
	if d.refused != nil {
		refused = 1
	}
	return []int{refused, len(d.aside), d.commits, d.folds}
}

// worse reports whether d costs more than best, whatever is replayed next.
func (d *folding) worse(best *folding) bool {
	if d.refused != nil {
		return true
	}
	n := d.commits
	for _, s := range d.aside {
		if !s.merge() {
			n++
		}
	}
	return best.refused == nil && len(best.aside) == 0 && n > best.commits
}

// left says why d is no whole plan.
func (d *folding) left() error {
	if d.refused == nil && len(d.aside) > 0 {
		return fmt.Errorf("%s conflicts with the commits before it, and no later merge holds exactly those commits", short(d.aside[0].sha))
	}
	return d.refused
}

// replay is order from the start, with the steps in forced set aside. It
// returns nothing once that cannot be better than best.
func (f *folder) replay(order []step, forced map[string]bool, best *folding) (*folding, error) {
	start, err := f.g.Tree(f.p.SourceOld)
	if err != nil {
		return nil, err
	}
	d := &folding{seen: new(big.Int), tree: start, forced: forced}
	for _, s := range order {
		if err := f.add(d, s); err != nil {
			return nil, err
		}
		if best != nil && d.worse(best) {
			return nil, nil
		}
	}
	return d, nil
}

func (f *folder) fold() (*folding, error) {
	now, err := f.replay(nil, nil, nil)
	if err != nil {
		return nil, err
	}
	for _, s := range f.steps {
		before := now
		now = before.clone()
		if err := f.add(now, s); err != nil {
			return nil, err
		}
		landing := s.sha == f.p.LandingMerge
		if !s.merge() || !landing && now.folds == before.folds && now.refused == nil {
			continue
		}
		// The merge folds something, so its sides are tried in the other
		// order. The commits that landed with a sync PR go first anyway, as
		// in the usual plan.
		for i, parent := range s.parents {
			order := f.first(before.order, parent)
			if slices.EqualFunc(order, before.order, func(a, b step) bool { return a.sha == b.sha }) {
				continue
			}
			d, err := f.replay(append(order, s), nil, now)
			if err != nil {
				return nil, err
			}
			if d == nil {
				continue
			}
			if c := slices.Compare(d.cost(), now.cost()); c < 0 || c == 0 && landing && i == 1 {
				d.swaps = slices.Clip(before.swaps)
				if !landing || i != 1 {
					d.swaps = append(d.swaps, swap{s.commit, i})
				}
				now = d
			}
		}
	}
	return now, nil
}

// first is order with the commits in the history of rev moved to the front.
func (f *folder) first(order []step, rev string) []step {
	past := f.past[rev]
	if past == nil {
		past = new(big.Int)
	}
	var in, out []step
	for _, s := range order {
		if past.Bit(f.at[s.sha]) == 1 {
			in = append(in, s)
		} else {
			out = append(out, s)
		}
	}
	return append(in, out...)
}

// add replays one more step.
func (f *folder) add(d *folding, s step) error {
	d.order = append(d.order, s)
	if d.refused != nil {
		return nil
	}
	d.seen = new(big.Int).SetBit(d.seen, f.at[s.sha], 1)
	settles := false
	if s.merge() && d.seen.Cmp(f.past[s.sha]) == 0 {
		var err error
		if settles, err = f.starts(s.sha); err != nil {
			return err
		}
	}
	if s.carry != nil && !d.forced[s.sha] && (len(d.aside) == 0 || !settles) {
		pick, err := f.try(s.carry.BaseTree, d.tree, s.carry.Tree)
		if err != nil {
			return err
		}
		if pick.Clean {
			d.tree, d.carries = pick.Tree, append(d.carries, *s.carry)
		} else {
			d.aside = append(d.aside, s)
		}
	} else if s.carry != nil {
		d.aside = append(d.aside, s)
	}
	if !settles || len(d.aside) == 0 && d.tree == s.tree {
		return nil
	}
	c, other, err := f.settle(d, s)
	if err != nil {
		return err
	}
	if len(other) > 0 {
		last, err := f.last(d, other)
		if err != nil {
			return err
		}
		if last != "" {
			forced := maps.Clone(d.forced)
			if forced == nil {
				forced = map[string]bool{}
			}
			forced[last] = true
			again, err := f.replay(d.order, forced, nil)
			if err == nil {
				again.swaps = d.swaps
				*d = *again
			}
			return err
		}
		d.refused = fmt.Errorf("merge %s differs from the commits before it in %s, which no commit that conflicts there changes", short(s.sha), some(other))
		return nil
	}
	for _, x := range c.Folds {
		if d.folds++; x.Kind == report.KindCommit {
			d.commits++
		}
	}
	d.tree, d.carries, d.aside = c.Tree, append(d.carries, c), nil
	return nil
}

// last is the last step of d that changes one of paths and is not forced yet.
func (f *folder) last(d *folding, paths []string) (string, error) {
	if f.touches == nil {
		f.touches = map[string]pathSet{}
		var cs []report.Carry
		for _, s := range f.steps {
			if s.carry != nil {
				cs = append(cs, *s.carry)
			}
		}
		of, err := changed(f.g, cs)
		if err != nil {
			return "", err
		}
		for i, c := range cs {
			f.touches[c.SHA] = pathsOf(of[i])
		}
	}
	for _, s := range slices.Backward(d.order) {
		if !d.forced[s.sha] && slices.ContainsFunc(paths, f.touches[s.sha].has) {
			return s.sha, nil
		}
	}
	return "", nil
}

// starts reports whether a merge's history has the commits that the plan
// starts from, without which its tree lacks their changes.
func (f *folder) starts(sha string) (bool, error) {
	if ok, known := f.whole[sha]; known {
		return ok, nil
	}
	ok, err := f.g.IsAncestor(f.p.SourceOld, sha)
	if err == nil && ok && f.p.PreviousSync != "" {
		ok, err = f.g.IsAncestor(f.p.PreviousSync, sha)
	}
	f.whole[sha] = ok
	return ok, err
}

func (f *folder) try(base, ours, theirs string) (replay.Pick, error) {
	k := [3]string{base, ours, theirs}
	if p, ok := f.tried[k]; ok {
		return p, nil
	}
	p, err := f.pk.Try(base, ours, theirs)
	f.tried[k] = p
	return p, err
}

// settle folds what d set aside into merge m. It also returns the paths
// that differ although nothing folded changes them: the plan does not
// account for those, and no carry may hide it.
func (f *folder) settle(d *folding, m step) (report.Carry, []string, error) {
	c := report.Carry{SHA: m.sha, Subject: "commits folded into merge " + short(m.sha) + ": " + m.subject, Author: m.author, Kind: report.KindFolded,
		BaseTree: d.tree, Tree: m.tree}
	for _, s := range d.aside {
		c.Folds = append(c.Folds, *s.carry)
		c.FirstParentIndex, c.TopoIndex = s.carry.FirstParentIndex, s.carry.TopoIndex
	}
	if len(d.aside) == 0 {
		other, err := unexplained(f.g, c, nil)
		return c, other, err
	}
	what := "commit "
	if d.aside[0].merge() {
		what = "the change that is only in merge "
	}
	what += short(d.aside[0].sha)
	merge := "merge " + short(m.sha)
	if d.aside[0].sha == m.sha {
		merge = "that merge"
	}
	if d.forced[d.aside[0].sha] {
		what += " picks cleanly after the commits before it, but not to what " + merge + " has"
	} else {
		what += " conflicts when it is picked after the commits before it"
	}
	who := "it is"
	if n := len(d.aside) - 1; n == 1 {
		who = "it and one more change are"
	} else if n > 1 {
		who = fmt.Sprintf("it and %d more changes are", n)
	}
	c.Reason = fmt.Sprintf("%s, so %s one carry, as %s settled it", what, who, merge)
	other, err := unexplained(f.g, c, c.Folds)
	return c, other, err
}

// unexplained lists the paths that c changes and none of by does.
func unexplained(g git.Repo, c report.Carry, by []report.Carry) ([]string, error) {
	of, err := changed(g, append([]report.Carry{c}, by...))
	if err != nil {
		return nil, err
	}
	known := pathsOf(slices.Concat(of[1:]...))
	var out []string
	for _, x := range of[0] {
		if !known.has(x.path) {
			out = append(out, x.path)
		}
	}
	return out, nil
}

// pathSet holds the paths that some changes touch, as true, and the
// directories above them, as false.
type pathSet map[string]bool

func pathsOf(cs []change) pathSet {
	s := pathSet{}
	for _, x := range cs {
		s[x.path] = true
		for d := path.Dir(x.path); d != "."; d = path.Dir(d) {
			s[d] = s[d]
		}
	}
	return s
}

// has reports whether s has p, or a path that no tree can hold together
// with p: a file where p has a directory, or the other way around.
func (s pathSet) has(p string) bool {
	if _, ok := s[p]; ok {
		return true
	}
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if s[d] {
			return true
		}
	}
	return false
}

// some names a few of paths and counts the rest.
func some(paths []string) string {
	const n = 3
	if len(paths) <= n {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:n], ", "), len(paths)-n)
}

// MergeOnly lists the paths of a folded carry whose result is the merge's
// alone: the file is not as any folded commit left it, and has more of a line
// than the commits before it, the folded ones and their versions account for,
// or fewer than any of those versions. Otherwise the merge took a side, and
// the carry is that side's commit by name. What the other side lost by it is
// for FindSettled to say.
func MergeOnly(g git.Repo, c report.Carry) ([]string, error) {
	cs := c.FoldedCommits()
	of, err := changed(g, append([]report.Carry{c}, cs...))
	if err != nil {
		return nil, err
	}
	sides := map[string][]change{}
	for _, changes := range of[1:] {
		for _, x := range changes {
			sides[x.path] = append(sides[x.path], x)
		}
	}
	var open []change
	var need []string
	for _, x := range of[0] {
		if slices.ContainsFunc(sides[x.path], func(s change) bool { return s.to == x.to }) {
			continue
		}
		open = append(open, x)
		need = append(need, x.from, x.to)
		for _, s := range sides[x.path] {
			need = append(need, s.from, s.to)
		}
	}
	lines, err := fileLines(g, need)
	if err != nil {
		return nil, err
	}
	var own []string
	for _, x := range open {
		from, to := lines[x.from], lines[x.to]
		mine := from == nil || to == nil || len(sides[x.path]) == 0
		// most and least are how many copies of l the sides explain.
		explained := func(l string) (least, most int) {
			least, most = from[l], from[l]
			add := 0
			for _, s := range sides[x.path] {
				n := lines[s.to][l]
				least, most, add = min(least, n), max(most, n), add+max(0, n-lines[s.from][l])
			}
			return least, max(most, from[l]+add)
		}
		for l, n := range to {
			_, most := explained(l)
			mine = mine || n > most
		}
		for l := range from {
			least, _ := explained(l)
			mine = mine || to[l] < least
		}
		if mine {
			own = append(own, x.path)
		}
	}
	return own, nil
}

// GivenUp lists the paths where the merge of folded carry c gave up lines of
// commits that the policy keeps although a carry in out changed the same
// path, and those carries. Without them the fork can have neither change.
func GivenUp(g git.Repo, c report.Carry, out []report.Carry) (paths []string, by []report.Carry, err error) {
	keeps := slices.DeleteFunc(c.FoldedCommits(), report.Carry.Omitted)
	if len(keeps) == 0 || len(out) == 0 {
		return nil, nil, nil
	}
	of, err := changed(g, append(slices.Clone(keeps), out...))
	if err != nil {
		return nil, nil, err
	}
	touched := map[string][]int{}
	for i, changes := range of[len(keeps):] {
		for _, x := range changes {
			touched[x.path] = append(touched[x.path], i)
		}
	}
	has, err := files(g, c.Tree)
	if err != nil {
		return nil, nil, err
	}
	var open []change
	var need []string
	for _, changes := range of[:len(keeps)] {
		for _, x := range changes {
			if touched[x.path] != nil && has[x.path] != x.to {
				open = append(open, x)
				need = append(need, x.from, x.to, has[x.path])
			}
		}
	}
	lines, err := fileLines(g, need)
	if err != nil {
		return nil, nil, err
	}
	in := map[int]bool{}
	for _, x := range open {
		lost := lines[x.from] == nil || lines[x.to] == nil || lines[has[x.path]] == nil
		from, to, now := words(lines[x.from]), words(lines[x.to]), words(lines[has[x.path]])
		if maps.Equal(from, to) {
			from, to, now = lines[x.from], lines[x.to], lines[has[x.path]]
		}
		for l, n := range to {
			lost = lost || n > from[l] && now[l] < n
		}
		for l, n := range from {
			lost = lost || n > to[l] && now[l] >= n
		}
		if lost && !slices.Contains(paths, x.path) {
			paths = append(paths, x.path)
			for _, i := range touched[x.path] {
				in[i] = true
			}
		}
	}
	for i, x := range out {
		if in[i] {
			by = append(by, x)
		}
	}
	return paths, by, nil
}

// fileLines counts the lines of files, each named by its mode and object. A
// file that is no text has none, and one that is not there is empty.
func fileLines(g git.Repo, files []string) (map[string]map[string]int, error) {
	out := map[string]map[string]int{"": {}}
	var ids []string
	for _, f := range files {
		if _, ok := out[f]; ok {
			continue
		}
		out[f] = nil
		if mode, _, _ := strings.Cut(f, " "); strings.HasPrefix(mode, "100") {
			ids = append(ids, f)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	var in strings.Builder
	for _, f := range ids {
		_, id, _ := strings.Cut(f, " ")
		in.WriteString(id + "\n")
	}
	b, err := g.Run([]byte(in.String()), []string{"cat-file", "--batch"})
	if err != nil {
		return nil, err
	}
	rest := string(b)
	for _, f := range ids {
		head, body, _ := strings.Cut(rest, "\n")
		h := strings.Fields(head)
		if len(h) != 3 {
			return nil, fmt.Errorf("git cat-file: unexpected header %q", head)
		}
		n, err := strconv.Atoi(h[2])
		if err != nil || n+1 > len(body) {
			return nil, fmt.Errorf("git cat-file: unexpected header %q", head)
		}
		text := body[:n]
		rest = body[n+1:]
		if strings.ContainsRune(text, 0) {
			continue
		}
		ls := map[string]int{}
		for _, l := range strings.Split(text, "\n") {
			ls[l]++
		}
		out[f] = ls
	}
	return out, nil
}
