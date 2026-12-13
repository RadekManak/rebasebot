package verify

// hunk is one changed region: a[OldStart:OldEnd] became b[NewStart:NewEnd].
type hunk struct {
	OldStart, OldEnd, NewStart, NewEnd int
}

// maxEdits bounds the Myers search. A larger difference becomes one hunk
// over the differing middle, which keeps counts correct and only coarsens
// the region.
const maxEdits = 1000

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
	i, j := 0, 0
	var cur *hunk
	for _, op := range ops {
		switch op {
		case '=':
			if cur != nil {
				hs = append(hs, *cur)
				cur = nil
			}
			i++
			j++
		case '-':
			if cur == nil {
				cur = &hunk{pre + i, pre + i, pre + j, pre + j}
			}
			i++
			cur.OldEnd = pre + i
		case '+':
			if cur == nil {
				cur = &hunk{pre + i, pre + i, pre + j, pre + j}
			}
			j++
			cur.NewEnd = pre + j
		}
	}
	if cur != nil {
		hs = append(hs, *cur)
	}
	return hs
}

// myers returns an edit script of '=', '-' and '+' or false when the
// difference exceeds maxEdits.
func myers(a, b []string) ([]byte, bool) {
	n, m := len(a), len(b)
	max := n + m
	if max > 2*maxEdits {
		max = 2 * maxEdits
	}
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
	for x > 0 && y > 0 {
		ops = append(ops, '=')
		x--
		y--
	}
	for i, j := 0, len(ops)-1; i < j; i, j = i+1, j-1 {
		ops[i], ops[j] = ops[j], ops[i]
	}
	return ops
}
