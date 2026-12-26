package verify

import "slices"

// hunk is one changed region: a[OldStart:OldEnd] became b[NewStart:NewEnd].
type hunk struct {
	OldStart, OldEnd, NewStart, NewEnd int
}

// maxEdits bounds the Myers search. A larger difference becomes one hunk
// over the differing middle, which keeps counts correct and only coarsens
// the region.
const maxEdits = 2000

// diff returns the hunks that turn a into b.
func diff(a, b []string) []hunk {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	x, y := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(x) == 0 && len(y) == 0 {
		return nil
	}
	if len(x) == 0 || len(y) == 0 {
		return []hunk{{pre, pre + len(x), pre, pre + len(y)}}
	}
	ops, ok := myers(x, y)
	if !ok {
		return []hunk{{pre, pre + len(x), pre, pre + len(y)}}
	}
	var hs []hunk
	i, j, open := pre, pre, false
	for _, op := range ops {
		// Only an equal line closes a hunk, so one lies between any two.
		if op == '=' {
			i, j, open = i+1, j+1, false
			continue
		}
		if !open {
			hs, open = append(hs, hunk{i, i, j, j}), true
		}
		if op == '-' {
			i++
		} else {
			j++
		}
		h := &hs[len(hs)-1]
		h.OldEnd, h.NewEnd = i, j
	}
	return hs
}

// myers returns an edit script of '=', '-' and '+' or false when the
// difference exceeds maxEdits. a and b are not empty and differ in their
// first line.
func myers(a, b []string) ([]byte, bool) {
	n, m := len(a), len(b)
	max := min(n+m, maxEdits)
	if n-m > max || m-n > max {
		// Every edit script needs at least |n-m| insertions or deletions.
		return nil, false
	}
	off := max + 1
	v := make([]int, 2*max+3)
	// trace[d] keeps v[-d..d] as it was before step d.
	var trace [][]int
	for d := 0; d <= max; d++ {
		snap := make([]int, 2*d+1)
		copy(snap, v[off-d:off+d+1])
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = v[off+k+1]
			} else {
				x = v[off+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[off+k] = x
			if x >= n && y >= m {
				return backtrack(trace, a, b, d, k), true
			}
		}
	}
	return nil, false
}

func backtrack(trace [][]int, a, b []string, d, k int) []byte {
	x, y := len(a), len(b)
	var ops []byte
	for ; d > 0; d-- {
		v := trace[d]
		at := func(k int) int { return v[k+d] }
		var pk int
		if k == -d || (k != d && at(k-1) < at(k+1)) {
			pk = k + 1
		} else {
			pk = k - 1
		}
		px := at(pk)
		py := px - pk
		for x > px && y > py {
			ops = append(ops, '=')
			x--
			y--
		}
		if x == px {
			ops = append(ops, '+')
		} else {
			ops = append(ops, '-')
		}
		x, y = px, py
		k = pk
	}
	slices.Reverse(ops)
	return ops
}
