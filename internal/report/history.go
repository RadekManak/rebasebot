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
	Unchecked int `json:"unchecked"`
	// Others are the merges that brought in another line, newest first.
	// None of them is checked.
	Others      []OtherMerge `json:"other_merges"`
	NextActions []Action     `json:"next_actions"`
}

// UncheckedOthers counts the merges of other branches that somebody made
// by hand.
func (h *History) UncheckedOthers() int {
	n := 0
	for _, o := range h.Others {
		if !o.Own {
			n++
		}
	}
	return n
}

// OtherMerge is a merge of two lines with no commit of the fork in common,
// though upstream's branch holds neither of them: a merge of another
// upstream branch, or of a branch that somebody started from upstream.
// History does not say which side is upstream's, so it is not checked.
type OtherMerge struct {
	SHA     string   `json:"sha"`
	Subject string   `json:"subject"`
	Parents []string `json:"parents"`
	// Own says that the merge is the one Git itself makes of its parents,
	// so nobody chose what to leave out.
	Own      bool   `json:"own"`
	Evidence string `json:"evidence"`
	// Command audits it as a sync. It is empty when no command can.
	Command string `json:"command,omitempty"`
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
	p.line("Found %s of %s in the history of %s.", plural(len(h.Syncs), "sync merge", "sync merges"), h.upstream(), where)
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
	p.others(h)
	p.gap()
	p.r = &Report{Outcome: h.Outcome, Reason: h.Reason}
	p.outcome()
	p.actions("Next", h.NextActions)
}

// others lists the merges of other branches that somebody made by hand,
// and counts the rest.
func (p *printer) others(h *History) {
	if len(h.Others) == 0 {
		return
	}
	p.gap()
	n := h.UncheckedOthers()
	if n > 0 {
		p.line("%s in, which %s does not hold. Name its upstream with --onto to check it:", plural(n, "merge brought another branch", "merges brought other branches"), h.upstream())
		for _, o := range h.Others {
			if o.Own {
				continue
			}
			p.write("  " + p.paint("·", dim) + " " + p.paint(abbrev(o.SHA), dim) + " " + clip(o.Subject) + "  " + p.paint("[not checked]", dim))
			p.write("      " + p.paint("of "+strings.Join(shortAll(o.Parents), " and ")+"; "+p.prose(o.Evidence), dim))
		}
	}
	if own := len(h.Others) - n; own > 0 {
		p.line("%s in with Git's own merge, so nobody chose what to leave out.", plural(own, "merge brought another branch", "merges brought other branches"))
	}
}

func shortAll(xs []string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = abbrev(x)
	}
	return out
}

// upstream is the audited upstream branch as people write it.
func (h *History) upstream() string {
	return strings.TrimPrefix(strings.TrimPrefix(h.OntoArg, "refs/remotes/"), "refs/heads/")
}

func syncCommits(h *History) []string {
	var xs []string
	for _, s := range h.Syncs {
		xs = append(xs, s.SyncMerge, s.DestTip, s.Onto)
	}
	for _, o := range h.Others {
		xs = append(append(xs, o.SHA), o.Parents...)
	}
	return xs
}
