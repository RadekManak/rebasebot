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

// notedReport has n analyzer notes on its first carry and one on its
// second.
func notedReport(n int, message string) (*report.Report, prReviews) {
	r, rv := reviewedReport("-old\n+new\n")
	sha := strings.Repeat("a", 40)
	cite := report.Cite{Commit: sha, Path: "a dir/what (1)#?.md", Line: 4, EndLine: 6,
		Origins: []report.Span{{Line: 4, EndLine: 6, Origin: report.OriginUpstream, Commit: sha}}}
	for i := range n {
		r.Results[0].Checks = append(r.Results[0].Checks, report.Check{Name: report.CheckAnalysis, Kind: "flood", Result: report.Note,
			Evidence: fmt.Sprintf("%d %s", i, message), Cites: []report.Cite{cite}})
	}
	r.Results[1].Checks = append(r.Results[1].Checks, report.Check{Name: report.CheckAnalysis, Kind: "reach", Result: report.Note, Evidence: "On the second carry."})
	r.Analysis = &report.Analysis{Status: report.AdvisoryComplete, Notes: n + 1}
	return r, rv
}

// Each cited range links the file at its own commit, with a path that
// cannot end the link.
func TestPRTextLinksCitedLines(t *testing.T) {
	r, rv := notedReport(1, "Look here.")
	rv.linesURL = func(ct report.Cite) string { return linesURL("https://github.com/acme/fork", ct) }
	text := prText(r, "", rv)
	want := "    - [`a dir/what (1)#?.md:4-6`](https://github.com/acme/fork/blob/" + strings.Repeat("a", 40) + "/a%20dir/what%20%281%29%23%3F.md?plain=1#L4-L6) at aaaaaaaaaaaa, upstream in this range (aaaaaaaaaaaa)\n"
	if !strings.Contains(text, want) {
		t.Errorf("no %q in\n%s", want, text)
	}
	fitsWithRecord(t, text)
}

// Notes that do not fit are counted, a note that fits is not lost behind
// them, and the rest of the body keeps its room.
func TestPRTextBoundsNotes(t *testing.T) {
	r, rv := notedReport(100, strings.Repeat("ü", 1990))
	r.Triage = []report.Triage{{Group: r.Results[1].Carry.SHA, Status: report.AdvisoryComplete, Text: strings.Repeat("a line of text\n", 500) + "end"}}
	text := prText(r, "", rv)
	for _, w := range []string{
		"101 optional review notes. Notes do not affect readiness.",
		"97 more optional review notes are not shown here",
		"- 222222222222 · `Retry slow requests`\n  - analysis (reach): `On the second carry.`\n  - Triage: `a line of text`<br>",
		"<br>The rest is not shown here; rebasebot report shows it.",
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

// A check run annotates each line once per note, and only the head the
// notes were checked against.
func TestNoteAnnotationsMatchTheHead(t *testing.T) {
	r, _ := notedReport(1, "Look here.")
	head := &report.Place{Path: "a.txt", Line: 7, EndLine: 9}
	ck := &r.Results[0].Checks[0]
	ck.Cites[0].Head = head
	ck.Cites = append(ck.Cites, report.Cite{Head: head}, report.Cite{Path: "gone.txt", Line: 3})
	r.Publication = &report.Publication{PublishedHead: "h1", ExpectedHead: "h1"}
	got := checkRun(r, "h1", "").Annotations
	if len(got) != 1 || got[0].Path != "a.txt" || got[0].Line != 7 || got[0].Level != "notice" || !strings.Contains(got[0].Message, "111111111111 · Own the OWNERS file, analysis (flood): 0 Look here.") {
		t.Errorf("annotations %+v", got)
	}
	r.Publication.ExpectedHead = "h2"
	if got := checkRun(r, "h2", "").Annotations; len(got) != 0 {
		t.Errorf("a branch that moved on got annotations %+v", got)
	}
}
