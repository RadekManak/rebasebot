package engine

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// ScopeActions keeps follow-up commands on the selected session when
// another session exists. The repair worktree may disappear between
// commands, so its current directory is not enough to identify a session.
// Commands that run in dir, the caller's worktree, need no --state-dir
// when dir is bound to the session; commands that change directory
// first always get one, since that worktree may be bound to another.
// Under strategy: merge it also drops the commands the session refuses.
func ScopeActions(dir string, r *report.Report) {
	if r == nil {
		return
	}
	if r.Plan.Merge() {
		r.NextActions = slices.DeleteFunc(r.NextActions, func(a report.Action) bool {
			rest, ok := strings.CutPrefix(a.Command, "rebasebot ")
			verb, _, _ := strings.Cut(rest, " ")
			return ok && refuseMergeRepair(r, verb) != nil
		})
	}
	scopeActionList(dir, r, r.NextActions)
}

func scopeActionList(dir string, r *report.Report, actions []report.Action) {
	if r == nil || r.Session == nil || r.Session.Dir == "" {
		return
	}
	// publish takes a session that is set aside only when it is named.
	aside := false
	if dir != "" {
		mark, err := asideMark(git.Repo{Dir: dir}, r.Session.ID)
		aside = err == nil && mark != ""
	}
	dirs, err := sessionDirs(filepath.Dir(r.Session.Dir))
	if err == nil && len(dirs) == 1 && samePath(dirs[0], r.Session.Dir) && !aside {
		return
	}
	bound := dir != "" && boundSession(git.Repo{Dir: dir}) == r.Session.ID && !aside
	for i, a := range actions {
		rest, ok := strings.CutPrefix(a.Command, "rebasebot ")
		if ok && bound {
			continue
		}
		if !ok {
			_, rest, ok = strings.Cut(a.Command, " && rebasebot ")
		}
		if !ok || strings.Contains(rest, " --state-dir ") {
			continue
		}
		verb, _, _ := strings.Cut(rest, " ")
		switch verb {
		case "status", "next", "edit", "show", "continue", "drop", "accept", "arrange", "report", "verify", "publish", "push", "pr":
			actions[i].Command += " --state-dir " + quote(r.Session.Dir)
		}
	}
}

// publishActions are the commands that publish a session with a
// publish target: fold in waiting unmapped commits first, then preview
// and publish local work the PR does not have yet. A session without a
// target gets none, so a local-only sync offers no publishing.
func publishActions(r *report.Report) []report.Action {
	pub := r.Publication
	if pub == nil {
		return nil
	}
	var as []report.Action
	for _, u := range openUnmapped(r) {
		for _, c := range u.Candidates {
			as = append(as, report.Action{Command: "rebasebot edit " + short(c) + " --fold-in " + short(u.SHA),
				Description: fmt.Sprintf("fold %s · %s into %s, then run rebasebot continue", short(u.SHA), u.Subject, short(c))})
		}
		if len(u.Candidates) == 0 {
			as = append(as, report.Action{Command: "git show " + short(u.SHA),
				Description: fmt.Sprintf("inspect %s · %s and fold it into its carry with rebasebot edit <carry> --fold-in %s", short(u.SHA), u.Subject, short(u.SHA))})
		}
	}
	if len(as) > 0 || unpublished(r) == "" {
		return as
	}
	return []report.Action{
		{Command: "rebasebot publish --dry-run", Description: "preview the update to " + publishedWhere(pub)},
		{Command: "rebasebot publish", Description: "push it with a lease and update " + publishedWhere(pub)},
	}
}

func publishedWhere(pub *report.Publication) string {
	if pub.Number > 0 {
		return fmt.Sprintf("PR #%d", pub.Number)
	}
	return pub.Remote + "/" + pub.Branch
}

// unpublished says how the PR differs from the session, or "".
func unpublished(r *report.Report) string {
	pub := r.Publication
	switch {
	case pub == nil:
		return ""
	case pub.Revision == 0:
		return "nothing is published yet"
	case pub.SyncID != r.Session.ID:
		return fmt.Sprintf("the session moved to destination %s and upstream %s, which %s does not show yet", short(r.Inputs.DestTip), short(r.Inputs.Onto), publishedWhere(pub))
	case contentHash(r, pub, pub.Repo) != pub.Content:
		return fmt.Sprintf("local work differs from revision %d on %s", pub.Revision, publishedWhere(pub))
	case pub.ExpectedHead != pub.PublishedHead:
		return fmt.Sprintf("%s/%s is at %s and not at the published head %s", pub.Remote, pub.Branch, short(pub.ExpectedHead), short(pub.PublishedHead))
	}
	return ""
}

// publicationLine is status's line about published and local work.
func publicationLine(r *report.Report) string {
	pub := r.Publication
	line := fmt.Sprintf("Publish target %s/%s into %s.", pub.Remote, pub.Branch, pub.Base)
	if pub.PR != "" {
		line = fmt.Sprintf("PR #%d (%s), revision %d at %s.", pub.Number, pub.PR, pub.Revision, short(pub.PublishedHead))
	}
	if why := unpublished(r); why != "" {
		line += " Unpublished: " + why + "."
	} else {
		line += " Every local decision is published."
	}
	if n := len(openUnmapped(r)); n > 0 {
		line += fmt.Sprintf(" %s on the PR branch %s to be folded into a carry before publishing.", capital(plural(n, "commit", "commits")), needVerb(n))
	}
	return line
}

// syncActions lists commands that work now for a local session, the
// recommended one first. Only a session with a publish target offers to
// publish, and publishing leads once nothing needs repair. ScopeActions
// adds --state-dir when another session exists.
func syncActions(r *report.Report) []report.Action {
	var as []report.Action
	k := nextTarget(r)
	if k >= 0 {
		as = append(as, report.Action{Command: "rebasebot next",
			Description: fmt.Sprintf("open %s · %s in a repair worktree", short(r.Results[k].Carry.SHA), r.Results[k].Carry.Subject)})
	} else {
		as = append(partlyMergedActions(r), publishActions(r)...)
		if len(as) == 0 && r.Outcome == report.Ready && r.Publication != nil && r.Publication.PR != "" && unpublished(r) == "" {
			as = append(as, report.Action{Command: "rebasebot resume " + quote(r.Publication.PR),
				Description: fmt.Sprintf("PR #%d is up to date and ready for review; resume it in another checkout", r.Publication.Number)})
		}
	}
	for _, res := range r.Results {
		if res.Outcome == report.Pending && len(res.Conflicts) > 0 {
			// A carry folded into another's commit has no commit of its
			// own; its replayed tree holds the markers.
			at := res.ReplayedSHA
			if at == "" {
				at = res.FinalTree
			}
			as = append(as, report.Action{
				Command:     "git show " + quote(short(at)+":"+res.Conflicts[0].Path),
				Description: fmt.Sprintf("inspect the first conflict of %s with Git's markers", short(res.Carry.SHA)),
			})
			break
		}
	}
	if r.Head != "" {
		as = append(as, report.Action{Command: fmt.Sprintf("git log --oneline %s..%s", short(r.Inputs.DestTip), short(r.Head)),
			Description: "list the local commits"})
	}
	if r.Command != "verify" {
		as = append(as, report.Action{Command: "rebasebot verify", Description: "rerun every check against the saved commits"})
	}
	if r.Command != "report" {
		as = append(as, report.Action{Command: "rebasebot report", Description: "show the saved result again"})
	}
	if k >= 0 {
		as = append(as, publishActions(r)...)
	}
	return as
}

func auditActions(r *report.Report) []report.Action {
	if r.Plan.Merge() {
		return auditMergeActions(r)
	}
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
	return append(as, landingActions(r)...)
}

// landingActions suggests what shows how a merge that landed the sync
// differs from Git's own: plain git show leaves out what equals a parent.
func landingActions(r *report.Report) []report.Action {
	var as []report.Action
	for _, m := range r.LandedBy {
		if i := slices.IndexFunc(m.Checks, func(c report.Check) bool { return c.Open() && c.Path != "" }); i >= 0 {
			as = append(as, report.Action{Command: "git show --remerge-diff " + short(m.SHA) + " -- " + quote(pathspec(m.Checks[i].Path)),
				Description: "show how " + short(m.SHA) + " differs from Git's own merge"})
		}
	}
	return as
}

// auditMergeActions suggests a diff for the first finding of each kind on
// a past merge sync: against the side that lost something, or the commit
// that brought the finding in.
func auditMergeActions(r *report.Report) []report.Action {
	var as []report.Action
	m, dest, onto := short(r.SyncMerge), short(r.Inputs.DestTip), short(r.Inputs.Onto)
	seen := map[string]bool{}
	for _, c := range append(slices.Clone(r.Results[0].Checks), r.FinalChecks...) {
		if !c.Open() || c.Path == "" || seen[c.Name+c.Commit] {
			continue
		}
		path := " -- " + quote(pathspec(c.Path))
		switch {
		case c.Commit != "":
			as = append(as, report.Action{Command: "git show " + short(c.Commit) + path, Description: "show what " + short(c.Commit) + " did to it"})
		case seen[c.Name]:
			continue
		case c.Name == verify.CheckUpstream:
			as = append(as, report.Action{Command: "git diff " + onto + " " + m + path, Description: "compare upstream's version with the landed merge's"})
		case c.Name == verify.CheckIntent:
			as = append(as, report.Action{Command: "git diff " + dest + " " + m + path, Description: "compare the destination's version with the landed merge's"})
		}
		seen[c.Name+c.Commit], seen[c.Name] = true, true
	}
	as = append(as, landingActions(r)...)
	if r.Outcome != report.Ready && !r.Results[0].Landed.TreeEqual {
		as = append(as, report.Action{Command: "rebasebot replay --sync " + m, Description: "redo the merge and compare it with what landed"})
	}
	return limit(as, 5)
}

// pathspec names exactly one path. Git reads *, ?, [ and \ as wildcards
// and a leading colon as magic, so such names get the literal prefix.
func pathspec(p string) string {
	if strings.ContainsAny(p, "*?[\\") || strings.HasPrefix(p, ":") {
		return ":(literal)" + p
	}
	return p
}
