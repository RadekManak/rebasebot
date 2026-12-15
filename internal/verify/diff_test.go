package verify

import (
	"math/rand"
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
		if len(got) != len(b) {
			t.Fatalf("diff(%q, %q) rebuilt %q", a, b, got)
		}
		for j := range b {
			if got[j] != b[j] {
				t.Fatalf("diff(%q, %q) rebuilt %q", a, b, got)
			}
		}
	}
}
