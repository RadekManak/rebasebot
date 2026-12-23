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
	if len(cs) == 0 {
		return nil, nil
	}
	of, err := changed(g, cs)
	if err != nil {
		return nil, err
	}
	dest, err := files(g, p.DestTip)
	if err != nil {
		return nil, err
	}
	is, err := files(g, final)
	if err != nil {
		return nil, err
	}
	var out []Lacking
	for i, c := range cs {
		up, err := files(g, c.AbsorbedBy)
		if err != nil {
			return nil, err
		}
		var open []change
		var need []string
		for _, f := range of[i] {
			// Upstream or the sync has the file just as the carry left it.
			if up[f.path] != f.to && is[f.path] != f.to && !pol.CoversGenerated(f.path) {
				open = append(open, f)
				need = append(need, f.from, f.to, dest[f.path], up[f.path], is[f.path])
			}
		}
		lines, err := fileLines(g, need)
		if err != nil {
			return nil, err
		}
		l := Lacking{Carry: c}
		for _, f := range open {
			if x := lackingIn(f, dest[f.path], up[f.path], is[f.path], lines); x.Whole || len(x.Added)+len(x.Removed) > 0 {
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

// lackingIn compares one file of a carry. dest, up and is are what the
// destination, upstream's merge and the result have at its path, and lines
// has the lines of them all.
func lackingIn(f change, dest, up, is string, lines map[string]map[string]int) LackingFile {
	x := LackingFile{Path: f.path}
	from, to, has, theirs, now := words(lines[f.from]), words(lines[f.to]), words(lines[dest]), words(lines[up]), words(lines[is])
	text := true
	for _, e := range []string{f.from, f.to, dest, up, is} {
		text = text && lines[e] != nil
	}
	if !text || f.to == "" || f.from != "" && kind(f.from) != kind(f.to) || maps.Equal(from, to) {
		x.Whole = dest == f.to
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
