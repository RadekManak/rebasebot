package report

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// CheckAnalysis names every note the policy's analyze command returned.
// Its Kind is the analyzer's own check name.
const CheckAnalysis = "analysis"

// AdvisoryStatus is how an analyze or triage command ended.
type AdvisoryStatus string

const (
	// AdvisoryDisabled means the command never runs for this candidate,
	// and AdvisoryDeferred that it waits for a complete one.
	AdvisoryDisabled    AdvisoryStatus = "disabled"
	AdvisoryDeferred    AdvisoryStatus = "deferred"
	AdvisoryComplete    AdvisoryStatus = "complete"
	AdvisoryUnavailable AdvisoryStatus = "unavailable"
)

// Analysis is the run of the policy's analyze command on this candidate.
// Its notes are on the results they name. A report without one has no
// analyze command.
type Analysis struct {
	Status  AdvisoryStatus `json:"status"`
	Command string         `json:"command"`
	// Reason says why the command did not run or its response was
	// discarded.
	Reason string `json:"reason,omitempty"`
	// Notes counts the notes the command returned.
	Notes int `json:"notes,omitempty"`
	// Output holds the last lines the command wrote to stderr, when its
	// response was discarded.
	Output []string `json:"output,omitempty"`
	// Key identifies the command, its scripts and what it read, so a
	// response is reused only for the same question.
	Key string `json:"key,omitempty"`
}

// Triage is what the policy's triage command said about one group of
// findings. It explains them and decides nothing.
type Triage struct {
	// Group is an original carry, or one of the groups below.
	Group  string         `json:"group"`
	Status AdvisoryStatus `json:"status"`
	Text   string         `json:"text,omitempty"`
	Reason string         `json:"reason,omitempty"`
	Key    string         `json:"key"`
}

// Groups of findings that belong to no single carry.
const (
	GroupMerge      = "merge"
	GroupRegenerate = policy.Regenerate
	GroupRefresh    = policy.Refresh
	GroupFinal      = "final"
)

// Cite is one location an advisory note cites, in the file as Commit has
// it.
type Cite struct {
	Commit  string `json:"commit"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
	// Origins says where each cited line came from, as Git blame reports
	// it for Commit.
	Origins []Span `json:"origins"`
	// Head is where the cited lines are in the candidate head, or unset
	// when they are not there unchanged or could be in several places.
	Head *Place `json:"head,omitempty"`
}

// Place is a range of lines in a file of the candidate head.
type Place struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
}

// Origins of a cited line.
const (
	// OriginUpstream is a commit of the upstream range being synced, and
	// OriginHistory anything older.
	OriginUpstream = "upstream"
	OriginHistory  = "history"
	// OriginCarry is a downstream change, OriginMerge an edit a merge
	// commit made itself.
	OriginCarry = "carry"
	OriginMerge = "merge"
	// OriginRegenerate and OriginRefresh are the preparation commits.
	OriginRegenerate = policy.Regenerate
	OriginRefresh    = policy.Refresh
	OriginUnknown    = "unknown"
)

// Span is a run of cited lines with one origin.
type Span struct {
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
	Origin  string `json:"origin"`
	// Commit is the commit Git blame names, and Carries the original
	// downstream commits it holds.
	Commit  string   `json:"commit,omitempty"`
	Carries []string `json:"carries,omitempty"`
}

// Advisory reports whether c is a note to review: one the analyzer wrote, a
// line-level finding that a rule or generated path makes advisory, a part of
// a change that leaves the fork, a carry whose pull request upstream merged in
// another form, one that upstream has too and has worked on since, the
// commits that a carry folds, or a whole conflict that a commit of the fork
// holds. Other notes record how the tool worked.
func (c Check) Advisory() bool {
	return c.Result == Note && c.Kind != "" && slices.Contains([]string{CheckAnalysis, CheckForkChange, CheckCarryOrigin, CheckFolded, "no-new-markers", "upstream-preserved", "intent-preserved"}, c.Name)
}

// OfMerge reports whether c is about what a merge of the fork decided.
func (c Check) OfMerge() bool { return c.Name == CheckFolded || c.Name == CheckRecovered }

// Shown are the lines that a summary shows below the finding: the commits
// that a carry folds, what a merge gave up, or what upstream's version of a
// carry does not contain. It has the first of many.
func (c Check) Shown() []string {
	const n = 10
	switch {
	case !c.OfMerge() && c.Name != CheckForkChange:
		return nil
	case len(c.Lines) <= n+1:
		return c.Lines
	}
	where := "rebasebot show"
	switch {
	case c.Kind == ForkChangePartlyMerged && c.Result == Flag:
		where += " " + abbrev(c.Commit)
	case c.Name == CheckForkChange:
		where = "rebasebot report --json --full"
	}
	return append(slices.Clone(c.Lines[:n]), fmt.Sprintf("and %d more, which %s lists", len(c.Lines)-n, where))
}

// Source names the check that a note comes from. For a note the analyze
// command wrote, that is the analysis and not what the note calls itself.
func (c Check) Source() string {
	if c.Name == CheckAnalysis {
		return c.Name + " (" + c.Kind + ")"
	}
	return c.Name
}

// ReviewNotes counts the advisory notes on the results and the final tree.
func (r *Report) ReviewNotes() int {
	n := 0
	count := func(cs []Check) {
		for _, c := range cs {
			if c.Advisory() {
				n++
			}
		}
	}
	for _, res := range r.Results {
		count(res.Checks)
	}
	count(r.FinalChecks)
	return n
}

// GroupOf names the group a result's findings belong to.
func (r *Report) GroupOf(res Result) string {
	if r.Plan.Merge() {
		return GroupMerge
	}
	return res.Carry.SHA
}

// TriageOf returns what triage said about a group, or nil.
func (r *Report) TriageOf(group string) *Triage {
	for i := range r.Triage {
		if r.Triage[i].Group == group {
			return &r.Triage[i]
		}
	}
	return nil
}

// Where names the cited lines in their file.
func (c Cite) Where() string { return where(c.Path, c.Line, c.EndLine) }

// Where names the lines in the head's file.
func (p Place) Where() string { return where(p.Path, p.Line, p.EndLine) }

func where(path string, line, end int) string {
	if end > line {
		return fmt.Sprintf("%s:%d-%d", path, line, end)
	}
	return fmt.Sprintf("%s:%d", path, line)
}

// Origin says where the cited lines came from. name shortens a commit.
func (c Cite) Origin(name func(string) string) string {
	var out []string
	for _, s := range c.Origins {
		text := s.text(name)
		if len(c.Origins) > 1 {
			lines := fmt.Sprintf("line %d", s.Line)
			if s.EndLine > s.Line {
				lines = fmt.Sprintf("lines %d-%d", s.Line, s.EndLine)
			}
			text = lines + " " + text
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

func (s Span) text(name func(string) string) string {
	switch s.Origin {
	case OriginUpstream:
		return "upstream in this range (" + name(s.Commit) + ")"
	case OriginHistory:
		return "older history (" + name(s.Commit) + ")"
	case OriginCarry:
		var cs []string
		for _, c := range s.Carries {
			cs = append(cs, name(c))
		}
		if len(cs) == 1 {
			return "from carry " + cs[0]
		}
		return "from carries " + strings.Join(cs, " ")
	case OriginMerge:
		return "edited in merge " + name(s.Commit)
	case OriginRegenerate, OriginRefresh:
		return "written by " + s.Origin + " (" + name(s.Commit) + ")"
	}
	return "of unknown origin"
}
