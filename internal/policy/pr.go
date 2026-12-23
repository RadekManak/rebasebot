package policy

import (
	"fmt"
	"slices"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v3"
)

// Ways to mark a PR that needs a resolver.
const (
	NeedsResolverDraft  = "draft"
	NeedsResolverLabels = "labels"
)

// Conditions that pr.hold-auto-merge can list.
const (
	// HoldKeptCommits is a PR that names commits which people pushed to its
	// branch and which it lacks.
	HoldKeptCommits = "kept-commits"
	// HoldResolutions is a carry that a person or an agent resolved or edited,
	// HoldAcceptedFindings a finding that one accepted, and HoldDroppedCarries
	// a carry that one dropped, also with --exclude-commits.
	HoldResolutions      = "resolutions"
	HoldAcceptedFindings = "accepted-findings"
	HoldDroppedCarries   = "dropped-carries"
)

var holdConditions = []string{HoldKeptCommits, HoldResolutions, HoldAcceptedFindings, HoldDroppedCarries}

// PR is the pr: section: how the tool titles and marks the PR it
// publishes. Unset fields keep their defaults, which the methods on
// Policy apply.
type PR struct {
	// Title is a text/template over PRTitleData.
	Title       string   `json:"title,omitempty"`
	PauseLabels []string `json:"pause_labels,omitempty"`
	// NeedsResolver lists draft, labels or both.
	NeedsResolver        []string `json:"needs_resolver,omitempty"`
	NeedsResolverLabels  []string `json:"needs_resolver_labels,omitempty"`
	RebuildWhenDestMoves *bool    `json:"rebuild_when_dest_moves,omitempty"`
	// HoldAutoMerge is nil when unset. An empty list holds nothing.
	HoldAutoMerge []string `json:"hold_auto_merge,omitzero"`
}

// OntoRef is the upstream commit a PR title names. Ref is the ref or
// tag passed to --onto, or Short when that was a commit ID.
type OntoRef struct {
	SHA, Short, Ref string
}

// DestRef is the destination a PR title names: its tip and the branch
// the PR targets.
type DestRef struct {
	SHA, Short, Branch string
}

// PRTitleData is what pr.title can use.
type PRTitleData struct {
	Onto OntoRef
	Dest DestRef
}

var prSample = PRTitleData{
	Onto: OntoRef{SHA: strings.Repeat("b", 40), Short: strings.Repeat("b", 12), Ref: "v1.2.3"},
	Dest: DestRef{SHA: strings.Repeat("c", 40), Short: strings.Repeat("c", 12), Branch: "main"},
}

// PRTitle renders pr.title, or returns false when the policy sets none.
func (p Policy) PRTitle(d PRTitleData) (string, bool, error) {
	if p.PR == nil || p.PR.Title == "" {
		return "", false, nil
	}
	t, err := renderTitle(p.PR.Title, d)
	return t, true, err
}

// PauseLabels are the labels that stop sync from touching an open PR.
func (p Policy) PauseLabels() []string {
	if p.PR == nil {
		return nil
	}
	return p.PR.PauseLabels
}

// ResolverDraft reports whether a PR that needs a resolver is a draft.
func (p Policy) ResolverDraft() bool {
	return p.PR == nil || p.PR.NeedsResolver == nil || slices.Contains(p.PR.NeedsResolver, NeedsResolverDraft)
}

// ResolverLabels are the labels a PR that needs a resolver gets.
func (p Policy) ResolverLabels() []string {
	if p.PR == nil || !slices.Contains(p.PR.NeedsResolver, NeedsResolverLabels) {
		return nil
	}
	return p.PR.NeedsResolverLabels
}

// RebuildWhenDestMoves reports whether sync rebuilds an open PR with no
// resolver work when only the destination moved.
func (p Policy) RebuildWhenDestMoves() bool {
	return p.PR == nil || p.PR.RebuildWhenDestMoves == nil || *p.PR.RebuildWhenDestMoves
}

// HoldAutoMerge are the conditions that keep a ready PR from merging on its
// own.
func (p Policy) HoldAutoMerge() []string {
	if p.PR == nil || p.PR.HoldAutoMerge == nil {
		return []string{HoldKeptCommits}
	}
	return p.PR.HoldAutoMerge
}

func renderTitle(text string, d PRTitleData) (string, error) {
	t, err := template.New("title").Option("missingkey=error").Parse(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, d); err != nil {
		return "", err
	}
	return b.String(), nil
}

var prKeys = []string{"title", "pause-labels", "needs-resolver", "needs-resolver-labels", "rebuild-when-dest-moves", "hold-auto-merge"}

func prEntries(v *yaml.Node) (*PR, error) {
	f, err := entries(v, "pr", prKeys, nil)
	if err != nil {
		return nil, err
	}
	if len(f) == 0 {
		return nil, &Error{Line: v.Line, Msg: "pr must set at least one of " + strings.Join(prKeys, ", ")}
	}
	out := &PR{}
	if tv, ok := f["title"]; ok {
		if out.Title, err = text("pr.title", tv); err != nil {
			return nil, err
		}
		got, err := renderTitle(out.Title, prSample)
		switch {
		case err != nil:
			return nil, &Error{Line: tv.Line, Msg: fmt.Sprintf("pr.title is not a valid template: %v; it can use .Onto with .SHA, .Short and .Ref, and .Dest with .SHA, .Short and .Branch", err)}
		case strings.ContainsAny(got, "\n\x00"):
			return nil, &Error{Line: tv.Line, Msg: "pr.title must render as one line"}
		case strings.TrimSpace(got) == "":
			return nil, &Error{Line: tv.Line, Msg: "pr.title renders as an empty title"}
		}
	}
	if lv, ok := f["pause-labels"]; ok {
		if out.PauseLabels, err = labels("pr.pause-labels", lv, true); err != nil {
			return nil, err
		}
	}
	nv, hasModes := f["needs-resolver"]
	if hasModes {
		modes, err := labels("pr.needs-resolver", nv, false)
		if err != nil {
			return nil, err
		}
		for i, m := range modes {
			if m != NeedsResolverDraft && m != NeedsResolverLabels {
				return nil, &Error{Line: nv.Content[i].Line, Msg: fmt.Sprintf("pr.needs-resolver entry %q is not draft or labels", m)}
			}
		}
		out.NeedsResolver = modes
	}
	lv, hasLabels := f["needs-resolver-labels"]
	wantLabels := slices.Contains(out.NeedsResolver, NeedsResolverLabels)
	switch {
	case hasLabels && !wantLabels:
		return nil, &Error{Line: lv.Line, Msg: "pr.needs-resolver-labels applies only when pr.needs-resolver lists labels, as in needs-resolver: [draft, labels]"}
	case wantLabels && !hasLabels:
		return nil, &Error{Line: nv.Line, Msg: "pr.needs-resolver lists labels, so pr.needs-resolver-labels must name at least one label"}
	case hasLabels:
		if out.NeedsResolverLabels, err = labels("pr.needs-resolver-labels", lv, false); err != nil {
			return nil, err
		}
		for i, l := range out.NeedsResolverLabels {
			if slices.Contains(out.PauseLabels, l) {
				return nil, &Error{Line: lv.Content[i].Line, Msg: fmt.Sprintf("label %q is both a pause label and a needs-resolver label, so every sync would pause on the PR it marked", l)}
			}
		}
	}
	if bv, ok := f["rebuild-when-dest-moves"]; ok {
		if bv.Kind != yaml.ScalarNode || bv.Tag != "!!bool" {
			return nil, &Error{Line: bv.Line, Msg: "pr.rebuild-when-dest-moves must be true or false"}
		}
		b := bv.Value == "true"
		out.RebuildWhenDestMoves = &b
	}
	if hv, ok := f["hold-auto-merge"]; ok {
		if out.HoldAutoMerge, err = labels("pr.hold-auto-merge", hv, true); err != nil {
			return nil, err
		}
		for i, c := range out.HoldAutoMerge {
			if !slices.Contains(holdConditions, c) {
				return nil, &Error{Line: hv.Content[i].Line, Msg: fmt.Sprintf("pr.hold-auto-merge entry %q is not one of %s", c, strings.Join(holdConditions, ", "))}
			}
		}
	}
	return out, nil
}

// labels reads a list of distinct one-line strings. Only allowEmpty
// accepts [].
func labels(name string, v *yaml.Node, allowEmpty bool) ([]string, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 && !allowEmpty {
		return nil, &Error{Line: v.Line, Msg: name + " must list at least one entry"}
	}
	out := []string{}
	for _, it := range v.Content {
		if it.Kind != yaml.ScalarNode || it.Tag != "!!str" || strings.TrimSpace(it.Value) == "" || strings.ContainsAny(it.Value, "\n\x00") {
			return nil, &Error{Line: it.Line, Msg: "each " + name + " entry must be a nonempty one-line string; quote it if YAML reads it as another type"}
		}
		if slices.Contains(out, it.Value) {
			return nil, &Error{Line: it.Line, Msg: fmt.Sprintf("%s lists %q twice", name, it.Value)}
		}
		out = append(out, it.Value)
	}
	return out, nil
}
