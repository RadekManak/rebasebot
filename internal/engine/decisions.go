package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// maxDiff bounds the diff a decision keeps. The trees stay exact.
const maxDiff = 64 << 10

// fixer turns r's decisions into replay fixes for carries, in replay
// order. A drop applies wherever its carry replays. A resolution applies
// only on the parent tree it was made on, the newest first. applied
// records which resolution each carry used.
func fixer(r *report.Report, carries []report.Carry) (replay.Fixer, map[string]string) {
	applied := map[string]string{}
	return func(i int, parent string) replay.Fix {
		c := carries[i]
		if d := activeDrop(r, c.SHA); d != nil {
			return replay.Fix{Drop: true, Evidence: fmt.Sprintf("dropped on purpose by %s (decision %s): %s", d.Actor.Name, d.ID, d.Reason)}
		}
		if c.Tag == policy.TagDrop {
			return replay.Fix{Drop: true, Evidence: fmt.Sprintf("tagged drop by %s in %s; omitted from this sync after the plan reproduced the destination with it", c.Classified, policy.File)}
		}
		for k := len(r.Decisions) - 1; k >= 0; k-- {
			d := r.Decisions[k]
			if d.Kind == report.DecisionResolve && d.Status != report.DecisionUndone && d.Carry == c.SHA && d.ParentTree == parent {
				applied[c.SHA] = d.ID
				return replay.Fix{Tree: d.Tree, Evidence: fmt.Sprintf("resolved by %s in a repair worktree (decision %s)", d.Actor.Name, d.ID), Rules: slices.Clone(d.Rules)}
			}
		}
		return replay.Fix{}
	}, applied
}

// markResolutions sets each resolution's status after a replay: active
// when used, superseded by a newer one on the same parent, and stale when
// the carry's parent changed or the carry is dropped.
func markResolutions(r *report.Report, results []report.Result, applied map[string]string) {
	parent := map[string]report.Result{}
	for _, res := range results {
		parent[res.Carry.SHA] = res
	}
	for k := range r.Decisions {
		d := &r.Decisions[k]
		if d.Kind != report.DecisionResolve || d.Status == report.DecisionUndone {
			continue
		}
		res, ok := parent[d.Carry]
		switch {
		case applied[d.Carry] == d.ID:
			d.Status, d.Note = report.DecisionActive, ""
		case ok && res.Outcome == report.Dropped:
			d.Status, d.Note = report.DecisionStale, "the carry is dropped"
		case ok && res.ParentTree == d.ParentTree:
			d.Status, d.Note = report.DecisionSuperseded, "a newer resolution on the same parent replaced it"
		default:
			d.Status, d.Note = report.DecisionStale, "the commits before this carry changed, so it no longer applies; its tree is kept in "+d.Saved
		}
	}
}

// flagID names a finding by everything it depends on.
func flagID(carry, parent, tree string, c report.Check) string {
	h := sha256.New()
	for _, s := range []string{carry, parent, tree, c.Name, c.Kind, c.Path, strconv.Itoa(c.Line), c.Evidence, strings.Join(c.Lines, "\n")} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return "f" + hex.EncodeToString(h.Sum(nil))[:10]
}

// applyAcceptances names every flag and failure, then marks each flag an
// active acceptance names. An acceptance whose flag is gone is stale.
// Failures are never accepted.
func applyAcceptances(r *report.Report) {
	byID := map[string]*report.Check{}
	for i := range r.Results {
		res := &r.Results[i]
		for j := range res.Checks {
			c := &res.Checks[j]
			c.Accepted = nil
			if c.Result == report.Flag || c.Result == report.Fail {
				c.ID = flagID(res.Carry.SHA, res.ParentTree, res.FinalTree, *c)
				byID[c.ID] = c
			}
		}
	}
	for j := range r.FinalChecks {
		c := &r.FinalChecks[j]
		c.Accepted = nil
		if c.Result == report.Flag || c.Result == report.Fail {
			c.ID = flagID("final", r.SyncMerge, r.FinalTree, *c)
			byID[c.ID] = c
		}
	}
	for k := range r.Decisions {
		d := &r.Decisions[k]
		if d.Kind != report.DecisionAccept || d.Status == report.DecisionUndone || d.Flag == nil {
			continue
		}
		c := byID[d.Flag.ID]
		if c == nil || c.Result != report.Flag {
			d.Status, d.Note = report.DecisionStale, "the flag's evidence, parent or result changed, so this acceptance no longer applies"
			continue
		}
		c.Accepted = &report.Acceptance{Decision: d.ID, Reason: d.Reason, Actor: d.Actor}
		d.Status, d.Note = report.DecisionActive, ""
	}
}

// intendedDest is the destination the final checks compare with. With no
// drops it is dest. With drops it is the plan replayed onto the old
// upstream without them, so an evidenced drop is not an unexplained
// loss. When that replay conflicts, dest stays and a flag says why.
func intendedDest(g git.Repo, r *report.Report) (string, []report.Check, error) {
	dest, err := g.Tree(r.Plan.DestTip)
	if err != nil {
		return "", nil, err
	}
	var names []string
	for _, c := range r.Plan.Carries {
		if activeDrop(r, c.SHA) != nil || classifiedDrop(r, c) {
			names = append(names, short(c.SHA))
		}
	}
	if len(names) == 0 {
		return dest, nil, nil
	}
	old, err := g.Tree(r.Plan.SourceOld)
	if err != nil {
		return "", nil, err
	}
	fix := func(i int, _ string) replay.Fix {
		c := r.Plan.Carries[i]
		return replay.Fix{Drop: activeDrop(r, c.SHA) != nil || classifiedDrop(r, c)}
	}
	results, err := replay.Run(g, old, r.Plan.Carries, fix, policy.Policy{}, nil)
	if err != nil {
		return "", nil, err
	}
	tree := old
	for _, res := range results {
		if res.Outcome == report.Pending {
			return dest, []report.Check{{Name: "drops-accounted", Result: report.Flag,
				Evidence: fmt.Sprintf("without %s, carry %s conflicts on the previous upstream, so the final checks compare with the destination and its losses include the dropped changes; review them", strings.Join(names, ", "), short(res.Carry.SHA))}}, nil
		}
		tree = res.FinalTree
	}
	return tree, []report.Check{{Name: "drops-accounted", Result: report.Note,
		Evidence: fmt.Sprintf("the final checks compare with the destination without the dropped %s", strings.Join(names, ", "))}}, nil
}

// classifiedDrop reports whether carry c is omitted because classify
// tagged it drop, rather than by a recorded decision.
func classifiedDrop(r *report.Report, c report.Carry) bool {
	return c.Tag == policy.TagDrop && activeDrop(r, c.SHA) == nil
}

// classifyOmitted explains a carry classify omitted and the one way to
// keep it. The policy comes from the destination's tip, so neither drop
// --undo nor another decision changes it.
func classifyOmitted(r *report.Report, c report.Carry) (string, report.Action) {
	return fmt.Sprintf("%s · %s is omitted from this sync by .rebasebot.yaml: %s, which tags it drop. To keep it, change classify in .rebasebot.yaml on the destination branch and sync again", short(c.SHA), c.Subject, c.Classified),
		report.Action{Command: "rebasebot plan --onto " + quote(r.Inputs.Onto) + " --explain", Description: "see how classify tagged each carry"}
}

func activeDrop(r *report.Report, sha string) *report.Decision {
	for k := range r.Decisions {
		d := &r.Decisions[k]
		if d.Kind == report.DecisionDrop && d.Status == report.DecisionActive && d.Carry == sha {
			return d
		}
	}
	return nil
}

func nextDecisionID(r *report.Report) string {
	return "d" + strconv.Itoa(len(r.Decisions)+1)
}

// actor is the Git identity of whoever runs the command. Kind is person
// unless REBASEBOT_ACTOR_KIND says agent.
func actor(g git.Repo) (report.Actor, error) {
	ident, err := g.Out("var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return report.Actor{}, fmt.Errorf("no Git identity to record the decision; set user.name and user.email: %w", err)
	}
	name, rest, _ := strings.Cut(ident, " <")
	email, _, _ := strings.Cut(rest, ">")
	kind := "person"
	if k := os.Getenv("REBASEBOT_ACTOR_KIND"); k == "agent" {
		kind = k
	}
	return report.Actor{Name: name, Email: email, Kind: kind}, nil
}

// changeDiff is a carry's original change as a patch, cut at maxDiff.
func changeDiff(g git.Repo, c report.Carry) (string, error) {
	return treeDiff(g, c.BaseTree, c.Tree)
}

func treeDiff(g git.Repo, a, b string) (string, error) {
	out, err := g.Run(nil, []string{"diff-tree", "-p", "--no-color", "--no-ext-diff", "--no-textconv", "--find-renames", a, b})
	if err != nil {
		return "", err
	}
	if len(out) > maxDiff {
		return string(out[:maxDiff]) + fmt.Sprintf("\n... %d more bytes; run git diff %s %s\n", len(out)-maxDiff, short(a), short(b)), nil
	}
	return string(out), nil
}

// resolveCarries maps SHAs or unique prefixes to planned carries.
func resolveCarries(carries []report.Carry, args []string) ([]report.Carry, error) {
	var out []report.Carry
	for _, a := range args {
		c, err := findCarry(carries, a)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(x report.Carry) bool { return x.SHA == c.SHA }) {
			out = append(out, c)
		}
	}
	return out, nil
}

func findCarry(carries []report.Carry, arg string) (report.Carry, error) {
	arg = strings.ToLower(strings.TrimSpace(arg))
	if len(arg) < 4 {
		return report.Carry{}, fmt.Errorf("carry %q is too short; give at least 4 characters of its SHA", arg)
	}
	var ms []report.Carry
	for _, c := range carries {
		if strings.HasPrefix(c.SHA, arg) {
			ms = append(ms, c)
		}
	}
	switch len(ms) {
	case 1:
		return ms[0], nil
	case 0:
		var as []report.Action
		for _, c := range limitCarries(carries, 10) {
			as = append(as, report.Action{Command: short(c.SHA), Description: c.Subject})
		}
		return report.Carry{}, &AmbiguousError{Msg: fmt.Sprintf("no carry in this sync matches %q; carries are listed by rebasebot report", arg), Choices: as}
	}
	var as []report.Action
	for _, c := range ms {
		as = append(as, report.Action{Command: c.SHA, Description: c.Subject})
	}
	return report.Carry{}, &AmbiguousError{Msg: fmt.Sprintf("%d carries match %q; give more of the SHA", len(ms), arg), Choices: as}
}

func limitCarries(cs []report.Carry, n int) []report.Carry {
	if len(cs) > n {
		return cs[:n]
	}
	return cs
}

func appendNew(xs []string, ys ...string) []string {
	for _, y := range ys {
		if !slices.Contains(xs, y) {
			xs = append(xs, y)
		}
	}
	return xs
}
