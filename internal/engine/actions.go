package engine

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// ScopeActions keeps follow-up commands on the selected session when
// another session exists. The repair worktree may disappear between
// commands, so its current directory is not enough to identify a session.
func ScopeActions(r *report.Report) {
	scopeActionList(r, r.NextActions)
}

func scopeActionList(r *report.Report, actions []report.Action) {
	if r == nil || r.Session == nil || r.Session.Dir == "" {
		return
	}
	dirs, err := sessionDirs(filepath.Dir(r.Session.Dir))
	if err == nil && len(dirs) == 1 && samePath(dirs[0], r.Session.Dir) {
		return
	}
	for i, a := range actions {
		var rest string
		var ok bool
		if rest, ok = strings.CutPrefix(a.Command, "rebasebot "); !ok {
			_, rest, ok = strings.Cut(a.Command, " && rebasebot ")
		}
		if !ok || strings.Contains(rest, " --state-dir ") {
			continue
		}
		verb, _, _ := strings.Cut(rest, " ")
		switch verb {
		case "status", "next", "edit", "show", "continue", "drop", "accept", "report", "verify":
			actions[i].Command += " --state-dir " + quote(r.Session.Dir)
		}
	}
}

// syncActions lists commands that work now for a local session. Nothing
// here publishes, because this build has no publishing.
func syncActions(r *report.Report) []report.Action {
	var as []report.Action
	if k := nextTarget(r); k >= 0 {
		as = append(as, report.Action{Command: "rebasebot next",
			Description: fmt.Sprintf("open %s · %s in a repair worktree", short(r.Results[k].Carry.SHA), r.Results[k].Carry.Subject)})
	}
	for _, res := range r.Results {
		if res.Outcome == report.Pending && len(res.Conflicts) > 0 {
			as = append(as, report.Action{
				Command:     "git show " + quote(short(res.ReplayedSHA)+":"+res.Conflicts[0].Path),
				Description: fmt.Sprintf("inspect the first conflict of %s with Git's markers", short(res.Carry.SHA)),
			})
			break
		}
	}
	as = append(as,
		report.Action{Command: "rebasebot report --state-dir " + quote(r.Session.Dir), Description: "show the saved result again"},
		report.Action{Command: "rebasebot verify --state-dir " + quote(r.Session.Dir), Description: "rerun every check against the saved commits"},
	)
	if r.Head != "" {
		as = append(as, report.Action{Command: fmt.Sprintf("git log --oneline %s..%s", short(r.Inputs.DestTip), short(r.Head)),
			Description: "list the local commits"})
	}
	return as
}

func auditActions(r *report.Report) []report.Action {
	var as []report.Action
	for _, res := range r.Results {
		for _, c := range res.Checks {
			if c.Name == "upstream-preserved" && c.Result == report.Flag && c.Path != "" {
				as = append(as, report.Action{Command: fmt.Sprintf("git diff %s^ %s -- %s", short(res.ReplayedSHA), short(res.ReplayedSHA), quote(pathspec(c.Path))),
					Description: fmt.Sprintf("inspect the change in %s that the flag cites", short(res.ReplayedSHA))})
				return as
			}
		}
	}
	return as
}

// pathspec names exactly one path. Git reads *, ?, [ and \ as wildcards
// and a leading colon as magic, so such names get the literal prefix.
func pathspec(p string) string {
	if strings.ContainsAny(p, "*?[\\") || strings.HasPrefix(p, ":") {
		return ":(literal)" + p
	}
	return p
}
