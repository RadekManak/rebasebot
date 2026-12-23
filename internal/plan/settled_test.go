package plan

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// saysSettled writes each of found as "who path what", where who has the
// letters of the parents a and b, or m for the merge.
func saysSettled(found []Settled, a, b string) (out []string) {
	for _, s := range found {
		who := ""
		for _, p := range s.Parents {
			who += map[string]string{a: "a", b: "b"}[p]
		}
		what := s.What
		if what == "" {
			what = map[bool]string{false: "+", true: "-"}[s.Back] + s.Line
		}
		if s.Clean {
			what += " (clean)"
		}
		if who == "" {
			who = "m"
		}
		out = append(out, who+" "+s.Path+" "+what)
	}
	return out
}

// A merge has lost what one side changed when Git's own merge has it, or
// when both sides changed the place and it is not in what a person wrote.
func TestFindSettledNamesWhatEachSideLost(t *testing.T) {
	t.Parallel()
	const ten = "1 2 3 4 5 6 7 8 9 10 11 12"
	f := func(words string) tree { return tree{"f": text(words)} }
	for name, c := range map[string]struct {
		base, a, b, merge tree
		want              []string
	}{
		"Git's own merge": {f(ten), f("x 1 2 3 4 5 6 7 8 9 10 11 12"), f("1 2 3 4 5 6 7 8 9 10 11 12 y"), f("x 1 2 3 4 5 6 7 8 9 10 11 12 y"), nil},
		"both sides kept": {f(ten), f("1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 11 12"), f("1 2 3 b a 5 6 7 8 9 10 11 12"), nil},
		"one side of the conflict": {f(ten), f("1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 b2 12"), f("1 2 3 a 5 6 7 8 9 10 b2 12"),
			[]string{"b f +b"}},
		"one side of the file": {f(ten), f("1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 b2 12"), f("1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b f -11 (clean)", "b f +b2 (clean)", "b f +b"}},
		"a removed line came back": {f(ten), f("1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 12"), f("1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b f -11 (clean)", "b f +b"}},
		"a second copy of a line": {f(ten), f("1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 11 5 12"), f("1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b f +5 (clean)", "b f +b"}},
		"one of two copies removed": {f("5 " + ten), f("5 1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 11 12"), f("5 1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b f -5 (clean)", "b f +b"}},
		"a removed line that the other side moved": {f(ten), f("1 2 a 5 6 7 8 9 10 11 12"), f("1 2 5 6 7 8 9 3 4 10 11 12"), f("1 2 5 6 7 8 9 3 4 10 11 12"),
			[]string{"a f -3", "a f -4", "a f +a"}},
		"both sides": {f(ten), f("a1 1 2 3 a 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 b2 12"), f("1 2 3 m 5 6 7 8 9 10 11 12"),
			[]string{"b f -11 (clean)", "a f +a1 (clean)", "b f +b2 (clean)", "a f +a", "b f +b", "m f +m"}},
		"both added the line": {f(ten), f("1 2 3 a z 5 6 7 8 9 10 11 12"), f("1 2 3 b z 5 6 7 8 9 10 11 12"), f("1 2 3 a b 5 6 7 8 9 10 11 12"),
			[]string{"ab f +z"}},
		"one copy of what both added": {f(ten), f("1 2 3 a z 5 6 7 8 9 10 11 12"), f("1 2 3 b z 5 6 7 8 9 10 11 12"), f("1 2 3 a b z 5 6 7 8 9 10 11 12"), nil},
		"a change of its own":         {f(ten), f("x " + ten), f(ten + " y"), f("x 1 2 3 5 6 7 8 9 10 11 12 y m"), []string{"m f -4", "m f +m"}},
		"a file of its own":           {f(ten), f("x " + ten), f(ten + " y"), tree{"f": text("x " + ten + " y"), "g": "g\n"}, []string{"m g the file, which no side has"}},
		"a file is gone":              {f(ten), f("x " + ten), f(ten + " y"), tree{"g": "g\n"}, []string{"a f +x (clean)", "b f +y (clean)", "m f no such file, though both sides have it", "m g the file, which no side has"}},
		"a new file is gone": {f(ten), tree{"f": text("1 2 3 a 5 6 7 8 9 10 11 12")}, tree{"f": text("1 2 3 b 5 6 7 8 9 10 11 12"), "new": "n\n"}, f("1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b new +n (clean)", "b f +b"}},
		"a removed file is back":        {tree{"f": text(ten), "g": "g\n"}, f("1 2 3 a 5 6 7 8 9 10 11 12"), tree{"f": text("1 2 3 b 5 6 7 8 9 10 11 12"), "g": "g\n"}, tree{"f": text("1 2 3 b 5 6 7 8 9 10 11 12"), "g": "g\n"}, []string{"a g the removal of the file (clean)", "a f +a"}},
		"the removal of a changed file": {f(ten), tree{"g": "g\n"}, f("1 2 3 b 5 6 7 8 9 10 11 12"), tree{"g": "g\n"}, []string{"b f +b"}},
		"a changed file that a side removed": {f(ten), tree{"g": "g\n"}, f("1 2 3 b 5 6 7 8 9 10 11 12"), tree{"f": text("1 2 3 b 5 6 7 8 9 10 11 12"), "g": "g\n"},
			[]string{"a f the removal of the file"}},
		"a line in the renamed file": {f(ten), tree{"g": text("1 2 3 a 5 6 7 8 9 10 11 12")}, f("1 2 3 b 5 6 7 8 9 10 b2 12"), tree{"g": text("1 2 3 a 5 6 7 8 9 10 11 12")},
			[]string{"b g -11 (clean)", "b g +b2 (clean)", "b g +b"}},
		"the new name": {f(ten), tree{"g": text("1 2 3 a 5 6 7 8 9 10 11 12")}, f("1 2 3 b 5 6 7 8 9 10 11 12"), f("1 2 3 b 5 6 7 8 9 10 11 12"),
			[]string{"a f the name g", "a f +a"}},
		"both names": {f(ten), tree{"g": text("1 2 3 a 5 6 7 8 9 10 11 12")}, f("1 2 3 b 5 6 7 8 9 10 11 12"), tree{"f": text("1 2 3 b 5 6 7 8 9 10 11 12"), "g": text("1 2 3 a 5 6 7 8 9 10 11 12")},
			[]string{"a f its move to g, since the merge has both files", "b g +b"}},
		"the mode": {f(ten), f("1 2 3 a 5 6 7 8 9 10 11 12"), tree{"f*": text("1 2 3 b 5 6 7 8 9 10 11 12")}, f("1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b f the mode 100755", "b f +b"}},
		"no text":      {tree{"f": "\x00"}, tree{"f": "\x00a"}, tree{"f": "\x00b"}, tree{"f": "\x00a"}, []string{"b f its version of the file"}},
		"only spacing": {tree{"f": "if a:\n  b\n"}, tree{"f": "if a:\n    b\n"}, tree{"f": "if a:\n\tb\n"}, tree{"f": "if a:\n\tb\n"}, []string{"a f a change of only spacing or punctuation"}},
		"spacing beside a line": {tree{"f": "1\n2\n3\n4\n5\n"}, tree{"f": "1\na\n3\n4\r\n5\r\n"}, tree{"f": "1\nb\n3\n4\n5\n"}, tree{"f": "1\nb\n3\n4\n5\n"},
			[]string{"a f a change of only spacing or punctuation (clean)", "a f +a"}},
		"other spacing of a lost line": {tree{"f": "1\n2 {\n}\n3\n"}, tree{"f": "1\na {\n}\n}\n3\n"}, tree{"f": "1\nb {\n}\n3\n"}, tree{"f": "1\nb {\n}\n3\n"},
			[]string{"a f +a {"}},
		"marker text": {f("======= " + ten), f("======= 1 2 3 a 5 6 7 8 9 10 11 12"), f("======= 1 2 3 b 5 6 7 8 9 10 b2 12"), f("======= 1 2 3 a 5 6 7 8 9 10 11 12"),
			[]string{"b f -11 (clean)", "b f +b2 (clean)", "b f +b"}},
		"a file where a side has a directory": {tree{"d/f": "f\n"}, tree{"d/f": "f\n", "d/a": "a\n"}, tree{"d": "b\n"}, tree{"d/a": "a\n"}, []string{"b d +b"}},
		"no common history":                   {nil, f("a"), f("b"), f("a"), []string{"b f +b"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			var base []string
			if c.base != nil {
				base = append(base, commitTree(t, g, run, c.base))
			}
			a, b := commitTree(t, g, run, c.a, base...), commitTree(t, g, run, c.b, base...)
			m := commitTree(t, g, run, c.merge, a, b)
			found, rebuilt, err := FindSettled(g, report.Carry{SHA: m, Kind: report.KindFolded, Tree: m}, policy.Policy{})
			if err != nil || rebuilt != 0 {
				t.Fatalf("%d %v", rebuilt, err)
			}
			if got := saysSettled(found, a, b); !slices.Equal(got, c.want) {
				t.Errorf("settled\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			for _, s := range found {
				if s.Merge != m {
					t.Errorf("%+v is not of merge %s", s, m)
				}
			}
		})
	}
}

// A folded carry can hold merges that were made before its own. What one of
// those lost is named with that merge, unless a later one put it back.
func TestFindSettledReadsTheMergesInAFold(t *testing.T) {
	t.Parallel()
	const ten = "1 2 3 4 5 6 7 8 9 10 11 12"
	g, run := scratch(t)
	f := func(words string) tree { return tree{"f": text(words)} }
	base := commitTree(t, g, run, f(ten))
	a, b := commitTree(t, g, run, f("1 2 3 a 5 6 7 8 9 10 a2 12"), base), commitTree(t, g, run, f("1 2 3 b 5 6 7 8 9 10 11 12"), base)
	inner := commitTree(t, g, run, f("1 2 3 b 5 6 7 8 9 10 11 12"), a, b)
	c := commitTree(t, g, run, f("1 2 3 c 5 6 7 8 9 10 11 12"), base)
	for name, x := range map[string]struct {
		outer string
		want  []string
	}{
		"both lost":        {"1 2 3 c 5 6 7 8 9 10 11 12", []string{"a f -11 (clean)", "a f +a2 (clean)", "a f +a", "b f +b"}},
		"a line is back":   {"1 2 3 c 5 6 7 8 9 10 a2 12", []string{"a f +a", "b f +b", "m f -11", "m f +a2"}},
		"nothing is lost":  {"1 2 3 a b c 5 6 7 8 9 10 a2 12", []string{"m f -11", "m f +a", "m f +a2"}},
		"only the inner's": {"1 2 3 b c 5 6 7 8 9 10 11 12", []string{"a f -11 (clean)", "a f +a2 (clean)", "a f +a"}},
	} {
		m := commitTree(t, g, run, f(x.outer), inner, c)
		found, _, err := FindSettled(g, report.Carry{SHA: m, Kind: report.KindFolded, Tree: m, Folds: []report.Carry{
			{SHA: a, Kind: report.KindCommit}, {SHA: inner, Kind: report.KindRecovered}, {SHA: m, Kind: report.KindRecovered},
		}}, policy.Policy{})
		if err != nil {
			t.Fatal(err)
		}
		for i, s := range found {
			if s.Merge == m && slices.Equal(s.Parents, []string{inner}) {
				found[i].Parents = []string{b}
			}
		}
		if got := saysSettled(found, a, b); !slices.Equal(got, x.want) {
			t.Errorf("%s: settled\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(x.want, "\n"))
		}
	}
}

// Git leaves the first side's version of a binary file in a conflict. A merge
// that takes it has no change of its own to fold, and still loses the other's.
func TestFindSettledReadsMergesThatAreNotInTheFold(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	f := func(bin, words string) tree { return tree{"b": "\x00" + bin, "f": text(words)} }
	base := commitTree(t, g, run, f("0", "1 2 3"))
	a, b := commitTree(t, g, run, f("a", "1 2 3"), base), commitTree(t, g, run, f("b", "1 2 3"), base)
	first := commitTree(t, g, run, f("a", "1 2 3"), a, b)
	left, right := commitTree(t, g, run, f("a", "x 2 3"), first), commitTree(t, g, run, f("0", "y 2 3"), base)
	outer := commitTree(t, g, run, f("a", "x 2 3"), left, right)
	c := report.Carry{SHA: outer, Kind: report.KindFolded, Tree: outer, Folds: []report.Carry{{SHA: b, Kind: report.KindCommit}, {SHA: right, Kind: report.KindCommit}}}
	found, _, err := FindSettled(g, c, policy.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := saysSettled(found, right, b), []string{"b b its version of the file", "a f +y"}; !slices.Equal(got, want) {
		t.Errorf("settled %q, want %q", got, want)
	}
}

// Files that regenerate writes are counted and not compared, and two sides
// that merged each other are compared with what Git makes of their bases.
func TestFindSettledOfGeneratedFilesAndCrossedMerges(t *testing.T) {
	t.Parallel()
	const ten = "1 2 3 4 5 6 7 8 9 10 11 12"
	pol, err := policy.Parse([]byte("rules:\n  - {paths: ['gen/**'], as: generated}\nregenerate:\n  run: make\n  outputs: ['gen/**']\n"))
	if err != nil {
		t.Fatal(err)
	}
	g, run := scratch(t)
	f := func(words, gen string) tree { return tree{"f": text(words), "gen/g": gen + "\n"} }
	base := commitTree(t, g, run, f(ten, "0"))
	a1, b1 := commitTree(t, g, run, f("a "+ten, "0"), base), commitTree(t, g, run, f(ten+" b", "0"), base)
	a2, b2 := commitTree(t, g, run, f("a "+ten+" b", "0"), a1, b1), commitTree(t, g, run, f("a "+ten+" b", "0"), b1, a1)
	a, b := commitTree(t, g, run, f("a 1 2 3 a3 5 6 7 8 9 10 11 12 b", "a"), a2), commitTree(t, g, run, f("a 1 2 3 b3 5 6 7 8 9 10 11 12 b", "b"), b2)
	m := commitTree(t, g, run, f("a 1 2 3 a3 5 6 7 8 9 10 11 12 b", "a"), a, b)
	found, rebuilt, err := FindSettled(g, report.Carry{SHA: m, Kind: report.KindFolded, Tree: m}, pol)
	if err != nil || rebuilt != 1 {
		t.Fatalf("%d %v", rebuilt, err)
	}
	if got := saysSettled(found, a, b); !slices.Equal(got, []string{"b f +b3"}) {
		t.Errorf("settled %q", got)
	}
}
