package report

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

const (
	carrySHA = "2a014867706d5cb3d1c7a8d8e3e0f00d4b8a9c11"
	destSHA  = "a4d921859bfe0e2a7d3e6c0b4d8f1a2b3c4d5e6f"
	ontoSHA  = "3e0c04f6a1b2c3d4e5f60718293a4b5c6d7e8f90"
)

func repairReport(cwd string) *Report {
	wt := cwd + "/.rebasebot/wt/5c6457d75a4d/2a014867706d"
	return &Report{
		Command: "next",
		Inputs:  Inputs{DestTip: destSHA, Onto: ontoSHA},
		Results: []Result{{Carry: CarryRef{SHA: carrySHA, Subject: "Retry slow requests"}, Outcome: Pending}},
		Session: &Session{ID: "5c6457d75a4d", Dir: cwd + "/.git/rebasebot/5c6457d75a4d"},
		Repair:  &Repair{Carry: carrySHA, Worktree: wt},
		Summary: []string{
			"Commit 1 of 1 · 2a014867706d · Retry slow requests",
			"Edit '" + wt + "/service settings.ini'",
			"Progress is saved locally in " + cwd + "/.git/rebasebot/5c6457d75a4d.",
		},
		Focus: &Focus{Carry: carrySHA, Worktree: wt, Outcome: Pending},
		NextActions: []Action{
			{Command: "rebasebot continue", Description: "save and verify your edits"},
			{Command: "git -C '" + wt + "' add -- new.go", Description: "include the new file"},
			{Command: "cd '" + cwd + "' && git worktree remove --force '" + wt + "'", Description: "remove the worktree"},
		},
	}
}

func render(r *Report, o TextOptions) string {
	var b bytes.Buffer
	WriteTextWith(&b, r, o)
	return b.String()
}

// Paths under the working directory print relative to it, commit names
// print short in prose, and the session ID, which is not a commit, stays
// whole. A command that changes directory keeps its absolute paths.
func TestTextShortensPathsAndCommitsForPeople(t *testing.T) {
	cwd := "/home/someone/src/fork with space"
	out := render(repairReport(cwd), TextOptions{Cwd: cwd})
	for _, want := range []string{
		"Commit 1 of 1 · 2a01486 · Retry slow requests\n",
		"Edit '.rebasebot/wt/5c6457d75a4d/2a014867706d/service settings.ini'\n",
		"Progress is saved locally in .git/rebasebot/5c6457d75a4d.\n",
		"Repair worktree .rebasebot/wt/5c6457d75a4d/2a014867706d\n",
		"no cd, git add or git commit needed",
		"\n    git -C '.rebasebot/wt/5c6457d75a4d/2a014867706d' add -- new.go\n",
		"\n    cd '" + cwd + "' && git worktree remove --force '" + cwd + "/.rebasebot/wt/5c6457d75a4d/2a014867706d'\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// Without a working directory nothing is shortened.
	if out := render(repairReport(cwd), TextOptions{}); !strings.Contains(out, "Repair worktree "+cwd+"/.rebasebot/") {
		t.Errorf("no cwd: paths changed:\n%s", out)
	}
}

// Every suggested command sits alone on its own line under its
// description, so copying the line copies only the command.
func TestTextPutsEachCommandOnItsOwnLine(t *testing.T) {
	out := render(repairReport("/w"), TextOptions{Cwd: "/w"})
	want := "\nNext\n  Save and verify your edits\n    rebasebot continue\n"
	if !strings.Contains(out, want) {
		t.Fatalf("output lacks %q:\n%s", want, out)
	}
	if !strings.Contains(out, "\nOther actions\n  Include the new file\n    git -C ") {
		t.Fatalf("other actions are not one per line:\n%s", out)
	}
	if strings.Contains(out, ", run ") {
		t.Fatalf("a command shares a line with prose:\n%s", out)
	}
}

func TestRelLeavesPathsThatDoNotStartAWord(t *testing.T) {
	p := newPrinter(nil, nil, TextOptions{Cwd: "/w"})
	for in, want := range map[string]string{
		"/w/a b":        "a b",
		"x /w/a":        "x a",
		"x=/w/a":        "x=a",
		"/other/w/a":    "/other/w/a",
		"/w/-rf":        "/w/-rf",
		"/w":            "/w",
		"'/w/a' '/w/b'": "'a' 'b'",
	} {
		if got := p.rel(in); got != want {
			t.Errorf("rel(%q) = %q, want %q", in, got, want)
		}
	}
	if got := newPrinter(nil, nil, TextOptions{Cwd: "/"}).rel("/etc/x"); got != "/etc/x" {
		t.Errorf("cwd / rewrote %q", got)
	}
}

func sha(i int) string { return fmt.Sprintf("%07x%033d", 0xc0ffee0+i, 0) }

// A long stack folds runs of plain clean carries into one line, and still
// shows the first and last carry and every carry with something to say.
func TestGraphFoldsLongCleanRuns(t *testing.T) {
	r := &Report{Command: "sync", Inputs: Inputs{DestTip: destSHA, Onto: ontoSHA, OntoArg: "refs/remotes/upstream/main"}}
	for i := 0; i < 20; i++ {
		r.Results = append(r.Results, Result{Carry: CarryRef{SHA: sha(i), Subject: fmt.Sprintf("carry %d", i)}, Outcome: Clean})
	}
	r.Results[5].Outcome = Pending
	r.Results[5].Conflicts = []Conflict{{Path: "a.go"}, {Path: "b.go"}, {Path: "c.go"}}
	r.Results[6].BlockedBy = []string{sha(5)}
	r.Results[9].Outcome = Dropped
	r.Results[12].Checks = []Check{{Name: "upstream-preserved", Result: Flag}}
	r.Results[14].Outcome = Rule
	r.Repair = &Repair{Carry: sha(5)}
	out := render(r, TextOptions{DestRef: "main"})
	for _, want := range []string{
		"main (a4d9218) → onto upstream/main (3e0c04f)  [20 carries, oldest → newest: 16 clean, 1 open, 1 flagged, 1 blocked, 1 dropped]\n",
		"   1/20 ✓ " + sha(0)[:7] + " carry 0\n",
		"    … 4 clean carries (2/20–5/20) …\n",
		"   6/20 ▶ " + sha(5)[:7] + " carry 5  [open in a repair worktree; conflict: a.go, b.go +1 more]\n",
		"   7/20 · " + sha(6)[:7] + " carry 6  [waits on " + sha(5)[:7] + "]\n",
		"   7/20 · " + sha(6)[:7] + " carry 6  [waits on " + sha(5)[:7] + "]\n    … 2 clean carries (8/20–9/20) …\n  10/20 − ",
		"  10/20 − " + sha(9)[:7] + " carry 9  [dropped]\n",
		"  13/20 ! " + sha(12)[:7] + " carry 12  [1 finding]\n",
		"  15/20 ✓ " + sha(14)[:7] + " carry 14  [settled by a rule]\n",
		"    … 4 clean carries (16/20–19/20) …\n  20/20 ✓ " + sha(19)[:7] + " carry 19\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("graph lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("color is off, yet the output has escapes:\n%s", out)
	}
}

// A ready local sync preserves --state-dir on its publish suggestion when
// other sessions exist, and next hints at --edit in its prose.
func TestFinishScopesPublishAndNextHintsEdit(t *testing.T) {
	cwd := "/w"
	r := &Report{
		Command: "sync",
		Outcome: Ready,
		Reason:  "all checks passed",
		Inputs:  Inputs{DestTip: destSHA, Onto: ontoSHA},
		Head:    carrySHA,
		Session: &Session{ID: "5c6457d75a4d", Dir: cwd + "/.git/rebasebot/5c6457d75a4d", Ref: "refs/rebasebot/sessions/5c6457d75a4d"},
		NextActions: []Action{
			{Command: "rebasebot report --state-dir " + cwd + "/.git/rebasebot/5c6457d75a4d", Description: "show the saved result again"},
		},
	}
	out := render(r, TextOptions{Cwd: cwd, DestRef: "fork", Remote: "origin"})
	if !strings.Contains(out, "\n    rebasebot publish --to origin/rebase-fork --state-dir .git/rebasebot/5c6457d75a4d\n") {
		t.Fatalf("multi-session publish line missing --state-dir:\n%s", out)
	}
	r2 := &Report{
		Command:     "sync",
		Outcome:     NeedsResolver,
		Reason:      "1 carry has unresolved conflicts",
		NextActions: []Action{{Command: "rebasebot next", Description: "open 2a014867706d in a repair worktree"}},
	}
	out2 := render(r2, TextOptions{})
	if !strings.Contains(out2, "(or add --edit / --mergetool)") || !strings.Contains(out2, "\n    rebasebot next\n") {
		t.Fatalf("next action missing --edit/--mergetool hint or pure command:\n%s", out2)
	}
}

// Status with unsaved worktree edits suppresses stale pre-edit findings,
// and verify/report print distinct headers.
func TestStatusHidesStaleFindingsAndVerifyReportHeadersDiffer(t *testing.T) {
	r := repairReport("/w")
	r.Command = "status"
	r.Focus.Unsaved = []string{"M settings.ini"}
	r.Focus.Checks = []Check{{Name: "no-new-markers", Result: Fail, Path: "settings.ini", Evidence: "4 conflict marker lines"}}
	out := render(r, TextOptions{Cwd: "/w"})
	if strings.Contains(out, "4 conflict marker lines") {
		t.Fatalf("stale pre-edit finding still printed:\n%s", out)
	}
	if !strings.Contains(out, "Pre-edit findings on 2a01486 are omitted while unsaved edits are in the worktree") {
		t.Fatalf("missing stale-findings note:\n%s", out)
	}

	base := &Report{
		Inputs:  Inputs{DestTip: destSHA, Onto: ontoSHA},
		Plan:    Plan{DestTip: destSHA, SourceOld: ontoSHA, SourceNew: ontoSHA},
		Session: &Session{ID: "5c6457d75a4d", Ref: "refs/rebasebot/sessions/5c6457d75a4d"},
		Outcome: Ready,
		Reason:  "all checks passed",
	}
	v := *base
	v.Command = "verify"
	rep := *base
	rep.Command = "report"
	vOut, rOut := render(&v, TextOptions{}), render(&rep, TextOptions{})
	if !strings.Contains(vOut, "Verified saved session 5c6457d75a4d (built-in checks only") {
		t.Fatalf("verify header missing:\n%s", vOut)
	}
	if !strings.Contains(rOut, "Saved session 5c6457d75a4d.") || strings.Contains(rOut, "Verified saved session") {
		t.Fatalf("report header wrong:\n%s", rOut)
	}
}

func TestShowAndNextPrintAdvisoryNotes(t *testing.T) {
	r := repairReport("/w")
	r.Focus.Checks = []Check{
		{Name: "no-new-markers", Result: Fail, Path: "app.go", Line: 3, Evidence: "3 conflict marker lines"},
		{Name: "upstream-preserved", Result: Note, Kind: "lost", Path: "i18n/en.json", Line: 4, Lines: []string{`  "b": "B"`}, Evidence: ".rebasebot.yaml declares a driver rule (line 2) that settled this path"},
	}
	for _, cmd := range []string{"show", "next"} {
		r.Command = cmd
		out := render(r, TextOptions{Cwd: "/w"})
		if !strings.Contains(out, "Advisory notes on 2a01486:") || !strings.Contains(out, "note upstream-preserved (lost) i18n/en.json:4:") {
			t.Errorf("%s omitted advisory note:\n%s", cmd, out)
		}
	}
	r.Command = "status"
	if out := render(r, TextOptions{Cwd: "/w"}); strings.Contains(out, "Advisory notes on") {
		t.Errorf("status should stay concise and omit advisory notes:\n%s", out)
	}
}

// Each review note names the check it comes from, so a note the analyzer
// wrote cannot pass for one of the tool's own.
func TestReviewNotesNameTheirSource(t *testing.T) {
	r := &Report{Command: "report", Results: []Result{{Carry: CarryRef{SHA: carrySHA, Subject: "Retry slow requests"}, Checks: []Check{
		{Name: "upstream-preserved", Result: Note, Kind: "lost", Path: "i18n/en.json", Evidence: "a rule settled this path"},
		{Name: CheckAnalysis, Result: Note, Kind: "upstream-preserved", Evidence: "every upstream line is still here"},
	}}}}
	out := render(r, TextOptions{})
	for _, want := range []string{"\n  upstream-preserved i18n/en.json: a rule settled this path\n", "\n  analysis (upstream-preserved): every upstream line is still here\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}
