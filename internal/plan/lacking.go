package plan

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Lacking is a carry that a sync drops because upstream merged its pull
// request, or a commit that is no carry because upstream merged it itself,
// with what upstream's version of it does not contain. The Carry of the second
// has no AbsorbedPR.
type Lacking struct {
	Carry report.Carry
	// Files are in the order of their paths.
	Files []LackingFile
}

// LackingFile is one file of it. Added are the lines that the carry adds
// and the result lacks, and Removed those that the carry removes and the
// result still has, each once for every copy. Mode is the mode that the carry
// gives the file, when only the carry does. Whole says that no lines can
// tell: the file is binary, a link or a submodule, or only the space in its
// lines or its presence differs.
type LackingFile struct {
	Path           string
	Added, Removed []string
	Mode           string
	Whole          bool
}

func (x LackingFile) empty() bool {
	return !x.Whole && x.Mode == "" && len(x.Added)+len(x.Removed) == 0
}

// FindLacking compares the carries that p drops for a merged pull request, and
// the commits that p has no carry for because upstream merged them itself, with
// what upstream merged. final is the tree the sync would give the destination.
// A line counts when the destination has it as the carry left it, final does
// not, and upstream's merge did not make the same change in any file. So
// neither what the fork has changed since, nor what upstream took and has
// worked on later, counts. Nor does a file whose whole change Git finds in
// upstream's merge or in final, or one that regenerate writes. A carry in
// decided was dropped by a person.
//
// A review can reword a change, so what is lacking need not be a loss.
func FindLacking(g git.Repo, p report.Plan, pol policy.Policy, final string, decided map[string]bool) ([]Lacking, error) {
	cs, err := mergedItself(g, p)
	if err != nil {
		return nil, err
	}
	cs = append(absorbed(p, decided), cs...)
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
	// lacks leaves the files whose change the tree with these files has not,
	// under the name that as gives them.
	lacks := func(open []versions, has map[string]string, as func(versions) string) ([]versions, error) {
		each := make([][]change, len(open))
		for i, v := range open {
			each[i] = []change{{as(v), v.from, v.to}}
		}
		does, err := tryIn(g, each, has)
		if err != nil {
			return nil, err
		}
		var out []versions
		for i, v := range open {
			if does[i] != holds {
				out = append(out, v)
			}
		}
		return out, nil
	}
	var out []Lacking
	for i, c := range cs {
		up, err := files(g, c.AbsorbedBy)
		if err != nil {
			return nil, err
		}
		var open []versions
		for n, f := range of[i] {
			// Upstream can have renamed the file before that merge or since.
			as := at[i][n]
			v := versions{f, in.dest[as.dest], "", in.final[as.final], names{up: first(up, f.path, as.up, as.old), final: as.final}}
			v.up = up[v.as.up]
			if !pol.CoversGenerated(f.path) {
				open = append(open, v)
			}
		}
		if open, err = lacks(open, up, func(v versions) string { return v.as.up }); err != nil {
			return nil, err
		}
		if open, err = lacks(open, in.final, func(v versions) string { return v.as.final }); err != nil {
			return nil, err
		}
		if len(open) == 0 {
			continue
		}
		var need []string
		for _, f := range of[i] {
			need = append(need, f.from, f.to)
		}
		for _, v := range open {
			need = append(need, v.dest, v.up, v.is)
		}
		lines, err := fileLines(g, need)
		if err != nil {
			return nil, err
		}
		l := Lacking{Carry: c}
		for _, v := range open {
			if x := v.lacking(lines); !x.empty() {
				l.Files = append(l.Files, x)
			}
		}
		if slices.ContainsFunc(l.Files, func(x LackingFile) bool { return len(x.Added)+len(x.Removed) > 0 }) {
			if err := l.elsewhere(g, of[i], lines); err != nil {
				return nil, err
			}
		}
		if len(l.Files) > 0 {
			out = append(out, l)
		}
	}
	return out, nil
}

// Touched lists the files that each of the carries changes.
func Touched(g git.Repo, carries []report.Carry) ([][]string, error) {
	of, err := changed(g, carries)
	if err != nil {
		return nil, err
	}
	out := make([][]string, len(of))
	for i, cs := range of {
		for _, c := range cs {
			out[i] = append(out[i], c.path)
		}
	}
	return out, nil
}

// always is for the carries that upstream is known to have.
func always(int) bool { return true }

// absorbed are the carries that p omits for a merged pull request, and in
// place of a folded one its commits. Those in decided are left out.
func absorbed(p report.Plan, decided map[string]bool) []report.Carry {
	var cs []report.Carry
	for _, c := range p.Carries {
		if !c.Omitted() || decided[c.SHA] {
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

// mergedItself are the commits of the destination that upstream merged since,
// as when somebody proposes the same branch to both. They are in the new
// upstream's history, so p has no carry for them, whatever that merge made of
// their changes. AbsorbedBy is the merge that brought each to upstream's own
// line, which is that of first parents. What the destination took from there
// or in the last sync is no such commit, nor is one that p replays a copy of.
func mergedItself(g git.Repo, p report.Plan) ([]report.Carry, error) {
	line, err := g.Lines("rev-list", "--first-parent", "--parents", "--reverse", p.SourceNew, "^"+p.DestTip)
	if err != nil || len(line) == 0 {
		return nil, err
	}
	oldest := strings.Fields(line[0])
	if len(oldest) < 2 {
		return nil, nil // Upstream shares nothing with the destination.
	}
	had := []string{"^" + oldest[1]}
	if s, err := lastSync(g, p); err != nil {
		return nil, err
	} else if s.Upstream != "" {
		had = append(had, "^"+s.Upstream) // It can be of another release line.
	}
	theirs, err := g.Lines(append([]string{"rev-list", p.DestTip}, had...)...)
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, sha := range theirs {
		in[sha] = true
	}
	ups, err := g.Lines(append([]string{"rev-list", "--no-merges", p.SourceNew}, had...)...)
	if err != nil {
		return nil, err
	}
	left := map[string]bool{}
	for _, sha := range ups {
		if in[sha] {
			left[sha] = true
		}
	}
	if len(left) == 0 {
		return nil, nil
	}
	ids, err := identities(g, each(p.Carries))
	if err != nil {
		return nil, err
	}
	planned := map[string]bool{}
	for _, id := range ids {
		planned[id.dated()] = true
	}
	var cs []report.Carry
	for _, l := range line {
		f := strings.Fields(l)
		if len(f) < 3 || len(left) == 0 {
			continue
		}
		brought, err := authoredCarries(g, f[0], "^"+f[1])
		if err != nil {
			return nil, err
		}
		for _, x := range brought {
			if left[x.carry.SHA] && !planned[x.id.dated()] {
				x.carry.AbsorbedBy = f[0]
				cs = append(cs, x.carry)
			}
			delete(left, x.carry.SHA)
		}
	}
	return cs, nil
}

// mergedBefore are the commits of the fork that upstream had merged itself by
// the upstream that p starts from, so that a sync has landed with them. They
// are in both histories. Those of the fork's own commits that upstream lacks
// lead to them, and to them alone of what upstream has, apart from the
// commits of its own line of first parents that syncs and branches start from.
func mergedBefore(g git.Repo, p report.Plan) ([]report.Carry, error) {
	if cut, err := g.Shallow(); err != nil || len(cut) > 0 || p.SourceOld == "" {
		return nil, err // The own line of a shallow clone can end too early.
	}
	revs, err := withoutSyncs(g, p.DestTip, "^"+p.SourceOld, "^"+p.SourceNew)
	if err != nil {
		return nil, err
	}
	ends, err := g.Lines(append([]string{"rev-list", "--boundary"}, revs...)...)
	if err != nil {
		return nil, err
	}
	var tips []string
	for _, l := range ends {
		if sha, ok := strings.CutPrefix(l, "-"); ok {
			tips = append(tips, sha)
		}
	}
	if len(tips) == 0 {
		return nil, nil
	}
	line := []string{"rev-list", "--first-parent", p.SourceOld}
	if base, err := g.Out(append([]string{"merge-base", "--octopus", p.SourceOld}, tips...)...); err == nil {
		line = append(line, "^"+base+"^@")
	} else if git.ExitCode(err) != 1 {
		return nil, err
	}
	own, err := g.Lines(line...)
	if err != nil {
		return nil, err
	}
	planned, err := identities(g, each(p.Carries))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, id := range planned {
		seen[id.dated()] = true
	}
	var cs []report.Carry
	for _, tip := range tips {
		if slices.Contains(own, tip) {
			continue
		}
		if had, err := g.IsAncestor(tip, p.SourceOld); err != nil {
			return nil, err
		} else if !had {
			continue
		}
		// What tip has of upstream's own line, the fork took from there.
		from, err := g.Lines("rev-list", "--first-parent", "--parents", "--reverse", p.SourceOld, "^"+tip)
		if err != nil {
			return nil, err
		}
		oldest := strings.Fields(from[0])
		if len(oldest) < 2 {
			continue
		}
		brought, err := authoredCarries(g, tip, "^"+oldest[1])
		if err != nil {
			return nil, err
		}
		for _, x := range brought {
			if !seen[x.id.dated()] {
				seen[x.id.dated()] = true
				cs = append(cs, x.carry)
			}
		}
	}
	return cs, nil
}

// versions is one file of a carry, with what the destination, upstream and
// the result have there, and what the last two call it.
type versions struct {
	change
	dest, up, is string
	as           names
}

// lacking compares them. lines has the lines of them all.
func (f versions) lacking(lines map[string]map[string]int) LackingFile {
	x := LackingFile{Path: f.path}
	from, to, has, theirs, now := words(lines[f.from]), words(lines[f.to]), words(lines[f.dest]), words(lines[f.up]), words(lines[f.is])
	text := true
	for _, e := range []string{f.from, f.to, f.dest, f.up, f.is} {
		text = text && lines[e] != nil
	}
	if !text || f.to == "" || f.from != "" && kind(f.from) != kind(f.to) {
		x.Whole = f.dest == f.to
		return x
	}
	if m := mode(f.to); m != cmp.Or(mode(f.from), "100644") && mode(f.dest) == m && mode(f.up) != m && mode(f.is) != m {
		x.Mode = m
	}
	if maps.Equal(from, to) {
		x.Whole = x.Mode == "" && f.dest == f.to
		return x
	}
	for l, n := range to {
		x.Added = append(x.Added, slices.Repeat([]string{l}, max(0, min(n-from[l], n-theirs[l], has[l]-now[l])))...)
	}
	for l, n := range from {
		x.Removed = append(x.Removed, slices.Repeat([]string{l}, max(0, min(n-to[l], theirs[l]-to[l], now[l]-has[l])))...)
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
			v := versions{f, in.dest[as.dest], in.up[as.up], in.final[as.final], as}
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
// another file, or in another version of the same one. of are the files that
// the carry changes, and lines has their lines. Upstream's merge accounts for
// as many copies of a line as it adds or removes itself.
func (l *Lacking) elsewhere(g git.Repo, of []change, lines map[string]map[string]int) error {
	left := map[string]int{}
	for _, f := range of {
		from, to := words(lines[f.from]), words(lines[f.to])
		for s, n := range to {
			left["+"+s] += max(0, n-from[s])
		}
		for s, n := range from {
			left["-"+s] += max(0, n-to[s])
		}
	}
	out, err := g.Run(nil, []string{"diff-tree", "-p", "-U0", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", l.Carry.AbsorbedBy + "^1", l.Carry.AbsorbedBy})
	if err != nil {
		return err
	}
	// A line that moves within a file is no change to it.
	did, hunk := map[string]int{}, false
	file := func() {
		for s, n := range did {
			if n > 0 {
				left["+"+s] -= n
			} else {
				left["-"+s] += n
			}
		}
		clear(did)
	}
	for _, d := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(d, "diff "):
			file()
			hunk = false
		case strings.HasPrefix(d, "@@"):
			hunk = true
		case hunk && strings.HasPrefix(d, "+"):
			did[squeeze(d[1:])]++
		case hunk && strings.HasPrefix(d, "-"):
			did[squeeze(d[1:])]--
		}
	}
	file()
	still := func(sign string) func(string) bool {
		return func(s string) bool {
			left[sign+s]--
			return left[sign+s] < 0
		}
	}
	for i := range l.Files {
		x := &l.Files[i]
		x.Added = slices.DeleteFunc(x.Added, still("+"))
		x.Removed = slices.DeleteFunc(x.Removed, still("-"))
	}
	l.Files = slices.DeleteFunc(l.Files, LackingFile.empty)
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
