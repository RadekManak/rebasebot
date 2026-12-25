package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// sameFile has two carries that conflict with upstream in one file: the
// first at its top, the second at its bottom, with unchanged lines
// between.
func sameFile(t *testing.T) (*repo, string, string) {
	r := newRepo(t)
	r.commit("base", map[string]string{"f": lines("t=1", "m1", "m2", "m3", "m4", "b=1")})
	r.git("branch", "upstream")
	a := r.commit("carry: top", map[string]string{"f": lines("t=a", "m1", "m2", "m3", "m4", "b=1")})
	b := r.commit("carry: bottom", map[string]string{"f": lines("t=a", "m1", "m2", "m3", "m4", "b=b")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: top and bottom", map[string]string{"f": lines("t=up", "m1", "m2", "m3", "m4", "b=up")})
	r.git("checkout", "-q", "main")
	return r, a, b
}

// An edit to the top of a file carries a resolution of its bottom
// forward: Git merges the two cleanly, and the merged tree passes
// verification on the new parent.
func TestResolutionCarriesForwardWithinOneFile(t *testing.T) {
	t.Parallel()
	r, a, b := sameFile(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next")
	r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("t=up", "t=a", "m1", "m2", "m3", "m4", "b=up"))
	r.json("continue")
	opened, _ = r.json("next")
	if opened.Repair == nil || opened.Repair.Carry != b {
		t.Fatalf("next opened %+v, want %s", opened.Repair, b)
	}
	r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("t=up", "t=a", "m1", "m2", "m3", "m4", "b=up", "b=b"))
	if rep, code := r.json("continue"); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("after resolving b: exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}

	opened, _ = r.json("next", a[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "f"), lines("t=up", "t=a", "t=more", "m1", "m2", "m3", "m4", "b=up"))
	rep, code := r.json("continue")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	if res := resultFor(t, rep, b); res.Outcome != report.Proposed || !strings.Contains(res.Evidence, "carried forward") {
		t.Fatalf("b is %s: %s", res.Outcome, res.Evidence)
	}
	if d := decisionFor(rep, report.DecisionResolve, b); d == nil || d.Status != report.DecisionActive {
		t.Fatalf("b's resolution %+v, want active", d)
	}
	if got, want := r.git("show", rep.Head+":f"), strings.TrimSpace(lines("t=up", "t=a", "t=more", "m1", "m2", "m3", "m4", "b=up", "b=b")); got != want {
		t.Fatalf("final f:\n%s\nwant:\n%s", got, want)
	}
}

// ruledFork has an owned OWNERS file that the later carry settles by
// rule, while its main.go needs a resolver, and an earlier carry that
// conflicts on its own file and also appends to OWNERS.
func ruledFork(t *testing.T) (*repo, string, string) {
	r := newRepo(t)
	owners := []string{"l2", "l3", "l4", "l5"}
	r.commit("base", map[string]string{".rebasebot.yaml": lines("rules:", "  - {paths: [OWNERS], as: owned}"),
		"OWNERS": lines(append([]string{"a"}, owners...)...), "main.go": lines("x"), "a.txt": lines("a")})
	r.git("branch", "upstream")
	a := r.commit("carry: a", map[string]string{"a.txt": lines("fork a"), "OWNERS": lines(append(append([]string{"a"}, owners...), "A")...)})
	b := r.commit("carry: b", map[string]string{"OWNERS": lines(append(append([]string{"fork"}, owners...), "A")...), "main.go": lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.commit("up", map[string]string{"OWNERS": lines(append([]string{"up"}, owners...)...), "main.go": lines("up"), "a.txt": lines("up a")})
	r.git("checkout", "-q", "main")
	return r, a, b
}

func ruleOn(res report.Result, path string) bool {
	return slices.ContainsFunc(res.Rules, func(pr report.PathRule) bool { return pr.Applied && pr.Path == path })
}

// A carried-forward resolution keeps the credit of a rule whose settled
// path the earlier change left alone, and loses it once the earlier
// change reaches that path, since the rule no longer made that version.
func TestCarriedResolutionKeepsOnlyUntouchedRuleCredit(t *testing.T) {
	t.Parallel()
	r, a, b := ruledFork(t)
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if res := resultFor(t, rep, b); res.Outcome != report.Pending || !ruleOn(res, "OWNERS") {
		t.Fatalf("b is %s with rules %+v, want pending with OWNERS settled", res.Outcome, res.Rules)
	}
	opened, _ := r.json("next", b[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "main.go"), lines("up", "fork"))
	rep, _ = r.json("continue")
	if d := decisionFor(rep, report.DecisionResolve, b); d == nil || len(d.Rules) != 1 || d.Rules[0].Path != "OWNERS" {
		t.Fatalf("b's resolution %+v, want OWNERS rule credit", d)
	}
	r.cli("next", a[:8])
	rep, _ = r.json("status")
	r.write(filepath.Join(rep.Repair.Worktree, "a.txt"), lines("up a", "fork a"))
	rep, code := r.json("continue")
	res := resultFor(t, rep, b)
	if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Proposed || !ruleOn(res, "OWNERS") {
		t.Fatalf("exit %d outcome %s (%s), b %s rules %+v %+v", code, rep.Outcome, rep.Reason, res.Outcome, res.Rules, failing(rep))
	}
	if d := decisionFor(rep, report.DecisionResolve, b); d.Status != report.DecisionActive || !strings.Contains(d.Note, "carried forward") {
		t.Fatalf("b's resolution %+v", d)
	}

	opened, _ = r.json("next", a[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "OWNERS"), lines("up", "l2", "l3", "l4", "l5", "A", "A2"))
	rep, _ = r.json("continue")
	res = resultFor(t, rep, b)
	if res.Outcome != report.Proposed || ruleOn(res, "OWNERS") {
		t.Fatalf("b %s rules %+v, want carried forward without OWNERS credit", res.Outcome, res.Rules)
	}
	if got := r.git("show", res.ReplayedSHA+":OWNERS"); got != strings.TrimSpace(lines("fork", "l2", "l3", "l4", "l5", "A", "A2")) {
		t.Fatalf("b's OWNERS %q", got)
	}
	if d := decisionFor(rep, report.DecisionResolve, b); d.Status != report.DecisionActive || len(d.Rules) != 1 {
		t.Fatalf("b's resolution %+v, want active with its recorded credit kept", d)
	}
}

// flagsOn returns the IDs of the open or accepted flags on path, on the
// carry and on the final tree.
func flagsOn(rep report.Report, carry, path string) (onCarry, onFinal []string) {
	for _, res := range rep.Results {
		for _, c := range res.Checks {
			if res.Carry.SHA == carry && c.Result == report.Flag && c.Path == path {
				onCarry = append(onCarry, c.ID)
			}
		}
	}
	for _, c := range rep.FinalChecks {
		if c.Result == report.Flag && c.Path == path {
			onFinal = append(onFinal, c.ID)
		}
	}
	return onCarry, onFinal
}

// A flag on a path keeps its ID while other paths change, so accepting
// it survives an edit to an earlier carry on another file. Changing the
// flagged path itself makes the acceptance stale.
func TestAcceptanceSurvivesEditsToOtherPaths(t *testing.T) {
	t.Parallel()
	r, a, b := twoConflicts(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next")
	r.write(filepath.Join(opened.Repair.Worktree, "a"), lines("up a", "fork a"))
	r.json("continue")
	opened, _ = r.json("next")
	if opened.Repair == nil || opened.Repair.Carry != b {
		t.Fatalf("next opened %+v, want %s", opened.Repair, b)
	}
	r.write(filepath.Join(opened.Repair.Worktree, "b"), lines("fork b"))
	flagged, _ := r.json("continue")
	onCarry, onFinal := flagsOn(flagged, b, "b")
	if len(onCarry) == 0 || len(onFinal) == 0 {
		t.Fatalf("flags on b: carry %v final %v, want the lost upstream line on both", onCarry, onFinal)
	}
	args := []string{"accept"}
	for _, id := range append(slices.Clone(onCarry), onFinal...) {
		args = append(args, "--flag", id)
	}
	accepted, code := r.json(append(args, "--reason", "The fork replaces b")...)
	if code != 0 || accepted.Outcome != report.Ready {
		t.Fatalf("accept exit %d outcome %s (%s) %+v", code, accepted.Outcome, accepted.Reason, failing(accepted))
	}

	opened, _ = r.json("next", a[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "a"), lines("up a", "fork a", "more a"))
	edited, code := r.json("continue")
	if code != 0 || edited.Outcome != report.Ready {
		t.Fatalf("editing a: exit %d outcome %s (%s) %+v", code, edited.Outcome, edited.Reason, failing(edited))
	}
	if c, f := flagsOn(edited, b, "b"); !slices.Equal(c, onCarry) || !slices.Equal(f, onFinal) {
		t.Fatalf("flags on b changed ID: carry %v→%v final %v→%v", onCarry, c, onFinal, f)
	}
	for _, d := range edited.Decisions {
		if d.Kind == report.DecisionAccept && d.Status != report.DecisionActive {
			t.Fatalf("acceptance %s is %s: %s", d.ID, d.Status, d.Note)
		}
	}

	opened, _ = r.json("next", b[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "b"), lines("fork b", "fork b2"))
	changed, _ := r.json("continue")
	n := 0
	for _, d := range changed.Decisions {
		if d.Kind != report.DecisionAccept {
			continue
		}
		n++
		if d.Status != report.DecisionStale || !strings.Contains(d.Note, "or b changed") {
			t.Fatalf("acceptance %s is %s (%s), want stale after b changed", d.ID, d.Status, d.Note)
		}
	}
	if n != len(onCarry)+len(onFinal) {
		t.Fatalf("%d acceptances, want %d", n, len(onCarry)+len(onFinal))
	}
	if c, f := flagsOn(changed, b, "b"); len(c) == 0 || len(f) == 0 || slices.Contains(c, onCarry[0]) || slices.Contains(f, onFinal[0]) {
		t.Fatalf("flags on the changed b kept their IDs: carry %v final %v", c, f)
	}
}

// The final tree repeats what the carries lost. Once those flags are
// accepted, its flag needs no answer of its own, unless it also names a line
// that nobody accepted.
func TestAcceptanceOnTheCarriesCoversTheFinalTree(t *testing.T) {
	t.Parallel()
	r, a, b := sameFile(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	resolve := func(carry string, text ...string) report.Report {
		t.Helper()
		opened, _ := r.json("next", carry[:8])
		r.write(filepath.Join(opened.Repair.Worktree, "f"), lines(text...))
		rep, _ := r.json("continue")
		return rep
	}
	final := func(rep report.Report) *report.Check {
		t.Helper()
		i := slices.IndexFunc(rep.FinalChecks, func(c report.Check) bool { return c.Kind == "lost" && c.Path == "f" })
		if i < 0 {
			t.Fatalf("no final flag for the lost upstream lines: %+v", rep.FinalChecks)
		}
		return &rep.FinalChecks[i]
	}
	accept := func(carry, reason string) (report.Report, int) {
		t.Helper()
		rep, _ := r.json("report")
		ids, _ := flagsOn(rep, carry, "f")
		if len(ids) == 0 {
			t.Fatalf("no flag on %s", carry)
		}
		args := []string{"accept", "--reason", reason}
		for _, id := range ids {
			args = append(args, "--flag", id)
		}
		return r.json(args...)
	}
	resolve(a, "t=a", "m1", "m2", "m3", "m4", "b=up")
	resolve(b, "t=a", "m1", "m2", "m3", "m4", "b=b")
	rep, _ := accept(a, "The fork sets t")
	if c := final(rep); len(c.Lines) != 2 || !c.Open() {
		t.Fatalf("with one of its two lines accepted, the final flag is %+v", c)
	}
	rep, code := accept(b, "The fork sets b")
	want := "on " + b[:12] + ": The fork sets b; on " + a[:12] + ": The fork sets t"
	if c := final(rep); c.Open() || c.Accepted.Reason != want {
		t.Fatalf("the final flag is %+v, want it accepted for %q", c, want)
	}
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}

	// b now loses another line, so its acceptance and the final one go.
	rep = resolve(b, "t=a", "m1", "m2", "m4", "b=b")
	if len(failing(rep)) == 0 || rep.Outcome == report.Ready {
		t.Fatalf("outcome %s with a line lost that nobody accepted", rep.Outcome)
	}
}

// A newer Git replays the same session with its decisions.
func TestSessionOutlivesAGitUpdate(t *testing.T) {
	t.Parallel()
	r, a, _ := twoConflicts(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next")
	r.write(filepath.Join(opened.Repair.Worktree, "a"), lines("up a", "fork a"))
	was, _ := r.json("continue")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	program(t, filepath.Join(bin, "git"), "#!/bin/sh\nfor a; do [ \"$a\" = version ] && echo 'git version 9.9.9' && exit; done\nexec '"+real+"' \"$@\"\n")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	now, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if now.Inputs.GitVersion != "git version 9.9.9" || now.Inputs.GitVersion == was.Inputs.GitVersion {
		t.Fatalf("synced with %q", now.Inputs.GitVersion)
	}
	if d := decisionFor(now, report.DecisionResolve, a); now.Session.ID != was.Session.ID || d == nil || d.Status != report.DecisionActive {
		t.Fatalf("session %s became %s with decision %+v", was.Session.ID, now.Session.ID, d)
	}
}

// An acceptance whose finding is gone asks for nothing, and the report says
// so in one line for all of them. While the carry has conflicts, nobody
// knows yet whether the finding comes back.
func TestAcceptanceOfAGoneFindingNeedsNothing(t *testing.T) {
	t.Parallel()
	r, a, b := twoConflicts(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	resolve := func(carry, path string, text ...string) report.Report {
		t.Helper()
		opened, _ := r.json("next", carry[:8])
		r.write(filepath.Join(opened.Repair.Worktree, path), lines(text...))
		rep, _ := r.json("continue")
		return rep
	}
	resolve(a, "a", "up a", "fork a")
	flagged := resolve(b, "b", "fork b")
	onCarry, onFinal := flagsOn(flagged, b, "b")
	args := []string{"accept"}
	for _, id := range append(slices.Clone(onCarry), onFinal...) {
		args = append(args, "--flag", id)
	}
	if rep, code := r.json(append(args, "--reason", "The fork replaces b")...); code != 0 || len(onCarry) == 0 || len(onFinal) == 0 {
		t.Fatalf("accept %v exit %d: %s", args, code, rep.Reason)
	}

	fixed := resolve(b, "b", "up b", "fork b")
	if fixed.Outcome != report.Ready {
		t.Fatalf("outcome %s (%s) %+v", fixed.Outcome, fixed.Reason, failing(fixed))
	}
	n := 0
	for _, d := range fixed.Decisions {
		if d.Kind == report.DecisionAccept {
			n++
			if !d.Settled() || !strings.Contains(d.Note, "no longer reported") {
				t.Errorf("acceptance %s is %s: %s", d.ID, d.Status, d.Note)
			}
		}
	}
	text := r.cli("status").stdout
	if want := fmt.Sprintf("  %d acceptances of findings that are no longer reported, so nothing is needed: d", n); n != len(onCarry)+len(onFinal) || strings.Count(text, "no longer reported") != 1 || !strings.Contains(text, want) {
		t.Fatalf("want one line %q for all acceptances:\n%s", want, text)
	}

	if rep := resolve(b, "b", "fork b"); rep.Outcome != report.Ready {
		t.Fatalf("the finding is back as it was accepted, but the outcome is %s (%s): %+v", rep.Outcome, rep.Reason, rep.Decisions)
	}
}

// While a carry has conflicts nobody knows whether its findings come
// back, so its acceptances are not called settled.
func TestAcceptanceOnAConflictedCarryIsNotSettled(t *testing.T) {
	t.Parallel()
	r, a, b := sameFile(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	resolve := func(carry string, text ...string) report.Report {
		t.Helper()
		opened, _ := r.json("next", carry[:8])
		r.write(filepath.Join(opened.Repair.Worktree, "f"), lines(text...))
		rep, _ := r.json("continue")
		return rep
	}
	resolve(a, "t=up", "t=a", "m1", "m2", "m3", "m4", "b=up")
	onCarry, _ := flagsOn(resolve(b, "t=up", "t=a", "m1", "m2", "m3", "m4", "b=b"), b, "f")
	if len(onCarry) == 0 {
		t.Fatal("no flag for the lost upstream line")
	}
	if rep, _ := r.json("accept", "--flag", onCarry[0], "--reason", "The fork replaces it"); decisionFor(rep, report.DecisionAccept, b) == nil {
		t.Fatalf("not accepted: %s", rep.Reason)
	}
	rep := resolve(a, "t=up", "t=a", "m1", "m2", "m3", "m4", "b=other")
	d := decisionFor(rep, report.DecisionAccept, b)
	if res := resultFor(t, rep, b); res.Outcome != report.Pending || d == nil {
		t.Fatalf("b is %s, want pending; acceptance %+v", res.Outcome, d)
	}
	if d.Status != report.DecisionStale || d.Settled() || !strings.Contains(d.Note, "changed") {
		t.Fatalf("acceptance is %s: %s", d.Status, d.Note)
	}
}

// A flag with no path is scoped by the whole trees, so its acceptance
// goes stale when an earlier carry changes any file.
func TestAcceptanceOfAPathlessFlagFollowsTheTrees(t *testing.T) {
	t.Parallel()
	r, a, b := twoConflicts(t)
	r.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := r.json("next")
	r.write(filepath.Join(opened.Repair.Worktree, "a"), lines("up a", "fork a"))
	r.json("continue")
	opened, _ = r.json("next")
	if opened.Repair == nil || opened.Repair.Carry != b {
		t.Fatalf("next opened %+v, want %s", opened.Repair, b)
	}
	r.write(filepath.Join(opened.Repair.Worktree, "b"), lines("up b"))
	empty, _ := r.json("continue", "--allow-unchanged")
	var ids []string
	pathless := ""
	for _, c := range append(slices.Clone(resultFor(t, empty, b).Checks), empty.FinalChecks...) {
		if c.Open() {
			ids = append(ids, c.ID)
			if c.Path == "" && c.Kind == "empty-after-conflict" {
				pathless = c.ID
			}
		}
	}
	if pathless == "" {
		t.Fatalf("no pathless flag on b: %+v", failing(empty))
	}
	args := []string{"accept"}
	for _, id := range ids {
		args = append(args, "--flag", id)
	}
	if rep, code := r.json(append(args, "--reason", "Upstream's b is enough")...); code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("accept exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}

	opened, _ = r.json("next", a[:8])
	r.write(filepath.Join(opened.Repair.Worktree, "a"), lines("up a", "fork a", "more a"))
	edited, _ := r.json("continue")
	stale := false
	for _, d := range edited.Decisions {
		if d.Kind == report.DecisionAccept && d.Flag.ID == pathless {
			stale = d.Status == report.DecisionStale
		}
	}
	if !stale {
		t.Fatalf("the acceptance of pathless flag %s survived a change to a: %+v", pathless, edited.Decisions)
	}
	if edited.Outcome == report.Ready {
		t.Fatal("the pathless flag cleared itself instead of asking for review again")
	}
}
