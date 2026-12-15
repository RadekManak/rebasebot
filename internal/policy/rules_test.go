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
