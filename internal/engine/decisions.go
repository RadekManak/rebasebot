package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// maxDiff bounds the diff a decision keeps. The trees stay exact.
const maxDiff = 64 << 10

// fixTrace records what fixer did with each carry's resolutions during
// one replay.
type fixTrace struct {
	// applied maps a carry to the resolution its replay used.
	applied map[string]string
	// carried maps a carry whose resolution was carried forward to the
	// parent tree that resolution was made on.
	carried map[string]string
	// reopen maps a carry to the resolution that could not be carried
	// forward onto its new parent, and why.
	reopen map[string]reopening
	// err is the first Git failure, which the replay must not ignore.
	err    error
	picker *replay.Picker
}

func (t *fixTrace) close() {
	if t != nil && t.picker != nil {
		_ = t.picker.Close()
		t.picker = nil
	}
}

// reopening is the resolution a replay could not carry forward and the
// note that says why.
type reopening struct {
	decision, note string
}

// fixer turns r's decisions into replay fixes for carries, in replay
// order. A drop applies wherever its carry replays. A resolution made on
// the carry's current parent applies as saved, the newest first. Failing
// that, the newest resolution is carried forward: Git merges what changed
// in the parent since the resolution was made into the resolution's tree.
// A clean merge applies, and the carry is verified on its new parent like
// any other proposal. A conflicting merge reopens the carry, so Git
// replays it fresh.
func fixer(g git.Repo, r *report.Report, carries []report.Carry) (replay.Fixer, *fixTrace) {
	t := &fixTrace{applied: map[string]string{}, carried: map[string]string{}, reopen: map[string]reopening{}}
	return func(i int, parent string) replay.Fix {
		c := carries[i]
		if d := activeDrop(r, c.SHA); d != nil {
			return replay.Fix{Drop: true, Evidence: fmt.Sprintf("dropped on purpose by %s (decision %s): %s", d.Actor.Name, d.ID, d.Reason)}
		}
		if c.Tag == policy.TagDrop {
			return replay.Fix{Drop: true, Evidence: fmt.Sprintf("tagged drop by %s in %s; omitted from this sync after the plan reproduced the destination with it", c.Classified, policy.File)}
		}
		if c.Absorbed() {
			return replay.Fix{Drop: true, Evidence: fmt.Sprintf("tagged %s by %s in %s; upstream merged #%d in %s, so it is omitted from this sync after the plan reproduced the destination with it", c.Label(), c.Classified, policy.File, c.AbsorbedPR, short(c.AbsorbedBy))}
		}
		var newest *report.Decision
		for k := len(r.Decisions) - 1; k >= 0; k-- {
			d := &r.Decisions[k]
			if d.Kind != report.DecisionResolve || d.Status == report.DecisionUndone || d.Carry != c.SHA {
				continue
			}
			if d.ParentTree == parent {
				t.applied[c.SHA] = d.ID
				return replay.Fix{Tree: d.Tree, Evidence: fmt.Sprintf("resolved by %s in a repair worktree (decision %s)", d.Actor.Name, d.ID), Rules: slices.Clone(d.Rules)}
			}
			if newest == nil && d.ParentTree != "" && d.Tree != "" {
				newest = d
			}
		}
		if newest == nil || t.err != nil {
			return replay.Fix{}
		}
		d := newest
		for _, tree := range []string{d.ParentTree, d.Tree} {
			if _, err := g.Run(nil, []string{"cat-file", "-e", tree + "^{tree}"}); err != nil {
				t.reopen[c.SHA] = reopening{decision: d.ID, note: "the commits before this carry changed, and this repository lacks the trees of decision " + d.ID + " to carry it forward"}
				return replay.Fix{}
			}
		}
		if t.picker == nil {
			p, err := replay.NewPicker(g)
			if err != nil {
				t.err = fmt.Errorf("carrying decision %s forward onto the new parent of %s: %w", d.ID, short(c.SHA), err)
				return replay.Fix{}
			}
			t.picker = p
		}
		pick, err := t.picker.Try(d.ParentTree, parent, d.Tree)
		if err != nil {
			t.err = fmt.Errorf("carrying decision %s forward onto the new parent of %s: %w", d.ID, short(c.SHA), err)
			return replay.Fix{}
		}
		if !pick.Clean {
			var paths []string
			for _, c := range pick.Conflicts {
				paths = append(paths, c.Path)
			}
			t.reopen[c.SHA] = reopening{decision: d.ID,
				note: fmt.Sprintf("changes before this carry overlap decision %s on %s; its tree is kept in %s", d.ID, strings.Join(limit(paths, 5), ", "), d.Saved)}
			return replay.Fix{}
		}
		kept, err := preservedRules(g, d.Rules, d.Tree, pick.Tree)
		if err != nil {
			t.err = err
			return replay.Fix{}
		}
		t.applied[c.SHA], t.carried[c.SHA] = d.ID, d.ParentTree
		return replay.Fix{Tree: pick.Tree, Rules: kept,
			Evidence: fmt.Sprintf("resolved by %s in a repair worktree (decision %s, carried forward from parent %s)", d.Actor.Name, d.ID, short(d.ParentTree))}
	}, t
}

// mergeTrees applies base→theirs onto ours with plain Git and the replay's
// pinned merge options.
func mergeTrees(g git.Repo, base, ours, theirs string) (replay.Pick, error) {
	p, err := replay.NewPicker(g)
	if err != nil {
		return replay.Pick{}, err
	}
	defer p.Close()
	return p.Try(base, ours, theirs)
}

// markResolutions sets each resolution's status after a replay: active
// when used, on its own parent or carried forward, superseded by another
// resolution the replay used, and stale when the carry is dropped or its
// parent changed in a way the resolution could not be carried over.
func markResolutions(r *report.Report, results []report.Result, t *fixTrace) {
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
		case t.applied[d.Carry] == d.ID:
			d.Status, d.Note = report.DecisionActive, ""
			if t.carried[d.Carry] != "" && ok {
				d.Note = fmt.Sprintf("carried forward from parent %s onto %s", short(d.ParentTree), short(res.ParentTree))
			}
		case ok && res.Outcome == report.Dropped:
			d.Status, d.Note = report.DecisionStale, "the carry is dropped"
		case t.applied[d.Carry] != "":
			d.Status, d.Note = report.DecisionSuperseded, "decision "+t.applied[d.Carry]+" applies instead"
		case t.reopen[d.Carry].decision == d.ID:
			d.Status, d.Note = report.DecisionStale, t.reopen[d.Carry].note
		default:
			d.Status, d.Note = report.DecisionStale, "the commits before this carry changed, so it no longer applies; its tree is kept in "+d.Saved
		}
	}
}

// flagID names a finding by its scope and everything about it. A finding
// on a path is scoped by that path's tree entries, so it keeps its ID
// while the trees change elsewhere. One with no path is scoped by whole
// trees. Bytes that are not UTF-8 count as the saved record holds them,
// so reading the record back changes no ID.
func flagID(c report.Check, scope ...string) string {
	h := sha256.New()
	for _, s := range append(scope, c.Name, c.Kind, c.Path, strconv.Itoa(c.Line), c.Evidence, strings.Join(c.Lines, "\n")) {
		h.Write([]byte(git.Text([]byte(s))))
		h.Write([]byte{0})
	}
	return "f" + hex.EncodeToString(h.Sum(nil))[:10]
}

// ofFold reports whether c asks about what the merge of a folded carry
// decided.
func ofFold(c report.Check) bool { return c.Name == report.CheckFolded && c.Kind == "merge" }

// foldID names that flag by the carry alone. The carry goes by its merge, and
// that settles all the flag is about, whatever its words are.
func foldID(sha string) string {
	return flagID(report.Check{Name: report.CheckFolded, Kind: "merge"}, sha)
}

// answered is the ID of the flag that acceptance d is for. Older builds named
// the flag of a fold by its words too.
func answered(d report.Decision) string {
	if ofFold(*d.Flag) {
		return foldID(d.Carry)
	}
	return d.Flag.ID
}

// applyAcceptances names every flag and failure, then marks each flag an
// active acceptance names. An acceptance whose flag is gone is stale.
// Failures are never accepted.
//
// A carry's finding on a path depends on the carry and on that path in
// its replayed parent and result. A final finding on a path depends on
// that path in upstream, the destination and the final tree. Neither
// changes ID, so an acceptance of it holds, while other paths change.
// What a folded carry's merge decided depends on the merge alone, so its
// acceptance holds when upstream moves. What upstream did not merge of a
// dropped carry depends on the carry and the lines, and an acceptance also
// covers fewer of them. Findings with no path depend on the whole trees.
func applyAcceptances(g git.Repo, r *report.Report) error {
	ontoTree, err := g.Tree(r.Inputs.Onto)
	if err != nil {
		return err
	}
	destTree, err := g.Tree(r.Inputs.DestTip)
	if err != nil {
		return err
	}
	named := func(c report.Check) bool { return c.Result == report.Flag || c.Result == report.Fail }
	want := map[string][]string{}
	for _, res := range r.Results {
		for _, c := range res.Checks {
			if named(c) && c.Path != "" {
				want[res.ParentTree] = append(want[res.ParentTree], c.Path)
				want[res.FinalTree] = append(want[res.FinalTree], c.Path)
			}
		}
	}
	for _, c := range r.FinalChecks {
		if ps := about(c); named(c) && len(ps) > 0 && !byLines(c) {
			for _, t := range []string{ontoTree, destTree, r.FinalTree} {
				want[t] = append(want[t], ps...)
			}
		}
	}
	entries, err := pathEntries(g, want)
	if err != nil {
		return err
	}
	byID := map[string]*report.Check{}
	for i := range r.Results {
		res := &r.Results[i]
		for j := range res.Checks {
			c := &res.Checks[j]
			c.Accepted = nil
			if !named(*c) {
				continue
			}
			switch {
			case ofFold(*c):
				c.ID = foldID(res.Carry.SHA)
			case c.Name == report.CheckFolded:
				c.ID = flagID(*c, res.Carry.SHA)
			case c.Name == report.CheckRecovered:
				// The merge has the files, and older sessions list other lines.
				k := *c
				k.Lines = nil
				c.ID = flagID(k, res.Carry.SHA, res.ParentTree, res.FinalTree)
			case c.Path != "":
				c.ID = flagID(*c, res.Carry.SHA, entries[res.ParentTree][c.Path], entries[res.FinalTree][c.Path])
			default:
				c.ID = flagID(*c, res.Carry.SHA, res.ParentTree, res.FinalTree)
			}
			byID[c.ID] = c
		}
	}
	for j := range r.FinalChecks {
		c := &r.FinalChecks[j]
		c.Accepted = nil
		if !named(*c) {
			continue
		}
		if byLines(*c) {
			c.ID = byLinesID(*c)
			byID[c.ID] = c
			continue
		}
		scope := []string{"final"}
		for _, p := range about(*c) {
			scope = append(scope, entries[ontoTree][p], entries[destTree][p], entries[r.FinalTree][p])
		}
		if len(scope) == 1 {
			scope = append(scope, r.SyncMerge, r.FinalTree)
		}
		c.ID = flagID(*c, scope...)
		byID[c.ID] = c
	}
	matchAcceptances(r, byID)
	return nil
}

// reapplyAcceptances matches recorded acceptances against existing flag IDs
// without recomputing tree-entry scopes. Used by Accept, which changes no
// trees or check evidence; returns false if any flag or fail lacks an ID so
// the caller falls back to applyAcceptances.
func reapplyAcceptances(r *report.Report) bool {
	named := func(c report.Check) bool { return c.Result == report.Flag || c.Result == report.Fail }
	byID := map[string]*report.Check{}
	for i := range r.Results {
		for j := range r.Results[i].Checks {
			c := &r.Results[i].Checks[j]
			if !named(*c) {
				continue
			}
			if c.ID == "" {
				return false
			}
			byID[c.ID] = c
		}
	}
	for j := range r.FinalChecks {
		c := &r.FinalChecks[j]
		if !named(*c) {
			continue
		}
		if c.ID == "" {
			return false
		}
		byID[c.ID] = c
	}
	for i := range r.Results {
		for j := range r.Results[i].Checks {
			r.Results[i].Checks[j].Accepted = nil
		}
	}
	for j := range r.FinalChecks {
		r.FinalChecks[j].Accepted = nil
	}
	matchAcceptances(r, byID)
	return true
}

func matchAcceptances(r *report.Report, byID map[string]*report.Check) {
	for k := range r.Decisions {
		d := &r.Decisions[k]
		if d.Kind != report.DecisionAccept || d.Status == report.DecisionUndone || d.Flag == nil {
			continue
		}
		c := byID[answered(*d)]
		if c == nil && byLines(*d.Flag) {
			var more []string
			if c, more = fewerLines(r, *d.Flag); len(more) > 0 {
				d.Status, d.Note = report.DecisionStale, "the flag now also names "+strings.Join(limit(more, 3), ", ")+map[bool]string{true: " and more"}[len(more) > 3]+", which this acceptance did not see"
				continue
			}
		}
		if c == nil && notReported(r, *d) {
			d.Status, d.Note = report.DecisionStale, report.NotReported
			continue
		}
		if c == nil || c.Result != report.Flag {
			what := "evidence, parent or result"
			if ps := about(*d.Flag); len(ps) > 0 {
				what = "evidence or " + strings.Join(ps, ", ")
			}
			d.Status, d.Note = report.DecisionStale, "the flag's "+what+" changed, so this acceptance no longer applies"
			continue
		}
		c.Accepted = &report.Acceptance{Decision: d.ID, Reason: d.Reason, Actor: d.Actor}
		d.Status, d.Note = report.DecisionActive, ""
	}
	for i := range r.FinalChecks {
		if c := &r.FinalChecks[i]; c.Result == report.Flag && c.Accepted == nil {
			c.Accepted = acceptedOnCarries(r.Results, *c)
		}
	}
}

// acceptedOnCarries is the acceptance of a flag of the final tree that only
// repeats what was accepted on the carries: every line it names is in an
// accepted flag of the same check on the same path. Otherwise it is nil. It
// gives the reason of each carry it takes a line from, and names an agent's
// decision before a person's, who saw only a part of the lines.
func acceptedOnCarries(results []report.Result, final report.Check) *report.Acceptance {
	if final.Path == "" || len(final.Lines) == 0 {
		return nil
	}
	left := map[string]int{}
	for _, l := range final.Lines {
		left[l]++
	}
	var out *report.Acceptance
	var reasons []string
	for _, res := range slices.Backward(results) {
		for _, c := range res.Checks {
			if c.Accepted == nil || c.Name != final.Name || c.Kind != final.Kind || c.Path != final.Path {
				continue
			}
			took := false
			for _, l := range c.Lines {
				if left[l] > 0 {
					left[l]--
					took = true
				}
			}
			if !took {
				continue
			}
			if out == nil || out.Actor.Kind != "agent" && c.Accepted.Actor.Kind == "agent" {
				out = &report.Acceptance{Decision: c.Accepted.Decision, Actor: c.Accepted.Actor}
			}
			reasons = append(reasons, "on "+short(res.Carry.SHA)+": "+c.Accepted.Reason)
		}
	}
	for _, n := range left {
		if n > 0 {
			return nil
		}
	}
	out.Reason = strings.Join(reasons, "; ")
	return out
}

// byLines reports whether the flag c is about the lines of a dropped carry
// that upstream did not merge, which an acceptance then covers whatever else
// changes.
func byLines(c report.Check) bool { return c.Kind == report.ForkChangePartlyMerged }

// byLinesID names such a flag by its commit and lines alone, so an
// acceptance holds in later syncs.
func byLinesID(c report.Check) string {
	return flagID(report.Check{Name: c.Name, Kind: c.Kind, Lines: c.Lines}, "final", c.Commit)
}

// partlyMergedFlag is the open flag about what upstream did not merge of the
// dropped carry sha.
func partlyMergedFlag(r *report.Report, sha string) (report.Check, bool) {
	i := slices.IndexFunc(r.FinalChecks, func(c report.Check) bool { return byLines(c) && c.Open() && c.Commit == sha })
	if i < 0 {
		return report.Check{}, false
	}
	return r.FinalChecks[i], true
}

// subjectOf is the subject of a planned carry, or of a commit that one folds.
func subjectOf(p report.Plan, sha string) string {
	for _, c := range p.Carries {
		for _, x := range append(c.FoldedCommits(), c) {
			if x.SHA == sha {
				return x.Subject
			}
		}
	}
	return ""
}

// partlyMergedActions lead to each such flag of the sync.
func partlyMergedActions(r *report.Report) []report.Action {
	var as []report.Action
	for _, c := range r.FinalChecks {
		if c.Open() && byLines(c) {
			as = append(as, report.Action{Command: "rebasebot show " + short(c.Commit), Description: "see what upstream did not merge of a dropped carry, and let it go or keep it"})
		}
	}
	return limit(as, 3)
}

// fewerLines finds the flag that asks the same as was about its commit, and
// returns it when it has no line that was did not have, or else those lines.
func fewerLines(r *report.Report, was report.Check) (*report.Check, []string) {
	for i := range r.FinalChecks {
		c := &r.FinalChecks[i]
		if !byLines(*c) || c.Result != report.Flag || c.Commit != was.Commit {
			continue
		}
		seen := map[string]int{}
		for _, l := range was.Lines {
			seen[l]++
		}
		var more []string
		for _, l := range c.Lines {
			if seen[l]--; seen[l] < 0 {
				more = append(more, l)
			}
		}
		if len(more) > 0 {
			return nil, more
		}
		return c, nil
	}
	return nil, nil
}

// notReported reports whether the finding that d accepted is gone, rather
// than reported with other evidence: the same check flags nothing about the
// same files there. While a carry still has conflicts its findings, and those
// of the final tree, are not settled.
func notReported(r *report.Report, d report.Decision) bool {
	again := func(cs []report.Check) bool {
		return slices.ContainsFunc(cs, func(c report.Check) bool {
			if c.Name != d.Flag.Name || c.Result != report.Flag && c.Result != report.Fail {
				return false
			}
			ps, was := about(c), about(*d.Flag)
			return len(ps) == 0 || len(was) == 0 || slices.ContainsFunc(ps, func(p string) bool { return slices.Contains(was, p) })
		})
	}
	final := d.Carry == "final"
	for _, res := range r.Results {
		if (final || res.Carry.SHA == d.Carry) && (res.Outcome == report.Pending || !final && again(res.Checks)) {
			return false
		}
	}
	return !final || !again(r.FinalChecks)
}

// about lists the paths a finding is about, if it names any.
func about(c report.Check) []string {
	if c.Path != "" {
		return []string{c.Path}
	}
	return c.Paths
}

// pathEntries returns, for each tree in want, the entries of the wanted
// paths it has.
func pathEntries(g git.Repo, want map[string][]string) (map[string]map[string]string, error) {
	got := make(map[string]map[string]string, len(want))
	if len(want) <= 1 {
		for tree, paths := range want {
			var err error
			if got[tree], err = g.Entries(tree, paths); err != nil {
				return nil, err
			}
		}
		return got, nil
	}
	type job struct {
		tree  string
		paths []string
	}
	jobs := make([]job, 0, len(want))
	for tree, paths := range want {
		jobs = append(jobs, job{tree: tree, paths: paths})
	}
	workers := min(len(jobs), max(1, min(runtime.NumCPU(), 8)))
	ch := make(chan job, len(jobs))
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				mu.Lock()
				failed := firstErr != nil
				mu.Unlock()
				if failed {
					return
				}
				entries, err := g.Entries(j.tree, j.paths)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
				} else {
					got[j.tree] = entries
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return got, nil
}

// forkDelta is the destination the final checks compare with: dest with
// no drops, else what the plan built without the dropped carries.
type forkDelta struct {
	tree     string
	dropped  []string
	overlaps []replay.Overlap
}

// intendedDest leaves the dropped carries out of dest by replaying the
// plan onto the old upstream without them, so an evidenced drop is not an
// unexplained loss.
func intendedDest(g git.Repo, r *report.Report) (forkDelta, error) {
	dest, err := g.Tree(r.Plan.DestTip)
	if err != nil {
		return forkDelta{}, err
	}
	out := func(c report.Carry) bool { return activeDrop(r, c.SHA) != nil || classifiedDrop(r, c) }
	d := forkDelta{tree: dest}
	for _, c := range r.Plan.Carries {
		if out(c) {
			d.dropped = append(d.dropped, short(c.SHA))
		}
	}
	if len(d.dropped) == 0 {
		return d, nil
	}
	old, err := g.Tree(r.Plan.SourceOld)
	if err != nil {
		return forkDelta{}, err
	}
	d.tree, d.overlaps, err = replay.Without(g, old, r.Plan.Carries, out)
	return d, err
}

// overlapPaths lists the paths where a kept carry and a dropped one
// changed the same lines.
func (d forkDelta) overlapPaths() []string {
	var ps []string
	for _, o := range d.overlaps {
		ps = replay.AppendNew(ps, o.Paths...)
	}
	return ps
}

// contested reports whether a kept carry and a dropped one both changed
// line of path.
func (d forkDelta) contested(path, line string) bool {
	return slices.ContainsFunc(d.overlaps, func(o replay.Overlap) bool {
		ls, some := o.Lines[path]
		return slices.Contains(ls, line) || !some && slices.Contains(o.Paths, path)
	})
}

// account says how the final checks allowed for the dropped carries. The
// contested lines of an overlap are compared as the kept carry left them,
// dropped changes included. A missing one may be a dropped one, so those
// move out of their findings into one flag that asks for all of them. A
// lost upstream line keeps its own flag, and excused, what the upstream
// check finds when no deletion of the fork's excuses it, adds those the
// dropped carries' deletions may hide. A path whose findings policy already
// makes advisory needs no decision, so it is only noted.
func (d forkDelta) account(checks, excused []report.Check, advisory func(string) bool) []report.Check {
	if len(d.dropped) == 0 {
		return checks
	}
	names := strings.Join(d.dropped, ", ")
	where := func(want bool) (string, []string) {
		var who, all []string
		for _, o := range d.overlaps {
			var ps []string
			for _, p := range o.Paths {
				if advisory(p) == want {
					ps = append(ps, p)
				}
			}
			if len(ps) > 0 {
				who = append(who, short(o.Carry)+" in "+strings.Join(ps, ", "))
				all = replay.AppendNew(all, ps...)
			}
		}
		return strings.Join(who, "; "), all
	}
	c := report.Check{Name: "drops-accounted", Result: report.Note,
		Evidence: "the final checks compare with the destination without the dropped " + names}
	if who, _ := where(true); who != "" {
		c.Evidence += fmt.Sprintf(", except on advisory paths where a kept carry changed the same lines: %s", who)
	}
	checks = append(checks, c)
	who, paths := where(false)
	if who == "" {
		return checks
	}
	f := report.Check{Name: "drops-accounted", Kind: "overlap", Result: report.Flag, Paths: paths,
		Evidence: fmt.Sprintf("kept carries changed the same lines as the dropped %s, so the dropped changes cannot be told apart there: %s. Review these paths", names, who)}
	list := func(c report.Check, l string) {
		f.Lines = replay.AppendNew(f.Lines, fmt.Sprintf("%s: %s: %s", c.Path, c.Kind, l))
	}
	for i := range checks {
		c := &checks[i]
		if c.Name != verify.CheckIntent || c.Result != report.Flag || !slices.Contains(paths, c.Path) {
			continue
		}
		var own []string
		for _, l := range c.Lines {
			if d.contested(c.Path, l) {
				list(*c, l)
			} else {
				own = append(own, l)
			}
		}
		switch len(own) {
		case len(c.Lines):
		case 0:
			// Without a kind it is no optional note: the flag asks for it.
			c.Result, c.Kind = report.Note, ""
			c.Evidence += "; drops-accounted asks for this review, since some may be the dropped carry's own"
		default:
			c.Evidence += fmt.Sprintf("; drops-accounted lists %d of them, which may be the dropped carry's own", len(c.Lines)-len(own))
			c.Lines = own
		}
	}
	for _, c := range excused {
		if c.Result != report.Flag || !slices.Contains(paths, c.Path) {
			continue
		}
		for _, l := range c.Lines {
			if d.contested(c.Path, l) && !slices.ContainsFunc(checks, func(k report.Check) bool {
				return k.Name == c.Name && k.Kind == c.Kind && k.Path == c.Path && slices.Contains(k.Lines, l)
			}) {
				list(c, l)
			}
		}
	}
	if len(f.Lines) > 0 {
		f.Evidence += "; the lines listed are missing or back in the final tree, and some may be the dropped carry's own"
	}
	return append(checks, f)
}

// classifiedDrop reports whether carry c is omitted because classify
// tagged it drop, or tagged it upstream-pr and onto merged its PR,
// rather than by a recorded decision.
func classifiedDrop(r *report.Report, c report.Carry) bool {
	return c.Omitted() && activeDrop(r, c.SHA) == nil
}

// classifyOmitted explains a carry classify omitted and the one way to
// keep it. The policy comes from the destination's tip, so neither drop
// --undo nor another decision changes it.
func classifyOmitted(r *report.Report, c report.Carry) (string, report.Action) {
	if c.Absorbed() {
		return fmt.Sprintf("%s · %s is omitted from this sync by .rebasebot.yaml: %s, which tags it %s, and upstream merged #%d in %s. To keep it, change classify in .rebasebot.yaml on the destination branch and sync again", short(c.SHA), c.Subject, c.Classified, c.Label(), c.AbsorbedPR, short(c.AbsorbedBy)),
			report.Action{Command: "rebasebot plan --onto " + quote(r.Inputs.Onto) + " --explain", Description: "see how classify tagged each carry"}
	}
	return fmt.Sprintf("%s · %s is omitted from this sync by .rebasebot.yaml: %s, which tags it drop. To keep it, change classify in .rebasebot.yaml on the destination branch and sync again", short(c.SHA), c.Subject, c.Classified),
		report.Action{Command: "rebasebot plan --onto " + quote(r.Inputs.Onto) + " --explain", Description: "see how classify tagged each carry"}
}

func activeDrop(r *report.Report, sha string) *report.Decision {
	return activeDecision(r, report.DecisionDrop, sha)
}

// activeDecision is the active decision of kind on carry sha, or nil.
func activeDecision(r *report.Report, kind, sha string) *report.Decision {
	for k := range r.Decisions {
		d := &r.Decisions[k]
		if d.Kind == kind && d.Status == report.DecisionActive && d.Carry == sha {
			return d
		}
	}
	return nil
}

func nextDecisionID(r *report.Report) string {
	return "d" + strconv.Itoa(len(r.Decisions)+1)
}

// keepResolution points a ref under the session's saved refs at commit c,
// the resolution decision id records, and returns the ref. A command that
// was stopped before its save, or an earlier session with the same inputs,
// may have used the ID already. Its resolution keeps its ref.
func keepResolution(g git.Repo, r *report.Report, id, c string) (string, error) {
	return freeRef(g, savedRefs+r.Session.ID+"/"+id, c)
}

// freeRef points base, or base with the first number no other resolution
// has, at commit c and returns the ref.
func freeRef(g git.Repo, base, c string) (string, error) {
	for n := 1; ; n++ {
		ref := base
		if n > 1 {
			ref += "-" + strconv.Itoa(n)
		}
		if old, err := g.Commit(ref); err == nil {
			same, err := g.Lines("rev-parse", old+"^{tree}", old+"^@", c+"^{tree}", c+"^@")
			if err != nil {
				return "", err
			}
			if half := len(same) / 2; !slices.Equal(same[:half], same[half:]) {
				continue
			}
		}
		_, err := g.Run(nil, []string{"update-ref", ref, c})
		return ref, err
	}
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
	out, err := g.Run(nil, []string{"diff-tree", "-p", "--no-color", "--no-ext-diff", "--no-textconv", "--find-renames", c.BaseTree, c.Tree})
	if err != nil {
		return "", err
	}
	if len(out) > maxDiff {
		return string(out[:maxDiff]) + fmt.Sprintf("\n... %d more bytes; run git diff %s %s\n", len(out)-maxDiff, short(c.BaseTree), short(c.Tree)), nil
	}
	return string(out), nil
}

// findCarry maps a SHA or a unique prefix to a planned carry.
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
		for _, c := range carries {
			if slices.ContainsFunc(c.Folds, func(x report.Carry) bool { return strings.HasPrefix(x.SHA, arg) }) {
				return report.Carry{}, &AmbiguousError{Msg: fmt.Sprintf("%q is folded into the carry of merge %s and cannot be taken on its own", arg, short(c.SHA)),
					Choices: []report.Action{{Command: short(c.SHA), Description: c.Subject}}}
			}
		}
		var as []report.Action
		for _, c := range limit(carries, 10) {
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
