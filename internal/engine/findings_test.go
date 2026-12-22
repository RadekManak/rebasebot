package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Someone who sees only the PR must learn of every open finding: one about
// a path, about several, about a command or about nothing in particular.
func TestOpenFindingsAreShownOnThePR(t *testing.T) {
	r, rv := reviewedReport("")
	r.Outcome = report.VerificationFailed
	sha := r.Results[0].Carry.SHA
	r.Results[0].Checks = []report.Check{
		{Name: "upstream-preserved", Kind: "lost", Result: report.Flag, ID: "f1", Path: "a.go", Line: 7, Evidence: "2 lines are gone", Lines: []string{"\tcheckCertificate()", "}"}},
		{Name: "empty-replay", Result: report.Fail, ID: "f2", Evidence: "1 path is missing", Lines: []string{"b.go"}},
		{Name: "dependencies-resolved", Result: report.Flag, ID: "f3", Evidence: "waits for another"},
		{Name: "intent-preserved", Kind: "lost-addition", Result: report.Flag, ID: "f4", Path: "ok.go", Evidence: "accepted already", Accepted: &report.Acceptance{Reason: "fine"}},
	}
	r.FinalChecks = []report.Check{
		{Name: "drops-accounted", Kind: "overlap", Result: report.Flag, ID: "f5", Paths: []string{"c.go", "d.go"}, Evidence: "both changed them", Lines: []string{"c.go: lost: one", "d.go: lost: two"}},
		{Name: "repository-check", Kind: "failed", Result: report.Fail, ID: "f6", Command: "make test", Evidence: "exited 1", Lines: strings.Split("1\n2\n3\n4\n5\n6\nassertion failed", "\n")},
	}
	c := checkRun(r, "h", "")
	for name, text := range map[string]string{"check": c.Summary, "PR body": prText(r, "", rv)} {
		for _, want := range []string{
			"- " + short(sha) + " · ",
			"  - flag f1 · upstream-preserved (lost) `a.go`: `2 lines are gone`\n    - `\tcheckCertificate()`\n    - `}`\n",
			"  - fail f2 · empty-replay: `1 path is missing`\n    - `b.go`\n",
			"- Final tree\n  - flag f5 · drops-accounted (overlap) `c.go`, `d.go`: `both changed them`\n    - `c.go: lost: one`\n",
			"  - fail f6 · repository-check (failed) `make test`: `exited 1`\n    - `... 2 earlier`\n    - `3`\n",
			"    - `assertion failed`",
		} {
			if want = strings.ReplaceAll(want, "\t", " "); !strings.Contains(text, want) {
				t.Errorf("the %s lacks %q:\n%s", name, want, text)
			}
		}
		if strings.Contains(text, "f3") || strings.Contains(text, "accepted already") {
			t.Errorf("the %s lists what needs nothing:\n%s", name, text)
		}
	}
	at := func(p string) string {
		i := slices.IndexFunc(c.Annotations, func(a forge.Annotation) bool { return a.Path == p })
		if i < 0 {
			return ""
		}
		return fmt.Sprintf("%d %s %s", c.Annotations[i].Line, c.Annotations[i].Level, c.Annotations[i].Message)
	}
	if got := at("a.go"); !strings.HasPrefix(got, "7 warning ") || !strings.HasSuffix(got, "2 lines are gone\n|  checkCertificate()\n| }") {
		t.Errorf("annotation %q", got)
	}
	if one, two := at("c.go"), at("d.go"); one == "" || one != two || !strings.Contains(one, "\n| d.go: lost: two") {
		t.Errorf("annotations %q and %q", one, two)
	}

	r.Results[1].Outcome = report.Pending
	if text := openFindings(r); strings.Contains(text, "Final tree") || !strings.Contains(text, "f1") {
		t.Errorf("with a pending carry:\n%s", text)
	}
}

// A hundred findings with long lines leave room for the rest of the PR.
func TestOpenFindingsAreBounded(t *testing.T) {
	r, rv := reviewedReport("")
	r.FinalChecks = nil
	for i := range 100 {
		r.FinalChecks = append(r.FinalChecks, report.Check{Name: "upstream-preserved", Kind: "lost", Result: report.Flag, ID: fmt.Sprintf("f%d", i),
			Path: fmt.Sprintf("%d.js", i), Evidence: "gone", Lines: slices.Repeat([]string{strings.Repeat("é", 100_000)}, 9)})
	}
	text := openFindings(r)
	shown := strings.Count(text, "· upstream-preserved")
	if len(text) > maxFindingsText+200 || shown == 0 || !strings.Contains(text, fmt.Sprintf("\n%d more findings are not shown here", 100-shown)) {
		t.Errorf("%d characters show %d findings:\n%s", len(text), shown, text[max(0, len(text)-300):])
	}
	fitsWithRecord(t, prText(r, "", rv))
}
