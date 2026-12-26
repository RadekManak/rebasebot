package verify

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// trees writes each file set as a tree object in a fresh bare repository.
func trees(t *testing.T, sets ...map[string]string) (git.Repo, []string) {
	t.Helper()
	g := git.Repo{Dir: t.TempDir()}
	run := func(env []string, stdin string, args ...string) string {
		out, err := g.RunEnv(env, []byte(stdin), args)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	run(nil, "", "init", "-q", "--bare")
	var ids []string
	oids := map[string]string{}
	for i, files := range sets {
		env := []string{"GIT_INDEX_FILE=" + filepath.Join(g.Dir, fmt.Sprintf("index%d", i))}
		var index strings.Builder
		for path, body := range files {
			if oids[body] == "" {
				oids[body] = run(nil, body, "hash-object", "-w", "--stdin")
			}
			fmt.Fprintf(&index, "100644 %s\t%s\x00", oids[body], path)
		}
		run(env, index.String(), "update-index", "-z", "--index-info")
		ids = append(ids, run(env, "", "write-tree"))
	}
	return g, ids
}

// verifier opens a verifier on a repository that holds each file set as a
// tree.
func verifier(t *testing.T, sets ...map[string]string) (*Verifier, []string) {
	t.Helper()
	g, ts := trees(t, sets...)
	v, err := Open(g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	return v, ts
}

func carry(t *testing.T, b, c, p, r map[string]string) []report.Check {
	t.Helper()
	v, ts := verifier(t, b, c, p, r)
	checks, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	return checks
}

func flagged(checks []report.Check) []string {
	var out []string
	for _, c := range checks {
		if c.Result != report.Pass {
			out = append(out, fmt.Sprintf("%s %s %s", c.Name, c.Kind, c.Path))
		}
	}
	return out
}

func numbered(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}
	return b.String()
}

func TestReplayThatRepeatsTheOriginalPasses(t *testing.T) {
	t.Parallel()
	vendored := numbered("vendored", 5000)
	b := map[string]string{"go.mod": "module x\n"}
	c := map[string]string{"go.mod": "module x\n", "vendor/a.go": vendored}
	p := map[string]string{"go.mod": "module x\n", "upstream.go": "new\n"}
	r := map[string]string{"go.mod": "module x\n", "upstream.go": "new\n", "vendor/a.go": vendored}
	if got := flagged(carry(t, b, c, p, r)); len(got) != 0 {
		t.Fatalf("flagged %v", got)
	}
}

// The carry never touched these files, so only the replay's listing names
// them. In up.txt the replay drops a line upstream added whose text also
// sits above it; in other.txt it drops a line upstream never changed.
func TestUpstreamLinesAreCheckedWhereUpstreamChangedThem(t *testing.T) {
	t.Parallel()
	b := map[string]string{"carry.txt": "one\n", "up.txt": "dup\na\nb\n", "other.txt": "k\nl\nm\n"}
	c := map[string]string{"carry.txt": "one\ntwo\n", "up.txt": "dup\na\nb\n", "other.txt": "k\nl\nm\n"}
	p := map[string]string{"carry.txt": "one\n", "up.txt": "dup\na\ndup\nb\n", "other.txt": "k\nl\nm\nn\n"}
	r := map[string]string{"carry.txt": "one\ntwo\n", "up.txt": "dup\na\nb\n", "other.txt": "k\nm\nn\n"}
	got := strings.Join(flagged(carry(t, b, c, p, r)), "\n")
	if !strings.Contains(got, "upstream-preserved lost up.txt") {
		t.Errorf("want a lost upstream line in up.txt, got\n%s", got)
	}
	if strings.Contains(got, "upstream-preserved lost other.txt") || !strings.Contains(got, "upstream-preserved dropped other.txt") {
		t.Errorf("other.txt lost a line neither side changed, got\n%s", got)
	}
}

// Upstream made the fork's change itself, so the final tree has it without
// any replayed edit and only the fork's listing names the file.
func TestFinalPassesWhenUpstreamMadeTheForksChange(t *testing.T) {
	t.Parallel()
	oldUp := map[string]string{"f.txt": "a\nb\n", "g.txt": "x\n"}
	dest := map[string]string{"f.txt": "a\ncarry\nb\n", "g.txt": "x\n"}
	newUp := map[string]string{"f.txt": "a\ncarry\nb\n", "g.txt": "y\n"}
	v, ts := verifier(t, oldUp, dest, newUp)
	checks, err := v.Final(Change{Base: ts[0], Tree: ts[1]}, nil, ts[2], ts[2])
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged(checks); len(got) != 0 {
		t.Fatalf("flagged %v", got)
	}
}

// The replay resolved the carry's conflict to upstream's side and kept
// its other edit, so only the original's listing names the conflicted file.
func TestCarryEditMissingFromTheReplayIsFlagged(t *testing.T) {
	t.Parallel()
	b := map[string]string{"f.txt": "a\nb\nc\n", "g.txt": "x\n"}
	c := map[string]string{"f.txt": "a\ncarry\nc\n", "g.txt": "x\ny\n"}
	p := map[string]string{"f.txt": "a\nupstream\nc\n", "g.txt": "x\n"}
	r := map[string]string{"f.txt": "a\nupstream\nc\n", "g.txt": "x\ny\n"}
	got := strings.Join(flagged(carry(t, b, c, p, r)), "\n")
	if !strings.Contains(got, "intent-preserved lost-addition f.txt") {
		t.Fatalf("want the dropped edit flagged, got\n%s", got)
	}
}

func flagsOn(checks []report.Check, path string) []string {
	return slices.DeleteFunc(flagged(checks), func(s string) bool { return !strings.HasSuffix(s, " "+path) })
}

// Moving one block past another reads as moving either, so a line that
// upstream deleted can look like the carry's own addition. The carry adds
// no copy of it, wherever the diffs place it.
func TestLineUpstreamDeletedAndTheCarryMovedIsFlagged(t *testing.T) {
	t.Parallel()
	const flag = "upstream-preserved resurrected f.txt"
	body := func(digits string) map[string]string {
		return map[string]string{"f.txt": strings.Join(strings.Split(digits, ""), "\n") + "\n"}
	}
	for name, tc := range map[string]struct {
		base, carry, parent, result string
		want                        []string
	}{
		"the resolution takes the carry's file":     {"12345678", "12367845", "123458", "12367845", []string{flag}},
		"the resolution takes both changes":         {"12345678", "12367845", "123458", "123845", nil},
		"the line moved, and the deletion followed": {"123456", "134526", "13456", "13456", nil},
		"the line moved, and Git kept it":           {"123456", "134526", "13456", "134526", []string{flag}},
		"the resolution puts it elsewhere":          {"123456", "12345a", "13456", "1345a2", []string{flag}},
		"the carry added another copy":              {"123456", "1234526", "13456", "134526", nil},
		"upstream moved it too":                     {"123456", "134526", "134562", "134526", nil},
		"upstream added it, and the carry moved":    {"123456", "134526", "7123456", "7134526", nil},
	} {
		var got []string
		for _, f := range flagged(carry(t, body(tc.base), body(tc.carry), body(tc.parent), body(tc.result))) {
			if strings.HasPrefix(f, CheckUpstream) {
				got = append(got, f)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: flags %v, want %v", name, got, tc.want)
		}
	}

	// The resolution also gave the file other line endings.
	crlf := func(digits string) map[string]string {
		return map[string]string{"f.txt": strings.ReplaceAll(body(digits)["f.txt"], "\n", "\r\n")}
	}
	if !slices.ContainsFunc(carry(t, crlf("123456"), crlf("12345a"), crlf("13456"), body("1345a2")), func(c report.Check) bool {
		return c.Kind == "resurrected" && slices.Equal(c.Lines, []string{"2"})
	}) {
		t.Error("a line is not named when the result has other line endings")
	}
}

// Upstream deleted the x on both sides of m, and one edit of the resolution
// spans both places. Each line of the result counts for one deletion.
func TestLineBackBetweenTwoDeletionsIsCountedOnce(t *testing.T) {
	t.Parallel()
	body := func(words string) map[string]string {
		return map[string]string{"f.txt": strings.Join(strings.Fields(words), "\n") + "\n"}
	}
	for _, tc := range []struct {
		carry, result string
		want          []string
	}{
		{"x m x", "x", []string{"x"}},
		{"x m x", "x x", []string{"x", "x"}},
		{"x m x", "x m x", []string{"x", "x"}},
		{"x m x y x", "y x", nil}, // the carry's own x
	} {
		var got []string
		for _, c := range carry(t, body("x m x"), body(tc.carry), body("m"), body(tc.result)) {
			if c.Kind == "resurrected" {
				got = append(got, c.Lines...)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("carry %q, result %q: %q is back, want %q", tc.carry, tc.result, got, tc.want)
		}
	}
}

// The carry adds more lines than a diff compares one by one, so one edit of
// the resolution spans both places that upstream changed. Each of its lines
// makes up for one line there.
func TestLineOfALargeEditIsCountedOnce(t *testing.T) {
	t.Parallel()
	many := numbered("carry", 2001)
	body := func(s string) map[string]string { return map[string]string{"f.txt": s} }
	for _, tc := range []struct {
		name, base, parent, result string
		want                       []string
	}{
		{"both added lines kept", "m\n", "x\nm\nx\n", "x\nm\nx\n\n", nil},
		{"one added line kept", "m\n", "x\nm\nx\n", "m\nx\n\n", []string{"lost x"}},
		{"no added line kept", "m\n", "x\nm\nx\n", "m\n\n", []string{"lost x", "lost x"}},
		{"both deletions kept", "x\nm\nx\nk\n", "m\nk\nx\n", "m\nk\nx\n\n", nil},
		{"one deleted line back", "x\nm\nx\nk\n", "m\nk\nx\n", "x\nm\nk\nx\n\n", []string{"resurrected x"}},
	} {
		var got []string
		for _, c := range carry(t, body(tc.base), body(many+tc.base), body(tc.parent), body(many+tc.result)) {
			if c.Result == report.Flag {
				for _, l := range c.Lines {
					got = append(got, c.Kind+" "+l)
				}
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: flagged %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The carry sorted a line that upstream also sorted, and conflicted in
// another file. The result has the line where the carry put it.
func TestMoveUpstreamAlsoMadePasses(t *testing.T) {
	t.Parallel()
	b := map[string]string{"f.txt": "x\nb\na\nc\n", "h.txt": "1\n2\n3\n"}
	c := map[string]string{"f.txt": "x\na\nb\nc\n", "h.txt": "1\ncarry\n3\n"}
	p := map[string]string{"f.txt": "x\na\nb\nc\n", "h.txt": "1\nupstream\n3\n"}
	r := map[string]string{"f.txt": "x\na\nb\nc\n", "h.txt": "1\nupstream\ncarry\n3\n"}
	if got := flagsOn(carry(t, b, c, p, r), "f.txt"); len(got) != 0 {
		t.Fatalf("flagged %v", got)
	}
}

// The carry's move conflicts with an upstream edit next to it. Keeping
// the line where it was, in both places or somewhere else loses the move;
// moving it keeps it.
func TestMoveIsJudgedByPosition(t *testing.T) {
	t.Parallel()
	b := map[string]string{"f.txt": "x\nb\na\nc\n"}
	c := map[string]string{"f.txt": "x\na\nb\nc\n"}
	p := map[string]string{"f.txt": "x\nb\nA\nc\n"}
	kept := map[string]string{"f.txt": "x\nb\nA\nc\nend\n"}
	both := map[string]string{"f.txt": "x\nb\nA\nb\nc\n"}
	elsewhere := map[string]string{"f.txt": "x\nA\nc\nb\n"}
	moved := map[string]string{"f.txt": "x\nA\nb\nc\n"}
	for name, r := range map[string]map[string]string{"kept": kept, "both": both, "elsewhere": elsewhere} {
		if got := flagsOn(carry(t, b, c, p, r), "f.txt"); !slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "intent-preserved ") }) {
			t.Errorf("%s: want the lost move flagged, got %v", name, got)
		}
	}
	if got := flagsOn(carry(t, b, c, p, moved), "f.txt"); len(got) != 0 {
		t.Errorf("flagged %v", got)
	}
}

// The blocks of this file repeat, so where the carry moved a line away,
// another block still shows it between the same neighbours, as the carry's
// own result does.
func TestMoveAmongRepeatedBlocksPasses(t *testing.T) {
	t.Parallel()
	const block = "call()\n}\n\n"
	rest := "tail 1\ntail 2\n" + block + block
	b := map[string]string{"f.txt": block + block + block + block + rest, "h.txt": "1\n2\n3\n"}
	c := map[string]string{"f.txt": "call()\n}\n}\n\ncall()\n\n" + block + block + rest, "h.txt": "1\ncarry\n3\n"}
	p := map[string]string{"f.txt": "\n" + block + block + block + "call()\n}\n" + rest, "h.txt": "1\nupstream\n3\n"}
	r := map[string]string{"f.txt": "call()\n}\n}\n\ncall()\n\n" + block + "call()\n}\n" + rest, "h.txt": "1\nupstream\ncarry\n3\n"}
	if got := flagsOn(carry(t, b, c, p, r), "f.txt"); len(got) != 0 {
		t.Errorf("flagged %v", got)
	}
}

// ownersRewrite is a file the carry rewrote whole while upstream
// reordered it: diffing base to carry pairs "  - matzew" and "approvers:"
// differently from diffing upstream to the carry's file.
var ownersRewrite = [3]map[string]string{
	{"OWNERS": "# docs\n\napprovers:\n  - aliok\n  - matzew\n  - mikebrow\n  - jaideepr97\n  - Cali0707\n\nemeritus:\n  - arango\n"},
	{"OWNERS": "reviewers:\n  - aliok\n  - Cali0707\n  - jaideepr97\n  - matzew\n  - radek\napprovers:\n  - aliok\n  - Cali0707\n  - jaideepr97\n  - matzew\n  - radek\ncomponent: x\n"},
	{"OWNERS": "# docs\n\napprovers:\n  - aliok\n  - Cali0707\n  - jaideepr97\n  - matzew\n  - mikebrow\n\nemeritus:\n  - arango\n"},
}

// A result that is the carry's file has every edit the carry made, where
// the carry made it, however the diffs align.
func TestResultThatIsTheCarrysFileKeepsItsIntent(t *testing.T) {
	t.Parallel()
	b, c, p := ownersRewrite[0], ownersRewrite[1], ownersRewrite[2]
	for _, ch := range carry(t, b, c, p, c) {
		if ch.Name == CheckIntent && ch.Result != report.Pass {
			t.Errorf("%+v", ch)
		}
	}
}

// Presence is judged by how many copies of a line each side holds, not
// by which copies two separately aligned diffs call added. The result
// keeps the carry's lines, so only the heading the carry deleted and the
// result still holds is reported.
func TestPresenceDoesNotDependOnDiffAlignment(t *testing.T) {
	t.Parallel()
	b, c, p := ownersRewrite[0], ownersRewrite[1], ownersRewrite[2]
	r := map[string]string{"OWNERS": "# docs\n" + c["OWNERS"]}
	var got []string
	for _, ch := range carry(t, b, c, p, r) {
		if ch.Name == CheckIntent && ch.Result != report.Pass {
			got = append(got, ch.Kind+" "+strings.Join(ch.Lines, "|"))
		}
	}
	if want := []string{"lost-deletion # docs"}; !slices.Equal(got, want) {
		t.Fatalf("intent findings %q, want %q", got, want)
	}
}

// The carry and upstream made the same edit, upstream also changed other
// code that repeats some of its lines, and another file conflicted. The
// result has the edit even where the file's count of a line did not move.
// When upstream edited a different block instead, the carry's edit is lost.
// A block with no line that is unique in the file is judged by counts alone.
func TestEditUpstreamAlsoMadePasses(t *testing.T) {
	t.Parallel()
	block := func(name string) string { return "if " + name + " {\n\treturn nil\n}\n" }
	head, mid, tail := numbered("head", 6), numbered("mid", 6), numbered("tail", 6)
	with := head + block("a") + mid + block("b") + tail
	without := head + mid + block("b") + tail
	lines := []string{"\treturn nil", "if a {", "}"}
	for name, tc := range map[string]struct {
		base, carry, upstream string
		want                  []string
	}{
		"same deletion":  {with, without, without + block("c") + block("d"), nil},
		"other deletion": {with, without, head + block("a") + mid + tail + block("c") + block("d"), lines},
		"same deletion, rest moved": {head + block("a") + block("b") + mid + tail, head + block("b") + mid + tail,
			head + mid + block("b") + tail + block("c"), nil},
		"deleted line recurs in new code": {head + block("a") + block("a2") + mid + tail, head + mid + tail,
			head + mid + tail + block("c"), nil},
		"deleted block moved by upstream": {with, without, head + mid + block("b") + tail + block("a"), lines},
		"deletion of repeated lines only": {head + block("b") + "}\n" + mid + tail, head + block("b") + mid + tail,
			head + block("b") + "}\n" + mid + tail + block("c"), []string{"}"}},
		"same addition":  {without, with, head + block("a") + mid + tail, nil},
		"other addition": {without, with, head + mid + tail + block("c"), lines},
	} {
		b := map[string]string{"f.go": tc.base, "h.txt": "1\n2\n3\n"}
		c := map[string]string{"f.go": tc.carry, "h.txt": "1\ncarry\n3\n"}
		p := map[string]string{"f.go": tc.upstream, "h.txt": "1\nupstream\n3\n"}
		r := map[string]string{"f.go": tc.upstream, "h.txt": "1\nupstream\ncarry\n3\n"}
		var got []string
		for _, ch := range carry(t, b, c, p, r) {
			if ch.Path == "f.go" && ch.Result != report.Pass {
				got = append(got, ch.Lines...)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: flagged %q, want %q", name, got, tc.want)
		}
	}
}

// The per-file merge decides presence by content alone, so it stands
// whatever the tree merge's settings did.
func TestAbsentListsChangesTheParentLacks(t *testing.T) {
	t.Parallel()
	b := map[string]string{"have.txt": "a\nb\nc\n", "lack.txt": "a\nb\nc\n", "gone.txt": "x\n"}
	c := map[string]string{"have.txt": "a\nB\nc\n", "lack.txt": "a\nB\nc\n", "new.txt": "n\n"}
	p := map[string]string{"have.txt": "up\na\nB\nc\n", "lack.txt": "a\nb\nc\nup\n", "gone.txt": "x\n", "new.txt": "n\n"}
	v, ts := verifier(t, b, c, p)
	got, err := v.absent(Change{Base: ts[0], Tree: ts[1]}, ts[2])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"gone.txt", "lack.txt"}) {
		t.Fatalf("absent %v, want gone.txt and lack.txt", got)
	}
}

// Upstream's conflicting rewrite of the first line adds lines above the
// carry's other edit and shifts where it belongs. The added X is placed
// when it follows the second d, and misplaced after the first.
func TestPlacementFollowsUpstreamShifts(t *testing.T) {
	t.Parallel()
	b := map[string]string{"f.txt": "a\nd\ne\nd\nf\n"}
	c := map[string]string{"f.txt": "A\nd\ne\nd\nX\nf\n"}
	p := map[string]string{"f.txt": "u1\nu2\nu3\nB\nd\ne\nd\nf\n"}
	right := map[string]string{"f.txt": "u1\nu2\nu3\nB\nA\nd\ne\nd\nX\nf\n"}
	wrong := map[string]string{"f.txt": "u1\nu2\nu3\nB\nA\nd\nX\ne\nd\nf\n"}
	if got := flagsOn(carry(t, b, c, p, right), "f.txt"); len(got) != 0 {
		t.Errorf("right place flagged %v", got)
	}
	if got := flagsOn(carry(t, b, c, p, wrong), "f.txt"); !slices.Contains(got, "intent-preserved moved-edit f.txt") {
		t.Errorf("wrong place: flags %v, want moved-edit", got)
	}
}

// Upstream's change lost on a path whose first matching rule is owned is
// a note that keeps the lines; every other rule's path still flags. A
// rule listed earlier wins, so a catch-all owned rule after prefer-fork
// does not exempt the prefer-fork path.
func TestOwnedPathsReportUpstreamLossesAsNotes(t *testing.T) {
	t.Parallel()
	b := map[string]string{"OWNERS": "alice\n", "Makefile": "all: a\n"}
	c := map[string]string{"OWNERS": "carol\n", "Makefile": "all: fork\n"}
	p := map[string]string{"OWNERS": "bob\n", "Makefile": "all: upstream\n"}
	v, ts := verifier(t, b, c, p, c)
	v.Rules = []policy.Rule{{Paths: []string{"Makefile"}, As: policy.RulePreferFork, Line: 2}, {Paths: []string{"**"}, As: policy.RuleOwned, Line: 3}}
	checks, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	var owned, makefile []report.Check
	for _, c := range checks {
		switch {
		case c.Name == CheckUpstream && c.Path == "OWNERS":
			owned = append(owned, c)
		case c.Name == CheckUpstream && c.Path == "Makefile":
			makefile = append(makefile, c)
		}
	}
	if len(owned) != 1 || owned[0].Result != report.Note || owned[0].Kind != "lost" || !slices.Equal(owned[0].Lines, []string{"bob"}) ||
		!strings.Contains(owned[0].Evidence, "owned (line 3)") {
		t.Fatalf("owned path: %+v", owned)
	}
	if len(makefile) != 1 || makefile[0].Result != report.Flag || !slices.Equal(makefile[0].Lines, []string{"all: upstream"}) {
		t.Fatalf("prefer-fork path: %+v", makefile)
	}

	v.Rules = nil
	checks, err = v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged(checks); !slices.Contains(got, "upstream-preserved lost OWNERS") {
		t.Fatalf("without rules OWNERS must flag: %v", got)
	}
	for _, c := range checks {
		if c.Result == report.Note {
			t.Fatalf("a note without rules: %+v", c)
		}
	}
}

// owned keeps the fork's file whole, so a result that loses the fork's
// edit on an owned path breaks the rule and stays a flag.
func TestOwnedPathsFlagLostForkEdits(t *testing.T) {
	t.Parallel()
	b := map[string]string{"OWNERS": "alice\nbob\n", "g.txt": "x\n"}
	c := map[string]string{"OWNERS": "alice\ncarol\nbob\n", "g.txt": "x\ny\n"}
	p := map[string]string{"OWNERS": "alice\nbobby\n", "g.txt": "x\n"}
	r := map[string]string{"OWNERS": "alice\nbobby\n", "g.txt": "x\ny\n"}
	v, ts := verifier(t, b, c, p, r)
	v.Rules = []policy.Rule{{Paths: []string{"OWNERS"}, As: policy.RuleOwned, Line: 2}}
	checks, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged(checks); !slices.Contains(got, "intent-preserved lost-addition OWNERS") {
		t.Fatalf("flagged %v", got)
	}
	for _, c := range checks {
		if c.Name == CheckIntent && c.Result == report.Note {
			t.Fatalf("intent note on an owned path: %+v", c)
		}
	}
}

// regenerate rebuilds its outputs after the replay, so a carry leaves
// their preservation to the final tree. There a generated path that
// regenerate rebuilds reports upstream's lost lines as a note, and a
// semantic output such as go.mod that no rule marks generated flags.
func TestRegeneratedPathsReportLossesAsNotes(t *testing.T) {
	t.Parallel()
	b := map[string]string{"go.mod": "module x\n", "vendor/a.go": "v1\n"}
	c := map[string]string{"go.mod": "module x\n", "vendor/a.go": "fork\n"}
	p := map[string]string{"go.mod": "module x\nrequire y v1\n", "vendor/a.go": "upstream\n"}
	r := map[string]string{"go.mod": "module x\n", "vendor/a.go": "regenerated\n"}
	v, ts := verifier(t, b, c, p, r)
	v.Rules = []policy.Rule{{Paths: []string{"vendor/**"}, As: policy.RuleGenerated, Line: 2}}
	v.Regenerate = &policy.Command{Run: "make vendor", Outputs: []string{"go.mod", "vendor/**"}, Line: 4}
	checks, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.Result != report.Pass {
			t.Fatalf("a carry judges no regenerate output: %+v", c)
		}
	}
	checks, err = v.Final(Change{Base: ts[0], Tree: ts[1]}, nil, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged(checks); !slices.Contains(got, "upstream-preserved lost go.mod") {
		t.Fatalf("go.mod must flag on the final tree: %v", got)
	}
	for _, c := range checks {
		if c.Path != "vendor/a.go" || c.Result == report.Pass {
			continue
		}
		if c.Result != report.Note || !strings.Contains(c.Evidence, "generated (line 2)") || !strings.Contains(c.Evidence, "outputs (line 4)") {
			t.Fatalf("vendor/a.go: %+v", c)
		}
	}

	// Without regenerate the carry judges both paths, and the generated
	// path is no longer exempt.
	v.Regenerate = nil
	checks, err = v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	got := flagged(checks)
	if !slices.Contains(got, "upstream-preserved lost go.mod") || !slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, " vendor/a.go") }) {
		t.Fatalf("go.mod and vendor/a.go must flag without regenerate: %v", got)
	}
}

// A union of go.mod keeps the version upstream replaced. regenerate
// tidies it away, so the carry leaves go.mod to the final tree, which
// passes once regenerate has run and flags a fork line regenerate lost.
// Markers in an output still fail the carry.
func TestRegenerateOutputsAreJudgedOnTheFinalTree(t *testing.T) {
	t.Parallel()
	b := map[string]string{"go.mod": "module x\na v1\n"}
	c := map[string]string{"go.mod": "module x\na v1\nb v1\n"}
	p := map[string]string{"go.mod": "module x\na v2\n"}
	union := map[string]string{"go.mod": "module x\na v2\na v1\nb v1\n"}
	marked := map[string]string{"go.mod": "module x\n<<<<<<< ours\na v2\n=======\na v1\nb v1\n>>>>>>> theirs\n"}
	tidy := map[string]string{"go.mod": "module x\na v2\nb v1\n"}
	lossy := map[string]string{"go.mod": "module x\na v2\n"}
	v, ts := verifier(t, b, c, p, union, marked, tidy, lossy)
	orig := Change{Base: ts[0], Tree: ts[1]}
	v.Rules = []policy.Rule{{Paths: []string{"go.mod"}, As: policy.RuleUnion, Line: 2}}
	run := func(f func() ([]report.Check, error)) []string {
		t.Helper()
		cs, err := f()
		if err != nil {
			t.Fatal(err)
		}
		return flagged(cs)
	}
	if got := run(func() ([]report.Check, error) { return v.Carry(orig, ts[2], ts[3]) }); !slices.Contains(got, "upstream-preserved resurrected go.mod") {
		t.Fatalf("without regenerate the union must flag: %v", got)
	}
	v.Regenerate = &policy.Command{Run: "go mod tidy", Outputs: []string{"go.mod"}, Line: 4}
	checks, err := v.Carry(orig, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged(checks); len(got) != 0 {
		t.Fatalf("the carry judges go.mod before regenerate: %v", got)
	}
	if up := checks[len(checks)-1]; up.Name != CheckUpstream || !strings.Contains(up.Evidence, "1 path regenerate rebuilds is checked on the final tree") {
		t.Fatalf("upstream-preserved %+v", up)
	}
	if got := run(func() ([]report.Check, error) { return v.Carry(orig, ts[2], ts[4]) }); !slices.Contains(got, "no-new-markers  go.mod") {
		t.Fatalf("markers must fail before regenerate: %v", got)
	}
	if got := run(func() ([]report.Check, error) { return v.Final(orig, nil, ts[2], ts[5]) }); len(got) != 0 {
		t.Fatalf("the regenerated tree is flagged: %v", got)
	}
	if got := run(func() ([]report.Check, error) { return v.Final(orig, nil, ts[2], ts[6]) }); !slices.Contains(got, "intent-preserved lost-addition go.mod") {
		t.Fatalf("the fork line regenerate lost must flag: %v", got)
	}
}

// On paths a driver rule settled, upstream-preserved and intent-preserved
// findings become advisory notes, while no-new-markers stays a failure.
// Paths matching the same rule that the driver did not settle, and paths
// matching other rules (such as prefer-fork), still flag.
func TestDriverSettledPathsReportPreservationFindingsAsNotes(t *testing.T) {
	t.Parallel()
	b := map[string]string{"i18n/en.json": "a\n", "i18n/de.json": "a\n", "Makefile": "all: a\n"}
	c := map[string]string{"i18n/en.json": "fork-en\n", "i18n/de.json": "fork-de\n", "Makefile": "all: fork\n"}
	p := map[string]string{"i18n/en.json": "up-en\n", "i18n/de.json": "up-de\n", "Makefile": "all: up\n"}
	r := map[string]string{"i18n/en.json": "other-en\n", "i18n/de.json": "other-de\n", "Makefile": "all: fork\n"}
	marked := map[string]string{"i18n/en.json": "<<<<<<< ours\nup-en\n=======\nfork-en\n>>>>>>> theirs\n", "i18n/de.json": "up-de\nfork-de\n", "Makefile": "all: up\nall: fork\n"}
	v, ts := verifier(t, b, c, p, r, marked)
	v.Rules = []policy.Rule{
		{Paths: []string{"i18n/*.json"}, As: policy.RuleDriver, Driver: "cat %B > %A", Line: 2},
		{Paths: []string{"Makefile"}, As: policy.RulePreferFork, Line: 3},
	}
	v.DriverSettled = map[string]bool{"i18n/en.json": true, "Makefile": true}

	for _, name := range []string{"carry", "final"} {
		var checks []report.Check
		var err error
		if name == "carry" {
			checks, err = v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
		} else {
			checks, err = v.Final(Change{Base: ts[0], Tree: ts[1]}, nil, ts[2], ts[3])
		}
		if err != nil {
			t.Fatal(err)
		}
		var enUp, enIn, deUp, mkUp []report.Check
		for _, ck := range checks {
			switch {
			case ck.Path == "i18n/en.json" && ck.Name == CheckUpstream:
				enUp = append(enUp, ck)
			case ck.Path == "i18n/en.json" && ck.Name == CheckIntent:
				enIn = append(enIn, ck)
			case ck.Path == "i18n/de.json" && ck.Name == CheckUpstream:
				deUp = append(deUp, ck)
			case ck.Path == "Makefile" && ck.Name == CheckUpstream:
				mkUp = append(mkUp, ck)
			}
		}
		if len(enUp) != 1 || enUp[0].Result != report.Note || !strings.Contains(enUp[0].Evidence, "driver rule (line 2)") {
			t.Errorf("%s i18n/en.json upstream-preserved = %+v, want Note", name, enUp)
		}
		if len(enIn) == 0 || enIn[0].Result != report.Note || !strings.Contains(enIn[0].Evidence, "driver rule (line 2)") {
			t.Errorf("%s i18n/en.json intent-preserved = %+v, want Note", name, enIn)
		}
		if len(deUp) != 1 || deUp[0].Result != report.Flag {
			t.Errorf("%s unsettled i18n/de.json upstream-preserved = %+v, want Flag", name, deUp)
		}
		if len(mkUp) != 1 || mkUp[0].Result != report.Flag {
			t.Errorf("%s prefer-fork Makefile upstream-preserved = %+v, want Flag", name, mkUp)
		}
	}

	checks, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[4])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(checks, func(ck report.Check) bool {
		return ck.Name == CheckMarkers && ck.Path == "i18n/en.json" && ck.Result == report.Fail
	}) {
		t.Fatalf("markers on driver-settled path did not fail: %+v", checks)
	}
}

// Prepared flags every path a preparation command changes outside its
// outputs, and markers it leaves anywhere.
func TestPreparedChecksOutputsAndMarkers(t *testing.T) {
	t.Parallel()
	parent := map[string]string{"go.mod": "module x\n", "keep.txt": "k\n", "gone.txt": "g\n"}
	tree := map[string]string{"go.mod": "module y\n", "keep.txt": "k\n", "new.txt": "n\n", "vendor/a.go": "<<<<<<< ours\na\n=======\nb\n>>>>>>> theirs\n"}
	v, ts := verifier(t, parent, tree)
	checks, err := v.Prepared("regenerate", []string{"go.mod", "vendor/**"}, Change{Base: ts[0], Tree: ts[0]}, nil, ts[0], ts[1])
	if err != nil {
		t.Fatal(err)
	}
	got := flagged(checks)
	for _, want := range []string{"declared-outputs outside-declared-outputs new.txt", "declared-outputs outside-declared-outputs gone.txt"} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
	if slices.ContainsFunc(got, func(s string) bool {
		return strings.HasPrefix(s, "declared-outputs") && strings.HasSuffix(s, " go.mod")
	}) {
		t.Fatalf("a declared output was flagged: %v", got)
	}
	if !slices.ContainsFunc(checks, func(c report.Check) bool {
		return c.Name == CheckMarkers && c.Result == report.Fail && strings.HasPrefix(c.Evidence, "regenerate leaves ")
	}) {
		t.Fatalf("markers not reported: %+v", checks)
	}

	clean, err := v.Prepared("refresh", []string{"**"}, Change{Base: ts[0], Tree: ts[0]}, nil, ts[0], ts[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged(clean); len(got) != 0 {
		t.Fatalf("an empty change flagged %v", got)
	}
}

// Upstream renamed a file and added a copy of it. To Git either name can be
// the rename, and when the result lacks one of them, the other is.
func TestFinalSeesThatACopyOfARenamedFileIsGone(t *testing.T) {
	t.Parallel()
	file := "1\n2\n3\n4\n5\n6\n"
	for _, gone := range []string{"m.txt", "n.txt"} {
		b := map[string]string{"a.txt": file}
		p := map[string]string{"m.txt": file, "n.txt": file}
		r := map[string]string{"m.txt": file, "n.txt": file}
		delete(r, gone)
		v, ts := verifier(t, b, p, r)
		checks, err := v.Final(Change{Base: ts[0], Tree: ts[0]}, nil, ts[1], ts[2])
		if err != nil {
			t.Fatal(err)
		}
		if got := flagged(checks); !slices.Contains(got, "upstream-preserved lost "+gone) {
			t.Errorf("without %s: %v", gone, got)
		}
	}
}

// Upstream renamed two files of one content and added a third copy, and the
// result edits the third. An accepted finding has to match on every run.
func TestCopyOfTwoRenamedFilesGivesTheSameFindings(t *testing.T) {
	t.Parallel()
	file := "1\n2\n3\n4\n5\n6\n"
	b := map[string]string{"a.txt": file, "b.txt": file}
	p := map[string]string{"c.txt": file, "d.txt": file, "e.txt": file}
	r := map[string]string{"c.txt": "1\n2\n3\n4\n5\nc\n", "d.txt": file, "e.txt": "1\n2\n3\n4\n5\ne\n"}
	v, ts := verifier(t, b, p, r)
	var first []string
	for i := range 20 {
		checks, err := v.Carry(Change{Base: ts[0], Tree: ts[0]}, ts[1], ts[2])
		if err != nil {
			t.Fatal(err)
		}
		if got := flagged(checks); i == 0 {
			first = got
		} else if !slices.Equal(got, first) {
			t.Fatalf("run %d: %v, the first run: %v", i, got, first)
		}
	}
}

// Git takes an exact copy for the renamed file, also when upstream has edited
// the file under another name. A carry and its revert can take the copy out,
// and the whole delta does not show that.
func TestFinalSeesThatAFileUpstreamMovedIsGone(t *testing.T) {
	t.Parallel()
	file, edited := "1\n2\n3\n4\n5\n6\n", "1\n2\n3\n4\n5\n"
	b := map[string]string{"a.txt": file}
	p := map[string]string{"copy.txt": file, "moved.txt": edited}
	v, ts := verifier(t, b, p, map[string]string{"moved.txt": edited}, map[string]string{"moved.txt": edited, "x.txt": "x\n"})
	const gone = "upstream-preserved lost-kind copy.txt"
	for name, c := range map[string]struct {
		fork, final string
		want        bool
	}{
		"the copy is gone":          {ts[0], ts[2], true},
		"the fork had deleted them": {ts[3], ts[3], false},
		"both are there":            {ts[0], ts[1], false},
	} {
		checks, err := v.Final(Change{Base: ts[0], Tree: c.fork}, nil, ts[1], c.final)
		if err != nil {
			t.Fatal(err)
		}
		if got := flagged(checks); slices.Contains(got, gone) != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A carry leaves what regenerate can write to the final tree. When
// regenerate did not write such a file, a line that the carry's resolution
// lost is lost there too, also one that neither side had changed.
func TestFinalSeesWhatAResolutionLostInAFileThatRegenerateLeft(t *testing.T) {
	t.Parallel()
	b := map[string]string{"gen/a": "1\n2\n3\n4\n5\n", "gen/b": "1\n2\n3\n"}
	c := map[string]string{"gen/a": "1\n2\n3\n4\nfork\n", "gen/b": "1\n2\n3\n"}
	p := map[string]string{"gen/a": "up\n2\n3\n4\n5\n", "gen/b": "1\n2\n3\n"}
	lost := map[string]string{"gen/a": "up\n2\n4\nfork\n", "gen/b": "1\n2\n3\n"}
	final := map[string]string{"gen/a": "up\n2\n4\nfork\n", "gen/b": "1\n3\n"}
	v, ts := verifier(t, b, c, p, lost, final)
	v.Regenerate = &policy.Command{Run: "make", Outputs: []string{"gen/**"}, Line: 4}
	for as, want := range map[string][2]report.Level{"": {report.Flag, ""}, policy.RuleGenerated: {report.Note, ""}} {
		v.Rules = nil
		if as != "" {
			v.Rules = []policy.Rule{{Paths: []string{"gen/**"}, As: as, Line: 2}}
		}
		v.Replayed = ts[3]
		checks, err := v.Final(Change{Base: ts[0], Tree: ts[1]}, nil, ts[2], ts[4])
		if err != nil {
			t.Fatal(err)
		}
		for i, path := range []string{"gen/a", "gen/b"} {
			var got report.Level
			for _, k := range checks {
				if k.Path == path && k.Kind == "dropped" {
					got = k.Result
				}
			}
			if got != want[i] {
				t.Errorf("rule %q, %s: %q, want %q\n%+v", as, path, got, want[i], checks)
			}
		}
	}
}

// The old upstream can have a carry's change too, when upstream took it and
// then took it back. The fork's whole delta shows nothing in that file, and
// each carry leaves an output of regenerate to the final tree. What
// regenerate made of the carry's change there is named all the same.
func TestFinalSeesWhatRegenerateDidToAChangeThatTheOldUpstreamHasToo(t *testing.T) {
	t.Parallel()
	const gen, src = "gen/a", "src/a"
	before, forks := "1\n2\n3\n4\n5\n", "1\n2\n3\n4\nfork\n"
	long := before + strings.Repeat("fork", 99) + "\n"
	for name, c := range map[string]struct {
		was, now              string // The path before and after upstream's change.
		step, replayed, final string
		rule                  string
		want                  report.Level
	}{
		"regenerate takes the line out":     {gen, gen, forks, forks, before, "", report.Flag},
		"and the policy calls it generated": {gen, gen, forks, forks, before, policy.RuleGenerated, report.Note},
		"upstream moved the file there":     {src, gen, forks, forks, before, policy.RuleGenerated, report.Note},
		"and the line is most of the file":  {src, gen, long, long, before, policy.RuleGenerated, report.Note},
		"regenerate keeps the line":         {gen, gen, forks, forks, "1\n2\n3\n4\nfork\nnew\n", "", ""},
		"no carry had changed the file":     {gen, gen, before, forks, before, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, ts := verifier(t, map[string]string{c.was: before}, map[string]string{c.was: c.step}, map[string]string{c.was: c.replayed},
				map[string]string{c.now: before}, map[string]string{c.now: c.replayed}, map[string]string{c.now: c.final})
			v.Regenerate = &policy.Command{Run: "make", Outputs: []string{"gen/**"}, Line: 4}
			if c.rule != "" {
				v.Rules = []policy.Rule{{Paths: []string{"gen/**"}, As: c.rule, Line: 2}}
			}
			v.Replayed = ts[4]
			steps := func() ([]Change, error) { return []Change{{Base: ts[0], Tree: ts[1]}}, nil }
			checks, err := v.Final(Change{Base: ts[2], Tree: ts[2]}, steps, ts[3], ts[5])
			if err != nil {
				t.Fatal(err)
			}
			var got report.Level
			for _, k := range checks {
				if k.Kind == "lost-addition" && k.Path == gen && len(k.Lines) == 1 && strings.HasPrefix(k.Lines[0], "fork") {
					got = k.Result
				}
			}
			if intent := checks[len(checks)-1]; got != c.want || (got == "") != (intent.Name == CheckIntent && intent.Result == report.Pass) {
				t.Errorf("%q, want %q:\n%+v", got, c.want, checks)
			}
		})
	}
}
