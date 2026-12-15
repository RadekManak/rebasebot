package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// fullOnly are the keys only --json --full prints.
var fullOnly = []string{"results", "final_checks", "decisions"}

// assertCompact fails unless raw is a compact report: none of the full
// report's bulk, no policy in its inputs, and every key in want.
func assertCompact(t *testing.T, step string, raw map[string]json.RawMessage, want ...string) {
	t.Helper()
	for _, k := range fullOnly {
		if _, ok := raw[k]; ok {
			t.Fatalf("%s: compact report has %q", step, k)
		}
	}
	var inputs map[string]json.RawMessage
	if err := json.Unmarshal(raw["inputs"], &inputs); err != nil {
		t.Fatalf("%s: inputs: %v", step, err)
	}
	for _, k := range []string{"policy", "committer", "merge_options", "git_version"} {
		if _, ok := inputs[k]; ok {
			t.Fatalf("%s: compact inputs have %q", step, k)
		}
	}
	for _, k := range append([]string{"version", "command", "outcome", "reason", "inputs", "head", "published", "next_actions"}, want...) {
		if _, ok := raw[k]; !ok {
			t.Fatalf("%s: compact report lacks %q; it has %v", step, k, keys(raw))
		}
	}
}

func keys(m map[string]json.RawMessage) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// --json prints the compact report on every session command: the
// verdict, counts, open checks, session, repair, focus and next actions,
// without the per-carry results, checks, decisions or policy. --full
// prints the whole report, and the saved session keeps it.
func TestJSONIsCompactByDefault(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)

	synced, raw, code := f.compactRaw("sync", "--onto", "upstream", "--no-publish")
	assertCompact(t, "sync", raw, "counts", "open_checks", "session")
	if code != 0 || synced.Outcome != report.NeedsResolver || synced.Counts[report.Pending] != 1 || synced.Counts[report.Clean]+synced.Counts[report.Empty] != 2 ||
		synced.Session == nil || synced.Inputs.Onto != f.git("rev-parse", "upstream") || synced.Plan != nil {
		t.Fatalf("sync: exit %d %+v", code, synced)
	}

	st, raw, _ := f.compactRaw("status")
	assertCompact(t, "status", raw, "counts", "open_checks", "session", "summary")
	if st.Session.ID != synced.Session.ID || st.Counts[report.Pending] != 1 {
		t.Fatalf("status: %+v", st)
	}

	opened, raw, _ := f.compactRaw("next")
	assertCompact(t, "next", raw, "counts", "session", "repair", "focus", "summary")
	if opened.Repair == nil || opened.Repair.Carry != f.first || opened.Focus == nil {
		t.Fatalf("next: %+v", opened)
	}
	wt := opened.Repair.Worktree

	f.write(filepath.Join(wt, settings), settingsCarry)
	wrong, raw, code := f.compactRaw("continue")
	assertCompact(t, "continue", raw, "counts", "open_checks", "session", "repair", "focus", "summary")
	if code != 3 || wrong.Outcome != report.VerificationFailed || wrong.OpenChecks == 0 || wrong.Counts[report.Proposed] != 1 {
		t.Fatalf("continue with a lost upstream line: exit %d %+v", code, wrong)
	}

	f.write(filepath.Join(wt, settings), settingsCorrect)
	done, raw, code := f.compactRaw("continue")
	assertCompact(t, "continue", raw, "counts", "session", "summary")
	if code != 0 || done.Outcome != report.Ready || done.OpenChecks != 0 || done.Repair != nil {
		t.Fatalf("continue: exit %d %+v", code, done)
	}

	saved, raw, _ := f.compactRaw("report")
	assertCompact(t, "report", raw, "counts", "session", "final_tree")
	if saved.Head != done.Head || saved.FinalTree == "" {
		t.Fatalf("report: %+v", saved)
	}

	full, code := f.json("report")
	var fullRaw map[string]json.RawMessage
	res := f.cli("report", "--json", "--full")
	if err := json.Unmarshal([]byte(res.stdout), &fullRaw); err != nil || code != 0 {
		t.Fatalf("report --json --full: exit %d %v", code, err)
	}
	var fullInputs map[string]json.RawMessage
	json.Unmarshal(fullRaw["inputs"], &fullInputs)
	for _, k := range append(fullOnly, "plan") {
		if _, ok := fullRaw[k]; !ok {
			t.Fatalf("report --json --full lacks %q", k)
		}
	}
	if _, ok := fullInputs["policy"]; !ok || len(full.Results) != 3 || len(full.Decisions) == 0 || full.Head != done.Head {
		t.Fatalf("report --json --full: %d results, %d decisions, inputs %v", len(full.Results), len(full.Decisions), fullInputs)
	}
	if compact := f.cli("report", "--json"); len(compact.stdout) >= len(res.stdout) {
		t.Fatalf("compact report is %d bytes, full is %d", len(compact.stdout), len(res.stdout))
	}

	pub, raw, code := f.compactRaw("publish", "--to", "origin/rebase-main")
	assertCompact(t, "publish", raw, "counts", "session", "publish", "publication")
	if code != 0 || !pub.Published || pub.Publish == nil || pub.Publication == nil || pub.Publication.PR == "" {
		t.Fatalf("publish: exit %d %+v", code, pub)
	}

	b := f.clone()
	resumed, raw, code := b.compactRaw("resume", pub.Publication.PR)
	assertCompact(t, "resume", raw, "counts", "session", "publication")
	if code != 0 || resumed.Head != done.Head || resumed.Outcome != report.Ready {
		t.Fatalf("resume: exit %d %+v", code, resumed)
	}
}

// plan --json keeps the plan, since the plan is its result.
func TestPlanJSONKeepsThePlan(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	p, raw, code := f.compactRaw("plan", "--onto", "upstream")
	assertCompact(t, "plan", raw, "plan")
	if code != 0 || p.Plan == nil || len(p.Plan.Carries) != 3 || p.Plan.Carries[0].SHA != f.first {
		t.Fatalf("plan: exit %d %+v", code, p.Plan)
	}
}

// --full only changes what --json prints.
func TestFullRequiresJSON(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	for _, args := range [][]string{{"status", "--full"}, {"sync", "--onto", "upstream", "--no-publish", "--full"}, {"publish", "--full"}, {"resume", "x", "--full"}} {
		res := f.cli(args...)
		if res.code != 1 || !strings.Contains(res.stderr, "--full requires --json") || res.stdout != "" {
			t.Fatalf("%v: exit %d\nstdout %s\nstderr %s", args, res.code, res.stdout, res.stderr)
		}
	}
	if exists(filepath.Join(f.dir, ".git", "rebasebot")) {
		t.Fatal("a refused --full saved a session")
	}
}

// A resolution keeps its change in its saved commit, not inline in the
// session, while a drop keeps the diff it omits.
func TestSavedResolutionHasNoInlineDiff(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	f.json("sync", "--onto", "upstream", "--no-publish")
	f.json("drop", f.first[:8], "--reason", "Handle retries centrally")
	f.json("drop", "--undo", f.first[:8])
	opened, _ := f.json("next")
	f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	done, code := f.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d %s (%s)", code, done.Outcome, done.Reason)
	}
	var saved report.Report
	if err := json.Unmarshal([]byte(f.savedRecord(done)), &saved); err != nil {
		t.Fatal(err)
	}
	resolve, drop := decisionFor(saved, report.DecisionResolve, f.first), decisionFor(saved, report.DecisionDrop, f.first)
	if resolve == nil || resolve.Diff != "" || resolve.Saved == "" || f.git("rev-parse", resolve.Saved+"^{tree}") != resolve.Tree {
		t.Fatalf("saved resolution %+v", resolve)
	}
	if drop == nil || !strings.Contains(drop.Diff, "+retries=3") {
		t.Fatalf("saved drop %+v", drop)
	}
}
