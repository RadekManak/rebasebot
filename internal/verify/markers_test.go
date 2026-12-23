package verify

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

const (
	// sample is marker text that a fork keeps on purpose.
	sample = "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic\n"
	// clash is what a replay writes for a conflict.
	clash = "<<<<<<< upstream main (0123456789ab)\nup\n||||||| parent of 89abcdef0123\nline 9\n=======\nfork\n>>>>>>> 89abcdef0123 a carry\n"
	// lookalike is a conflict whose markers read like sample's.
	lookalike = "<<<<<<< HEAD\nup\n=======\nfork\n>>>>>>> topic\n"
)

// tenWith puts text into ten lines after line n.
func tenWith(n int, text string) string {
	ls := strings.SplitAfter(numbered("line", 10), "\n")
	return strings.Join(slices.Insert(ls, n, text), "")
}

func crlf(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

func markerFails(checks []report.Check) []string {
	var out []string
	for _, c := range checks {
		if c.Name == CheckMarkers && c.Result == report.Fail {
			out = append(out, c.Path)
		}
	}
	return out
}

// A fork may keep text that looks like conflict markers, where its own
// carry adds it.
func TestMarkerTextOfTheCarryPasses(t *testing.T) {
	t.Parallel()
	const f = "f.txt"
	plain := numbered("line", 10)
	edited := strings.Replace(plain, "line 9", "up", 1)
	type tree = map[string]string
	long := numbered("text", 30)
	for name, tc := range map[string]struct{ base, carry, parent, result tree }{
		"in a new file":                          {tree{"a": "a\n"}, tree{"a": "a\n", f: sample}, tree{"a": "b\n"}, tree{"a": "b\n", f: sample}},
		"beside upstream's edit":                 {tree{f: plain}, tree{f: tenWith(3, sample)}, tree{f: edited}, tree{f: strings.Replace(tenWith(3, sample), "line 9", "up", 1)}},
		"in a file that upstream renamed":        {tree{f: long}, tree{f: long + sample}, tree{"new.txt": long}, tree{"new.txt": long + sample}},
		"in a file that the carry renamed":       {tree{f: long}, tree{"new.txt": long + sample}, tree{f: "up\n" + long}, tree{"new.txt": "up\n" + long + sample}},
		"that upstream took":                     {tree{f: plain}, tree{f: tenWith(3, sample)}, tree{f: tenWith(3, sample)}, tree{f: tenWith(3, sample)}},
		"that a resolution moved":                {tree{f: plain}, tree{f: tenWith(3, sample)}, tree{f: edited}, tree{f: tenWith(8, sample)}},
		"that a resolution edited inside":        {tree{f: plain}, tree{f: tenWith(3, sample)}, tree{f: edited}, tree{f: tenWith(3, strings.Replace(sample, "ours", "up", 1))}},
		"with other line endings":                {tree{f: plain}, tree{f: tenWith(3, sample)}, tree{f: edited}, tree{f: crlf(tenWith(3, sample))}},
		"in a file of CRLF lines":                {tree{f: crlf(plain)}, tree{f: crlf(tenWith(3, sample))}, tree{f: crlf(edited)}, tree{f: crlf(strings.Replace(tenWith(3, sample), "line 9", "up", 1))}},
		"twice":                                  {tree{f: plain}, tree{f: tenWith(3, sample) + sample}, tree{f: edited}, tree{f: tenWith(3, sample) + sample}},
		"beside upstream's own":                  {tree{f: tenWith(6, sample)}, tree{f: tenWith(6, sample) + sample}, tree{f: "up\n" + tenWith(6, sample)}, tree{f: "up\n" + tenWith(6, sample) + sample}},
		"with one marker, above a heading":       {tree{f: plain}, tree{f: tenWith(3, "<<<<<<< HEAD\n")}, tree{f: tenWith(8, "Title\n=======\n")}, tree{f: strings.Replace(tenWith(8, "Title\n=======\n"), "line 3", "<<<<<<< HEAD\nline 3", 1)}},
		"as a new label of upstream's text":      {tree{f: tenWith(3, sample)}, tree{f: strings.Replace(tenWith(3, sample), "HEAD", "mine", 1)}, tree{f: "up\n" + tenWith(3, sample)}, tree{f: "up\n" + strings.Replace(tenWith(3, sample), "HEAD", "mine", 1)}},
		"cut short by the carry":                 {tree{f: sample + plain}, tree{f: "theirs\n>>>>>>> topic\n" + plain}, tree{f: sample + edited + sample}, tree{f: "theirs\n>>>>>>> topic\n" + edited + sample}},
		"cut short beside a resolved conflict":   {tree{f: sample + plain}, tree{f: "theirs\n>>>>>>> topic\n" + strings.Replace(plain, "line 9", "fork", 1)}, tree{f: sample + edited}, tree{f: "theirs\n>>>>>>> topic\n" + strings.Replace(plain, "line 9", "up and fork", 1)}},
		"as a separator in upstream's sample":    {tree{f: sample + plain}, tree{f: strings.Replace(sample, "ours\n", "ours\n=======\n", 1) + plain}, tree{f: sample + edited}, tree{f: strings.Replace(sample, "ours\n", "ours\n=======\n", 1) + edited}},
		"that Git merges into upstream's":        {tree{f: sample + plain}, tree{f: "<<<<<<< HEAD\nours\n" + plain}, tree{f: sample + edited + sample}, tree{f: "<<<<<<< HEAD\nours\n" + edited + sample}},
		"when both sides edit upstream's sample": {tree{f: sample + plain}, tree{f: strings.Replace(sample, "ours", "fork", 1) + plain}, tree{f: strings.Replace(sample, "theirs", "up", 1) + plain}, tree{f: strings.Replace(strings.Replace(sample, "ours", "fork", 1), "theirs", "up", 1) + plain}},
	} {
		checks := carry(t, tc.base, tc.carry, tc.parent, tc.result)
		if got := markerFails(checks); len(got) != 0 {
			t.Errorf("%s: fails on %v: %+v", name, got, checks[0])
		}
	}
}

// What a replay or a resolver leaves is a conflict wherever it stands, also
// where the carry adds marker text and where both read the same.
func TestConflictBesideMarkerTextFails(t *testing.T) {
	t.Parallel()
	const f = "f.txt"
	plain := numbered("line", 10)
	edited := strings.Replace(plain, "line 9", "up", 1)
	added := tenWith(3, sample)
	in := func(text, conflict string) string { return strings.Replace(text, "line 9\n", conflict, 1) }
	type tree = map[string]string
	for name, tc := range map[string]struct{ carry, parent, result tree }{
		"beside it":                                  {tree{f: added}, tree{f: edited}, tree{f: in(added, clash)}},
		"beside it, with the same labels":            {tree{f: added}, tree{f: edited}, tree{f: in(added, lookalike)}},
		"in its place":                               {tree{f: added}, tree{f: edited}, tree{f: in(plain, clash)}},
		"in its place, with the same labels":         {tree{f: added}, tree{f: edited}, tree{f: in(plain, lookalike)}},
		"around it":                                  {tree{f: added}, tree{f: edited}, tree{f: tenWith(3, "<<<<<<< upstream main (0123456789ab)\nup\n||||||| parent of 89abcdef0123\n=======\n"+sample+">>>>>>> 89abcdef0123 a carry\n")}},
		"beside it, where upstream has the text too": {tree{f: added}, tree{f: tenWith(3, sample)}, tree{f: in(added, lookalike)}},
		"with only its last line left":               {tree{f: added}, tree{f: edited}, tree{f: in(added, "up\nfork\n>>>>>>> 89abcdef0123 a carry\n")}},
		"with only its first line left":              {tree{f: added}, tree{f: edited}, tree{f: in(added, "<<<<<<< HEAD\nup\nfork\n")}},
		"with a separator left inside it":            {tree{f: added}, tree{f: edited}, tree{f: strings.Replace(added, "ours\n", "up\n=======\nours\n", 1)}},
		"with one more copy of it":                   {tree{f: added}, tree{f: edited}, tree{f: added + sample}},
		"with a copy of its first line above it, where upstream has it too": {tree{f: added}, tree{f: added}, tree{f: strings.Replace(added, sample, "<<<<<<< HEAD\n"+sample, 1)}},
		"with a copy of its last line below it, where upstream has it too":  {tree{f: added}, tree{f: added}, tree{f: strings.Replace(added, sample, sample+">>>>>>> topic\n", 1)}},
		"over a line of it that both sides wrote":                           {tree{f: added}, tree{f: strings.Replace(added, "ours", "up", 1)}, tree{f: strings.Replace(added, "ours\n", "<<<<<<< HEAD\nup\n=======\nours\n>>>>>>> topic\n", 1)}},
		"above it, where upstream has it too":                               {tree{f: "<<<<<<< HEAD\n=======\n>>>>>>> topic\n" + plain}, tree{f: "up\n<<<<<<< HEAD\n=======\n>>>>>>> topic\n" + edited}, tree{f: "<<<<<<< HEAD\nup\n=======\n>>>>>>> topic\n<<<<<<< HEAD\n=======\n>>>>>>> topic\n" + edited}},
		"around two of it that both sides wrote":                            {tree{f: tenWith(3, "<<<<<<< HEAD\n=======\n>>>>>>> topic\n")}, tree{f: added}, tree{f: tenWith(3, "<<<<<<< HEAD\n"+sample+"=======\n>>>>>>> topic\n")}},
		"over all of it that both sides wrote":                              {tree{f: added}, tree{f: strings.NewReplacer("ours", "up 1", "theirs", "up 2").Replace(added)}, tree{f: strings.Replace(added, "ours\n=======\ntheirs\n", "<<<<<<< HEAD\nup 1\n=======\nours\n>>>>>>> topic\n=======\n<<<<<<< HEAD\nup 2\n=======\ntheirs\n>>>>>>> topic\n", 1)}},
		"in another file":                                                   {tree{f: added}, tree{f: plain, "g.txt": plain}, tree{f: added, "g.txt": plain + sample}},
		"in a file of CRLF lines":                                           {tree{f: added}, tree{f: edited}, tree{f: crlf(in(added, lookalike))}},
	} {
		base := tree{f: plain}
		if _, ok := tc.parent["g.txt"]; ok {
			base["g.txt"], tc.carry["g.txt"] = plain, plain
		}
		checks := carry(t, base, tc.carry, tc.parent, tc.result)
		if got := markerFails(checks); len(got) != 1 {
			t.Errorf("%s: fails on %v, want one path\n%s", name, got, checks[0].Evidence)
		}
	}

	// Where the carry's text was, the same labels pass for it, but the
	// text's own lines are gone.
	checks := carry(t, tree{f: plain}, tree{f: added}, tree{f: tenWith(3, "up\n")}, tree{f: tenWith(3, lookalike)})
	if !slices.ContainsFunc(checks, func(c report.Check) bool { return c.Open() && slices.Contains(c.Lines, "theirs") }) {
		t.Errorf("a conflict where the text was: nothing names the lost text: %+v", checks)
	}

	// Text of upstream's that upstream deleted is not the carry's, and
	// neither is a conflict that an earlier sync left.
	if got := markerFails(carry(t, tree{f: added}, tree{f: "fork\n" + added}, tree{f: plain}, tree{f: "fork\n" + added})); len(got) != 1 {
		t.Errorf("deleted by upstream: fails on %v, want one path", got)
	}
	if got := markerFails(carry(t, tree{f: added}, tree{f: plain}, tree{f: strings.Replace(added, "line 9", "up", 1)}, tree{f: in(plain, lookalike)})); len(got) != 1 {
		t.Errorf("a conflict where the carry deletes such text: fails on %v, want one path", got)
	}
	checks = carry(t, tree{f: plain}, tree{f: in(plain, clash)}, tree{f: "up\n" + plain}, tree{f: "up\n" + in(plain, clash)})
	if got := markerFails(checks); len(got) != 1 || !strings.Contains(checks[0].Evidence, "an earlier sync left the conflict unresolved") {
		t.Errorf("left by an earlier sync: fails on %v: %s", got, checks[0].Evidence)
	}
}

// A merge of files in which both sides keep marker text fails exactly when
// Git leaves a conflict in it, though the conflict's labels read like the
// text's, and when a single marker is left in a clean one. Where an edit cut
// a block short, only the conflicts are certain. MARKER_MERGES sets how many
// merges to try.
func TestGeneratedMarkerText(t *testing.T) {
	t.Parallel()
	merges := 400
	if n, err := strconv.Atoi(os.Getenv("MARKER_MERGES")); err == nil {
		merges = n
	}
	const workers = 4
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]int{}
	for w := range workers {
		dir := t.TempDir()
		wg.Go(func() {
			for seed := w; seed < merges; seed += workers {
				h := &markerHistory{rng: rand.New(rand.NewPCG(uint64(seed), 0))}
				b := h.body()
				p, c := h.edit(b), h.edit(b)
				if h.rng.IntN(5) == 0 {
					p = h.edit(c)
				}
				r, clean, err := h.merge(dir, p, b, c)
				if err != nil {
					t.Error(err)
					return
				}
				m := &markerText{size: 7, own: bag{}}
				m.own.join(m.adds(b, c))
				m.parent, m.before = tagged(p, 7), len(markerLines(p, 7))
				m.files = append(m.files, p)
				if clean && (h.cut || slices.Contains(nested(r, 7), true)) {
					continue // Git may run two blocks into one another.
				}
				kind := fmt.Sprintf("clean %t, own text %t, cut %t", clean, len(m.own) > 0, h.cut)
				bad := len(m.left(r)) > 0 == clean
				if clean && len(m.own) > 0 && !bad {
					stray := []string{"<<<<<<< HEAD", ">>>>>>> topic"}[h.rng.IntN(2)]
					r = slices.Insert(r, h.rng.IntN(len(r)+1), stray)
					kind, bad = "a stray marker", len(m.left(r)) == 0
				}
				mu.Lock()
				seen[kind]++
				mu.Unlock()
				if bad {
					show := func(ls []string) string { return "\n\t" + strings.Join(ls, "\n\t") }
					t.Errorf("seed %d, %s: wrong answer\nbase:%s\nparent:%s\ncarry:%s\nresult:%s", seed, kind, show(b), show(p), show(c), show(r))
				}
			}
		})
	}
	wg.Wait()
	t.Log(seen)
	if len(seen) < 6 {
		t.Errorf("only %v came up", seen)
	}
}

type markerHistory struct {
	rng *rand.Rand
	// cut is set once an edit deleted a line of a marker block.
	cut bool
}

func (h *markerHistory) word() string {
	return []string{"a", "b", "}", "", fmt.Sprint("line ", h.rng.IntN(1000)), fmt.Sprint("line ", h.rng.IntN(1000))}[h.rng.IntN(6)]
}

func (h *markerHistory) body() []string {
	var ls []string
	for range 6 + h.rng.IntN(10) {
		ls = append(ls, h.word())
	}
	if h.rng.IntN(3) == 0 {
		return h.edit(ls)
	}
	return ls
}

// edit adds and removes marker blocks, edits any line that is no marker, and
// now and then deletes one that is.
func (h *markerHistory) edit(ls []string) []string {
	ls = slices.Clone(ls)
	for range 1 + h.rng.IntN(3) {
		bs := blocks(ls, 7)
		i := h.rng.IntN(len(ls) + 1)
		in := slices.IndexFunc(bs, func(b [2]int) bool { return b[0] < i && i < b[1] })
		switch op := h.rng.IntN(6); {
		case op < 2:
			if in >= 0 {
				i = bs[in][1]
			}
			b := []string{"<<<<<<< HEAD", fmt.Sprint("line ", h.rng.IntN(1000))}
			for range h.rng.IntN(3) {
				b = append(b, h.word())
			}
			b = append(b, "=======")
			for range h.rng.IntN(3) {
				b = append(b, h.word())
			}
			ls = slices.Insert(ls, i, append(b, ">>>>>>> topic")...)
		case op == 2:
			ls = slices.Insert(ls, i, h.word())
		case op == 3 && in >= 0:
			ls = slices.Delete(ls, bs[in][0], bs[in][1])
		case i < len(ls) && op == 4:
			h.cut = h.cut || marker(ls[i], 7) != 0
			ls = slices.Delete(ls, i, i+1)
		case i < len(ls) && marker(ls[i], 7) == 0:
			ls[i] = h.word()
		}
	}
	return ls
}

func (h *markerHistory) merge(dir string, p, b, c []string) (r []string, clean bool, err error) {
	args := []string{"merge-file", "-p", []string{"-q", "--diff3", "--zdiff3"}[h.rng.IntN(3)], "-L", "HEAD", "-L", "base", "-L", "topic"}
	for i, ls := range [][]string{p, b, c} {
		f := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(f, []byte(strings.Join(ls, "\n")+"\n"), 0o644); err != nil {
			return nil, false, err
		}
		args = append(args, f)
	}
	out, err := exec.Command("git", args...).Output()
	var exit *exec.ExitError
	if clean = err == nil; errors.As(err, &exit) && exit.ExitCode() < 128 {
		err = nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"), clean, err
}

// Marker lengths are read from each line. A size near the integer limit
// matches nothing new, costs nothing, and leaves the default markers found.
func TestMarkerLinesWithHugeSize(t *testing.T) {
	huge := int(^uint(0) >> 1)
	ls := []string{"hi", "<<<", "===", "<<<<<<< ours", "x", "=======", "y", ">>>>>>> theirs", "<<<<<<<<"}
	if at := markerLines(ls, huge); !slices.Equal(at, []int{3, 5, 7}) {
		t.Fatalf("got markers at %v, want 3, 5 and 7", at)
	}
	if allocs := testing.AllocsPerRun(10, func() { marker(ls[1], huge) }); allocs != 0 {
		t.Fatalf("%v allocations, want none", allocs)
	}
	if at := markerLines([]string{"<<< a", "===", ">>>"}, 3); len(at) != 3 {
		t.Fatalf("size 3 block: markers at %v, want all three lines", at)
	}
}
