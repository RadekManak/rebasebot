package engine

import (
	"regexp"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// hostile tries every way text from a commit could act on a GitHub page.
const hostile = "UPSTREAM: <carry>: @octocat @org/team fixes #1, api/repo#2 GH-3 https://github.com/api/repo/issues/4 www.evil.example " +
	`| a \| b ` + "`x` ``` **b** _i_ [l](https://evil.example) ![i](https://evil.example/i.png) <img src=x> </details> </code> $x$ " +
	"<!-- rebasebot:end --> &lt; \x1b[2J\u202e"

// acts matches what GitHub would act on outside code.
var acts = regexp.MustCompile(`@|#\d|(?i:gh-\d)|evil|<img|<carry>|\*\*b|_i_|\\\||&lt;`)

var (
	codeTags = regexp.MustCompile(`<code>[^<]*</code>`)
	links    = regexp.MustCompile(`\]\(https://github\.com/acme/fork/[^)]*\)`)
	ticks    = regexp.MustCompile("`+")
)

// outsideCode is Markdown without its code and the tool's own links. Code
// ends at the next run of as many backticks as opened it.
func outsideCode(md string) string {
	md = codeTags.ReplaceAllString(md, "")
	var b strings.Builder
	for {
		open := ticks.FindStringIndex(md)
		if open == nil {
			return links.ReplaceAllString(b.String()+md, "")
		}
		b.WriteString(md[:open[0]])
		fence, rest := md[open[0]:open[1]], md[open[1]:]
		end := -1
		for _, r := range ticks.FindAllStringIndex(rest, -1) {
			if r[1]-r[0] == len(fence) {
				end = r[1]
				break
			}
		}
		if end < 0 {
			b.WriteString(fence)
			end = 0
		}
		md = rest[end:]
	}
}

// hostileReport has hostile text everywhere a session keeps text from Git
// or a person.
func hostileReport() (*report.Report, prReviews) {
	r, rv := reviewedReport("+" + hostile + "\n")
	for i := range r.Results {
		res := &r.Results[i]
		res.Carry.Subject = hostile
		res.ArrangeOp, res.RewordedSubject = report.ArrangeReword, hostile
		for j := range res.Rules {
			res.Rules[j].Path = hostile
		}
		for j := range res.Conflicts {
			res.Conflicts[j].Path = hostile
		}
		res.Checks = append(res.Checks, report.Check{Name: "upstream-preserved", ID: "f1", Result: report.Flag, Path: hostile, Evidence: hostile,
			Accepted: &report.Acceptance{Reason: hostile, Actor: report.Actor{Name: hostile, Kind: "person"}}},
			report.Check{Name: "drops-accounted", ID: "f2", Result: report.Flag, Paths: []string{hostile, hostile}, Evidence: hostile, Lines: []string{hostile, "two\nlines"}},
			report.Check{Name: "repository-check", ID: "f3", Result: report.Fail, Command: hostile, Evidence: hostile, Lines: []string{hostile}})
	}
	pending := r.Results[1]
	pending.Outcome = report.Pending
	r.Results = append(r.Results, pending)
	r.Decisions[0].Subject, r.Decisions[0].Reason, r.Decisions[0].Actor.Name = hostile, "two\nlines "+hostile, hostile
	r.Decisions = append(r.Decisions, report.Decision{ID: "d2", Kind: report.DecisionArrange, Subject: hostile, Status: report.DecisionActive,
		Actor:       report.Actor{Name: hostile, Kind: "agent"},
		Arrangement: &report.Arrangement{Entries: []report.ArrangeEntry{{Op: report.ArrangeReword, Carry: r.Results[0].Carry.SHA, Message: hostile + "\n\nbody\n"}}}},
		report.Decision{ID: "d3", Kind: report.DecisionDrop, Carry: strings.Repeat("7", 40), Subject: hostile, Reason: hostile, Status: report.DecisionActive,
			Actor: report.Actor{Name: hostile, Kind: "person"}},
		report.Decision{ID: "d4", Kind: report.DecisionAccept, Carry: strings.Repeat("1", 40), Subject: hostile, Reason: hostile, Status: report.DecisionActive,
			Actor: report.Actor{Name: hostile, Kind: "person"}, Flag: &report.Check{Name: "upstream-preserved", ID: "f1", Path: hostile}})
	r.Preparation = []report.Prep{{Name: "regenerate", Status: report.PrepCommitted, Commit: strings.Repeat("8", 40), Subject: hostile}}
	r.Reason = hostile
	r.Publication = &report.Publication{Unmapped: []report.Unmapped{{SHA: strings.Repeat("9", 40), Subject: hostile}}}
	return r, rv
}

// Nothing a commit, a path or a person wrote acts in the PR body or the
// check: outside code, only the tool's own words and links are left.
func TestUntrustedTextIsInertOnGitHub(t *testing.T) {
	r, rv := hostileReport()
	text := prText(r, "https://github.com/acme/fork/pull/7", rv)
	fitsWithRecord(t, text)
	ck := checkRun(r, strings.Repeat("8", 40), "")
	for name, md := range map[string]string{"PR body": text, "check summary": ck.Summary} {
		if !strings.Contains(md, "octocat") {
			t.Errorf("the %s does not show the text", name)
		}
		left := outsideCode(md)
		if m := acts.FindString(left); m != "" {
			t.Errorf("%q is live in the %s:\n%s", m, name, left)
		}
		if strings.Contains(md, "<!--") || strings.ContainsAny(md, "\x1b\u202e") {
			t.Errorf("the %s holds a comment or a control character:\n%q", name, md)
		}
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "| 111111111111") {
			if n := len(regexp.MustCompile(`(^|[^\\])\|`).FindAllString(l, -1)); n != 4 {
				t.Errorf("the row has %d cell marks, want 4:\n%s", n, l)
			}
		}
	}
	for _, a := range ck.Annotations {
		if strings.ContainsAny(a.Message, "\x1b\u202e") || strings.Count(a.Message, "\n") != strings.Count(a.Message, "\n| ") {
			t.Errorf("annotation %q", a.Message)
		}
	}
}

// The commits the tool writes itself notify nobody and link nothing but
// the upstream range.
func TestUntrustedTextIsInertInCommitMessages(t *testing.T) {
	r, _ := hostileReport()
	r.Inputs.OntoArg, r.Inputs.DestBranch = "refs/tags/v1#2-@octocat", "main@octocat"
	r.Inputs.Policy.Upstream = "https://github.com/acme/upstream"
	r.Plan.SourceOld = strings.Repeat("c", 40)
	live := regexp.MustCompile(`(?i)@[a-z]|#\d|gh-\d|www\.[a-z]|https?://[a-z]|/(issues|pull)/\d|\n(accepted|dropped) by`)
	msgs := []string{syncMergeMessage(r), mergeSubject(r.Inputs), conflictsMessage(r, r.Results[1], strings.Repeat("a", 40)), resolutionMessage(r, r.Results[1])}
	for _, m := range msgs {
		m = strings.Replace(m, "Compare: https://github.com/acme/upstream/compare/", "", 1)
		if got := live.FindString(m); got != "" {
			t.Errorf("%q is live in:\n%s", got, m)
		}
		if !strings.Contains(strings.ReplaceAll(m, joiner, ""), "@octocat") {
			t.Errorf("the message does not show the text:\n%s", m)
		}
	}
	for _, s := range []string{"UPSTREAM: <carry>: keep a|b `c`", "UPSTREAM: 123: fix", "mail dana@", "C# and F#"} {
		if got := quiet(s); got != s {
			t.Errorf("quiet(%q) = %q", s, got)
		}
	}
}

// Text shows as it was written. want is what GitHub renders inside code.
func TestUntrustedTextShowsAsWritten(t *testing.T) {
	r, rv := reviewedReport("-a\t|\n+b `c`\n")
	r.Results[0].Carry.Subject = "UPSTREAM: <carry>: a | b  c"
	r.Results[1].Carry.Subject = "UPSTREAM: 123: use `x`"
	text := prText(r, "", rv)
	for _, w := range []string{
		"| 111111111111 · `UPSTREAM: <carry>: a \\| b  c` | Rule |",
		"| 222222222222 · `` UPSTREAM: 123: use `x` `` | Proposed |",
		"- 111111111111 · `UPSTREAM: <carry>: a | b  c`: `OWNERS` by rule",
		"<code>UPSTREAM: &lt;carry&gt;: a | b  c</code></summary>\n\n```diff\n-a\t|\n+b `c`\n```\n",
	} {
		if !strings.Contains(text, w) {
			t.Errorf("PR text lacks %q:\n%s", w, text)
		}
	}
}

// Runs of backticks longer than GitHub's longest fence are still fenced.
func TestLongBacktickRunsStayInCode(t *testing.T) {
	for n := 60; n < 300; n += 7 {
		s := codeSpan("a" + strings.Repeat("`", n) + "@octocat")
		fence := s[:len(s)-len(strings.TrimLeft(s, "`"))]
		if len(fence) > 80 || strings.Count(s, fence) != 2 {
			t.Errorf("%d backticks: fence of %d", n, len(fence))
		}
	}
}

// A body an earlier version wrote, with raw subjects in its table, is read
// as before and gets the new text in place, keeping what people wrote.
func TestEarlierPRBodyIsUpdatedInPlace(t *testing.T) {
	sha := strings.Repeat
	old := "Reviewer: see #9.\n\n<!-- rebasebot:begin -->\n**rebasebot: ready.** All checks passed.\n\n" +
		"| Carry | Outcome | Replayed |\n| --- | --- | --- |\n| 111111111111 · UPSTREAM: <carry>: &lt;!-- @octocat \\| #1 | Clean | 333333333333 |\n\n" +
		`<!-- rebasebot:record {"sync_id":"s0","revision":2,"published_head":"` + sha("c", 40) + `","dest_tip":"` + sha("b", 40) + `","onto":"` + sha("a", 40) +
		`","inputs_hash":"s0","has_resolver_work":true,"title":"Sync"} -->` + "\n<!-- rebasebot:end -->\n\nNotes from Dana."
	rec, err := forge.ParseRecord(old)
	if err != nil || rec == nil || rec.SyncID != "s0" || rec.Revision != 2 || !rec.HasResolverWork || rec.Title != "Sync" {
		t.Fatalf("record %+v, %v", rec, err)
	}
	r, rv := hostileReport()
	next := *rec
	next.Revision = 3
	body := forge.Body(old, prText(r, "", rv), next)
	if !strings.HasPrefix(body, "Reviewer: see #9.\n\n<!-- rebasebot:begin -->\n") || !strings.HasSuffix(body, "<!-- rebasebot:end -->\n\nNotes from Dana.") {
		t.Errorf("text outside the section changed:\n%s", body)
	}
	if strings.Contains(body, "&lt;!-- @octocat") || strings.Count(body, "<!--") != 3 {
		t.Errorf("the old section is not replaced whole:\n%s", body)
	}
	if got, err := forge.ParseRecord(body); err != nil || got.Revision != 3 {
		t.Errorf("record %+v, %v", got, err)
	}
	if again := forge.Body(body, prText(r, "", rv), next); again != body {
		t.Error("writing the same text again changes the body")
	}
}
