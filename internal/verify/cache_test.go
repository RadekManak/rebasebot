package verify

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// The long-lived process must answer as a run of its own does, also after a
// merge that it cannot do, which ends it.
func TestMergeAnswersAsASingleRunDoes(t *testing.T) {
	t.Parallel()
	v, ts := verifier(t,
		map[string]string{"f": "a\nb\nc\n", "g": "x\n"},
		map[string]string{"f": "a\nours\nc\n", "g": "x\n"},
		map[string]string{"f": "a\ntheirs\nc\n", "g": "y\n"},
		map[string]string{"f": "a\nb\nc\n", "g": "y\n", "new\nline": "z\n"},
		map[string]string{"f/dir": "a\n", "g": "ours\n"},
		map[string]string{},
	)
	missing := strings.Repeat("1", len(ts[0]))
	revs := append(ts, missing)
	for _, base := range revs {
		for _, ours := range revs {
			for _, theirs := range revs {
				tree, clean, paths, err := v.merge(base, ours, theirs)
				wantTree, wantClean, wantPaths, wantErr := gitMerge(v.g, base, ours, theirs)
				if tree != wantTree || clean != wantClean || !reflect.DeepEqual(paths, wantPaths) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
					t.Errorf("merge(%s, %s, %s) = %s %v %q %v, want %s %v %q %v", base, ours, theirs,
						tree, clean, paths, err, wantTree, wantClean, wantPaths, wantErr)
				}
			}
		}
	}
}

// Upstream drops the paths it is not asked about from its listing, which
// later checks of the same trees need whole.
func TestAnswersDoNotDependOnEarlierChecks(t *testing.T) {
	t.Parallel()
	v, ts := verifier(t,
		map[string]string{"a": "1\n2\n3\n", "b": "1\n2\n3\n"},
		map[string]string{"a": "1\n2\n3\nfork\n", "b": "1\n2\n3\nfork\n"},
		map[string]string{"a": "1\nup\n2\n3\n", "b": "1\nup\n2\n3\n"},
		map[string]string{"a": "1\n2\n3\nfork\n", "b": "1\n2\n3\n"},
	)
	fork := Change{Base: ts[0], Tree: ts[1]}
	final := func(v *Verifier) []report.Check {
		cs, err := v.Final(fork, nil, ts[2], ts[3])
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	first, err := Open(v.g)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	want := final(first)
	if _, err := v.Upstream(fork, nil, ts[2], ts[3], []string{"b"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := final(v); !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}

// A path's marker size counts although only files with a line that may be a
// marker are looked up.
func TestShortMarkersOfAConfiguredSizeAreFound(t *testing.T) {
	t.Parallel()
	conflict := "<<<< ours\na\n====\nb\n>>>> theirs\n"
	v, ts := verifier(t,
		map[string]string{".gitattributes": "*.short conflict-marker-size=4\n", "f.short": "a\n", "f.txt": "a\n"},
		map[string]string{".gitattributes": "*.short conflict-marker-size=4\n", "f.short": "b\n", "f.txt": "b\n"},
		map[string]string{".gitattributes": "*.short conflict-marker-size=4\n", "f.short": conflict, "f.txt": conflict},
	)
	v.g.AttrSource = ts[0]
	cs, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[0], ts[2])
	if err != nil {
		t.Fatal(err)
	}
	var marked []string
	for _, c := range cs {
		if c.Name == CheckMarkers && c.Result == report.Fail {
			marked = append(marked, c.Path)
		}
	}
	if !slices.Equal(marked, []string{"f.short"}) {
		t.Errorf("markers found in %q, want only f.short", marked)
	}
}

func TestCacheStaysWithinItsLimit(t *testing.T) {
	t.Parallel()
	c := newCache[int, int](10 << 10)
	for i := range 1000 {
		c.put(i, i, 100)
		if got, ok := c.get(i); !ok || got != i {
			t.Fatalf("get(%d) = %d, %v", i, got, ok)
		}
		if c.used > c.limit || len(c.kept) > 10<<10/100 {
			t.Fatalf("holds %d answers of %d bytes", len(c.kept), c.used)
		}
	}
	c.put(-1, 0, 20<<10)
	if _, ok := c.get(-1); ok || len(c.kept) == 0 {
		t.Error("an answer over the limit is kept, or drops the others")
	}
}
