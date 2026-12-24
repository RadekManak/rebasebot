package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Text the tool did not write is one run of inline code that nothing
// inside can end, and it holds no mark of an HTML comment.
func TestCodeSpan(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain text", "`plain text`"},
		{"two\nlines\tand\r\n\x1b[31mcolour\x07", "`two lines and colour\\x07`"},
		{"a `quoted` word", "``a `quoted` word``"},
		{"`edges`", "`` `edges` ``"},
		{"ends in ``", "``` ends in `` ```"},
		{"<!-- x -->", "`<!-\u200d- x -\u200d->`"},
		{"<!--->", "`<!-\u200d-\u200d->`"},
		{"<!-\u200d- hidden -\u2060->", "`<!-\u200d- hidden -\\u2060->`"},
		{"\u202eexe.txt\u2066 \u200b", "`\\u202eexe.txt\\u2066 \\u200b`"},
		{"bad \xff byte", "`bad \uFFFD byte`"},
		{"two  spaces ", "`two  spaces `"},
		{" both ends ", "`  both ends  `"},
		{"\n", ""},
	} {
		got := codeSpan(c.in)
		if got != c.want {
			t.Errorf("codeSpan(%q) = %q, want %q", c.in, got, c.want)
		}
		if strings.Contains(got, "<!--") || strings.Contains(got, "-->") {
			t.Errorf("codeSpan(%q) = %q holds a comment mark", c.in, got)
		}
	}
}

// notedReport has n notes on its first carry and one on its second.
func notedReport(n int, message string) (*report.Report, prReviews) {
	r, rv := reviewedReport("-old\n+new\n")
	for i := range n {
		r.Results[0].Checks = append(r.Results[0].Checks, report.Check{Name: report.CheckFolded, Kind: "flood", Result: report.Note, Evidence: fmt.Sprintf("%d %s", i, message)})
	}
	r.Results[1].Checks = append(r.Results[1].Checks, report.Check{Name: report.CheckFolded, Kind: "reach", Result: report.Note, Evidence: "On the second carry."})
	return r, rv
}

// Notes that do not fit are counted, a note that fits is not lost behind
// them, and the rest of the body keeps its room.
func TestPRTextBoundsNotes(t *testing.T) {
	r, rv := notedReport(100, strings.Repeat("ü", 1990))
	text := prText(r, "", rv)
	for _, w := range []string{
		"101 optional review notes. Notes do not affect readiness.",
		"97 more optional review notes are not shown here",
		"- 222222222222 · `Retry slow requests`\n  - folded-merge: `On the second carry.`\n",
		"| 222222222222 · `Retry slow requests` | Proposed |",
		"Upstream's delta on owned",
	} {
		if !strings.Contains(text, w) {
			t.Errorf("PR text lacks %q:\n%.2000s", w, text)
		}
	}
	fitsWithRecord(t, text)

	// A body with no room left still counts them at the top.
	for i := range 3000 {
		r.Results = append(r.Results, report.Result{Carry: report.CarryRef{SHA: fmt.Sprintf("%040x", i), Subject: strings.Repeat("x", 60)}, Outcome: report.Clean})
	}
	text = prText(r, "", rv)
	if !strings.Contains(text, "101 optional review notes.") || !strings.Contains(text, "more carries are not shown") {
		t.Errorf("PR text:\n%.2000s", text)
	}
	fitsWithRecord(t, text)
}
