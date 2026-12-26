package verify

import (
	"slices"
	"sync"
)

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

// search is the memory of one myers call, kept for the next.
type search struct{ v, trace []int32 }

var searches = sync.Pool{New: func() any { return &search{v: make([]int32, 2*maxEdits+3)} }}

// farApart is the step at which myers numbers the lines, which makes the
// steps after it faster and shows whether they can end within maxEdits.
// Most searches end long before it.
const farApart = 256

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
	s := searches.Get().(*search)
	defer searches.Put(s)
	const off = maxEdits + 1
	// v holds what an earlier search left. Step d reads only what step d-1
	// wrote, and step 0 reads this.
	v := s.v
	v[off+1] = 0
	// trace holds v[-d+1], v[-d+3] .. v[d-1] as they were before step d, for
	// each d in turn: the d values that step d reads. They start at d(d-1)/2.
	s.trace = s.trace[:0]
	var as, bs []int32 // a and b once numbered
	for d := 0; d <= max; d++ {
		if d == farApart {
			var unshared int
			if as, bs, unshared = number(a, b); unshared > max {
				return nil, false
			}
		}
		for k := -d + 1; k < d; k += 2 {
			s.trace = append(s.trace, v[off+k])
		}
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = int(v[off+k+1])
			} else {
				x = int(v[off+k-1]) + 1
			}
			y := x - k
			if as != nil {
				for x < n && y < m && as[x] == bs[y] {
					x++
					y++
				}
			} else {
				for x < n && y < m && a[x] == b[y] {
					x++
					y++
				}
			}
			v[off+k] = int32(x)
			if x >= n && y >= m {
				return backtrack(s.trace, a, b, d, k), true
			}
		}
	}
	return nil, false
}

// number gives equal lines equal numbers. It also counts the lines that one
// of a and b has more copies of than the other, each of which every edit
// script inserts or deletes.
func number(a, b []string) (as, bs []int32, unshared int) {
	ids := make(map[string]int32, len(a))
	var extra []int // how many more copies a has, by number
	of := func(ls []string, copies int) []int32 {
		out := make([]int32, len(ls))
		for i, l := range ls {
			id, ok := ids[l]
			if !ok {
				id = int32(len(extra))
				ids[l] = id
				extra = append(extra, 0)
			}
			extra[id] += copies
			out[i] = id
		}
		return out
	}
	as, bs = of(a, 1), of(b, -1)
	for _, n := range extra {
		unshared += max(n, -n)
	}
	return as, bs, unshared
}

func backtrack(trace []int32, a, b []string, d, k int) []byte {
	x, y := len(a), len(b)
	ops := make([]byte, 0, (x+y+d)/2)
	for ; d > 0; d-- {
		v := trace[d*(d-1)/2:]
		at := func(k int) int { return int(v[(k+d-1)/2]) }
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
