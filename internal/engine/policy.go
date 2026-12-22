package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// checkMode says whether a command may run the policy's verify,
// regenerate and refresh commands.
type checkMode int

const (
	// execute runs them on a complete candidate: sync and verify.
	execute checkMode = iota
	// deferred records that they have not run yet: replay --onto.
	deferred
	// historical never runs them: audit and replay --sync.
	historical
)

// loadPolicy reads the policy from the destination commit and names it in
// any error, since an invalid policy stops every command.
func loadPolicy(g git.Repo, dest string) (policy.Policy, error) {
	p, err := policy.Load(g, dest)
	var pe *policy.Error
	if errors.As(err, &pe) {
		return p, fmt.Errorf("the destination %s has an invalid policy: %w", short(dest), err)
	}
	return p, err
}

// checkSavedPolicy rereads the policy from Git and refuses a saved session
// whose recorded policy or scripts differ, before anything runs.
func checkSavedPolicy(g git.Repo, r *report.Report) error {
	p, err := loadPolicy(g, r.Inputs.DestTip)
	if err != nil {
		return err
	}
	a, _ := json.Marshal(p)
	b, _ := json.Marshal(r.Inputs.Policy)
	if !bytes.Equal(a, b) {
		return fmt.Errorf("session %s records a policy that differs from %s in the destination %s; rerun the sync", r.Session.ID, policy.File, short(r.Inputs.DestTip))
	}
	return nil
}

// repositoryChecks reports whether the candidate changes the policy and
// runs, defers or skips each verify command.
func repositoryChecks(g git.Repo, r *report.Report, mode checkMode) ([]report.Check, error) {
	p := r.Inputs.Policy
	var checks []report.Check
	got, err := policy.Entry(g, r.FinalTree, policy.File)
	if err != nil {
		return nil, err
	}
	switch {
	case got != p.Entry:
		checks = append(checks, report.Check{Name: "policy-from-destination", Result: report.Flag, Path: policy.File,
			Evidence: "the candidate " + change(p.Entry, got) + " " + policy.File + "; this sync applies the destination's policy, and the change takes effect only after it lands"})
	case p.Entry != "":
		checks = append(checks, report.Check{Name: "policy-from-destination", Result: report.Pass, Path: policy.File,
			Evidence: "the candidate keeps the destination's " + policy.File})
	}
	drv, err := driverChecks(g, r)
	if err != nil {
		return nil, err
	}
	checks = append(checks, drv...)
	if len(p.Verify) == 0 {
		return append(checks, report.Check{Name: "repository-checks", Result: report.Note, Evidence: "no repository checks are configured"}), nil
	}
	notRun := func(level report.Level, why string) []report.Check {
		for _, c := range p.Verify {
			checks = append(checks, report.Check{Name: "repository-check", Command: c, Kind: "not-run", Result: level, Evidence: "not run: " + why})
		}
		return checks
	}
	if level, why := held(r, mode); why != "" {
		return notRun(level, why), nil
	}
	for _, pr := range r.Preparation {
		if !pr.Ran() {
			return notRun(report.Fail, pr.Name+" did not complete, so the candidate is not prepared"), nil
		}
	}
	pinned := pinnedScripts(p)
	var runnable []policy.Step
	blocked := map[string]report.Check{}
	for _, c := range p.Verify {
		step, why, err := stepFor(g, r.FinalTree, c, pinned)
		if err != nil {
			return nil, err
		}
		if why != "" {
			blocked[c] = report.Check{Name: "repository-check", Command: c, Kind: "blocked", Result: report.Fail, Evidence: "not run: " + why}
		} else {
			runnable = append(runnable, step)
		}
	}
	var results []policy.Result
	if len(runnable) > 0 {
		timeout, err := policy.Timeout()
		if err != nil {
			return nil, err
		}
		if results, err = policy.Run(g, r.Head, runnable, commandInputs(r), timeout); err != nil {
			return nil, err
		}
	}
	for _, c := range p.Verify {
		if b, ok := blocked[c]; ok {
			checks = append(checks, b)
			continue
		}
		checks = append(checks, resultCheck(results[0], r.Head))
		results = results[1:]
	}
	return checks, nil
}

// commandInputs returns what every repository command gets from the sync:
// its pinned commits and its Git identity.
func commandInputs(r *report.Report) policy.Inputs {
	return policy.Inputs{
		Onto: r.Inputs.Onto,
		Dest: r.Inputs.DestTip,
		Base: r.Plan.SourceOld,

		Name:  r.Inputs.Committer.Name,
		Email: r.Inputs.Committer.Email,
	}
}

// held says why repository commands may not run on r's candidate now,
// with the level a held command's check gets, or returns no reason when
// they may run.
func held(r *report.Report, mode checkMode) (report.Level, string) {
	switch {
	case mode == historical:
		return report.Note, "historical audits and replays never run repository commands"
	case mode == deferred:
		return report.Fail, "rebasebot replay does not run repository commands; rebasebot verify runs them"
	case r.Head == "":
		return report.Fail, "there is no candidate head"
	case r.Stop != nil && r.Stop.At != "":
		return report.Fail, "the replay is stopped for review (--stop-at " + r.Stop.Arg() + "), so the candidate is provisional; they run once it passes the last stop"
	}
	if n := incomplete(r); n > 0 {
		return report.Fail, plural(n, "carry is unresolved or waits on an unresolved one", "carries are unresolved or wait on unresolved carries") + ", so the candidate is incomplete"
	}
	return "", ""
}

// pinnedScripts indexes the destination's pinned scripts by path.
func pinnedScripts(p policy.Policy) map[string]policy.Script {
	pinned := map[string]policy.Script{}
	for _, s := range p.Scripts {
		pinned[s.Path] = s
	}
	return pinned
}

// stepFor pairs command with the pinned scripts it runs, or explains why
// the candidate may not run it: the command names a script that cannot be
// resolved, or the candidate changes, adds or removes one, directly or
// through a symlink.
func stepFor(g git.Repo, tree, command string, pinned map[string]policy.Script) (policy.Step, string, error) {
	step := policy.Step{Command: command}
	paths, err := policy.References(command)
	if err != nil {
		return step, "cannot tell which local scripts it runs, so the candidate could change them: " + err.Error(), nil
	}
	var changed []string
	for _, p := range paths {
		want, ok := pinned[p]
		if !ok {
			return step, "cannot resolve " + p + " in the destination", nil
		}
		got, err := policy.Resolve(g, tree, p)
		if err != nil {
			return step, "cannot resolve " + p + " in the candidate: " + err.Error(), nil
		}
		if !slices.Equal(got, want.Chain) {
			changed = append(changed, changeChain(want.Chain, got)+" "+p)
		}
		step.Scripts = append(step.Scripts, want)
	}
	if len(changed) > 0 {
		return step, "the candidate " + strings.Join(changed, " and ") + ", which this command runs; the destination's version governs this sync, and the change takes effect only after it lands", nil
	}
	return step, "", nil
}

// changeChain names what the candidate did to a script's chain.
func changeChain(was, now []policy.Link) string {
	switch {
	case !present(was):
		return "adds"
	case !present(now):
		return "removes"
	}
	return "changes"
}

func present(chain []policy.Link) bool {
	return len(chain) > 0 && chain[len(chain)-1].Mode != "absent"
}

func change(was, now string) string {
	switch {
	case was == "":
		return "adds"
	case now == "":
		return "removes"
	}
	return "changes"
}

// incomplete counts carries that leave the candidate unfinished.
func incomplete(r *report.Report) int {
	n := 0
	for _, res := range r.Results {
		if res.Outcome == report.Pending || len(res.BlockedBy) > 0 {
			n++
		}
	}
	return n
}

func resultCheck(res policy.Result, head string) report.Check {
	c := report.Check{Name: "repository-check", Command: res.Command, Kind: string(res.Status), Result: report.Fail, Lines: res.Output}
	where := " in an isolated checkout of " + short(head)
	switch res.Status {
	case policy.Passed:
		c.Result = report.Pass
		c.Evidence = fmt.Sprintf("exited 0 after %s%s", res.Duration, where)
	case policy.Failed:
		if res.ExitCode >= 0 {
			c.Evidence = fmt.Sprintf("exited %d after %s%s", res.ExitCode, res.Duration, where)
		} else {
			c.Evidence = fmt.Sprintf("%s after %s%s", res.Detail, res.Duration, where)
		}
	case policy.Blocked:
		c.Kind = "blocked"
		c.Evidence = "not run: " + res.Detail
	case policy.TimedOut:
		c.Evidence = res.Detail + where + "; set REBASEBOT_VERIFY_TIMEOUT to allow longer"
	default:
		c.Evidence = "could not run: " + res.Detail
	}
	return c
}

// drivers runs the policy's merge drivers from the destination, or is nil
// when it has none or the replay is historical: those never run repository
// code.
func drivers(g git.Repo, r *report.Report) (*policy.Drivers, error) {
	if r.Comparison != nil || !r.Inputs.Policy.HasDrivers() {
		return nil, nil
	}
	timeout, err := policy.Timeout()
	if err != nil {
		return nil, err
	}
	return policy.NewDrivers(g, r.Inputs.DestTip, r.Inputs.Policy, timeout), nil
}

// driverChecks flags each script a driver rule runs that the candidate
// adds, changes or removes. Replay ran the destination's version.
func driverChecks(g git.Repo, r *report.Report) ([]report.Check, error) {
	p := r.Inputs.Policy
	pinned := pinnedScripts(p)
	var checks []report.Check
	seen := map[string]bool{}
	for _, rule := range p.Rules {
		if rule.As != policy.RuleDriver {
			continue
		}
		paths, err := policy.DriverScripts(rule.Driver)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			want, ok := pinned[path]
			if !ok || seen[path] {
				continue
			}
			seen[path] = true
			got, err := policy.Resolve(g, r.FinalTree, path)
			switch {
			case err != nil:
				checks = append(checks, report.Check{Name: "policy-from-destination", Result: report.Flag, Path: path,
					Evidence: fmt.Sprintf("cannot resolve %s in the candidate (%v), which the merge driver on %s line %d runs; this sync ran the destination's version, and the change takes effect only after it lands",
						path, err, policy.File, rule.Line)})
			case !slices.Equal(got, want.Chain):
				checks = append(checks, report.Check{Name: "policy-from-destination", Result: report.Flag, Path: path,
					Evidence: fmt.Sprintf("the candidate %s %s, which the merge driver on %s line %d runs; this sync ran the destination's version, and the change takes effect only after it lands",
						changeChain(want.Chain, got), path, policy.File, rule.Line)})
			}
		}
	}
	return checks, nil
}
