package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A command that publishes, or that leaves a branch as it is, says whether the
// open PR of that branch may merge on its own. A workflow goes by that answer
// and by nothing else, so a PR that rebasebot cannot answer for is held.

func answer(holds []report.Hold) *report.AutoMerge {
	if holds == nil {
		holds = []report.Hold{}
	}
	return &report.AutoMerge{Allowed: len(holds) == 0, Reasons: holds}
}

func hold(condition, format string, a ...any) report.Hold {
	return report.Hold{Condition: condition, Reason: report.OneLine(fmt.Sprintf(format, a...))}
}

// cannotTell holds a PR because err kept rebasebot from reading it.
func cannotTell(err error) report.Hold {
	return hold(report.HoldUnknown, "rebasebot cannot tell what this PR holds: %v", err)
}

// ofPR lists what holds the open PR itself, whatever is published on it.
func ofPR(pol policy.Policy, pr *forge.PR) []report.Hold {
	var out []report.Hold
	for _, l := range pr.Labels {
		if slices.Contains(pol.PauseLabels(), l) {
			out = append(out, hold(report.HoldPaused, "it carries the pause label %s", l))
		}
	}
	return out
}

// ofSession lists what holds a PR that shows the session s and lacks the
// commits in kept, by the conditions that pol names.
func ofSession(pol policy.Policy, s *report.Report, kept []report.KeptCommits) []report.Hold {
	var out []report.Hold
	if s.Outcome != report.Ready {
		out = append(out, hold(report.HoldNotReady, "it is not ready (%s, %s)", s.Outcome, s.Reason))
	}
	if us := openUnmapped(s); len(us) > 0 {
		out = append(out, hold(report.HoldNotReady, "it is not ready (%s on its branch in no carry)", plural(len(us), "commit", "commits")))
	}
	decided := func(kind string) (shas []string, n int) {
		for _, d := range s.Decisions {
			if d.Kind != kind || d.Status != report.DecisionActive {
				continue
			}
			n++
			name := "the final tree"
			if d.Carry != "final" {
				name = short(d.Carry)
			}
			if !slices.Contains(shas, name) {
				shas = append(shas, name)
			}
		}
		return shas, n
	}
	for _, c := range pol.HoldAutoMerge() {
		switch c {
		case policy.HoldKeptCommits:
			n := 0
			var shas []string
			for _, k := range kept {
				n += k.Total
				for _, c := range k.Commits {
					shas = append(shas, short(c.SHA))
				}
			}
			if n > 0 {
				out = append(out, hold(c, "%s that people pushed %s not in it (%s)", plural(n, "commit", "commits"), isAre(n), firstOf(shas, n)))
			}
		case policy.HoldResolutions:
			if shas, _ := decided(report.DecisionResolve); len(shas) > 0 {
				what := plural(len(shas), "carry", "carries")
				if s.Plan.Merge() {
					what = "the merge"
				}
				out = append(out, hold(c, "a person or an agent resolved or edited %s (%s)", what, firstOf(shas, len(shas))))
			}
		case policy.HoldAcceptedFindings:
			if shas, n := decided(report.DecisionAccept); n > 0 {
				out = append(out, hold(c, "a person or an agent accepted %s (on %s)", plural(n, "finding", "findings"), firstOf(shas, len(shas))))
			}
		case policy.HoldDroppedCarries:
			if shas, _ := decided(report.DecisionDrop); len(shas) > 0 {
				out = append(out, hold(c, "%s dropped on request (%s)", plural(len(shas), "carry was", "carries were"), firstOf(shas, len(shas))))
			}
		}
	}
	return out
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// firstOf names the first of n things.
func firstOf(names []string, n int) string {
	names = limit(names, maxListed)
	if more := n - len(names); more > 0 {
		names = append(slices.Clone(names), fmt.Sprintf("and %d more", more))
	}
	return strings.Join(names, ", ")
}

// standing answers for the open PR of a branch that this run leaves as it is.
// It goes by the session published there, which is what would merge, and by
// the policy that r reads now.
func (t *branchTarget) standing(g git.Repo, r *report.Report, o PublishOptions) *report.AutoMerge {
	pr := t.look.Open
	switch {
	case o.PushOnly:
		return answer([]report.Hold{hold(report.HoldUnknown, "push reads no PR; rebasebot pr and rebasebot publish do")})
	case pr == nil:
		return answer([]report.Hold{hold(report.HoldNoPR, "no PR is open")})
	}
	pol := r.Inputs.Policy
	holds := ofPR(pol, pr)
	rec, err := forge.ParseRecord(pr.Body)
	switch {
	case err != nil:
		return answer(append(holds, cannotTell(err)))
	case rec == nil:
		return answer(append(holds, hold(report.HoldUnknown, "it has no rebasebot record")))
	}
	pub := t.pub
	sha := t.refs[recordRef(pub.Branch)]
	if sha == "" {
		return answer(append(holds, cannotTell(fmt.Errorf("the session record %s is missing from %s", recordRef(pub.Branch), pub.Remote))))
	}
	m, err := readManifest(g, t.ep.env, pub.Remote, recordRef(pub.Branch), sha)
	if err != nil {
		return answer(append(holds, cannotTell(err)))
	}
	if pr.Draft && m.Session.Outcome == report.Ready {
		// Someone made it one, or the last publication stopped before it
		// updated the PR.
		holds = append(holds, hold(report.HoldDraft, "it is a draft"))
	}
	if head := t.refs[branchRef(pub.Branch)]; head != m.PublishedHead {
		holds = append(holds, hold(report.HoldPushed, "someone pushed to its branch since rebasebot published it (%s, now %s)", short(m.PublishedHead), short(head)))
	}
	kept, err := t.kept(g, m)
	if err != nil {
		holds = append(holds, cannotTell(err))
	}
	return answer(append(holds, ofSession(pol, m.Session, kept)...))
}

// kept lists the commits that people pushed to the branch and that the
// session published on it lacks.
func (t *branchTarget) kept(g git.Repo, m *manifest) ([]report.KeptCommits, error) {
	k := &keeper{g: g, ep: t.ep, r: m.Session, pub: t.pub, refs: t.refs, prs: t.look.All}
	if !slices.ContainsFunc(report.SortedKeys(t.refs), k.lists) {
		return nil, nil
	}
	defer k.close()
	var absent []string
	for _, ref := range report.SortedKeys(m.Inputs) {
		if !k.has(m.Inputs[ref]) {
			absent = append(absent, ref)
		}
	}
	if len(absent) > 0 {
		if err := k.fetch(absent...); err != nil {
			return nil, err
		}
	}
	var err error
	if k.tree, err = g.Tree(m.PublishedHead); err != nil {
		return nil, err
	}
	return k.read()
}

// leave says that r has nothing to publish to the target of o, and answers
// for the PR that is open there. Reading it is no part of the work, so what
// goes wrong holds the PR and does not stop the command.
func leave(g git.Repo, r *report.Report, o PublishOptions, action string) {
	r.Publish = &report.PublishResult{DryRun: o.DryRun, Action: action, Target: o.To}
	t, err := readTarget(g, r, o)
	if err != nil {
		r.Publish.AutoMerge = answer([]report.Hold{cannotTell(err)})
		return
	}
	r.Publish.PR = standingPR(t.look.Open)
	r.Publish.AutoMerge = t.standing(g, r, o)
}

// standingPR is the PR as it is, or nil.
func standingPR(pr *forge.PR) *report.PRState {
	if pr == nil {
		return nil
	}
	return &report.PRState{URL: pr.URL, Number: pr.Number, Action: "unchanged", State: string(pr.State), Draft: pr.Draft, Title: pr.Title}
}

// AutoMergeText is a in Markdown, as the PR and the summary of a job show it.
// about names the PR, or is empty in the PR itself.
func AutoMergeText(a *report.AutoMerge, about string) string {
	if a.Allowed {
		return "**Auto-merge: allowed**" + about + ".\n\n"
	}
	b := "**Auto-merge: held**" + about + " for as long as this is so:\n\n"
	for _, h := range a.Reasons {
		b += "- " + sentence(h.Reason) + "\n"
	}
	return b + "\n"
}
