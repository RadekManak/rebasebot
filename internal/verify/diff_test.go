package verify

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// apply rebuilds b from a and the hunks, which proves the hunks describe
// the edit exactly.
func apply(a, b []string, hs []hunk) []string {
	var out []string
	i := 0
	for _, h := range hs {
		out = append(out, a[i:h.OldStart]...)
		out = append(out, b[h.NewStart:h.NewEnd]...)
		i = h.OldEnd
	}
	return append(out, a[i:]...)
}

func TestDiffRebuildsTarget(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(1))
	words := []string{"a", "b", "c", "}", ""}
	gen := func() []string {
		n := r.Intn(12)
		s := make([]string, n)
		for i := range s {
			s[i] = words[r.Intn(len(words))]
		}
		return s
	}
	for i := 0; i < 20000; i++ {
		a, b := gen(), gen()
		got := apply(a, b, diff(a, b))
		if !slices.Equal(got, b) {
			t.Fatalf("diff(%q, %q) rebuilt %q", a, b, got)
		}
	}
}

// Past farApart the search compares numbers for lines, and gives up early on
// files that share too little.
func TestDiffOfLargeEditsRebuildsTarget(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(1))
	for _, edits := range []int{100, 400, 900, 3000} {
		var a []string
		for i := range 4000 {
			a = append(a, fmt.Sprint(i%700))
		}
		b := slices.Clone(a)
		for range edits {
			b[r.Intn(len(b))] = fmt.Sprint("new ", r.Intn(5000))
		}
		if hs := diff(a, b); !slices.Equal(apply(a, b, hs), b) || edits < 1000 && len(hs) < 2 {
			t.Errorf("%d edits: %d hunks do not rebuild the target", edits, len(hs))
		}
	}
}
