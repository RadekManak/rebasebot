package plan

import (
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Lacking is a carry that a sync drops because upstream merged its pull
// request, with what upstream's version of it does not contain.
type Lacking struct {
	Carry report.Carry
	// Files are in the order of their paths.
	Files []LackingFile
}

// LackingFile is one file of it. Added are the lines that the carry adds
// and upstream's version lacks, and Removed those that the carry removes
// and it still has. Whole says that no lines can tell: the file is binary, a
// link or a submodule, or only its mode or its presence differs.
type LackingFile struct {
	Path           string
	Added, Removed []string
	Whole          bool
}

// FindLacking compares the carries that p drops for a merged pull request
// with what upstream merged. final is the tree the sync would give the
// destination. A line counts when the destination has it as the carry left
// it, final does not, and upstream's pull request did not make the same
// change in any file. So neither what the fork has changed since, nor what
// upstream took and has worked on later, counts. Files that regenerate
// writes do not either.
//
// A difference alone does not show a loss: a review can reword a change.
func FindLacking(g git.Repo, p report.Plan, pol policy.Policy, final string) ([]Lacking, error) {
	cs := absorbed(p)
	if len(cs) == 0 {
		return nil, nil
	}
	of, err := changed(g, cs)
	if err != nil {
		return nil, err
	}
	in, err := sidesOf(g, p, final)
	if err != nil {
		return nil, err
	}
	at, err := named(g, p, cs, of, in, always)
	if err != nil {
		return nil, err
	}
	var out []Lacking
	for i, c := range cs {
		up, err := files(g, c.AbsorbedBy)
		if err != nil {
			return nil, err
		}
		var open []versions
		var need []string
		for n, f := range of[i] {
			// Upstream can have renamed the file before that merge or since.
			as := at[i][n]
			v := versions{f, in.dest[as.dest], up[first(up, f.path, as.up, as.old)], in.final[as.final]}
			// Upstream or the sync has the file just as the carry left it.
			if v.up != f.to && v.is != f.to && !pol.CoversGenerated(f.path) {
				open = append(open, v)
				need = append(need, f.from, f.to, v.dest, v.up, v.is)
			}
		}
		lines, err := fileLines(g, need)
		if err != nil {
			return nil, err
		}
		l := Lacking{Carry: c}
		for _, v := range open {
			if x := v.lacking(lines); x.Whole || len(x.Added)+len(x.Removed) > 0 {
				l.Files = append(l.Files, x)
			}
		}
		if slices.ContainsFunc(l.Files, func(x LackingFile) bool { return !x.Whole }) {
			if err := l.elsewhere(g); err != nil {
				return nil, err
			}
		}
		if len(l.Files) > 0 {
			out = append(out, l)
		}
	}
	return out, nil
}

// always is for the carries that upstream is known to have.
func always(int) bool { return true }

// absorbed are the carries that p omits for a merged pull request, and in
// place of a folded one its commits.
func absorbed(p report.Plan) []report.Carry {
	var cs []report.Carry
	for _, c := range p.Carries {
		if !c.Omitted() {
			continue
		}
		for _, x := range append(c.FoldedCommits(), c) {
			if x.Absorbed() && (x.Kind != report.KindFolded || len(c.FoldedCommits()) == 0) {
				cs = append(cs, x)
			}
		}
	}
	return cs
}

// versions is one file of a carry, with what the destination, upstream and
// the result have there.
type versions struct {
	change
	dest, up, is string
}

// lacking compares them. lines has the lines of them all.
func (f versions) lacking(lines map[string]map[string]int) LackingFile {
	x := LackingFile{Path: f.path}
	from, to, has, theirs, now := words(lines[f.from]), words(lines[f.to]), words(lines[f.dest]), words(lines[f.up]), words(lines[f.is])
	text := true
	for _, e := range []string{f.from, f.to, f.dest, f.up, f.is} {
		text = text && lines[e] != nil
	}
	if !text || f.to == "" || f.from != "" && kind(f.from) != kind(f.to) || maps.Equal(from, to) {
		x.Whole = f.dest == f.to
		return x
	}
	for l, n := range to {
		if n > from[l] && has[l] >= n && theirs[l] < n && now[l] < n {
			x.Added = append(x.Added, l)
		}
	}
	for l, n := range from {
		if n > to[l] && has[l] < n && theirs[l] >= n && now[l] >= n {
			x.Removed = append(x.Removed, l)
		}
	}
	slices.Sort(x.Added)
	slices.Sort(x.Removed)
	return x
}

// Restored is a carry that a sync drops, with the lines of an earlier one
// that the carry had taken out.
type Restored struct {
	Carry report.Carry
	// Files have those lines in Removed, or are Whole.
	Files []LackingFile
	// Merge says that upstream has no pull request of the carry, and that
	// the lines are those that its merge had decided against.
	Merge bool
}

// FindRestored looks for what comes back when p drops a carry. An earlier
// carry can have written lines that the dropped one replaced, and a folded
// carry can hold a merge that decided against them. The replay of the earlier
// carry then writes them again, or a file that the dropped one had moved. A
// line counts when final has it and neither the destination nor the new
// upstream does, and so does a file.
//
// That goes for each carry whose pull request upstream merged. The policy or
// a person, by a decision in decided, can also drop one to undo it, and then
// what it had replaced is to come back. Only a folded carry holds more than
// that: what its merge had taken out without any of its commits.
func FindRestored(g git.Repo, p report.Plan, pol policy.Policy, final string, decided map[string]bool) ([]Restored, error) {
	merged := func(c report.Carry) bool {
		return c.Omitted() && (c.Absorbed() || slices.ContainsFunc(c.FoldedCommits(), report.Carry.Absorbed))
	}
	var cs []report.Carry
	for _, c := range p.Carries {
		if merged(c) || c.Kind == report.KindFolded && (c.Omitted() || decided[c.SHA]) {
			cs = append(cs, c)
		}
	}
	if len(cs) == 0 {
		return nil, nil
	}
	of, err := changed(g, cs)
	if err != nil {
		return nil, err
	}
	in, err := sidesOf(g, p, final)
	if err != nil {
		return nil, err
	}
	at, err := named(g, p, cs, of, in, always)
	if err != nil {
		return nil, err
	}
	var need []string
	for i, fs := range of {
		for n, f := range fs {
			as := at[i][n]
			need = append(need, f.from, f.to, in.dest[as.dest], in.up[as.up], in.final[as.final])
		}
	}
	lines, err := fileLines(g, need)
	if err != nil {
		return nil, err
	}
	var out []Restored
	for i, c := range cs {
		x := Restored{Carry: c, Merge: !merged(c)}
		var settled []Settled
		if x.Merge {
			if settled, _, err = FindSettled(g, c, pol); err != nil {
				return nil, err
			}
		}
		for n, f := range of[i] {
			as := at[i][n]
			f.path = as.final
			v := versions{f, in.dest[as.dest], in.up[as.up], in.final[as.final]}
			if v.from == "" || v.is == "" || v.is == v.dest || v.is == v.up || pol.CoversGenerated(f.path) {
				continue
			}
			y := v.restored(lines)
			if x.Merge {
				y.byMerge(as.carry, settled)
			}
			if y.Whole || len(y.Removed) > 0 {
				x.Files = append(x.Files, y)
			}
		}
		if len(x.Files) > 0 {
			out = append(out, x)
		}
	}
	return out, nil
}

func (f versions) restored(lines map[string]map[string]int) LackingFile {
	x := LackingFile{Path: f.path}
	if f.to == "" && f.dest == "" && f.up == "" {
		x.Whole = true // Its lines may be in both under another name.
		return x
	}
	if lines[f.from] == nil || lines[f.is] == nil {
		x.Whole = f.is == f.from
		return x
	}
	from, to, has, theirs, now := words(lines[f.from]), words(lines[f.to]), words(lines[f.dest]), words(lines[f.up]), words(lines[f.is])
	for l, n := range from {
		if n > to[l] && now[l] >= n && has[l] < n && theirs[l] < n {
			x.Removed = append(x.Removed, l)
		}
	}
	slices.Sort(x.Removed)
	return x
}

// byMerge leaves in x what a merge took out itself, as settled says of its
// file path. Where the merge took the side of the commits that go, the lines
// of the other side come back, as they should. That is no longer so for a
// line that was in no conflict, nor when the merge did not keep the side of
// the commits that go either.
func (x *LackingFile) byMerge(path string, settled []Settled) {
	settled = slices.DeleteFunc(slices.Clone(settled), func(s Settled) bool { return s.Path != path })
	neither := slices.ContainsFunc(settled, func(s Settled) bool { return !slices.Equal(s.Parents, settled[0].Parents) || len(s.Parents) != 1 })
	x.Whole = x.Whole && slices.ContainsFunc(settled, func(s Settled) bool { return neither || s.Clean })
	x.Removed = slices.DeleteFunc(x.Removed, func(l string) bool {
		return !slices.ContainsFunc(settled, func(s Settled) bool { return !s.Back && s.Line == l && (neither || s.Clean) })
	})
}

// elsewhere takes out the lines that upstream's merge adds or removes in
// any file.
func (l *Lacking) elsewhere(g git.Repo) error {
	out, err := g.Run(nil, []string{"diff-tree", "-p", "-U0", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", l.Carry.AbsorbedBy + "^1", l.Carry.AbsorbedBy})
	if err != nil {
		return err
	}
	did := map[string]bool{}
	for _, d := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(d, "+") || strings.HasPrefix(d, "-") {
			did[d[:1]+squeeze(d[1:])] = true
		}
	}
	for i := range l.Files {
		x := &l.Files[i]
		x.Added = slices.DeleteFunc(x.Added, func(s string) bool { return did["+"+s] })
		x.Removed = slices.DeleteFunc(x.Removed, func(s string) bool { return did["-"+s] })
	}
	l.Files = slices.DeleteFunc(l.Files, func(x LackingFile) bool { return !x.Whole && len(x.Added)+len(x.Removed) == 0 })
	return nil
}

// kind is the type of file that a tree entry names.
func kind(entry string) string { return entry[:min(2, len(entry))] }

// words counts lines that hold more than punctuation, whatever the space in
// them.
func words(lines map[string]int) map[string]int {
	out := map[string]int{}
	for l, n := range lines {
		if strings.ContainsFunc(l, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			out[squeeze(l)] += n
		}
	}
	return out
}

func squeeze(l string) string { return strings.Join(strings.Fields(l), " ") }
