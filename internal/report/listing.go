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
	Root        string         `json:"root"`
	Sessions    []SessionEntry `json:"sessions"`
	NextActions []Action       `json:"next_actions"`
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
func WriteListing(w io.Writer, l *Listing) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	p("%s. Nothing changed.", capitalize(l.Reason))
	for _, s := range l.Sessions {
		p("")
		if s.Error != "" {
			p("Session %s cannot be read: %s", s.ID, s.Error)
			p("  State dir %s", s.Dir)
			continue
		}
		p("Session %s · %s onto %s · %s: %s.", s.ID, short(s.DestTip), short(s.Onto), s.Outcome, s.Reason)
		p("  Last saved by rebasebot %s.", s.LastCommand)
		p("  State dir %s", s.Dir)
		if s.Head != "" {
			p("  %s, head %s at %s.", capitalize(plural(s.Carries, "carry", "carries")), short(s.Head), s.Ref)
		} else {
			p("  Nothing replayed; the plan does not reproduce the destination.")
		}
		if s.Decisions > 0 {
			p("  %s recorded locally.", capitalize(plural(s.Decisions, "decision", "decisions")))
		}
		if s.Stop != nil && s.Stop.At != "" {
			p("  Replay stopped at %s (--stop-at %s).", short(s.Stop.At), s.Stop.Arg())
		}
		if rep := s.Repair; rep != nil {
			where := "in " + rep.Worktree
			if !s.RepairPresent {
				where = "; its worktree " + rep.Worktree + " is gone"
			}
			p("  Open repair · %s · %s %s", short(rep.Carry), rep.Subject, where)
		}
		for _, a := range s.NextActions {
			p("  To %s, run %s", a.Description, a.Command)
		}
	}
	if len(l.NextActions) > 0 {
		p("")
		for _, a := range l.NextActions {
			p("To %s, run %s", a.Description, a.Command)
		}
	}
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
func WriteInit(w io.Writer, r *InitResult) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	for _, l := range r.Summary {
		p("%s", l)
	}
	if r.DryRun {
		p("")
		for _, l := range strings.Split(strings.TrimRight(r.Content, "\n"), "\n") {
			p("    %s", l)
		}
	}
	if len(r.NextActions) > 0 {
		p("")
		for _, a := range r.NextActions {
			p("To %s, run %s", a.Description, a.Command)
		}
	}
}
