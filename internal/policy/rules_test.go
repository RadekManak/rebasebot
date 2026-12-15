package policy

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const example = `classify:
  - {subject: '^UPSTREAM: <drop>:', as: drop}
  - {subject: '^UPSTREAM: <carry>:', as: carry}
  - {subject: '^UPSTREAM: ([\d|]+):', as: upstream-pr, pr: $1}
  - subject: '^UPSTREAM: (?P<nums>\d+)!'
    as: upstream-pr
    pr: '${nums}'
rules:
  - {paths: [OWNERS, OWNERS_ALIASES, .ci-operator.yaml], as: owned}
  - {paths: [Makefile, "**/Dockerfile*"], as: prefer-fork}
  - {paths: [.gitignore], as: union}
  - {paths: ["vendor/**", go.sum, "openshift/manifests/**"], as: generated}
  - {paths: ["**"], as: owned}
subjects:
  regenerate: 'UPSTREAM: <drop>: regenerate'
  refresh: 'UPSTREAM: <drop>: refresh'
  recovered: 'UPSTREAM: <carry>: changes made in merge {{.Merge.Short}}'
`

func TestParseClassifyRulesAndSubjects(t *testing.T) {
	t.Parallel()
	p, err := Parse([]byte(example))
	if err != nil {
		t.Fatal(err)
	}
	// The default regenerate and refresh subjects get drop entries after
	// the repository's own.
	if len(p.Classify) != 6 || p.Classify[2].PR != "$1" || p.Classify[0].Line != 2 || p.Classify[3].Line != 5 ||
		!p.Classify[4].Default || p.Classify[4].As != TagDrop || !p.Classify[5].Default || p.Classify[3].Default {
		t.Fatalf("classify %+v", p.Classify)
	}
	if len(p.Rules) != 5 || p.Rules[1].As != RulePreferFork || p.Rules[1].Line != 10 || !slices.Equal(p.Rules[3].Paths, []string{"vendor/**", "go.sum", "openshift/manifests/**"}) {
		t.Fatalf("rules %+v", p.Rules)
	}
	for _, c := range []struct {
		subject, tag string
		prs          []int
		entry        int
	}{
		{"UPSTREAM: <drop>: bump", TagDrop, nil, 1},
		{"UPSTREAM: <carry>: keep", TagCarry, nil, 2},
		{"UPSTREAM: 123: fix", TagUpstreamPR, []int{123}, 3},
		{"UPSTREAM: 123|456: fix", TagUpstreamPR, []int{123, 456}, 3},
		{"UPSTREAM: 77! named", TagUpstreamPR, []int{77}, 4},
		{"Fix a bug", TagUntagged, nil, 0},
	} {
		got := p.Tag(c.subject)
		if got.Tag != c.tag || !slices.Equal(got.PRs, c.prs) || got.Entry != c.entry {
			t.Errorf("%q: got %+v", c.subject, got)
		}
	}
	for path, want := range map[string]string{
		"OWNERS": RuleOwned, "Makefile": RulePreferFork, "images/Dockerfile.rhel": RulePreferFork,
		".gitignore": RuleUnion, "vendor/a/b.go": RuleGenerated, "go.sum": RuleGenerated,
		"pkg/x.go": RuleOwned, // the catch-all comes last, so earlier rules win
	} {
		if r, ok := p.RuleFor(path); !ok || r.As != want {
			t.Errorf("%s: got %+v %v, want %s", path, r, ok, want)
		}
	}
	if s, err := p.RecoveredSubject("0123456789abcdef0123", "b", "c"); err != nil || s != "UPSTREAM: <carry>: changes made in merge 0123456789ab" {
		t.Fatalf("recovered %q %v", s, err)
	}
	if s, err := (Policy{}).RecoveredSubject("abc", "b", "c"); s != "" || err != nil {
		t.Fatalf("no template: %q %v", s, err)
	}
}

// A policy the build cannot apply exactly is refused with its line.
func TestParseRulesFailClosed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"rules:\n  - paths: [a]\n    as: driver\n", "line 2: a driver rule needs driver: <shell command>"},
		{"rules:\n  - {paths: [a], as: union, driver: ./x %A}\n", "line 2: driver applies only to as: driver"},
		{"rules:\n  - {paths: [a], as: theirs}\n", `line 2: rule as "theirs" is not one of`},
		{"rules:\n  - {paths: [/a], as: owned}\n", "line 2: path pattern \"/a\" must be relative"},
		{"rules:\n  - paths:\n      - ok\n      - 'a**'\n    as: owned\n", "line 4: path pattern \"a**\" uses **"},
		{"rules:\n  - {paths: ['[ab'], as: union}\n", "no closing ]"},
		{"rules:\n  - {paths: [], as: owned}\n", "paths must list at least one"},
		{"rules:\n  - {paths: [3], as: owned}\n", "each path pattern must be a string"},
		{"rules:\n  - {as: owned}\n", "line 2: a rule needs paths"},
		{"rules:\n  - {paths: [a]}\n", "a rule needs as"},
		{"rules:\n  - {paths: [a], as: owned, why: x}\n", "unknown key why in rule"},
		{"rules:\n  - {paths: [a], paths: [b], as: owned}\n", "rule sets paths twice"},
		{"rules: []\n", "rules must list at least one entry"},
		{"rules:\n  - owned\n", "each rule must be a mapping"},
		{"classify:\n  - {subject: '(', as: drop}\n", "line 2: subject \"(\" is not a valid regular expression"},
		{"classify:\n  - {subject: x, as: skip}\n", `classify as "skip" is not one of`},
		{"classify:\n  - {subject: '(\\d+)', as: upstream-pr}\n", "an upstream-pr entry needs pr:"},
		{"classify:\n  - {subject: '(\\d+)', as: upstream-pr, pr: $2}\n", "refers to group 2, but the subject has 1 groups"},
		{"classify:\n  - {subject: '(\\d+)', as: upstream-pr, pr: '${n}'}\n", `refers to group "n"`},
		{"classify:\n  - {subject: '\\d+', as: upstream-pr, pr: 'none'}\n", "names no group"},
		{"classify:\n  - {subject: x, as: drop, pr: $1}\n", "pr applies only to as: upstream-pr"},
		{"classify:\n  - {as: drop}\n", "needs subject"},
		{"classify:\n  - {as: drop}\n", "a classify entry needs subject: <regular expression> or trailer: <key>"},
		{"classify:\n  - {subject: x, trailer: Upstream-PR, as: drop}\n", "line 2: a classify entry may set subject or trailer, not both"},
		{"classify:\n  - {trailer: 'Upstream PR', as: drop}\n", `trailer "Upstream PR" is not a Git trailer key`},
		{"classify:\n  - {trailer: 'Upstream-PR:', as: drop}\n", `trailer "Upstream-PR:" is not a Git trailer key`},
		{"classify:\n  - {trailer: '', as: drop}\n", "trailer must be a nonempty string"},
		{"classify:\n  - {trailer: 7, as: drop}\n", "trailer must be a nonempty string"},
		{"classify:\n  - {trailer: Upstream-PR, as: upstream-pr, pr: $1}\n", "line 2: pr applies only to subject: entries with as: upstream-pr; trailer: reads PR numbers from the trailer value"},
		{"classify:\n  - {trailer: Upstream-PR}\n", "a classify entry needs as"},
		{"classify:\n  - {subject: x, as: drop, author: y}\n", "unknown key author in classify entry"},
		{"subjects:\n  regenerate: 'rebasebot: regenerate'\n", "line 2: subjects.regenerate renders as \"rebasebot: regenerate\", and no classify entry matches it"},
		{"classify:\n  - {subject: '^x', as: drop}\n  - {subject: refresh, as: carry}\nsubjects:\n  refresh: 'y: refresh'\n", "line 5: subjects.refresh renders as \"y: refresh\", and the classify entry on line 3 tags it carry"},
		{"classify:\n  - {subject: merge, as: drop}\nsubjects:\n  recovered: 'changes made in merge {{.Merge.Short}}'\n", "recovered merge changes must stay carries"},
		{"subjects:\n  recovered: '{{.Nope}}'\n", "subjects.recovered is not a valid template"},
		{"subjects:\n  recovered: '{{'\n", "subjects.recovered is not a valid template"},
		{"subjects:\n  rebase: x\n", "unknown key rebase in subjects"},
		{"verify: [make]\nsubjects: {}\n", "line 2: subjects must set at least one of regenerate, refresh, recovered"},
		{"include-prs:\n  - author: bot\n", "line 1: include-prs is not supported"},
		{"pr:\n  titel: x\n", "line 2: unknown key titel in pr"},
		{"analyze: ./x\n", "analyze is not supported"},
		{"triage: ./x\n", "triage is not supported"},
	} {
		_, err := Parse([]byte(c.in))
		var pe *Error
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an *Error containing %q", c.in, err, c.want)
		}
	}
}

// The subject templates may come before classify in the file; the check
// runs on the whole policy.
func TestSubjectsCheckedAgainstTheWholeClassifyList(t *testing.T) {
	t.Parallel()
	in := "subjects:\n  regenerate: 'rebasebot: regenerate'\nclassify:\n  - {subject: '^rebasebot: ', as: drop}\n"
	if _, err := Parse([]byte(in)); err != nil {
		t.Fatal(err)
	}
}

func TestParseTrailerClassifyEntries(t *testing.T) {
	t.Parallel()
	in := `classify:
  - {subject: '^UPSTREAM: <drop>:', as: drop}
  - {trailer: Upstream-PR, as: upstream-pr}
  - {trailer: Rebasebot-Drop, as: drop}
  - {trailer: Fork-Carry, as: carry}
  - {subject: '^UPSTREAM: ([\d|]+):', as: upstream-pr, pr: $1}
`
	p, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if c := p.Classify[1]; c.Trailer != "Upstream-PR" || c.Subject != "" || c.As != TagUpstreamPR || c.PR != "" || c.Line != 3 {
		t.Fatalf("upstream-pr trailer entry %+v", c)
	}
	if c := p.Classify[2]; c.Trailer != "Rebasebot-Drop" || c.As != TagDrop {
		t.Fatalf("drop trailer entry %+v", c)
	}
	if c := p.Classify[3]; c.Trailer != "Fork-Carry" || c.As != TagCarry {
		t.Fatalf("carry trailer entry %+v", c)
	}
	tr := func(kv ...string) []Trailer {
		var out []Trailer
		for i := 0; i < len(kv); i += 2 {
			out = append(out, Trailer{Key: kv[i], Value: kv[i+1]})
		}
		return out
	}
	for _, c := range []struct {
		name     string
		subject  string
		trailers []Trailer
		tag      string
		prs      []int
		entry    int
	}{
		{"bare number", "fork: add sidebar filter", tr("Upstream-PR", "25069"), TagUpstreamPR, []int{25069}, 2},
		{"key case", "fork: x", tr("upstream-pr", "#25069"), TagUpstreamPR, []int{25069}, 2},
		{"several numbers", "fork: x", tr("Upstream-PR", "123, 456, #123"), TagUpstreamPR, []int{123, 456}, 2},
		{"several lines", "fork: x", tr("Upstream-PR", "123", "Signed-off-by", "A <a@b>", "UPSTREAM-PR", "456"), TagUpstreamPR, []int{123, 456}, 2},
		{"zero is no PR", "fork: x", tr("Upstream-PR", "0"), TagUntagged, nil, 0},
		{"no number falls through", "fork: x", tr("Upstream-PR", "none", "Fork-Carry", "yes"), TagCarry, nil, 4},
		{"empty value falls through", "fork: x", tr("Upstream-PR", ""), TagUntagged, nil, 0},
		{"drop trailer", "fork: x", tr("Rebasebot-Drop", ""), TagDrop, nil, 3},
		{"carry trailer ignores numbers", "fork: x", tr("Fork-Carry", "12"), TagCarry, nil, 4},
		{"subject wins when first", "UPSTREAM: <drop>: x", tr("Upstream-PR", "25069"), TagDrop, nil, 1},
		{"trailer wins when first", "UPSTREAM: 77: x", tr("Upstream-PR", "25069"), TagUpstreamPR, []int{25069}, 2},
		{"subject after trailers", "UPSTREAM: 77: x", nil, TagUpstreamPR, []int{77}, 5},
		{"other key", "fork: x", tr("Upstream-PRs", "25069"), TagUntagged, nil, 0},
	} {
		got := p.TagCommit(c.subject, c.trailers)
		if got.Tag != c.tag || !slices.Equal(got.PRs, c.prs) || got.Entry != c.entry {
			t.Errorf("%s: got %+v, want %s %v entry %d", c.name, got, c.tag, c.prs, c.entry)
		}
	}
	// Tag reads the subject alone, so trailer entries never match.
	if got := p.Tag("fork: x"); got.Tag != TagUntagged {
		t.Fatalf("Tag matched a trailer entry: %+v", got)
	}
}

func TestParseTrailers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		raw  string
		want []Trailer
	}{
		{"", nil},
		{"\n\n", nil},
		{"Upstream-PR: 25069\n", []Trailer{{"Upstream-PR", "25069"}}},
		{"Upstream-PR: 1\r\nSigned-off-by: A <a@b>\n\nUpstream-PR:2\n", []Trailer{{"Upstream-PR", "1"}, {"Signed-off-by", "A <a@b>"}, {"Upstream-PR", "2"}}},
		// %(trailers:unfold) joins a folded value onto one line.
		{"Upstream-PR: 123 456\n", []Trailer{{"Upstream-PR", "123 456"}}},
		{"Link: https://example.com/pr/1\n", []Trailer{{"Link", "https://example.com/pr/1"}}},
		{"not a trailer\nKey:\n", []Trailer{{"Key", ""}}},
	} {
		if got := ParseTrailers(c.raw); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %+v, want %+v", c.raw, got, c.want)
		}
	}
}
