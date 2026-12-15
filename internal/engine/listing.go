package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// StatusAll lists every saved session in the repository with the exact
// --state-dir commands that continue it. It changes nothing and takes no
// lock. A record that cannot be read is listed with the reason instead
// of stopping the listing.
func StatusAll(dir string) (*report.Listing, error) {
	g := git.Repo{Dir: dir}
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	l := &report.Listing{Version: report.Version, Command: "status", Root: root, Sessions: []report.SessionEntry{}, NextActions: []report.Action{}}
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	bad := 0
	known := map[string]bool{}
	for _, e := range entries {
		// The lock and temporary files start with a dot; sessions never do.
		if strings.HasPrefix(e.Name(), ".") || !e.IsDir() {
			continue
		}
		known[e.Name()] = true
		d := filepath.Join(root, e.Name())
		s := listEntry(d)
		if s.Error != "" {
			bad++
		}
		l.Sessions = append(l.Sessions, s)
	}
	l.OrphanWorktrees = orphanWorktrees(g, known)
	switch n := len(l.Sessions); {
	case n == 0:
		l.Reason = "no saved sessions in this repository"
		l.NextActions = append(l.NextActions, report.Action{Command: "rebasebot sync --onto <upstream> --no-publish", Description: "start a local sync"})
	case bad > 0:
		l.Reason = fmt.Sprintf("%s in %s, %d unreadable", plural(n, "saved session", "saved sessions"), root, bad)
	default:
		l.Reason = fmt.Sprintf("%s in %s", plural(n, "saved session", "saved sessions"), root)
	}
	return l, nil
}

// orphanWorktrees lists leftover repair worktrees under .rebasebot/wt/<id>/
// whose session directory no longer exists.
func orphanWorktrees(g git.Repo, known map[string]bool) []string {
	main, err := mainWorktree(g)
	if err != nil {
		return nil
	}
	base := filepath.Join(main, ".rebasebot", "wt")
	sessions, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []string
	for _, se := range sessions {
		if !se.IsDir() || known[se.Name()] {
			continue
		}
		sdir := filepath.Join(base, se.Name())
		wts, err := os.ReadDir(sdir)
		if err != nil {
			continue
		}
		for _, w := range wts {
			if w.IsDir() {
				out = append(out, filepath.Join(sdir, w.Name()))
			}
		}
	}
	slices.Sort(out)
	return out
}

// listEntry summarizes one session directory.
func listEntry(d string) report.SessionEntry {
	s := report.SessionEntry{ID: filepath.Base(d), Dir: d, NextActions: []report.Action{}}
	r, err := read(d)
	if err != nil {
		s.Error = err.Error()
		return s
	}
	s.LastCommand, s.DestTip, s.Onto, s.Head, s.Ref = r.Command, r.Inputs.DestTip, r.Inputs.Onto, r.Head, r.Session.Ref
	s.Outcome, s.Reason, s.Carries, s.Decisions = r.Outcome, r.Reason, len(r.Plan.Carries), activeDecisions(r)
	s.Stop = r.Stop
	state := " --state-dir " + quote(d)
	s.NextActions = append(s.NextActions, report.Action{Command: "rebasebot status" + state, Description: "show its progress, local edits and next step"})
	switch rep := r.Repair; {
	case rep != nil:
		s.Repair, s.RepairPresent = rep, exists(rep.Worktree)
		if s.RepairPresent {
			s.NextActions = append(s.NextActions, report.Action{Command: "rebasebot continue" + state, Description: "save and verify the edits in " + rep.Worktree})
		} else {
			s.NextActions = append(s.NextActions, report.Action{Command: "rebasebot next" + state, Description: "recreate the repair worktree for " + short(rep.Carry)})
		}
	case r.Head == "":
		s.NextActions = append(s.NextActions, report.Action{Command: "rebasebot plan --onto " + quote(r.Inputs.Onto) + " --explain", Description: "see why the plan does not reproduce the destination"})
	default:
		if k := nextTarget(r); k >= 0 {
			s.NextActions = append(s.NextActions, report.Action{Command: "rebasebot next" + state,
				Description: fmt.Sprintf("open %s · %s in a repair worktree", short(r.Results[k].Carry.SHA), r.Results[k].Carry.Subject)})
		}
	}
	s.NextActions = append(s.NextActions, report.Action{Command: "rebasebot report" + state, Description: "show the saved result"})
	return s
}
