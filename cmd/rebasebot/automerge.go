package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// tellActions gives the GitHub Actions step that runs this command the answer
// about auto-merge, as outputs that a later step obeys and in the summary of
// the job. r and err are what the command returned. An error is an answer too:
// the PR of an earlier run may have a new head by then. A dry run changes no
// PR, so it says nothing here. Elsewhere this does nothing. It returns err,
// joined with what went wrong here.
func tellActions(r *report.Report, err error, dryRun bool) error {
	if os.Getenv("GITHUB_ACTIONS") != "true" || dryRun {
		return err
	}
	a := &report.AutoMerge{Reasons: []report.Hold{{Condition: report.HoldUnknown, Reason: "rebasebot failed before it read the PR"}}}
	number, about := "", ""
	if r != nil && r.Publish != nil {
		if r.Publish.AutoMerge != nil {
			a = r.Publish.AutoMerge
		}
		if pr := r.Publish.OpenPR(); pr != nil {
			number, about = fmt.Sprint(pr.Number), fmt.Sprintf(" for PR #%d", pr.Number)
		}
	}
	var reasons strings.Builder
	for _, h := range a.Reasons {
		reasons.WriteString(report.OneLine(h.Reason) + "\n")
	}
	// A reason can hold text that other people wrote. No line of it can end
	// the value, because nobody knows the mark that does.
	end := "end-" + rand.Text()
	out := fmt.Sprintf("auto-merge=%t\nauto-merge-pr=%s\nauto-merge-reasons<<%s\n%s%s\n", a.Allowed, number, end, reasons.String(), end)
	for _, f := range []struct{ env, text string }{
		{"GITHUB_OUTPUT", out},
		{"GITHUB_STEP_SUMMARY", engine.AutoMergeText(a, about)},
	} {
		if werr := appendTo(os.Getenv(f.env), f.text); werr != nil {
			err = errors.Join(err, fmt.Errorf("cannot write the answer about auto-merge to %s: %w", f.env, werr))
		}
	}
	return err
}

func appendTo(path, text string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}
