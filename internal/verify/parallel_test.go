package verify

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// tangle makes a fork of several steps, an upstream and a result in which
// files are edited, renamed, deleted and replaced under their old names, and
// some hold conflict markers. The trees are the base, one for each step,
// upstream and the result.
func tangle(r *rand.Rand, files int) []map[string]string {
	name := func(i int) string { return fmt.Sprintf("d%d/f%d", i%3, i) }
	change := func(in map[string]string, by string, odds int) map[string]string {
		out := maps.Clone(in)
		for _, p := range slices.Sorted(maps.Keys(in)) {
			ls := strings.SplitAfter(in[p], "\n")
			at := r.IntN(len(ls))
			switch r.IntN(odds) {
			case 0:
				out[p] = strings.Join(slices.Insert(ls, at, by+" "+p+"\n"), "")
			case 1:
				out[p] = strings.Join(slices.Delete(ls, at, min(len(ls), at+3)), "")
			case 2:
				delete(out, p)
				out[p+"."+by] = in[p]
			case 3: // Renamed, and something else takes the old name.
				out[p+"."+by] = in[p]
				out[p] = strings.Join(slices.Insert(ls, at, "new "+p+"\n")[at:], "")
			case 4:
				if r.IntN(3) == 0 {
					delete(out, p)
				}
			case 5:
				out[p] = in[p] + "<<<<<<< " + by + "\na\n=======\nb\n>>>>>>> " + p + "\n"
			case 6:
				out["moved/"+p] = in[p] + by + "\n"
				delete(out, p)
			}
		}
		return out
	}
	base := map[string]string{}
	for i := range files {
		base[name(i)] = numbered(name(i), 12) + "same\n\nsame\n"
	}
	sets := []map[string]string{base}
	for i := range 3 {
		sets = append(sets, change(sets[i], fmt.Sprintf("fork%d", i), 14))
	}
	up := change(base, "up", 10)
	// The result takes each path from one side, now and then changed again.
	result := map[string]string{}
	for _, side := range []map[string]string{up, sets[len(sets)-1]} {
		for _, p := range slices.Sorted(maps.Keys(side)) {
			if _, ok := result[p]; !ok || r.IntN(2) == 0 {
				result[p] = side[p]
			}
		}
	}
	return append(sets, up, change(result, "result", 16))
}

// allChecks runs every check that looks at files in parallel.
func allChecks(t *testing.T, v *Verifier, ts []string) [][]report.Check {
	t.Helper()
	n := len(ts)
	up, result := ts[n-2], ts[n-1]
	var steps []Change
	for i := range n - 3 {
		steps = append(steps, Change{Base: ts[i], Tree: ts[i+1], Name: fmt.Sprint("step ", i)})
	}
	fork := Change{Base: ts[0], Tree: ts[n-3], Name: "fork"}
	all := func() ([]Change, error) { return steps, nil }
	var out [][]report.Check
	keep := func(cs []report.Check, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, cs)
	}
	keep(v.Final(fork, all, up, result))
	keep(v.Final(fork, nil, up, result))
	cs, err := v.changes(up, result)
	if err != nil {
		t.Fatal(err)
	}
	keep(v.Upstream(fork, all, up, result, pathsOf(cs)))
	keep(v.Carry(fork, up, result))
	keep(v.Markers(steps, up, result))
	v.Regenerate = &policy.Command{Outputs: []string{"d1/**"}}
	v.Replayed = ts[n-3]
	keep(v.Final(fork, all, up, result))
	keep(v.Carry(fork, up, result))
	v.Regenerate, v.Replayed = nil, ""
	return out
}

func TestHelpersDoNotChangeTheChecks(t *testing.T) {
	t.Parallel()
	kinds := map[string]int{}
	var mu sync.Mutex
	t.Run("seeds", func(t *testing.T) {
		for seed := range uint64(6) {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				g, ts := trees(t, tangle(rand.New(rand.NewPCG(seed, 1)), 45)...)
				run := func(spare chan struct{}) [][]report.Check {
					v, err := Open(g)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := v.Close(); err != nil {
							t.Error(err)
						}
					}()
					v.spare = spare
					return allChecks(t, v, ts)
				}
				want := run(nil)
				for range 2 {
					got := run(make(chan struct{}, 7))
					for i := range want {
						if !reflect.DeepEqual(got[i], want[i]) {
							t.Errorf("check run %d: got %+v\nwant %+v", i, got[i], want[i])
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				for _, cs := range want {
					for _, c := range cs {
						kinds[c.Name+" "+c.Kind]++
					}
				}
			})
		}
	})
	for _, k := range []string{CheckMarkers + " ", CheckUpstream + " lost", CheckUpstream + " resurrected", CheckUpstream + " lost-kind",
		CheckIntent + " lost-addition", CheckIntent + " lost-deletion", CheckIntent + " lost-kind"} {
		if kinds[k] < 2 {
			t.Errorf("the trees show %d findings %q, too few to compare: %v", kinds[k], k, kinds)
		}
	}
}

// A helper that waits for the steps would keep the steps from getting one.
func TestStepsAreReadWithHelpers(t *testing.T) {
	t.Parallel()
	v, ts := verifier(t, tangle(rand.New(rand.NewPCG(1, 1)), 45)...)
	v.spare = make(chan struct{}, 3)
	n, calls := len(ts), 0
	_, err := v.Final(Change{Base: ts[0], Tree: ts[n-3]}, func() ([]Change, error) {
		calls++
		if used := len(v.spare); used != 0 {
			t.Errorf("%d helpers are busy when the steps are read", used)
		}
		return []Change{{Base: ts[0], Tree: ts[n-3]}}, nil
	}, ts[n-2], ts[n-1])
	if err != nil || calls != 1 {
		t.Errorf("steps read %d times, error %v", calls, err)
	}
}

func TestErrorsWithTheStepsStopTheCheck(t *testing.T) {
	t.Parallel()
	v, ts := verifier(t, tangle(rand.New(rand.NewPCG(1, 1)), 45)...)
	v.spare = make(chan struct{}, 3)
	n, broken := len(ts), errors.New("no steps")
	fork := Change{Base: ts[0], Tree: ts[n-3]}
	missing := strings.Repeat("1", len(ts[0]))
	for _, steps := range []func() ([]Change, error){
		func() ([]Change, error) { return nil, broken },
		func() ([]Change, error) { return []Change{fork, {Base: ts[0], Tree: missing}}, nil },
	} {
		if cs, err := v.Final(fork, steps, ts[n-2], ts[n-1]); err == nil {
			t.Errorf("no error, but %d checks", len(cs))
		}
	}
	if _, err := v.Final(fork, nil, ts[n-2], ts[n-1]); err != nil {
		t.Errorf("a later check fails too: %v", err)
	}
}

func TestEachCallsEveryIndexOnce(t *testing.T) {
	t.Parallel()
	for _, spare := range []chan struct{}{nil, make(chan struct{}), make(chan struct{}, 3)} {
		v := &Verifier{spare: spare}
		for _, n := range []int{0, 1, 2, 5, 100} {
			seen := make([]atomic.Int32, n)
			v.each(n, 2, func(i int) {
				seen[i].Add(1)
				v.each(3, 1, func(int) {})
			})
			for i := range seen {
				if got := seen[i].Load(); got != 1 {
					t.Errorf("%d of %d called %d times with room for %d", i, n, got, cap(spare))
				}
			}
			if len(spare) != 0 {
				t.Errorf("%d helpers left over", len(spare))
			}
		}
	}
}

// Readers at the same time each get whole answers from a process of their
// own, and Close ends all of those.
func TestObjectsServeSeveralReaders(t *testing.T) {
	t.Parallel()
	files := map[string]string{}
	for i := range 40 {
		files[fmt.Sprint("f", i)] = numbered(fmt.Sprint("file ", i), 50+300*i)
	}
	g, ts := trees(t, files)
	o, err := openObjects(g)
	if err != nil {
		t.Fatal(err)
	}
	paths := slices.Sorted(maps.Keys(files))
	es, err := entries(g, ts[0], paths)
	if err != nil {
		t.Fatal(err)
	}
	const readers = 4
	var wg sync.WaitGroup
	for k := range readers {
		wg.Go(func() {
			for i := range es {
				i = (i + 7*k) % len(es)
				if data, err := o.content(es[i]); err != nil || string(data) != files[paths[i]] {
					t.Errorf("%s: wrong content, error %v", paths[i], err)
				}
			}
		})
	}
	wg.Wait()
	all := slices.Clone(o.idle)
	if len(all) == 0 || len(all) > readers {
		t.Errorf("%d processes for %d readers", len(all), readers)
	}
	if err := o.close(); err != nil {
		t.Error(err)
	}
	for _, r := range all {
		if _, err := r.batch.In.Write([]byte("x\n")); err == nil {
			t.Error("a process still takes requests after close")
		}
	}
}

func TestCacheCountsAnAnswerOnce(t *testing.T) {
	t.Parallel()
	c := newCache[int, int](10 << 10)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 10 {
				c.put(i, i, 100)
				if got, ok := c.get(i); !ok || got != i {
					t.Errorf("get(%d) = %d, %v", i, got, ok)
				}
			}
		})
	}
	wg.Wait()
	if want := 10 * (100 + 256); c.used != want {
		t.Errorf("counts %d bytes, want %d", c.used, want)
	}
}

func TestObjectsDiscardBrokenReader(t *testing.T) {
	t.Parallel()
	g, ts := trees(t, map[string]string{"a.txt": "hello\n"})
	o, err := openObjects(g)
	if err != nil {
		t.Fatal(err)
	}
	defer o.close()
	es, err := entries(g, ts[0], []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	// Missing OID returns an error and must close/discard the reader instead of poisoning idle.
	if _, err := o.content(entry{mode: "100644", oid: strings.Repeat("0", 40)}); err == nil {
		t.Fatal("expected error for missing blob")
	}
	got, err := o.content(es[0])
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("subsequent content read failed after error: %q, %v", got, err)
	}
}

func TestVerifierCloseIdempotent(t *testing.T) {
	t.Parallel()
	g, ts := trees(t,
		map[string]string{"a.txt": "one\n"},
		map[string]string{"a.txt": "two\n"},
	)
	v, err := Open(g)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[0], ts[1]); err != nil {
		t.Fatal(err)
	}
	if err := v.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := v.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
