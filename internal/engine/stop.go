package engine

import (
	"errors"
	"fmt"
	"slices"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// parseStop reads a --stop-at value. A carry is checked against the plan
// once it exists.
func parseStop(arg string) *report.Stop {
	switch arg {
	case "":
		return nil
	case report.StopConflicts, report.StopAll:
		return &report.Stop{Mode: arg}
	}
	return &report.Stop{Mode: report.StopCarry, Target: arg}
}

// resolveStop names the carry a carry-mode stop targets, before anything
// is replayed, so an unknown or ambiguous prefix changes nothing.
func resolveStop(r *report.Report) error {
	st := r.Stop
	if st == nil || st.Mode != report.StopCarry {
		return nil
	}
	c, err := findCarry(r.Plan.Carries, st.Target)
	if err != nil {
		return fmt.Errorf("--stop-at: %w", err)
	}
	if slices.Contains(r.Inputs.ExcludeCommits, c.SHA) {
		return fmt.Errorf("--stop-at %s names a carry that --exclude-commits omits", short(c.SHA))
	}
	st.Target = c.SHA
	return nil
}

// stopIndex is the result index the replay is stopped at, or -1.
func stopIndex(r *report.Report) int {
	if r.Stop == nil || r.Stop.At == "" {
		return -1
	}
	return slices.IndexFunc(r.Results, func(res report.Result) bool { return res.Carry.SHA == r.Stop.At })
}

// nextTarget is the carry next opens without an argument: the stop, else
// the first carry that needs work.
func nextTarget(r *report.Report) int {
	if k := stopIndex(r); k >= 0 {
		return k
	}
	return firstWork(r)
}

// stopFrom is the first result at or after from that the stop's mode
// stops at, or -1.
func stopFrom(r *report.Report, from int) int {
	st := r.Stop
	for j := from; j < len(r.Results); j++ {
		res := r.Results[j]
		switch {
		case st.Mode == report.StopAll && res.Outcome != report.Dropped,
			st.Mode == report.StopConflicts && res.Outcome == report.Pending,
			st.Mode == report.StopCarry && res.Carry.SHA == st.Target && res.Outcome != report.Dropped:
			return j
		}
	}
	return -1
}

// stopReplay places a fresh replay's stop, saves the session and opens
// the stopped carry in a repair worktree, under the lock Sync holds.
func stopReplay(g git.Repo, dir string, r *report.Report) (*report.Report, error) {
	st := r.Stop
	i := -1
	if r.Head != "" {
		i = stopFrom(r, 0)
	}
	if i < 0 {
		r.Stop = nil
		switch {
		case r.Head == "":
		case st.Mode == report.StopConflicts:
			r.Summary = append(r.Summary, "No carry conflicts, so the replay ran to the end without stopping.")
		case st.Mode == report.StopCarry:
			if k := slices.IndexFunc(r.Plan.Carries, func(c report.Carry) bool { return c.SHA == st.Target }); k >= 0 && classifiedDrop(r, k) {
				msg, _ := classifyOmitted(r, k)
				r.Summary = append(r.Summary, msg+", so the replay ran to the end without stopping.")
			} else {
				r.Summary = append(r.Summary, fmt.Sprintf("%s is dropped in this session, so the replay ran to the end without stopping. Restore it with rebasebot drop --undo %s.", short(st.Target), short(st.Target)))
			}
		default:
			r.Summary = append(r.Summary, "No carry to stop at, so the replay ran to the end.")
		}
		return r, save(g, r)
	}
	st.At = r.Results[i].Carry.SHA
	r.Outcome, r.Reason = "", ""
	r.Decide()
	r.NextActions = syncActions(r)
	if err := save(g, r); err != nil {
		return nil, err
	}
	s := &session{g: g, r: r, unlock: func() {}, here: resolve(dir)}
	if main, err := mainWorktree(g); err == nil {
		s.g.Dir = main
	}
	out, err := s.next(st.At, false)
	var amb *AmbiguousError
	if errors.As(err, &amb) {
		r.Summary = append(r.Summary, fmt.Sprintf("The replay stopped at commit %d of %d · %s · %s, but it was not opened: %s.", i+1, len(r.Results), short(st.At), r.Results[i].Carry.Subject, amb.Error()))
		r.NextActions = append(slices.Clone(amb.Choices), r.NextActions...)
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	s.extra(out)
	return out, nil
}

// step moves the stop past result i once that carry is kept, resolved or
// dropped, and reports where the replay stops next. Repository checks do
// not run while the replay is stopped, so passing the last stop reruns
// the final checks against the finished candidate.
func (s *session) step(i int) error {
	r := s.r
	if r.Stop == nil || r.Stop.At != r.Results[i].Carry.SHA {
		return nil
	}
	next := -1
	if r.Stop.Mode != report.StopCarry {
		next = stopFrom(r, i+1)
	}
	if next < 0 {
		r.Summary = append(r.Summary, fmt.Sprintf("That was the last stop for --stop-at %s; the replay no longer stops.", r.Stop.Arg()))
		r.Stop = nil
		if err := verifyAll(s.g, r, slices.Clone(r.Results)); err != nil {
			return err
		}
	} else {
		r.Stop.At = r.Results[next].Carry.SHA
	}
	r.Outcome, r.Reason = "", ""
	r.Decide()
	return nil
}

// stopLine describes where the replay is stopped.
func stopLine(r *report.Report, k int) string {
	res := r.Results[k]
	return fmt.Sprintf("The replay is stopped at commit %d of %d · %s · %s (--stop-at %s).", k+1, len(r.Results), short(res.Carry.SHA), res.Carry.Subject, r.Stop.Arg())
}

// finishAction reruns the same replay without stopping. It is offered
// only while the main worktree is still at the destination and --onto
// still names the same commit, so it reaches this session.
func (s *session) finishAction() (report.Action, bool) {
	r := s.r
	if r.Comparison != nil || r.Inputs.ForceRebase || len(r.Inputs.ExcludeCommits) > 0 || r.Inputs.OntoArg == "" {
		return report.Action{}, false
	}
	main, err := mainWorktree(s.g)
	if err != nil {
		return report.Action{}, false
	}
	mg := git.Repo{Dir: main}
	if head, err := mg.Commit("HEAD"); err != nil || head != r.Inputs.DestTip {
		return report.Action{}, false
	}
	if onto, err := mg.Commit(r.Inputs.OntoArg); err != nil || onto != r.Inputs.Onto {
		return report.Action{}, false
	}
	return report.Action{Command: "cd " + quote(main) + " && rebasebot replay --onto " + quote(r.Inputs.OntoArg),
		Description: "stop stepping and keep the rest of the replay as it is, with your decisions"}, true
}
