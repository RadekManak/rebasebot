package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// review is the pair of review commits for one carry that a rule, a
// resolver or an accepted flag changed. Conflicts is Git's own merge of
// the carry onto its published predecessor, markers included, and
// Resolution puts the carry's published tree on top of it, so the diff
// between them is exactly that resolution. Ref names Resolution. Under
// strategy: merge, Conflicts is Git's merge with its markers on onto, so
// it shows downstream's change as the carry's would show, and Resolution
// shows what the resolver changed in it.
type review struct {
	Carry      string
	Ref        string
	Conflicts  string
	Resolution string
}

// reviewPrefix holds the review commits of the PRs into base, one ref per
// carry, named by the carry's full SHA so no two carries collide.
func reviewPrefix(base string) string { return "refs/rebasebot/review/" + base + "/" }

// reviewed reports whether a carry gets review commits: a rule or a
// resolver changed it, or a flag on it is accepted.
func reviewed(res report.Result) bool {
	if res.Outcome == report.Rule || res.Outcome == report.Proposed {
		return true
	}
	return res.Outcome != report.Dropped && slices.ContainsFunc(res.Checks, func(c report.Check) bool { return c.Accepted != nil })
}

// reviews writes the review commits of r's published stack into the PRs
// against base. pushed maps a written commit to the commit the branch
// carries, for the linear shape. The pinned committer writes them, so the
// same session gives the same commits and a rerun pushes nothing.
func reviews(g git.Repo, r *report.Report, base string, pushed map[string]string) ([]review, error) {
	commitOf := map[string]string{}
	for _, res := range r.Results {
		if res.ReplayedSHA != "" {
			commitOf[res.Carry.SHA] = res.ReplayedSHA
		}
	}
	var picker *replay.Picker
	defer func() {
		if picker != nil {
			picker.Close()
		}
	}()
	var out []review
	for i, res := range r.Results {
		if !reviewed(res) {
			continue
		}
		written := res.ReplayedSHA
		if res.SquashedInto != "" {
			written = commitOf[res.SquashedInto]
		}
		if written == "" {
			continue
		}
		parent := r.Inputs.Onto
		if !r.Plan.Merge() {
			var err error
			if parent, err = g.Commit(pushedSHA(pushed, written) + "^"); err != nil {
				return nil, fmt.Errorf("finding the published predecessor of %s: %w", short(res.Carry.SHA), err)
			}
		}
		merged := res.GitTree
		if merged == "" {
			merged = res.FinalTree
		} else if _, err := g.Run(nil, []string{"cat-file", "-e", merged + "^{tree}"}); err != nil {
			// A fresh checkout that resumed the session never had Git's
			// merge, which the published commits do not hold. Merge again.
			if picker == nil {
				if picker, err = replay.NewPicker(g); err != nil {
					return nil, err
				}
			}
			c := carryOf(r, i)
			pick, err := picker.Pick(c.BaseTree, res.ParentTree, c.Tree, carryLabels(r, c, i))
			if err != nil {
				return nil, fmt.Errorf("merging %s again for its review commits: %w", short(res.Carry.SHA), err)
			}
			merged = pick.Tree
		}
		conflicts, err := reviewCommit(g, r, merged, parent, conflictsMessage(r, res, parent))
		if err != nil {
			return nil, err
		}
		resolution, err := reviewCommit(g, r, res.FinalTree, conflicts, resolutionMessage(r, res))
		if err != nil {
			return nil, err
		}
		out = append(out, review{Carry: res.Carry.SHA, Ref: reviewPrefix(base) + res.Carry.SHA, Conflicts: conflicts, Resolution: resolution})
	}
	return out, nil
}

// reviewCommit writes tree on parent with the pinned committer as author
// and committer.
func reviewCommit(g git.Repo, r *report.Report, tree, parent, msg string) (string, error) {
	c := r.Inputs.Committer
	env := []string{"GIT_AUTHOR_NAME=" + c.Name, "GIT_AUTHOR_EMAIL=" + c.Email, "GIT_AUTHOR_DATE=" + c.Date,
		"GIT_COMMITTER_NAME=" + c.Name, "GIT_COMMITTER_EMAIL=" + c.Email, "GIT_COMMITTER_DATE=" + c.Date}
	out, err := g.RunEnv(env, []byte(msg), []string{"commit-tree", tree, "-p", parent})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func conflictsMessage(r *report.Report, res report.Result, parent string) string {
	var b strings.Builder
	if r.Plan.Merge() {
		fmt.Fprintf(&b, "conflicts: %s\n\nGit's merge of downstream %s into upstream %s from merge base %s, conflict markers included.\n", quiet(res.Carry.Subject), res.Carry.SHA, parent, r.Plan.SourceOld)
	} else {
		fmt.Fprintf(&b, "conflicts: %s\n\nGit's merge of carry %s onto its published predecessor %s, conflict markers included.\n", quiet(res.Carry.Subject), res.Carry.SHA, parent)
	}
	for _, c := range res.Conflicts {
		fmt.Fprintf(&b, "Conflict: %s (%s)\n", quiet(c.Path), strings.Join(c.Types, ", "))
	}
	return b.String()
}

// resolutionMessage names what changed the carry: the rules on each path,
// the resolver's decision, and each accepted flag.
func resolutionMessage(r *report.Report, res report.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "resolution: %s\n\nThe published tree of carry %s (%s).\n", quiet(res.Carry.Subject), res.Carry.SHA, res.Outcome)
	for _, pr := range res.Rules {
		if pr.Applied {
			fmt.Fprintf(&b, "Rule: %s settled %s\n", pr.Rule, quiet(pr.Path))
		}
	}
	if d := resolver(r, res.Carry.SHA); d != nil {
		fmt.Fprintf(&b, "Resolver: %s (%s), decision %s\n", quiet(d.Actor.Name), d.Actor.Kind, d.ID)
	}
	for _, c := range res.Checks {
		if c.Accepted != nil {
			fmt.Fprintf(&b, "Accepted: %s %s %s by %s (%s): %s\n", c.Name, c.ID, place(c, quiet), quiet(c.Accepted.Actor.Name), c.Accepted.Actor.Kind, quiet(c.Accepted.Reason))
		}
	}
	return b.String()
}

// resolver is the active resolution decision for carry, or nil.
func resolver(r *report.Report, carry string) *report.Decision {
	for i := range r.Decisions {
		d := &r.Decisions[i]
		if d.Kind == report.DecisionResolve && d.Status == report.DecisionActive && d.Carry == carry {
			return d
		}
	}
	return nil
}

// reviewUpdates compares the review refs under base's prefix on the
// remote with want. It returns the ref updates, deletions of refs for
// carries no longer reviewed included, and the matching push specs.
func reviewUpdates(remote map[string]string, base string, want []review) ([]report.RefUpdate, []string) {
	prefix := reviewPrefix(base)
	keep := map[string]string{}
	for _, rv := range want {
		keep[rv.Ref] = rv.Resolution
	}
	var updates []report.RefUpdate
	var specs []string
	for _, ref := range report.SortedKeys(keep) {
		if remote[ref] != keep[ref] {
			updates = append(updates, report.RefUpdate{Ref: ref, Old: remote[ref], New: keep[ref]})
			specs = append(specs, "+"+keep[ref]+":"+ref)
		}
	}
	for _, ref := range report.SortedKeys(remote) {
		name, ok := strings.CutPrefix(ref, prefix)
		// A branch named base/x keeps its own refs under base/x/.
		if !ok || strings.Contains(name, "/") {
			continue
		}
		if _, wanted := keep[ref]; !wanted {
			updates = append(updates, report.RefUpdate{Ref: ref, Old: remote[ref]})
			specs = append(specs, ":"+ref)
		}
	}
	return updates, specs
}
