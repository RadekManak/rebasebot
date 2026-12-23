package plan

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// saysLacking has a line for each thing that the files lack.
func saysLacking(fs []LackingFile) (out []string) {
	for _, f := range fs {
		for _, l := range f.Added {
			out = append(out, f.Path+" +"+l)
		}
		for _, l := range f.Removed {
			out = append(out, f.Path+" -"+l)
		}
		if f.Mode != "" {
			out = append(out, f.Path+" "+f.Mode)
		}
		if f.Whole {
			out = append(out, f.Path+" whole")
		}
	}
	return out
}

// Upstream merged the pull request of a carry, so the sync drops the carry.
// What upstream's version left out is missing when the fork had it and the
// result does not, whatever upstream or the fork did with the rest.
func TestFindLackingNamesWhatUpstreamLeftOut(t *testing.T) {
	t.Parallel()
	const (
		ten = "1 2 3 4 5 6 7 8 9 10"
		fix = "1 a 3 4 5 6 7 8 b 10"
	)
	f := func(words string) tree { return tree{"f": text(words)} }
	for name, c := range map[string]struct {
		base, carry  tree
		merged       tree // Upstream's merge of the pull request.
		later        tree // What upstream made of it, or nil.
		dest, result tree // The fork's own later state and the result, or nil when the carry's and upstream's.
		want         []string
	}{
		"nothing":                 {base: f(ten), carry: f(fix), merged: f(fix)},
		"beside upstream's work":  {base: f(ten), carry: f(fix), merged: f("1 a 3 4 5 u 7 8 b 10")},
		"one of two lines":        {base: f(ten), carry: f(fix), merged: f("1 a 3 4 5 6 7 8 9 10"), want: []string{"f +b", "f -9"}},
		"a line in another form":  {base: f(ten), carry: f(fix), merged: f("1 a 3 4 5 6 7 8 B 10"), want: []string{"f +b"}},
		"a second copy of a line": {base: f(ten), carry: f("1 a 3 4 5 6 7 8 a 10"), merged: f("1 a 3 4 5 6 7 8 10"), want: []string{"f +a"}},
		"a copy upstream had already": {base: f("a " + ten), carry: f("a 1 a 3 4 5 6 7 8 9 10"), merged: f("a 1 3 4 5 6 7 8 9 10"),
			want: []string{"f +a"}},
		"a file":                 {base: f(ten), carry: tree{"f": text(fix), "g": text("g h")}, merged: f(fix), want: []string{"g +g", "g +h"}},
		"a removal":              {base: tree{"f": text(ten), "g": text("g")}, carry: f(fix), merged: tree{"f": text(fix), "g": text("g")}, want: []string{"g whole"}},
		"a mode":                 {base: f(ten), carry: tree{"f*": text(fix)}, merged: f(fix), want: []string{"f 100755"}},
		"a file without lines":   {base: tree{"f": "\x00"}, carry: tree{"f": "\x00a"}, merged: tree{"f": "\x00b"}, want: []string{"f whole"}},
		"a line in another file": {base: f(ten), carry: f(fix), merged: tree{"f": text("1 a 3 4 5 6 7 8 10"), "g": text("b")}},
		"one of two copies elsewhere": {base: f(ten), carry: tree{"f": text("1 a 3 4 5 6 7 8 9 10"), "h": text("a")}, merged: tree{"f": text(ten), "g": text("a")},
			want: []string{"f +a", "f -2"}},
		"only spacing":          {base: f(ten), carry: tree{"f": strings.ReplaceAll(text(fix), "a\n", "a x\n")}, merged: tree{"f": strings.ReplaceAll(text(fix), "a\n", "  a   x\n")}},
		"upstream went on":      {base: f(ten), carry: f(fix), merged: f(fix), later: f("1 A 3 4 5 6 7 8 10")},
		"upstream added it":     {base: f(ten), carry: f(fix), merged: f("1 a 3 4 5 6 7 8 9 10"), later: f(fix)},
		"the fork took it out":  {base: f(ten), carry: f(fix), merged: f("1 a 3 4 5 6 7 8 9 10"), dest: f("1 a 3 4 5 6 7 8 9 10")},
		"another carry adds it": {base: f(ten), carry: f(fix), merged: f("1 a 3 4 5 6 7 8 9 10"), dest: f(fix), result: f(fix)},
		"generated":             {base: tree{"gen/f": text(ten)}, carry: tree{"gen/f": text(fix)}, merged: tree{"gen/f": text(ten)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			base := commitTree(t, g, run, c.base)
			carry := commitTree(t, g, run, c.carry, base)
			merged := commitTree(t, g, run, c.merged, base)
			dest, onto := carry, merged
			if c.dest != nil {
				dest = commitTree(t, g, run, c.dest, carry)
			}
			if c.later != nil {
				onto = commitTree(t, g, run, c.later, merged)
			}
			result := onto
			if c.result != nil {
				result = commitTree(t, g, run, c.result, onto)
			}
			tree := func(sha string) string { return run("rev-parse", sha+"^{tree}") }
			p := report.Plan{SourceOld: base, SourceNew: onto, DestTip: dest, Carries: []report.Carry{
				{SHA: carry, Kind: report.KindCommit, BaseTree: tree(base), Tree: tree(carry), Tag: policy.TagUpstreamPR, AbsorbedPR: 7, AbsorbedBy: merged}}}
			pol := policy.Policy{Rules: []policy.Rule{{Paths: []string{"gen/**"}, As: policy.RuleGenerated}}, Regenerate: &policy.Command{Outputs: []string{"gen/**"}}}

			ls, err := FindLacking(g, p, pol, tree(result), nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, l := range ls {
				got = append(got, saysLacking(l.Files)...)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("lacking %q, want %q", got, c.want)
			}
			if ls, err = FindLacking(g, p, pol, tree(result), map[string]bool{carry: true}); err != nil || len(ls) > 0 {
				t.Errorf("a carry that a person dropped lacks %+v (%v)", ls, err)
			}
			p.Carries[0].Tag, p.Carries[0].AbsorbedBy = policy.TagDrop, ""
			if ls, err = FindLacking(g, p, pol, tree(result), nil); err != nil || len(ls) > 0 {
				t.Errorf("a carry that the policy drops lacks %+v (%v)", ls, err)
			}
		})
	}
}

// Upstream merges a branch of the fork itself. Its commits are in both
// histories then, and only what upstream's own line gained by that merge is
// asked about: not what the fork took from upstream, also from a release line
// that upstream merged later, and not a commit that the plan has a copy of.
func TestMergedItself(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	base := commitTree(t, g, run, tree{"f": "f\n"})
	run("branch", "upstream", base)
	on := func(parents ...string) string {
		return commitTree(t, g, run, tree{"f": "f\n", "g": strings.Join(parents, "")}, parents...)
	}
	theirs := on(base)
	taken := on(base, theirs) // The fork takes upstream.
	first := on(taken)
	second := on(first)
	dest := on(second)
	up := on(theirs)
	merge := on(up, second)
	onto := on(merge)
	shas := func(cs []report.Carry) (out []string) {
		for _, c := range cs {
			if c.AbsorbedBy != merge || c.AbsorbedPR != 0 {
				t.Errorf("%s came with %q and #%d", c.SHA, c.AbsorbedBy, c.AbsorbedPR)
			}
			out = append(out, c.SHA)
		}
		return out
	}
	for name, c := range map[string]struct {
		p    report.Plan
		want []string
	}{
		"both commits":              {report.Plan{SourceNew: onto, DestTip: dest}, []string{second, first}},
		"before upstream merged it": {report.Plan{SourceNew: up, DestTip: dest}, nil},
		"the destination has all":   {report.Plan{SourceNew: merge, DestTip: on(dest, onto)}, nil},
		"nothing shared":            {report.Plan{SourceNew: commitTree(t, g, run, tree{"h": "h\n"}), DestTip: dest}, nil},
	} {
		got, err := mergedItself(g, c.p)
		if err != nil || !slices.Equal(shas(got), c.want) {
			t.Errorf("%s: %v (%v), want %v", name, got, err, c.want)
		}
	}
	release := on(theirs)
	sync := on(dest, release)
	released := on(on(merge, release))
	p := report.Plan{SourceNew: released, DestTip: on(sync), SourceOld: release, PreviousSync: sync}
	if got, err := mergedItself(g, p); err != nil || !slices.Equal(shas(got), []string{second, first}) {
		t.Errorf("after a sync with a release line: %v (%v)", got, err)
	}
	copied := report.Plan{SourceNew: onto, DestTip: dest, Carries: []report.Carry{{SHA: first, Kind: report.KindCommit}}}
	if got, err := mergedItself(g, copied); err != nil || slices.Contains(shas(got), first) {
		t.Errorf("a planned commit is in %v (%v)", got, err)
	}
}
