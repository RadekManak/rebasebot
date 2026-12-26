package verify

import "slices"

// stretch is what the four versions hold between two lines that each of
// them holds once, in the same order.
type stretch struct{ b, c, p, r []string }

// stretches splits the four versions at every line that each holds once,
// leaving out lines whose order differs. A diff pairs repeated lines as it
// likes, and these lines are the ones it cannot mistake.
func stretches(q *quad) []stretch {
	// Map each unique non-blank line in q.b to its index in q.b; duplicates get -1.
	idOf := make(map[string]int32, len(q.b))
	for j, s := range q.b {
		if blank(s) {
			continue
		}
		if _, ok := idOf[s]; ok {
			idOf[s] = -1
		} else {
			idOf[s] = int32(j)
		}
	}
	// Track each unique q.b line's single occurrence in q.c, q.p, q.r.
	// -2 = unseen, >=0 = unique index, -1 = seen more than once.
	n := len(q.b)
	pos := make([]int32, 3*n)
	for i := range pos {
		pos[i] = -2
	}
	for k, v := range [3][]string{q.c, q.p, q.r} {
		off := k * n
		for j, s := range v {
			if blank(s) {
				continue
			}
			if bi, ok := idOf[s]; ok && bi >= 0 {
				idx := off + int(bi)
				if pos[idx] == -2 {
					pos[idx] = int32(j)
				} else {
					pos[idx] = -1
				}
			}
		}
	}
	var cuts [][4]int
	for i, s := range q.b {
		if blank(s) || idOf[s] != int32(i) {
			continue
		}
		c1, c2, c3 := pos[i], pos[n+i], pos[2*n+i]
		if c1 >= 0 && c2 >= 0 && c3 >= 0 {
			cuts = append(cuts, [4]int{i, int(c1), int(c2), int(c3)})
		}
	}
	for k := 1; k < 4; k++ {
		cuts = rising(cuts, k)
	}
	var out []stretch
	var lo [4]int
	for _, hi := range append(cuts, [4]int{len(q.b), len(q.c), len(q.p), len(q.r)}) {
		if hi[0] > lo[0] || hi[1] > lo[1] || hi[2] > lo[2] || hi[3] > lo[3] {
			out = append(out, stretch{b: q.b[lo[0]:hi[0]], c: q.c[lo[1]:hi[1]], p: q.p[lo[2]:hi[2]], r: q.r[lo[3]:hi[3]]})
		}
		for k := range hi {
			lo[k] = hi[k] + 1
		}
	}
	return out
}

// rising returns the longest run of cuts, not necessarily adjacent, whose
// k-th indexes rise.
func rising(cuts [][4]int, k int) [][4]int {
	ordered := true
	for i := 1; i < len(cuts); i++ {
		if cuts[i][k] <= cuts[i-1][k] {
			ordered = false
			break
		}
	}
	if ordered {
		return cuts
	}
	var ends []int // ends[n] is the cut that ends the best run of n+1
	before := make([]int, len(cuts))
	for i, c := range cuts {
		ck := c[k]
		lo, hi := 0, len(ends)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if cuts[ends[mid]][k] < ck {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		n := lo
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
	if len(s.b) == 0 && len(s.c) == 0 && len(s.p) == 0 && len(s.r) == 0 {
		return true
	}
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
