package report

import (
	"fmt"
	"io"
	"strings"
)

// Listing is the result of status --all: every saved session in the
// repository, read without changing anything.
type Listing struct {
	Version int    `json:"version"`
	Command string `json:"command"`
	Reason  string `json:"reason"`
	// Root is the directory that holds the sessions.
	Root     string         `json:"root"`
	Sessions []SessionEntry `json:"sessions"`
	// OrphanWorktrees lists leftover repair worktrees under
	// .rebasebot/wt/<id>/ whose session no longer exists.
	OrphanWorktrees []string `json:"orphan_worktrees,omitempty"`
	NextActions     []Action `json:"next_actions"`
}

// SessionEntry is one saved session in a listing. Error is set, and the
// other fields may be empty, when its record cannot be read.
type SessionEntry struct {
	ID  string `json:"id"`
	Dir string `json:"dir"`
	// LastCommand is the command that last saved the session.
	LastCommand string  `json:"last_command,omitempty"`
	DestTip     string  `json:"dest_tip,omitempty"`
	Onto        string  `json:"onto,omitempty"`
	Head        string  `json:"head,omitempty"`
	Ref         string  `json:"ref,omitempty"`
	Outcome     Outcome `json:"outcome,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	Carries     int     `json:"carries"`
	Decisions   int     `json:"decisions"`
	Repair      *Repair `json:"repair,omitempty"`
	// RepairPresent says whether the open repair's worktree still exists.
	RepairPresent bool     `json:"repair_present,omitempty"`
	Stop          *Stop    `json:"stop,omitempty"`
	Error         string   `json:"error,omitempty"`
	NextActions   []Action `json:"next_actions"`
}

// WriteListing renders status --all for a terminal.
func WriteListing(w io.Writer, l *Listing, o TextOptions) {
	p := newPrinter(w, nil, o)
	p.line("%s. Nothing changed.", Capitalize(l.Reason))
	for _, s := range l.Sessions {
		p.gap()
		if s.Error != "" {
			p.line("Session %s cannot be read: %s", s.ID, s.Error)
			p.line("  State dir %s", p.path(s.Dir))
			continue
		}
		p.write(p.paint("Session "+s.ID, bold) + p.prose(fmt.Sprintf(" · %s onto %s · %s: %s.", abbrev(s.DestTip), abbrev(s.Onto), s.Outcome, s.Reason)))
		p.line("  Last saved by rebasebot %s.", s.LastCommand)
		p.line("  State dir %s", p.path(s.Dir))
		if s.Head != "" {
			p.line("  %s, head %s at %s.", Capitalize(Plural(s.Carries, "carry", "carries")), abbrev(s.Head), s.Ref)
		} else {
			p.line("  Nothing replayed; the plan does not reproduce the destination.")
		}
		if s.Decisions > 0 {
			p.line("  %s recorded locally.", Capitalize(Plural(s.Decisions, "decision", "decisions")))
		}
		if s.Stop != nil && s.Stop.At != "" {
			p.line("  Replay stopped at %s (--stop-at %s).", abbrev(s.Stop.At), s.Stop.Arg())
		}
		if rep := s.Repair; rep != nil {
			where := "in " + p.path(rep.Worktree)
			if !s.RepairPresent {
				where = "; its worktree " + p.path(rep.Worktree) + " is gone"
			}
			p.line("  Open repair · %s · %s %s", abbrev(rep.Carry), rep.Subject, where)
		}
		for _, a := range s.NextActions {
			p.line("  %s", Capitalize(a.Description))
			p.command("    ", a.Command)
		}
	}
	if len(l.OrphanWorktrees) > 0 {
		p.gap()
		p.line("Orphan repair worktrees with no saved session (%d):", len(l.OrphanWorktrees))
		for _, wt := range l.OrphanWorktrees {
			p.line("  %s", p.path(wt))
		}
		p.line("  Review anything you need there, then remove with git worktree remove --force <path>.")
	}
	p.actions("Next", l.NextActions)
}

// InitResult is the result of init: the skeleton policy and where it was
// written, or would be with --dry-run.
type InitResult struct {
	Version     int      `json:"version"`
	Command     string   `json:"command"`
	Path        string   `json:"path"`
	Written     bool     `json:"written"`
	Replaced    bool     `json:"replaced"`
	DryRun      bool     `json:"dry_run"`
	Content     string   `json:"content"`
	Summary     []string `json:"summary"`
	NextActions []Action `json:"next_actions"`
}

// WriteInit renders init for a terminal. A preview shows the skeleton.
func WriteInit(w io.Writer, r *InitResult, o TextOptions) {
	p := newPrinter(w, nil, o)
	for _, l := range r.Summary {
		p.line("%s", l)
	}
	if r.DryRun {
		p.gap()
		for _, l := range strings.Split(strings.TrimRight(r.Content, "\n"), "\n") {
			p.write("    " + l)
		}
	}
	p.actions("Next", r.NextActions)
}
