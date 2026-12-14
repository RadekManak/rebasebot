package report

import (
	"bytes"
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
