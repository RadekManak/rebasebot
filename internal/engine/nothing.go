package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// nothingFile stands in for a session while none is saved and the last
// sync --no-publish found nothing to do. A job that publishes in a step of
// its own copies it as it copies the sessions. It tells publish that there
// is nothing to publish, where a session that is missing for any other
// reason is an error. A build that does not know the file ignores it.
const nothingFile = ".nothing-to-publish"

type nothing struct {
	DestTip  string `json:"dest_tip"`
	Onto     string `json:"onto"`
	Strategy string `json:"strategy"`
	Reason   string `json:"reason"`
}

func nothingPath(g git.Repo) (string, error) {
	root, err := sessionsDir(g)
	return filepath.Join(root, nothingFile), err
}

// foundNothing records that r has nothing to publish. Next to a saved
// session, which publish would take, it changes nothing. The caller holds
// the session lock.
func foundNothing(g git.Repo, r *report.Report) error {
	p, err := nothingPath(g)
	if err != nil {
		return err
	}
	if dirs, err := sessionDirs(filepath.Dir(p)); err != nil || len(dirs) > 0 {
		return err
	}
	b, err := json.Marshal(nothing{DestTip: r.Inputs.DestTip, Onto: r.Inputs.Onto, Strategy: r.Plan.Strategy, Reason: r.Reason})
	if err != nil {
		return err
	}
	// A command that was killed while it wrote left these.
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), "."+nothingFile+".*.tmp"))
	for _, tmp := range left {
		os.Remove(tmp)
	}
	if err := writeAtomic(p, append(b, '\n')); err != nil {
		return fmt.Errorf("cannot record that there is nothing to publish: %w", err)
	}
	return nil
}

// forgetNothing removes that record when a new sync starts or a session is
// about to be saved.
func forgetNothing(g git.Repo) error {
	p, err := nothingPath(g)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot remove what the last sync left: %w", err)
	}
	return nil
}

// nothingToPublish is the report of a publish after a sync that found
// nothing to do, and nil when the last sync was not such a one.
func nothingToPublish(g git.Repo, cmd string, o PublishOptions) *report.Report {
	p, err := nothingPath(g)
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var n nothing
	if json.Unmarshal(b, &n) != nil || !fullID.MatchString(n.DestTip) || !fullID.MatchString(n.Onto) {
		return nil
	}
	r := &report.Report{Version: report.Version, Command: cmd, Outcome: report.UpToDate, Reason: n.Reason,
		Inputs:  report.Inputs{DestTip: n.DestTip, Onto: n.Onto},
		Summary: []string{fmt.Sprintf("Nothing to publish. The last sync found upstream %s already in %s.", short(n.Onto), short(n.DestTip))},
		Results: []report.Result{}, FinalChecks: []report.Check{}, NextActions: []report.Action{},
		Plan: report.Plan{Strategy: n.Strategy, SourceNew: n.Onto, DestTip: n.DestTip, Carries: []report.Carry{}}}
	r.Inputs.Policy, err = loadPolicy(g, n.DestTip)
	if leave(g, r, o, "up-to-date"); err != nil {
		r.Publish.AutoMerge = answer([]report.Hold{cannotTell(err)})
	}
	return r
}
