package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// checkMode says whether a command may run the policy's verify commands.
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
	if len(p.Verify) == 0 {
		return append(checks, report.Check{Name: "repository-checks", Result: report.Note, Evidence: "no repository checks are configured"}), nil
	}
	notRun := func(level report.Level, why string) []report.Check {
		for _, c := range p.Verify {
			checks = append(checks, report.Check{Name: "repository-check", Command: c, Kind: "not-run", Result: level, Evidence: "not run: " + why})
		}
		return checks
	}
	switch {
	case mode == historical:
		return notRun(report.Note, "historical audits and replays never run repository commands"), nil
	case mode == deferred:
		return notRun(report.Fail, "rebasebot replay does not run repository commands; rebasebot verify runs them"), nil
	case r.Head == "":
		return notRun(report.Fail, "there is no candidate head"), nil
	}
	if n := incomplete(r); n > 0 {
		return notRun(report.Fail, fmt.Sprintf("%d carries are unresolved or wait on unresolved carries, so the candidate is incomplete", n)), nil
	}
	scripts := map[string]string{}
	for _, s := range p.Scripts {
		scripts[s.Path] = s.Entry
	}
	var runnable []string
	blocked := map[string]report.Check{}
	for _, c := range p.Verify {
		if why, err := blockedBy(g, r.FinalTree, c, scripts); err != nil {
			return nil, err
		} else if why != "" {
			blocked[c] = report.Check{Name: "repository-check", Command: c, Kind: "blocked", Result: report.Fail, Evidence: "not run: " + why}
		} else {
			runnable = append(runnable, c)
		}
	}
	var results []policy.Result
	if len(runnable) > 0 {
		timeout, err := policy.Timeout()
		if err != nil {
			return nil, err
		}
		if results, err = policy.Run(g, r.Head, runnable, timeout); err != nil {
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

// blockedBy explains why the candidate may not run command: it changes,
// adds or removes a script the command names, or the command names one
// that cannot be resolved.
func blockedBy(g git.Repo, tree, command string, dest map[string]string) (string, error) {
	paths, ambiguous := policy.References(command)
	if len(ambiguous) > 0 {
		return "cannot tell which local script " + strings.Join(ambiguous, ", ") + " names, so the candidate could change what runs", nil
	}
	var changed []string
	for _, p := range paths {
		got, err := policy.Entry(g, tree, p)
		if err != nil {
			return "", err
		}
		if want := dest[p]; got != want {
			changed = append(changed, change(want, got)+" "+p)
		}
	}
	if len(changed) == 0 {
		return "", nil
	}
	return "the candidate " + strings.Join(changed, " and ") + ", which this command runs; the destination's version governs this sync, and the change takes effect only after it lands", nil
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
	case policy.TimedOut:
		c.Evidence = res.Detail + where + "; set REBASEBOT_VERIFY_TIMEOUT to allow longer"
	default:
		c.Evidence = "could not run: " + res.Detail
	}
	return c
}
