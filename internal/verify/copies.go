package verify

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// stretch is what the four versions hold between two lines that each of
// them holds once, in the same order. at is where it starts in each.
type stretch struct {
	b, c, p, r []string
	at         [4]int
}

// stretches splits the four versions at every line that each holds once,
// leaving out lines whose order differs. A diff pairs repeated lines as it
// likes, and these lines are the ones it cannot mistake.
func stretches(q *quad) []stretch {
	vs := [4][]string{q.b, q.c, q.p, q.r}
	var at [4]map[string]int
	for i, v := range vs {
		at[i] = make(map[string]int, len(v))
		for j, s := range v {
			if _, ok := at[i][s]; ok {
				j = -1
			}
			at[i][s] = j
		}
	}
	var cuts [][4]int
	for i, s := range q.b {
		cut := [4]int{i}
		ok := !blank(s) && at[0][s] == i
		for k := 1; ok && k < 4; k++ {
			cut[k], ok = at[k][s]
			ok = ok && cut[k] >= 0
		}
		if ok {
			cuts = append(cuts, cut)
		}
	}
	for k := 1; k < 4; k++ {
		cuts = rising(cuts, k)
	}
	var out []stretch
	var lo [4]int
	for _, hi := range append(cuts, [4]int{len(q.b), len(q.c), len(q.p), len(q.r)}) {
		out = append(out, stretch{b: q.b[lo[0]:hi[0]], c: q.c[lo[1]:hi[1]], p: q.p[lo[2]:hi[2]], r: q.r[lo[3]:hi[3]], at: lo})
		for k := range hi {
			lo[k] = hi[k] + 1
		}
	}
	return out
}

// rising returns the longest run of cuts, not necessarily adjacent, whose
// k-th indexes rise.
func rising(cuts [][4]int, k int) [][4]int {
	var ends []int // ends[n] is the cut that ends the best run of n+1
	before := make([]int, len(cuts))
	for i, c := range cuts {
		n := sort.Search(len(ends), func(n int) bool { return cuts[ends[n]][k] >= c[k] })
		before[i] = -1
		if n > 0 {
			before[i] = ends[n-1]
		}
		if n == len(ends) {
			ends = append(ends, i)
		}
		ends[n] = i
	}
	var out [][4]int
	if len(ends) > 0 {
		for i := ends[len(ends)-1]; i >= 0; i = before[i] {
			out = append(out, cuts[i])
		}
	}
	slices.Reverse(out)
	return out
}

// woven reports whether the result is the base with every hunk of both
// sides applied. Nothing is missing from such a result, however the line
// checks pair its repeated lines.
func woven(q *quad) bool {
	return !slices.ContainsFunc(stretches(q), func(s stretch) bool { return !s.woven() })
}

// woven applies both sides' hunks to the base. Where both put lines in one
// place, either may come first, and lines that both put there may stand
// once. Blank lines do not count.
func (s stretch) woven() bool {
	gone := make([]bool, len(s.b))
	put := map[int]*[2][]string{}
	for side, v := range [2][]string{s.c, s.p} {
		for _, h := range diff(s.b, v) {
			for i := h.OldStart; i < h.OldEnd; i++ {
				gone[i] = true
			}
			if put[h.OldStart] == nil {
				put[h.OldStart] = &[2][]string{}
			}
			put[h.OldStart][side] = filled(v[h.NewStart:h.NewEnd])
		}
	}
	r := filled(s.r)
	// at holds how far into r the text so far may reach.
	at := []int{0}
	for i := 0; i <= len(s.b) && len(at) > 0; i++ {
		if t := put[i]; t != nil {
			fork, up := t[0], t[1]
			ways := [][]string{slices.Concat(fork, up), slices.Concat(up, fork)}
			if slices.Equal(fork, up) {
				ways = append(ways, fork)
			}
			var next []int
			for _, x := range at {
				for _, w := range ways {
					if y := x + len(w); y <= len(r) && slices.Equal(r[x:y], w) && !slices.Contains(next, y) {
						next = append(next, y)
					}
				}
			}
			at = next
		}
		if i < len(s.b) && !gone[i] && !blank(s.b[i]) {
			next := at[:0]
			for _, x := range at {
				if x < len(r) && r[x] == s.b[i] {
					next = append(next, x+1)
				}
			}
			at = next
		}
	}
	return slices.Contains(at, len(r))
}

func filled(ls []string) []string {
	return slices.DeleteFunc(slices.Clone(ls), blank)
}

// miss is a line of which a stretch of the result has n copies too few or
// too many.
type miss struct {
	text, kind string
	n          int
	in         stretch
	// by is the side that added or deleted such lines here: 0 the fork, 1
	// upstream.
	by int
}

// misses compares how many copies of each line the result has with how
// many both sides' changes leave. The same addition, or deletions at the
// same place, may count once for both. A copy too many that neither side
// deleted has no kind. spare counts the deletions that both sides made and
// that count once here: when one side moved the lines, the other's deletion
// may have followed them to where they were added. once tells the lines that
// both sides added and that do not repeat in the file.
func (s stretch) misses(once func(string) bool) (short, over []miss, spare bag) {
	b, c, p, r := counts(s.b), counts(s.c), counts(s.p), counts(s.r)
	fork, up := diff(s.b, s.c), diff(s.b, s.p)
	added := [2]bag{addedLines(s.c, fork), addedLines(s.p, up)}
	deleted := [2]bag{removedLines(s.b, fork), removedLines(s.b, up)}
	// Where text repeats, a diff may place a deletion a few lines off, so
	// hunks that only touch may delete the same lines. Blocks are one
	// addition when either holds all of the other, or when they have a line
	// in common that does not repeat.
	bothAdd, bothDel := bag{}, bag{}
	for _, f := range fork {
		for _, u := range up {
			if f.OldStart <= u.OldEnd && u.OldStart <= f.OldEnd {
				bothDel.join(counts(s.b[f.OldStart:f.OldEnd]).common(counts(s.b[u.OldStart:u.OldEnd])))
			}
			ours, theirs := counts(s.c[f.NewStart:f.NewEnd]), counts(s.p[u.NewStart:u.NewEnd])
			same := ours.common(theirs)
			if maps.Equal(same, ours) || maps.Equal(same, theirs) || slices.ContainsFunc(slices.Collect(maps.Keys(same)), once) {
				bothAdd.join(same)
			}
		}
	}
	spare = bag{}
	all := maps.Clone(b)
	for _, m := range []bag{c, p, r} {
		maps.Copy(all, m)
	}
	for _, l := range slices.Sorted(maps.Keys(all)) {
		want := c[l] + p[l] - b[l]
		if n := want - min(bothAdd[l], added[0][l], added[1][l]) - r[l]; n > 0 {
			m := miss{text: l, kind: "dropped", n: n, in: s}
			if added[0][l] > 0 {
				m.kind = "lost-addition"
			} else if added[1][l] > 0 {
				m.kind, m.by = "lost", 1
			}
			short = append(short, m)
		}
		if n := r[l] - max(0, want+min(bothDel[l], deleted[0][l], deleted[1][l])); n > 0 {
			m := miss{text: l, n: n, in: s}
			if deleted[0][l] > 0 {
				m.kind = "lost-deletion"
			} else if deleted[1][l] > 0 {
				m.kind, m.by = "resurrected", 1
			}
			over = append(over, m)
		} else if n := r[l] - want; n > 0 {
			spare[l] = n
		}
	}
	return short, over, spare
}

// moved reports whether the side that added the line did so with a block it
// took from elsewhere in the file: one that holds a line the base has too,
// and that does not repeat.
func (m miss) moved(q *quad) bool {
	v, all := m.in.c, q.c
	if m.by == 1 {
		v, all = m.in.p, q.p
	}
	b, n := counts(q.b), counts(all)
	return slices.ContainsFunc(diff(m.in.b, v), func(h hunk) bool {
		block := v[h.NewStart:h.NewEnd]
		return slices.Contains(block, m.text) && slices.ContainsFunc(block, func(l string) bool { return b[l] == 1 && n[l] == 1 })
	})
}

// beside counts the copies of the line in blocks of which found, the lines
// each kind of finding names, holds a line. Where both sides added or both
// deleted such lines, the blocks of either may be what is missing or back.
func (m miss) beside(found map[string]bag) int {
	kinds, back := [2]string{"lost-addition", "lost"}, false
	switch m.kind {
	case "dropped", "repeated":
		return 0
	case "lost-deletion", "resurrected":
		kinds, back = [2]string{"lost-deletion", "resurrected"}, true
	}
	n := 0
	for side, v := range [2][]string{m.in.c, m.in.p} {
		named := found[kinds[side]]
		if len(named) == 0 {
			continue
		}
		for _, h := range diff(m.in.b, v) {
			block := v[h.NewStart:h.NewEnd]
			if back {
				block = m.in.b[h.OldStart:h.OldEnd]
			}
			if slices.ContainsFunc(block, func(l string) bool { return named[l] > 0 }) {
				n += counts(block)[m.text]
			}
		}
	}
	return n
}

// miscounts are the findings of miscounted, in order, with what each says
// about its lines.
var miscounts = []struct{ check, kind, says string }{
	{CheckUpstream, "lost", "upstream added missing from the result"},
	{CheckUpstream, "dropped", "neither side changed missing from the result"},
	{CheckUpstream, "resurrected", "upstream deleted back in the result"},
	{CheckUpstream, "repeated", "in the result more often than both sides together have it"},
	{CheckIntent, "lost-addition", "the original carry added missing from the result"},
	{CheckIntent, "lost-deletion", "the original carry deleted still in the result"},
}

// miscounted finds what the line checks cannot place because its text
// repeats: the diffs they compare do not say which copy is which. It
// counts copies within each stretch instead. A line that is short in one
// stretch and over in another moved. found is what the line checks say of
// the path. Lines that it names for the same check are left out, and so is
// the rest of a block of which it names a line. With union, copies that no
// side wrote or deleted count too: Git's union driver repeats lines that
// stand between two conflicts.
func miscounted(path, check string, q *quad, found []report.Check, union bool) []report.Check {
	var short, over []miss
	total, spare := bag{}, bag{}
	b, c, p := counts(q.b), counts(q.c), counts(q.p)
	once := func(l string) bool { return b[l] == 0 && c[l] == 1 && p[l] == 1 }
	for _, s := range stretches(q) {
		few, many, some := s.misses(once)
		spare.join(some)
		if s.woven() {
			continue
		}
		for _, m := range few {
			total[m.text] += m.n
		}
		for _, m := range many {
			total[m.text] -= m.n
		}
		short, over = append(short, few...), append(over, many...)
	}
	named, ofKind := map[string]bool{}, map[string]bag{}
	for _, c := range found {
		for _, l := range c.Lines {
			named[l] = named[l] || c.Name == check
		}
		if ofKind[c.Kind] == nil {
			ofKind[c.Kind] = bag{}
		}
		ofKind[c.Kind].join(counts(c.Lines))
	}
	byKind := map[string][]miss{}
	for i, ms := range [2][]miss{short, over} {
		sign := 1 - 2*i
		for _, m := range ms {
			if union && m.kind == "" {
				m.kind = "repeated"
			}
			m.n = min(m.n, sign*total[m.text])
			if spare[m.text] > 0 && i == 0 && m.kind != "dropped" && m.moved(q) {
				m.n = min(m.n, total[m.text]-spare[m.text])
			}
			if m.n <= 0 || m.kind == "" || named[m.text] {
				continue
			}
			total[m.text] -= sign * m.n
			if m.n -= m.beside(ofKind); m.n > 0 {
				byKind[m.kind] = append(byKind[m.kind], m)
			}
		}
	}
	var cs []report.Check
	for _, k := range miscounts {
		ms := byKind[k.kind]
		if k.check != check || len(ms) == 0 {
			continue
		}
		slices.SortStableFunc(ms, func(a, b miss) int { return cmp.Compare(a.in.at[3], b.in.at[3]) })
		var ls []string
		for _, m := range ms {
			ls = append(ls, slices.Repeat([]string{m.text}, m.n)...)
		}
		in := ms[0].in
		cs = append(cs, report.Check{Name: check, Result: report.Flag, Path: path, Kind: k.kind, Line: min(in.at[3]+1, len(q.r)), Lines: ls,
			Evidence: fmt.Sprintf("%s %s, counting the copies between lines that every version holds once; the first is between %s and %s (line numbers refer to the result)",
				count(len(ls), "repeated line"), k.says, edge(q.r, in.at[3]-1), edge(q.r, in.at[3]+len(in.r)))})
	}
	return cs
}

// edge names line i of the result, or the edge of the file past it.
func edge(r []string, i int) string {
	if i < 0 {
		return "the start of the file"
	}
	if i >= len(r) {
		return "its end"
	}
	s := []rune(r[i])
	if len(s) > 80 {
		s = append(s[:80], '…')
	}
	return fmt.Sprintf("line %d %q", i+1, string(s))
}
