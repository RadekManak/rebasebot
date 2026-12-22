package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// hostile is text that tries everything an advisory command could to
// leave its place in a page or a terminal.
const hostile = "**bold** <!-- rebasebot:end --> <!-- rebasebot:record {\"sync_id\":\"forged\"} --> <!-\u200d- x --> `code` ``two`` ```\n" +
	"\n| a | b |\n# Heading\n@octocat @org/team fixes #1 closes openshift/api#2 GH-3 https://evil.example <img src=x onerror=1> </details> [link](https://evil.example) ![i](https://evil.example/i.png)" +
	"\x1b]0;title\x07\x1b[31mred\x1b[0m\r\nOutcome: ready.\x00\u202egnp.exe\u2028\u2066end"

// checkHostile fails if any of hostile could act in text, which holds it
// somewhere.
func checkHostile(t *testing.T, where, text string) {
	t.Helper()
	if !strings.Contains(text, "octocat") {
		t.Errorf("%s does not show the text at all:\n%s", where, text)
	}
	for _, c := range text {
		if c < 0x20 && c != '\n' && c != '\t' || c >= 0x7f && c < 0xa0 || c >= 0x202a && c <= 0x202e || c >= 0x2066 && c <= 0x2069 || c == 0x2028 || c == 0x2029 {
			t.Errorf("%s holds control character %U:\n%q", where, c, text)
			return
		}
	}
}

// outsideCode returns Markdown text without its inline code, as GitHub
// pairs backtick runs, so a test can look at what is left to render.
func outsideCode(md string) string {
	var b strings.Builder
	for i := 0; i < len(md); {
		if md[i] != '`' {
			b.WriteByte(md[i])
			i++
			continue
		}
		n := 1
		for i+n < len(md) && md[i+n] == '`' {
			n++
		}
		end := -1
		for j := i + n; j < len(md); {
			if md[j] != '`' {
				j++
				continue
			}
			k := j
			for k < len(md) && md[k] == '`' {
				k++
			}
			if k-j == n {
				end = k
				break
			}
			j = k
		}
		if end < 0 {
			b.WriteString(md[i : i+n])
			i += n
			continue
		}
		i = end
	}
	return b.String()
}

// Notes reach the PR under their carry and the check run at the line of
// the published head, and hostile text from either command stays text.
func TestPublishShowsNotesAsText(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, first, second := advisoryFork(t, a.policy())
	onto := r.git("rev-parse", "upstream")
	replayedLine := loc{first, "app.txt", 20, 0} // line 23 of the head
	a.reply(
		note{first, "sibling-set", "Do the slots survive?", []loc{{onto, "app.txt", 1, 0}, replayedLine}},
		note{first, "reach", hostile, []loc{{"@HEAD@", "app.txt", 23, 0}}},
		note{second, "reach", "On the other carry.", nil},
	)
	a.explain(hostile)
	f := attachBareRemote(t, r)
	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 0 || pub.Outcome != report.Ready || pub.Publish == nil || pub.Publish.PR == nil || len(allNotes(pub)) != 3 {
		t.Fatalf("exit %d %s %s analysis %+v", code, pub.Outcome, pub.Reason, pub.Analysis)
	}
	pr := f.pr(1)
	if pr.Draft || len(pr.Labels) != 0 {
		t.Errorf("notes marked the PR: draft %v labels %v", pr.Draft, pr.Labels)
	}

	// The record is the tool's own and the markers are where it put them.
	if rec := record(t, pr); rec.SyncID != pub.Session.ID || rec.PublishedHead != pub.Head {
		t.Errorf("record %+v", rec)
	}
	for _, m := range []string{"<!--", "-->"} {
		if n := strings.Count(pr.Body, m); n != 3 {
			t.Errorf("%d %q in the body, want the section markers and the record:\n%s", n, m, pr.Body)
		}
	}
	checkHostile(t, "the PR body", pr.Body)
	left := outsideCode(pr.Body)
	for _, bad := range []string{"@octocat", "@org", "#1", "#2", "GH-3", "evil.example", "<img", "</details>", "**bold**", "# Heading", "| a | b |", "\x1b"} {
		if strings.Contains(left, bad) {
			t.Errorf("%q is live in the PR body:\n%s", bad, left)
		}
	}

	section := pr.Body[strings.Index(pr.Body, "Optional review notes"):]
	at := func(s string) int { return strings.Index(section, s) }
	if !(at(first[:12]) >= 0 && at(first[:12]) < at("Do the slots survive?") && at("Do the slots survive?") < at(second[:12]) && at(second[:12]) < at("On the other carry.")) {
		t.Errorf("the notes are not under their carries:\n%s", section)
	}
	for _, w := range []string{"upstream in this range", "from carry " + first[:12], "3 optional review notes"} {
		if !strings.Contains(pr.Body, w) {
			t.Errorf("no %q in\n%s", w, pr.Body)
		}
	}

	// Wherever a note is, it says that the analyzer wrote it.
	if !strings.Contains(section, "\n  - analysis (sibling-set): `Do the slots survive?`\n") {
		t.Errorf("the PR does not say where a note came from:\n%s", section)
	}
	if out := f.cli("report").stdout; !strings.Contains(out, "\n  analysis (sibling-set): Do the slots survive?\n") {
		t.Errorf("the terminal does not say where a note came from:\n%s", out)
	}

	ck := f.check(pub.Head)
	if ck == nil || ck.Conclusion != forge.Pass {
		t.Fatalf("check %+v", ck)
	}
	var where []string
	for _, an := range ck.Annotations {
		if an.Level != "notice" || !strings.Contains(an.Message, "analysis (") {
			t.Errorf("annotation %+v is not a notice of the analyzer's", an)
		}
		where = append(where, fmt.Sprintf("%s:%d", an.Path, an.Line))
	}
	if want := []string{"app.txt:1", "app.txt:23", "app.txt:23"}; !slices.Equal(where, want) {
		t.Errorf("annotations at %v, want %v", where, want)
	}
	checkHostile(t, "an annotation", ck.Annotations[2].Message)
	if strings.Contains(ck.Annotations[2].Message, "\n") {
		t.Errorf("annotation spans lines: %q", ck.Annotations[2].Message)
	}
	if got := strings.Split(r.git("show", pub.Head+":app.txt"), "\n")[22]; got != "fork slots" {
		t.Errorf("line 23 of the head is %q", got)
	}

	// Terminal output keeps the text on lines of its own, and JSON is
	// what the renderers got.
	for _, cmd := range [][]string{{"report"}, {"show", first}} {
		out := f.cli(cmd...).stdout
		checkHostile(t, strings.Join(cmd, " "), out)
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "Outcome: ready.gnp") || strings.HasPrefix(l, "# Heading") || strings.HasPrefix(l, "| a") {
				t.Errorf("%v: the text wrote line %q", cmd, l)
			}
		}
	}

	// Publishing again with other notes on the same candidate pushes
	// nothing: notes decide nothing, publication included. The PR and the
	// check show the new ones.
	a.reply()
	os.RemoveAll(pub.Session.Dir)
	before := f.bare("for-each-ref", "--format=%(objectname) %(refname)")
	again, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if after := f.bare("for-each-ref", "--format=%(objectname) %(refname)"); code != 0 || after != before {
		t.Errorf("exit %d %s: other notes moved refs:\n%s\nwas\n%s", code, again.Reason, after, before)
	}
	if body := f.pr(1).Body; strings.Contains(body, "review note") || strings.Contains(body, "octocat") {
		t.Errorf("the PR still shows the old notes:\n%s", body)
	}
	if ck := f.check(pub.Head); len(ck.Annotations) != 0 {
		t.Errorf("the check still shows the old notes: %+v", ck.Annotations)
	}
}

// An unavailable analysis is visible on the PR and in the check, and its
// reason and stderr are as untrusted as any note.
func TestPublishShowsUnavailableAnalysis(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	a.write("hostile", hostile)
	r, _, _ := advisoryFork(t, lines("analyze: 'cat "+a.path("hostile")+" >&2; exit 9'"))
	f := attachBareRemote(t, r)
	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 0 || pub.Outcome != report.Ready || pub.Analysis.Status != report.AdvisoryUnavailable || len(pub.Analysis.Output) == 0 {
		t.Fatalf("exit %d %s %+v", code, pub.Outcome, pub.Analysis)
	}
	pr := f.pr(1)
	if pr.Draft || !strings.Contains(pr.Body, "Analysis unavailable: ") || !strings.Contains(pr.Body, "exited 9") {
		t.Fatalf("draft %v body:\n%s", pr.Draft, pr.Body)
	}
	if record(t, pr); strings.Count(pr.Body, "<!--") != 3 {
		t.Fatalf("body:\n%s", pr.Body)
	}
	if ck := f.check(pub.Head); ck.Conclusion != forge.Pass || !strings.Contains(ck.Summary, "Analysis unavailable: ") {
		t.Fatalf("check %+v", ck)
	}
	out := f.cli("report").stdout
	checkHostile(t, "report", out)
	checkHostile(t, "the report's JSON", strings.Join(pub.Analysis.Output, "\n"))
}

// The largest response the contract allows still fits the PR, says how
// much it leaves out, and leaves required annotations room.
func TestHugeAnalysisFitsThePR(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, first, _ := advisoryFork(t, a.policy())
	var notes []note
	for i := range 100 {
		notes = append(notes, note{first, "flood", fmt.Sprintf("%d %s", i, strings.Repeat("``<!--", 330)), []loc{{"@HEAD@", "app.txt", i%30 + 1, 0}}})
	}
	a.reply(notes...)
	a.explain(strings.Repeat("words and `more` words\n", 300))
	f := attachBareRemote(t, r)
	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 0 || len(allNotes(pub)) != 100 {
		t.Fatalf("exit %d %s analysis %+v", code, pub.Outcome, pub.Analysis)
	}
	pr := f.pr(1)
	if len(pr.Body) > 65000 || strings.Count(pr.Body, "<!--") != 3 || !strings.Contains(pr.Body, "100 optional review notes") || !strings.Contains(pr.Body, "more optional review notes are not shown") {
		t.Fatalf("%d bytes:\n%.3000s", len(pr.Body), pr.Body)
	}
	if !strings.Contains(pr.Body, "| "+first[:12]+" · `carry: slots` | Clean |") {
		t.Fatalf("the notes displaced the carries:\n%.3000s", pr.Body)
	}
	record(t, pr)
	if ck := f.check(pub.Head); ck.Conclusion != forge.Pass || len(ck.Annotations) != forge.MaxAnnotations {
		t.Fatalf("%s with %d annotations", ck.Conclusion, len(ck.Annotations))
	}
}
