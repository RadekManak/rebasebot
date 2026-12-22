package report

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

// History is the result of audit without --sync: every sync merge found
// in the history of HEAD, newest first, with the verdict on each one
// checked.
type History struct {
	Version int     `json:"version"`
	Command string  `json:"command"`
	Outcome Outcome `json:"outcome"`
	Reason  string  `json:"reason"`
	// Head is the commit whose history was searched, and Branch its
	// branch when HEAD is on one.
	Head   string `json:"head"`
	Branch string `json:"branch,omitempty"`
	// Onto and OntoArg name the upstream that tells a sync from an
	// ordinary merge.
	Onto    string     `json:"onto"`
	OntoArg string     `json:"onto_arg"`
	Syncs   []PastSync `json:"syncs"`
	// Unchecked counts the replay syncs beyond the limit, which have no
	// outcome.
	Unchecked   int      `json:"unchecked"`
	NextActions []Action `json:"next_actions"`
}

// PastSync is one sync merge in a History. Error is set, with no outcome,
// when the merge cannot be audited.
type PastSync struct {
	SyncMerge string `json:"sync_merge"`
	Subject   string `json:"subject"`
	// Strategy is merge, or replay for a sync merge that replayed carries
	// follow.
	Strategy string `json:"strategy,omitempty"`
	DestTip  string `json:"dest_tip,omitempty"`
	Onto     string `json:"onto,omitempty"`
	// Clean says that a merge sync landed exactly Git's own merge.
	Clean   bool     `json:"clean"`
	Landing *Landing `json:"landing,omitempty"`
	Outcome Outcome  `json:"outcome,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	// Findings counts the open checks. One the merge has and the sync's
	// last commit keeps counts once.
	Findings int `json:"findings,omitempty"`
	// Flagged are the paths the findings name, and VendoredFiles counts
	// those that a vendored-modules flag lists. Command shows them.
	Flagged       []string `json:"flagged,omitempty"`
	VendoredFiles int      `json:"vendored_files,omitempty"`
	Error         string   `json:"error,omitempty"`
	// Command audits this sync alone and shows its findings.
	Command string `json:"command"`
}

// WriteHistory renders audit without --sync for a terminal: one line for
// each sync, and the findings each needs reviewed.
func WriteHistory(w io.Writer, h *History, o TextOptions) {
	p := newPrinter(w, nil, o)
	for _, s := range append([]string{h.Head, h.Onto}, syncCommits(h)...) {
		if len(s) >= 12 {
			p.known[s[:12]] = true
		}
	}
	where := abbrev(h.Head)
	if h.Branch != "" {
		where = h.Branch + " (" + where + ")"
	}
	up := strings.TrimPrefix(strings.TrimPrefix(h.OntoArg, "refs/remotes/"), "refs/heads/")
	p.line("Found %s of %s in the history of %s.", plural(len(h.Syncs), "sync merge", "sync merges"), up, where)
	p.line("A sync landed by squash or rebase leaves no merge, so it is not listed.")
	if len(h.Syncs) > 0 {
		p.gap()
	}
	for _, s := range h.Syncs {
		mark, st, verdict := "✓", green, "passed"
		if s.Clean {
			verdict = "passed; the same tree as Git's own merge"
		}
		switch {
		case s.Error != "":
			mark, st, verdict = "✗", red, "cannot be audited: "+s.Error
		case s.Outcome == "":
			mark, st, verdict = "·", dim, "replay sync, not checked"
		case s.Outcome != Ready:
			mark, st, verdict = "?", yellow, plural(s.Findings, "finding", "findings")
			where := limit(s.Flagged, 4)
			if n := len(s.Flagged) - 4; n > 0 {
				where = append(slices.Clone(where), plural(n, "other path", "other paths"))
			}
			if s.VendoredFiles > 0 {
				where = append(slices.Clone(where), plural(s.VendoredFiles, "vendored file", "vendored files"))
			}
			if len(where) > 0 {
				verdict += " in " + strings.Join(where, ", ")
			}
		}
		p.write("  " + p.paint(mark, st) + " " + p.paint(abbrev(s.SyncMerge), dim) + " " + clip(s.Subject) + "  " + p.paint("["+p.prose(verdict)+"]", st))
		if s.DestTip == "" {
			continue
		}
		d := fmt.Sprintf("upstream %s into %s", abbrev(s.Onto), abbrev(s.DestTip))
		if s.Strategy == "replay" {
			d = fmt.Sprintf("carries of %s replayed onto upstream %s", abbrev(s.DestTip), abbrev(s.Onto))
		}
		if l := s.Landing; l != nil {
			if l.Merge != "" {
				d += ", landed by merge " + abbrev(l.Merge)
			}
			if n := len(l.Commits); n > 0 {
				d += " with " + plural(n, "commit", "commits") + " after the merge"
			}
		}
		p.write("      " + p.paint(d, dim))
	}
	p.gap()
	p.r = &Report{Outcome: h.Outcome, Reason: h.Reason}
	p.outcome()
	p.actions("Next", h.NextActions)
}

func syncCommits(h *History) []string {
	var xs []string
	for _, s := range h.Syncs {
		xs = append(xs, s.SyncMerge, s.DestTip, s.Onto)
	}
	return xs
}
