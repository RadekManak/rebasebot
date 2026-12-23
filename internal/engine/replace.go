package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// branchState is what a publish target holds on its remote. The leases of
// the push that follows hold the remote to exactly this.
type branchState struct {
	// head is the branch's commit and record the commit of the session
	// record beside it. Each is empty when the remote has none.
	head, record string
	// session is the published session record names.
	session *manifest
	// pr is the record in the open PR's body. A publication that stopped
	// before it updated the PR leaves it behind session, so it only counts
	// when the remote has no session record.
	pr *forge.Record
	// over is set when nobody waits any more for what was last published on
	// the branch: it landed, or a PR that showed it was merged or closed.
	over bool
	// prEnded is set when the branch had a PR and none is open, whatever
	// that PR showed.
	prEnded bool
	// mergedAsIs is set when a PR was merged with the branch as it is now.
	mergedAsIs bool
	// last is the PR that over or prEnded goes by.
	last *forge.PR
}

// readBranch reads the state of pub's branch from refs, the remote's refs,
// and look, its PRs, which is nil for a command that does not read them.
func readBranch(g git.Repo, ep *endpoint, r *report.Report, pub *report.Publication, refs map[string]string, look *forge.Lookup, rec *forge.Record) (branchState, error) {
	s := branchState{head: refs[branchRef(pub.Branch)], record: refs[recordRef(pub.Branch)], pr: rec}
	if s.record != "" {
		var err error
		if s.session, err = readManifest(g, ep.env, pub.Remote, recordRef(pub.Branch), s.record); err != nil {
			return s, fmt.Errorf("%s on %s: %w", recordRef(pub.Branch), pub.Remote, err)
		}
	}
	if s.head == "" {
		return s, nil
	}
	landed := func(sha string) (bool, error) {
		if tip, err := g.Commit(sha); err == nil {
			return g.IsAncestor(tip, r.Inputs.DestTip)
		}
		return false, nil
	}
	var err error
	if s.over, err = landed(s.head); err != nil || s.over || look == nil || look.Open != nil {
		return s, err
	}
	s.last, s.prEnded = look.Last, look.Last != nil
	for i := len(look.All) - 1; i >= 0 && !s.over; i-- {
		pr := &look.All[i]
		s.mergedAsIs = pr.State == forge.Merged && pr.HeadSHA == s.head
		// What was published after the PR was closed is not what a person
		// closed.
		old, err := forge.ParseRecord(pr.Body)
		if s.mergedAsIs || pr.State == forge.Merged && pr.HeadSHA == s.publishedHead() ||
			err == nil && old != nil && s.session != nil && old.SyncID == s.session.SyncID && old.Revision == s.session.Revision {
			s.over, s.last = true, pr
		}
	}
	if !s.over {
		s.over, err = landed(s.publishedHead())
	}
	return s, err
}

// foreign reports a branch that rebasebot did not publish.
func (s branchState) foreign() bool { return s.head != "" && s.session == nil && s.pr == nil }

// publishedHead is the head of the last publication.
func (s branchState) publishedHead() string {
	switch {
	case s.session != nil:
		return s.session.PublishedHead
	case s.pr != nil:
		return s.pr.PublishedHead
	}
	return ""
}

// inputs returns the destination and upstream commits of the last
// publication.
func (s branchState) inputs() (dest, onto string) {
	switch {
	case s.session != nil:
		return s.session.Session.Inputs.DestTip, s.session.Session.Inputs.Onto
	case s.pr != nil:
		return s.pr.DestTip, s.pr.Onto
	}
	return "", ""
}

// The rule for every command that writes a published branch: replacing what
// is there must lose nobody's work. That holds when the branch is gone or
// what was published on it is over, and when it is still rebasebot's own
// output, with no commit and no decision that a person or agent added. While
// no PR shows them, commits that people pushed are no work in progress, and
// keep saves them. A command that runs unattended goes by touched alone. A
// session may replace more, by replaceable: exactly the state it read, whose
// decisions it therefore holds. If it never read the branch, it has to hold
// every decision of the last publication, and nothing may have been pushed
// since.

// touched says what a person or agent added to the branch since rebasebot
// built it, or "" when a new build can replace it.
func (s branchState) touched() string {
	switch {
	case s.head == "" || s.over:
		return ""
	case s.session != nil && resolverWork(s.session.Session), s.session == nil && s.pr != nil && s.pr.HasResolverWork:
		return "it holds resolver work"
	case s.head != s.publishedHead() && !s.prEnded:
		return "someone pushed to its branch since the last publication"
	}
	return ""
}

// replaceable returns the error that keeps a session from publishing over s.
// resume is the command that brings the session up to date with it.
func (s branchState) replaceable(r *report.Report, pub *report.Publication, resume string) error {
	switch {
	case s.head == "" || s.over:
		return nil
	case pub.ExpectedHead != "":
		if s.head != pub.ExpectedHead || s.record != "" && s.record != pub.Manifest {
			return s.changedError(pub, resume)
		}
		return nil
	case s.head != s.publishedHead() && !s.prEnded:
		return s.changedError(pub, resume)
	case s.session == nil:
		if s.pr.HasResolverWork {
			return s.unreadError(pub, nil, resume)
		}
		return nil
	}
	if ds := lacking(r, s.session.Session.Decisions); len(ds) > 0 {
		return s.unreadError(pub, ds, resume)
	}
	return nil
}

// changedError says how the remote moved past what the session read.
func (s branchState) changedError(pub *report.Publication, resume string) error {
	was, now := "no branch", "deleted"
	if pub.ExpectedHead != "" {
		was = short(pub.ExpectedHead)
	} else if h := s.publishedHead(); h != "" {
		was = "published at " + short(h)
	}
	if s.head != "" {
		now = "now " + short(s.head)
	}
	if s.head == pub.ExpectedHead && s.session != nil {
		was, now = fmt.Sprintf("revision %d of its session", pub.Revision), fmt.Sprintf("now revision %d with the same head", s.session.Revision)
	}
	return &AmbiguousError{Msg: fmt.Sprintf("%s changed since this session last read it (%s, %s). Nothing pushed. Local edits are saved.", publishedName(pub), was, now),
		Choices: []report.Action{{Command: resume, Description: "inspect the new head and reapply matching decisions"}}}
}

// unreadError says which published decisions the session does not have.
func (s branchState) unreadError(pub *report.Publication, ds []report.Decision, resume string) error {
	held := "resolver work"
	if len(ds) > 0 {
		held = listDecisions(ds)
	}
	return &AmbiguousError{Msg: fmt.Sprintf("%s holds work that this session never read: %s. Nothing pushed. Local edits are saved.", publishedName(pub), held),
		Choices: []report.Action{
			{Command: resume, Description: "bring that work into this session, then publish"},
			{Command: "rebasebot publish --to " + quote(pub.Remote+"/<another-branch>"), Description: "or publish to a branch of its own"}}}
}

func publishedName(pub *report.Publication) string {
	if pub.Number > 0 {
		return fmt.Sprintf("PR #%d", pub.Number)
	}
	return "the branch " + pub.Remote + "/" + pub.Branch
}

// resumeCommand resumes the published session of s: by its PR, or by its
// branch when no PR is open. A session on other inputs than r's moves onto
// them.
func (s branchState) resumeCommand(r *report.Report, pub *report.Publication, open *forge.PR) string {
	cmd := "rebasebot resume " + quote(pub.Remote+"/"+pub.Branch)
	if open != nil {
		cmd = "rebasebot resume " + quote(open.URL)
	}
	dest, onto := s.inputs()
	if dest != "" && dest != r.Inputs.DestTip {
		cmd += " --dest " + r.Inputs.DestTip
	}
	if onto != "" && onto != r.Inputs.Onto {
		cmd += " --onto " + quote(r.Inputs.Onto)
	}
	return cmd
}

// resolverWork reports whether a person or agent recorded a decision
// that the session keeps.
func resolverWork(r *report.Report) bool {
	return slices.ContainsFunc(r.Decisions, isResolverWork)
}

func isResolverWork(d report.Decision) bool {
	return d.Status == report.DecisionActive && !byExclude(d)
}

// byExclude reports whether d is a drop that the sync command asked for.
func byExclude(d report.Decision) bool {
	return strings.HasPrefix(d.Note, "excluded with --exclude-commits")
}

// sameDecision reports whether a and b record the same choice. Two checkouts
// number their decisions independently, so an ID says nothing, and a status
// says whether the choice applies, not what it is.
func sameDecision(a, b report.Decision) bool {
	flag := func(d report.Decision) string {
		if d.Flag == nil {
			return ""
		}
		return d.Flag.ID
	}
	aa, _ := json.Marshal(a.Arrangement)
	ab, _ := json.Marshal(b.Arrangement)
	return a.Kind == b.Kind && a.Carry == b.Carry && a.ParentTree == b.ParentTree && a.Tree == b.Tree && flag(a) == flag(b) &&
		a.Reason == b.Reason && slices.Equal(a.FoldedIn, b.FoldedIn) && string(aa) == string(ab)
}

// lacking lists the decisions of a person or agent in ds that r does not
// have, and those undone there that r still applies.
func lacking(r *report.Report, ds []report.Decision) []report.Decision {
	var out []report.Decision
	for i, k := range pairDecisions(ds, r.Decisions) {
		if isResolverWork(ds[i]) && k < 0 ||
			ds[i].Status == report.DecisionUndone && k >= 0 && r.Decisions[k].Status == report.DecisionActive {
			out = append(out, ds[i])
		}
	}
	return out
}

// unpublishedWork lists what a person or agent decided or undid in the saved
// session r since it last read or published its branch. Without a branch, or
// when Git no longer holds that revision, it is every decision.
func unpublishedWork(g git.Repo, r *report.Report) []report.Decision {
	if r.Publication != nil && unpublished(r) == "" {
		return nil
	}
	var m manifest
	if r.Publication != nil && r.Publication.Manifest != "" {
		if b, err := g.Run(nil, []string{"cat-file", "blob", r.Publication.Manifest + ":manifest.json"}); err != nil || json.Unmarshal(b, &m) != nil {
			m = manifest{}
		}
	}
	if m.Session == nil {
		m.Session = &report.Report{}
	}
	var out []report.Decision
	for i, k := range pairDecisions(r.Decisions, m.Session.Decisions) {
		d := r.Decisions[i]
		undone := d.Status == report.DecisionUndone
		if k < 0 && !undone && !byExclude(d) || k >= 0 && undone && m.Session.Decisions[k].Status != report.DecisionUndone {
			out = append(out, d)
		}
	}
	return out
}

// noLongerApplied lists the decisions that apply in old and that r has
// undone or found stale, or does not have. One that a newer decision on the
// same carry replaced is not among them.
func noLongerApplied(r, old *report.Report) []report.Decision {
	pair := pairDecisions(old.Decisions, r.Decisions)
	var out []report.Decision
	for i, d := range old.Decisions {
		if isResolverWork(d) && (pair[i] < 0 || r.Decisions[pair[i]].Status == report.DecisionUndone || r.Decisions[pair[i]].Status == report.DecisionStale) {
			out = append(out, d)
		}
	}
	return out
}

// pairDecisions finds for each decision in as the one in bs that records the
// same choice, preferring one with the same ID, or -1. A choice made, undone
// and made again is two decisions, so none is used twice.
func pairDecisions(as, bs []report.Decision) []int {
	pair, used := make([]int, len(as)), make([]bool, len(bs))
	for i := range pair {
		pair[i] = -1
	}
	for _, id := range []bool{true, false} {
		for i, a := range as {
			if pair[i] >= 0 {
				continue
			}
			for k, b := range bs {
				if !used[k] && (!id || a.ID == b.ID) && sameDecision(a, b) {
					pair[i], used[k] = k, true
					break
				}
			}
		}
	}
	return pair
}

// maxListed bounds how many decisions one line names.
const maxListed = 4

// listDecisions names the choices of ds, or counts them when there are many.
func listDecisions(ds []report.Decision) string {
	what := map[string]string{report.DecisionResolve: "resolution", report.DecisionDrop: "drop",
		report.DecisionAccept: "acceptance", report.DecisionArrange: "arrangement"}
	var out []string
	if len(ds) > maxListed {
		n := map[string]int{}
		for _, d := range ds {
			n[d.Kind]++
		}
		for _, k := range []string{report.DecisionResolve, report.DecisionDrop, report.DecisionAccept, report.DecisionArrange} {
			if n[k] > 0 {
				out = append(out, plural(n[k], what[k], what[k]+"s"))
			}
		}
		return strings.Join(out, ", ")
	}
	for _, d := range ds {
		s := "the " + what[d.Kind]
		if d.Status == report.DecisionUndone {
			s = "the undone " + what[d.Kind]
		}
		if d.Flag != nil {
			s += " of " + d.Flag.Name
			if ps := about(*d.Flag); len(ps) > 0 {
				s += " on " + strings.Join(limit(ps, 3), ", ")
			}
		}
		if d.Carry != "" {
			prep := " of "
			if d.Flag != nil {
				prep = " in "
			}
			s += prep + short(d.Carry) + " · " + d.Subject
		}
		out = append(out, s+" by "+d.Actor.Name)
	}
	return strings.Join(out, "; ")
}
