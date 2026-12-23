package policy

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestPRSectionDefaults(t *testing.T) {
	t.Parallel()
	p, err := Parse([]byte("verify: [make]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := p.PRTitle(prSample); ok || !p.ResolverDraft() || p.ResolverLabels() != nil || p.PauseLabels() != nil || !p.RebuildWhenDestMoves() ||
		!slices.Equal(p.HoldAutoMerge(), []string{HoldKeptCommits}) {
		t.Fatalf("defaults: %+v", p.PR)
	}
}

func TestPRSectionParses(t *testing.T) {
	t.Parallel()
	in := `pr:
  title: 'UPSTREAM-SYNC: {{.Onto.Ref}} ({{.Onto.Short}}) into {{.Dest.Branch}}'
  pause-labels: [rebase/manual]
  needs-resolver: [labels]
  needs-resolver-labels: [do-not-merge/hold, rebase/agent]
  rebuild-when-dest-moves: false
`
	p, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	title, ok, err := p.PRTitle(PRTitleData{Onto: OntoRef{SHA: "abc", Short: "abc", Ref: "v1.31.0"}, Dest: DestRef{Branch: "release-4.18"}})
	if err != nil || !ok || title != "UPSTREAM-SYNC: v1.31.0 (abc) into release-4.18" {
		t.Fatalf("title %q %v %v", title, ok, err)
	}
	if p.ResolverDraft() || !slices.Equal(p.ResolverLabels(), []string{"do-not-merge/hold", "rebase/agent"}) ||
		!slices.Equal(p.PauseLabels(), []string{"rebase/manual"}) || p.RebuildWhenDestMoves() {
		t.Fatalf("%+v", p.PR)
	}
}

// The list replaces the default, and an empty one holds nothing. A session
// keeps the policy as JSON, so an empty list has to come back as one. A policy
// that does not name the setting keeps the bytes that older builds write.
func TestHoldAutoMerge(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][]string{
		"pr:\n  title: x\n":            {HoldKeptCommits},
		"pr:\n  hold-auto-merge: []\n": {},
		"pr:\n  hold-auto-merge: [resolutions, accepted-findings]\n": {HoldResolutions, HoldAcceptedFindings},
	} {
		p, err := Parse([]byte(in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var saved Policy
		if err := json.Unmarshal(b, &saved); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(p.HoldAutoMerge(), want) || !slices.Equal(saved.HoldAutoMerge(), want) {
			t.Errorf("%q holds for %q, and for %q once saved, want %q", in, p.HoldAutoMerge(), saved.HoldAutoMerge(), want)
		}
		if named := strings.Contains(in, "hold-auto-merge"); strings.Contains(string(b), "hold_auto_merge") != named {
			t.Errorf("%q is saved as %s", in, b)
		}
	}
}

// Every pr: value that could drop or change a requirement is refused
// with the line to fix.
func TestPRSectionFailsClosed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"pr: {}\n", "line 1: pr must set at least one of"},
		{"pr: [x]\n", "line 1: each pr must be a mapping"},
		{"pr:\n  title: x\n  title: y\n", "line 3: pr sets title twice"},
		{"pr:\n  labels: [x]\n", "line 2: unknown key labels in pr"},
		{"pr:\n  title: '{{.Nope}}'\n", "line 2: pr.title is not a valid template"},
		{"pr:\n  title: '{{.Onto.Branch}}'\n", "pr.title is not a valid template"},
		{"pr:\n  title: '{{'\n", "pr.title is not a valid template"},
		{"pr:\n  title: 3\n", "pr.title must be a nonempty string"},
		{"pr:\n  title: '{{if false}}x{{end}}'\n", "pr.title renders as an empty title"},
		{"pr:\n  title: \"a\\nb\"\n", "pr.title must render as one line"},
		{"pr:\n  pause-labels: hold\n", "line 2: pr.pause-labels must list"},
		{"pr:\n  pause-labels: [hold, hold]\n", "pr.pause-labels lists \"hold\" twice"},
		{"pr:\n  pause-labels: [3]\n", "each pr.pause-labels entry must be a nonempty one-line string"},
		{"pr:\n  needs-resolver: []\n", "pr.needs-resolver must list at least one entry"},
		{"pr:\n  needs-resolver: [hold]\n", "line 2: pr.needs-resolver entry \"hold\" is not draft or labels"},
		{"pr:\n  needs-resolver: [draft, draft]\n", "lists \"draft\" twice"},
		{"pr:\n  needs-resolver: [draft, labels]\n", "line 2: pr.needs-resolver lists labels, so pr.needs-resolver-labels must name"},
		{"pr:\n  needs-resolver-labels: [hold]\n", "line 2: pr.needs-resolver-labels applies only when pr.needs-resolver lists labels"},
		{"pr:\n  needs-resolver: [labels]\n  needs-resolver-labels: []\n", "pr.needs-resolver-labels must list at least one entry"},
		{"pr:\n  pause-labels: [hold]\n  needs-resolver: [labels]\n  needs-resolver-labels: [agent, hold]\n", "line 4: label \"hold\" is both a pause label and a needs-resolver label"},
		{"pr:\n  title: x\n  hold-auto-merge: [kept-commits, resolved]\n", "line 3: pr.hold-auto-merge entry \"resolved\" is not one of kept-commits, resolutions, accepted-findings, dropped-carries"},
		{"pr:\n  hold-auto-merge:\n    - kept-commits\n    - not-ready\n", "line 4: pr.hold-auto-merge entry \"not-ready\" is not one of"},
		{"pr:\n  hold-auto-merge: [resolutions, resolutions]\n", "pr.hold-auto-merge lists \"resolutions\" twice"},
		{"pr:\n  hold-auto-merge: true\n", "line 2: pr.hold-auto-merge must list"},
		{"pr:\n  hold-auto-merge:\n", "line 2: pr.hold-auto-merge must list"},
		{"pr:\n  rebuild-when-dest-moves: 'no'\n", "pr.rebuild-when-dest-moves must be true or false"},
		{"pr:\n  rebuild-when-dest-moves: yes\n", "pr.rebuild-when-dest-moves must be true or false"},
	} {
		_, err := Parse([]byte(c.in))
		var pe *Error
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an *Error containing %q", c.in, err, c.want)
		}
	}
}
