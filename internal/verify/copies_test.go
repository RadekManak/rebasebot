package verify

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Between two lines that every version holds once, a resolution is judged
// by how many copies of each line it has. A digit stands for a line of its
// own and a letter for a line that repeats.
func TestCopiesAreCountedBetweenLinesThatDoNotRepeat(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base, fork, upstream, result string
		want                         string
	}{
		"both edits":                            {"1a2a3", "1a2a3b", "1ab2a3", "1ab2a3b", ""},
		"unchanged line dropped":                {"1a2a3", "1a2a4a3", "1a2a3", "12a4a3", "dropped a"},
		"unchanged line dropped, both added":    {"1a2a3", "14a2a3", "1a2a35a", "14a235a", "dropped a"},
		"upstream's line dropped":               {"1a2a3", "14a2a3", "1a2a5a3", "14a2a53", "lost a"},
		"fork's line dropped":                   {"1a2a3", "1a4a2a3", "1a2ab3", "1a42ab3", "lost-addition a"},
		"half of the fork's deletion back":      {"14a2a3", "12a3", "145a2a3", "15a2a3", "lost-deletion a"},
		"half of upstream's deletion back":      {"14a2a3", "14a52a3", "12a3", "1a52a3", "resurrected a"},
		"fork moved it elsewhere":               {"1a23a4", "123a4a", "1a23a45", "1a23a4a5", "lost-deletion a"},
		"same deletion":                         {"14a2a3", "12a3", "12a3a", "12a3a", ""},
		"same addition once":                    {"123", "14a23", "14a23a", "14a23a", ""},
		"same addition twice":                   {"123", "14a23", "14a23a", "14a14a23a", ""},
		"different blocks at one place":         {"123", "14a23", "15a23", "14a5a23", ""},
		"different blocks, one line missing":    {"123a", "14a23a", "15a23a", "14a523a", "lost-addition a"},
		"different blocks in the other order":   {"123", "14a23", "15a23", "15a4a23", ""},
		"deletion followed upstream's move":     {"14a5a23", "14a523", "1234a5a", "1234a5", ""},
		"resolution moved a line":               {"1a2a3", "1a2a34", "1a2a35", "12aa345", ""},
		"resolution wrote one more of its own":  {"1a2a3", "1a2a34", "1a2a35", "1a2aa345", ""},
		"unique lines whose order differs":      {"1a2a3a4", "1a3a2a4", "1a2a3a45", "1a3a2a45", ""},
		"deleted copy restored beside its twin": {"1aa2a3", "1a2a3", "1aa2a35", "1aa2a35", "lost-deletion a"},
	} {
		split := func(s string) []string { return strings.Split(s, "") }
		mode := entry{mode: "100644"}
		q := &quad{e: [4]entry{mode, mode, mode, mode}, b: split(tc.base), c: split(tc.fork), p: split(tc.upstream), r: split(tc.result)}
		var got []string
		for _, check := range []string{CheckUpstream, CheckIntent} {
			for _, c := range miscounted("f", check, q, nil, false) {
				if c.Result != report.Flag || c.Path != "f" || c.Name != check {
					t.Errorf("%s: %+v", name, c)
				}
				got = append(got, c.Kind+" "+strings.Join(c.Lines, " "))
			}
		}
		if s := strings.Join(got, ", "); s != tc.want {
			t.Errorf("%s: found %q, want %q", name, s, tc.want)
		}
	}
}

// Git's union driver writes a line between two conflicts once with each
// side. A person who repeats a line in a resolution chose to.
func TestCopiesThatOnlyTheUnionDriverMakes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ base, fork, upstream, result, want string }{
		"a line between two conflicts":     {"1am5b2", "1cm5d2", "1em5f2", "1em5fcm5d2", "upstream-preserved repeated 5 m"},
		"a line that both sides added":     {"12", "1cmd2", "1emf2", "1emfcmd2", ""},
		"a line that each side added once": {"1a2", "1a3a2", "1a4a2", "1a4a3a2", ""},
		"a line that one side deleted":     {"1ab2", "1c2", "1eb2", "1ebcb2", "intent-preserved lost-deletion b b"},
	} {
		split := func(s string) []string { return strings.Split(s, "") }
		mode := entry{mode: "100644"}
		q := &quad{e: [4]entry{mode, mode, mode, mode}, b: split(tc.base), c: split(tc.fork), p: split(tc.upstream), r: split(tc.result)}
		var got []string
		for _, check := range []string{CheckUpstream, CheckIntent} {
			for _, c := range miscounted("f", check, q, nil, true) {
				got = append(got, c.Name+" "+c.Kind+" "+strings.Join(c.Lines, " "))
			}
		}
		if s := strings.Join(got, ", "); s != tc.want {
			t.Errorf("%s: found %q, want %q", name, s, tc.want)
		}
	}
}

// Lines the other checks named are not named again.
func TestCopiesLeaveOutWhatIsNamed(t *testing.T) {
	t.Parallel()
	split := func(s string) []string { return strings.Split(s, "") }
	q := &quad{b: split("1a2a3"), c: split("1a2a4a3"), p: split("1a2a3"), r: split("12a4a3")}
	if got := miscounted("f", CheckUpstream, q, []report.Check{{Name: CheckUpstream, Lines: []string{"a"}}}, false); len(got) != 0 {
		t.Errorf("named twice: %+v", got)
	}
	got := miscounted("f", CheckUpstream, q, nil, false)
	if len(got) != 1 || got[0].Line != 2 || !strings.Contains(got[0].Evidence, `between line 1 "1" and line 2 "2"`) {
		t.Errorf("the finding does not say where: %+v", got)
	}
}

// Both sides added a block that ends in a, and a finding names upstream's
// as lost, so the missing a is part of it. A second one is not.
func TestCopiesLeaveOutTheRestOfANamedBlock(t *testing.T) {
	t.Parallel()
	split := func(s string) []string { return strings.Split(s, "") }
	lost := []report.Check{{Name: CheckUpstream, Kind: "lost", Lines: []string{"5"}}}
	for result, want := range map[string]int{"14a2a3": 0, "142a3": 1} {
		q := &quad{b: split("12a3"), c: split("14a2a3"), p: split("15a2a3"), r: split(result)}
		got := miscounted("f", CheckIntent, q, lost, false)
		n := 0
		for _, c := range got {
			n += len(c.Lines)
		}
		if n != want {
			t.Errorf("%s: %d lines named, want %d: %+v", result, n, want, got)
		}
	}
}

// Git merged the file without a conflict, so its own result decides, and
// only a path that the resolution changed is counted.
func TestCopiesAreCountedOnlyWhereAResolutionDecided(t *testing.T) {
	t.Parallel()
	b := map[string]string{"f.go": "1\na\n2\na\n3\n", "h.txt": "1\n2\n3\n"}
	c := map[string]string{"f.go": "1\na\n2\na\n4\na\n3\n", "h.txt": "1\ncarry\n3\n"}
	p := map[string]string{"f.go": "1\na\n2\na\n3\n", "h.txt": "1\nupstream\n3\n"}
	for body, want := range map[string][]string{c["f.go"]: nil, "1\n2\na\n4\na\n3\n": {"upstream-preserved dropped f.go"}} {
		r := map[string]string{"f.go": body, "h.txt": "1\nupstream\ncarry\n3\n"}
		if got := flagsOn(carry(t, b, c, p, r), "f.go"); !slices.Equal(got, want) {
			t.Errorf("%q: flags %v, want %v", body, got, want)
		}
	}
}
