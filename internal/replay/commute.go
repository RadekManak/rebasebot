package replay

import (
	"fmt"
	"iter"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// change is one path that differs between two trees. status is Git's
// letter for it, and newMode and newOID are zeros for a deleted path.
type change struct {
	path, status     string
	oldMode, newMode string
	newOID           string
}

// treeChanges lists what turns tree a into tree b, without renames.
func treeChanges(g git.Repo, a, b string) ([]change, error) {
	if a == b {
		return nil, nil
	}
	out, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", a, b})
	if err != nil {
		return nil, err
	}
	var cs []change
	for rest := string(out); rest != ""; {
		meta, after, ok := strings.Cut(rest, "\x00")
		name, next, ok2 := strings.Cut(after, "\x00")
		f := strings.Fields(strings.TrimPrefix(meta, ":"))
		if !ok || !ok2 || len(f) != 5 {
			return nil, fmt.Errorf("git diff-tree: unexpected entry %q", meta)
		}
		cs = append(cs, change{path: name, status: f[4], oldMode: f[0], newMode: f[1], newOID: f[3]})
		rest = next
	}
	return cs, nil
}

// plainFile reports whether c adds, deletes or modifies a file that is no
// submodule and keeps its type.
func (c change) plainFile() bool {
	return c.oldMode != "160000" && c.newMode != "160000" && (c.status == "M" || c.status == "A" || c.status == "D")
}

// ancestors yields the directories above name, deepest first, without the
// root.
func ancestors(name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for d := path.Dir(name); d != "." && d != "/"; d = path.Dir(d) {
			if !yield(d) {
				return
			}
		}
	}
}

// delta is what an edited carry changed in the parent tree of the carries
// after it. It stays the same past every carry it commutes with.
type delta struct {
	from, to string
	changes  []change
	// info is the delta in the form updateTree takes.
	info []byte
	// usable is false for a delta that may never move past a carry.
	usable bool
}

func newDelta(g git.Repo, o *objects, from, to string) (*delta, error) {
	cs, err := treeChanges(g, from, to)
	if err != nil {
		return nil, err
	}
	d := &delta{from: from, to: to, changes: cs}
	for _, c := range cs {
		if !c.plainFile() || c.status == "M" && c.oldMode != c.newMode || path.Base(c.path) == ".gitattributes" {
			return d, nil
		}
		mode := c.newMode
		if c.status == "D" {
			mode = "0"
		}
		d.info = fmt.Appendf(d.info, "%s %s\t%s\x00", mode, c.newOID, c.path)
	}
	if len(cs) == 0 {
		return d, nil
	}
	// Git's diff does not show everything a tree can differ in, such as the
	// modes of old histories. A delta that cannot be written is no error,
	// since a merge can still replay the carry.
	tree, err := o.updateTree(from, d.info)
	d.usable = err == nil && tree == to
	return d, nil
}

// commuter moves the results of unchanged carries onto a new parent tree
// without merging again.
type commuter struct {
	g    git.Repo
	objs *objects
	pol  policy.Policy
	d    *delta
}

// reuse is p, the earlier result of c, as a replay onto cur would give it,
// and the paths c touches. BlockedBy is left to the caller. ok is false
// when the difference between p's parent and cur might interact with c.
// labeled says that conflict markers have labels that do not depend on the
// parent.
func (m *commuter) reuse(p report.Result, c report.Carry, cur string, labeled bool) (r report.Result, touched []string, ok bool, err error) {
	if p.Carry.SHA != c.SHA || p.Carry.Subject != c.Subject || p.ParentTree == "" || p.FinalTree == "" || p.ParentTree == cur {
		return r, nil, false, nil
	}
	switch p.Outcome {
	case report.Clean, report.Rule, report.Pending:
	case report.Empty:
		if p.FinalTree != p.ParentTree {
			return r, nil, false, nil
		}
	default:
		return r, nil, false, nil
	}
	// Without labels the markers name the parent tree.
	if len(p.Conflicts) > 0 && !labeled {
		return r, nil, false, nil
	}
	// Git can put a file it merged itself in the stages of a rename conflict,
	// and the markers in that file name the parent tree.
	for _, cf := range p.Conflicts {
		if slices.ContainsFunc(cf.Types, func(t string) bool { return strings.Contains(t, "rename") }) {
			return r, nil, false, nil
		}
	}
	if m.d == nil || m.d.from != p.ParentTree || m.d.to != cur {
		if m.d, err = newDelta(m.g, m.objs, p.ParentTree, cur); err != nil {
			return r, nil, false, err
		}
	}
	d := m.d
	if !d.usable {
		return r, nil, false, nil
	}

	pairs := [][2]string{{c.BaseTree, c.Tree}, {p.ParentTree, p.FinalTree}}
	if p.GitTree != "" {
		pairs = append(pairs, [2]string{p.ParentTree, p.GitTree})
	}
	diffs := make([][]change, len(pairs))
	errs := make([]error, len(pairs))
	var wg sync.WaitGroup
	for i, t := range pairs {
		wg.Go(func() { diffs[i], errs[i] = treeChanges(m.g, t[0], t[1]) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return r, nil, false, err
		}
	}
	own := slices.Concat(diffs...)
	if !d.disjoint(own, p) {
		return r, nil, false, nil
	}
	if ok, err := d.independent(m.objs, own, c.BaseTree); err != nil || !ok {
		return r, nil, false, err
	}

	// As in newDelta, a tree that cannot be written leaves the carry to a
	// merge.
	r = clonePrefixResult(p)
	r.ParentTree, r.FinalTree = cur, cur
	if p.FinalTree != p.ParentTree {
		if r.FinalTree, err = m.objs.updateTree(p.FinalTree, d.info); err != nil {
			return r, nil, false, nil
		}
	}
	if p.GitTree != "" {
		if r.GitTree, err = m.objs.updateTree(p.GitTree, d.info); err != nil {
			return r, nil, false, nil
		}
		_, kept := carrySides(p.Conflicts)
		if p.Evidence != evidence(m.pol, p, kept) {
			kept = nil
			if p.Evidence != evidence(m.pol, p, nil) {
				return r, nil, false, nil
			}
		}
		r.Evidence = evidence(m.pol, r, kept)
	}
	m.d = &delta{from: p.FinalTree, to: r.FinalTree, changes: d.changes, info: d.info, usable: true}
	for _, ch := range diffs[0] {
		touched = append(touched, ch.path)
	}
	return r, touched, true, nil
}

// disjoint reports whether d shares no path with the changes own of a
// carry or with the conflicts and rules of its result p, where a file and
// a directory above it count as shared.
func (d *delta) disjoint(own []change, p report.Result) bool {
	files, dirs := map[string]bool{}, map[string]bool{}
	// Git names the parent tree in the path of a file that it moves out of
	// the way of a directory.
	add := func(name string) bool {
		files[name] = true
		for dir := range ancestors(name) {
			dirs[dir] = true
		}
		return !strings.Contains(name, p.ParentTree)
	}
	for _, c := range own {
		if !c.plainFile() || !add(c.path) {
			return false
		}
	}
	// A saved report cannot hold a path that is not UTF-8.
	for _, c := range p.Conflicts {
		if !add(c.Path) || strings.ContainsRune(c.Path, utf8.RuneError) {
			return false
		}
	}
	for _, r := range p.Rules {
		if !add(r.Path) || strings.ContainsRune(r.Path, utf8.RuneError) {
			return false
		}
	}
	for _, c := range d.changes {
		if files[c.path] || dirs[c.path] {
			return false
		}
		for dir := range ancestors(c.path) {
			if files[dir] {
				return false
			}
		}
	}
	return true
}

// independent reports whether d leaves alone what Git's rename detection
// makes of a carry with the changes own, made on the tree base. Git pairs
// the files that one side deleted since base with the ones it added, and
// moves the other side's additions along with a renamed directory. d is
// disjoint from own.
func (d *delta) independent(o *objects, own []change, base string) (bool, error) {
	has := func(cs []change, status string) bool {
		return slices.ContainsFunc(cs, func(c change) bool { return c.status == status })
	}
	was, now := &node{mode: "40000", oid: base}, &node{mode: "40000", oid: d.to}
	inBase := func() (bool, error) {
		for _, c := range d.changes {
			if n, err := o.lookup(was, c.path); err != nil || !n.isFile() {
				return false, err
			}
		}
		return true, nil
	}

	// Files that all sides have are neither deleted nor added.
	if !has(d.changes, "A") && !has(d.changes, "D") {
		if ok, err := inBase(); err != nil || ok {
			return ok, err
		}
	}

	// From here on the carry deletes nothing and the parent has every file
	// it modifies, so no renamed file concerns it.
	if has(own, "D") {
		return false, nil
	}
	for _, c := range own {
		b, err := o.lookup(was, c.path)
		if err != nil {
			return false, err
		}
		n, err := o.lookup(now, c.path)
		if err != nil {
			return false, err
		}
		if c.status == "M" && !(b.isFile() && n.isFile()) || c.status == "A" && (b != nil || n != nil) {
			return false, nil
		}
	}
	if !has(own, "A") {
		return true, nil
	}

	// A renamed directory would concern the files the carry adds. None of
	// theirs may be gone from the parent: Git pairs identical files across
	// all directories, so even a deletion elsewhere can change where it
	// thinks such a directory went.
	if has(d.changes, "A") {
		return false, nil
	}
	if ok, err := inBase(); err != nil || !ok {
		return false, err
	}
	deleted := map[string]bool{}
	for _, c := range d.changes {
		if c.status == "D" {
			for dir := range ancestors(c.path) {
				deleted[dir] = true
			}
		}
	}
	for _, c := range own {
		if c.status != "A" {
			continue
		}
		if !strings.Contains(c.path, "/") {
			return false, nil
		}
		for dir := range ancestors(c.path) {
			b, err := o.lookup(was, dir)
			if err != nil {
				return false, err
			}
			n, err := o.lookup(now, dir)
			if err != nil {
				return false, err
			}
			if deleted[dir] || b.isTree() && !n.isTree() {
				return false, nil
			}
		}
	}
	return true, nil
}
