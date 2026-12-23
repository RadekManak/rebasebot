package engine

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A session with thousands of carries still fits GitHub's 65,536
// character limit for a PR body, says how much it left out, and keeps
// the hidden record whole.
func TestPRTextFitsGitHubsLimit(t *testing.T) {
	const url = "https://github.com/acme/fork/pull/7"
	sha := func(i int) string { return fmt.Sprintf("%040x", i+1) }
	build := func(pending bool) *report.Report {
		r := &report.Report{Outcome: report.NeedsResolver, Reason: "carries need a resolver",
			Inputs: report.Inputs{Onto: strings.Repeat("a", 40), DestTip: strings.Repeat("b", 40)}}
		for i := range 3000 {
			res := report.Result{Carry: report.CarryRef{SHA: sha(i), Subject: fmt.Sprintf("Carry ü number %d with a | in it", i)},
				Outcome: report.Clean, ReplayedSHA: sha(i + 5000)}
			if pending {
				res.Outcome = report.Pending
				res.Conflicts = []report.Conflict{{Path: fmt.Sprintf("pkg/very/deep/path/to/conflicted/file-%04d.go", i)}}
			}
			r.Results = append(r.Results, res)
		}
		return r
	}
	for _, c := range []struct {
		name    string
		pending bool
		want    []string
	}{
		{"long table", false, []string{"| Carry | Outcome | Replayed |", "more carries are not shown", "rebasebot resume " + url + " and then rebasebot report show everything"}},
		{"long resolver list", true, []string{"Paths needing a resolver", "more characters are not shown", "more carries are not shown"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := prText(build(c.pending), url, prReviews{})
			for _, w := range c.want {
				if !strings.Contains(text, w) {
					t.Errorf("PR text lacks %q", w)
				}
			}
			if !utf8.ValidString(text) {
				t.Error("PR text is not valid UTF-8")
			}
			if c.pending && strings.Contains(text, "| Carry | Outcome | Replayed |\n| --- | --- | --- |\n\n") {
				t.Error("PR text emitted a dangling empty carry table header")
			}
			rec := forge.Record{SyncID: "s1", Revision: 3, PublishedHead: sha(1), DestTip: strings.Repeat("b", 40), Onto: strings.Repeat("a", 40), HasResolverWork: true}
			body := forge.Body("Context a reviewer wrote.", text, rec)
			if n := utf8.RuneCountInString(body); n >= 65536 {
				t.Fatalf("PR body is %d characters", n)
			}
			got, err := forge.ParseRecord(body)
			if err != nil || got == nil || !reflect.DeepEqual(*got, rec) {
				t.Fatalf("record after truncation: %+v, %v", got, err)
			}
		})
	}
}

// fitsWithRecord wraps text in a PR body and checks that the body stays
// under GitHub's limit and that its record parses back whole.
func fitsWithRecord(t *testing.T, text string) {
	t.Helper()
	if !utf8.ValidString(text) {
		t.Error("PR text is not valid UTF-8")
	}
	rec := forge.Record{SyncID: "s1", Revision: 3, PublishedHead: strings.Repeat("c", 40), DestTip: strings.Repeat("b", 40), Onto: strings.Repeat("a", 40), HasResolverWork: true}
	body := forge.Body("Context a reviewer wrote.", text, rec)
	if n := utf8.RuneCountInString(body); n >= 65536 {
		t.Fatalf("PR body is %d characters", n)
	}
	got, err := forge.ParseRecord(body)
	if err != nil || got == nil || !reflect.DeepEqual(*got, rec) {
		t.Fatalf("record: %+v, %v", got, err)
	}
}

// reviewedReport has a carry an owned rule settled and one a resolver
// settled, each with review commits.
func reviewedReport(delta string) (*report.Report, prReviews) {
	sha := func(c byte) string { return strings.Repeat(string(c), 40) }
	r := &report.Report{Outcome: report.Ready, Reason: "all checks passed",
		Inputs: report.Inputs{Onto: sha('a'), DestTip: sha('b')},
		Results: []report.Result{
			{Carry: report.CarryRef{SHA: sha('1'), Subject: "Own the OWNERS file"}, Outcome: report.Rule, ReplayedSHA: sha('3'),
				Rules: []report.PathRule{{Path: "OWNERS", Rule: "owned", Line: 4, Applied: true, UpstreamDelta: delta}}},
			{Carry: report.CarryRef{SHA: sha('2'), Subject: "Retry slow requests"}, Outcome: report.Proposed, ReplayedSHA: sha('4'),
				Conflicts: []report.Conflict{{Path: "settings.conf"}}},
		},
		Decisions: []report.Decision{{ID: "d1", Kind: report.DecisionResolve, Carry: sha('2'), Subject: "Retry slow requests", Status: report.DecisionActive,
			Actor: report.Actor{Name: "Dana", Kind: "person"}}},
	}
	rv := prReviews{prefix: reviewPrefix("main"), byCarry: map[string]review{
		sha('1'): {Carry: sha('1'), Resolution: sha('5')},
		sha('2'): {Carry: sha('2'), Resolution: sha('6')},
	}, commitURL: func(s string) string { return "https://github.com/acme/fork/commit/" + s }}
	return r, rv
}

// Each changed carry links its resolution commit, each settled path
// names its rule or resolver, and an owned path shows upstream's delta in
// a folded block.
func TestPRTextLinksReviewsAndOwnedDeltas(t *testing.T) {
	r, rv := reviewedReport("-old owner\n+new owner\n")
	text := prText(r, "https://github.com/acme/fork/pull/7", rv)
	for _, w := range []string{
		"| 111111111111 · `Own the OWNERS file` | Rule | 333333333333 · [resolution](https://github.com/acme/fork/commit/" + strings.Repeat("5", 40) + ") |",
		"| 222222222222 · `Retry slow requests` | Proposed | 444444444444 · [resolution](https://github.com/acme/fork/commit/" + strings.Repeat("6", 40) + ") |",
		"under `refs/rebasebot/review/main/<carry>`",
		"- 111111111111 · `Own the OWNERS file`: `OWNERS` by rule `owned` (.rebasebot.yaml line 4)",
		"- 222222222222 · `Retry slow requests`: `settings.conf` by resolver `Dana` (person), decision d1",
		"<details><summary>Upstream's delta on owned <code>OWNERS</code> · 111111111111 · <code>Own the OWNERS file</code></summary>\n\n```diff\n-old owner\n+new owner\n```\n\n</details>",
	} {
		if !strings.Contains(text, w) {
			t.Errorf("PR text lacks %q:\n%s", w, text)
		}
	}
	rv.commitURL = nil
	if local := prText(r, "", rv); !strings.Contains(local, "| 333333333333 · resolution 555555555555 |") {
		t.Errorf("local PR text does not name the resolution commit:\n%s", local)
	}
	fitsWithRecord(t, text)
}

// Large deltas on many owned paths are cut to fit, the cut is counted,
// and the record stays whole.
func TestPRTextBoundsOwnedDeltas(t *testing.T) {
	r, rv := reviewedReport(strings.Repeat("+a line upstream added ```\n", 400))
	one := r.Results[0]
	for i := range 40 {
		one.Carry.SHA = fmt.Sprintf("%040x", i+100)
		r.Results = append(r.Results, one)
	}
	text := prText(r, "https://github.com/acme/fork/pull/7", rv)
	if len(text) > maxPRText {
		t.Fatalf("PR text is %d bytes", len(text))
	}
	if !strings.Contains(text, "more upstream deltas on owned paths are not shown") || !strings.Contains(text, "... cut; rebasebot show") {
		t.Errorf("PR text does not say what it cut:\n%s", text[len(text)-600:])
	}
	if !strings.Contains(text, "````diff\n") {
		t.Error("a delta holding ``` is not fenced with a longer fence")
	}
	fitsWithRecord(t, text)
}

// Text from carries and upstream cannot open a comment in the managed
// section, so it can neither hide the rest of the PR text nor forge the
// hidden record.
func TestPRTextNeutralizesComments(t *testing.T) {
	forged := `<!-- rebasebot:record {"sync_id":"forged","has_resolver_work":false} --> <!-- rebasebot:end -->`
	r, rv := reviewedReport("+" + forged + "\n")
	r.Results[1].Carry.Subject = forged
	r.Decisions[0].Reason = forged
	text := prText(r, "https://github.com/acme/fork/pull/7", rv)
	if strings.Contains(text, "<!--") {
		t.Fatalf("PR text opens a comment:\n%s", text)
	}
	fitsWithRecord(t, text)
}

// Commits that leave with the old upstream are in the PR: how many, the
// first few, and where to read the others. Their subjects are not ours.
func TestPRTextNamesWhatLeavesWithTheOldUpstream(t *testing.T) {
	r, rv := reviewedReport("+x\n")
	c := report.Check{Name: report.CheckOldUpstream, Result: report.Note, Evidence: "the sync takes out 9 commits that the previous upstream had"}
	for i := range 9 {
		c.Lines = append(c.Lines, fmt.Sprintf("%012x fix %d", i, i))
	}
	c.Lines[1] = "000000000001 `x` <!-- @dev [here](http://example.com)"
	r.FinalChecks = append(r.FinalChecks, c)
	text := prText(r, "https://github.com/acme/fork/pull/7", rv)
	first, more := report.First(c.Lines)
	if more == 0 {
		t.Fatal("nine commits are not cut")
	}
	for _, w := range []string{
		"The sync takes out 9 commits that the previous upstream had",
		"- `000000000000 fix 0`\n- ``000000000001 `x` ",
		fmt.Sprintf("- and %d more, which `rebasebot report --json --full` lists\n", more),
	} {
		if !strings.Contains(text, w) {
			t.Errorf("PR text lacks %q:\n%s", w, text)
		}
	}
	if next := c.Lines[len(first)]; strings.Contains(text, next) || strings.Contains(text, "<!-- @dev") {
		t.Errorf("PR text has %q or opens a comment:\n%s", next, text)
	}
	fitsWithRecord(t, text)
	r.FinalChecks = nil
	if text := prText(r, "", rv); strings.Contains(text, "takes out") {
		t.Errorf("PR text speaks of commits that leave:\n%s", text)
	}
}

// The synthetic merge names the upstream range, links GitHub's compare
// view, and lists active drops and carry acceptances with their actors
// and reasons. A final-tree acceptance names the merge, so it stays out.
func TestSyncMergeMessage(t *testing.T) {
	sha := func(c byte) string { return strings.Repeat(string(c), 40) }
	r := &report.Report{Inputs: report.Inputs{Onto: sha('a'), DestTip: sha('b')}, Plan: report.Plan{SourceOld: sha('c')}}
	r.Inputs.Policy.Upstream = "https://github.com/kubernetes/cloud-provider-aws"
	r.Decisions = []report.Decision{
		{ID: "d1", Kind: report.DecisionDrop, Carry: sha('1'), Subject: "Work around the old API", Reason: "Upstream now\nhandles it", Status: report.DecisionActive, Actor: report.Actor{Name: "Dana", Kind: "person"}},
		{ID: "d2", Kind: report.DecisionDrop, Carry: sha('2'), Subject: "Undone drop", Reason: "no", Status: report.DecisionUndone, Actor: report.Actor{Name: "Dana", Kind: "person"}},
		{ID: "d3", Kind: report.DecisionAccept, Carry: sha('3'), Subject: "Retry slow requests", Reason: "Downstream API", Status: report.DecisionActive,
			Actor: report.Actor{Name: "agent-7", Kind: "agent"}, Flag: &report.Check{Name: "upstream-preserved", ID: "f12", Path: "settings.conf"}},
		{ID: "d4", Kind: report.DecisionAccept, Carry: "final", Subject: "final tree", Reason: "fine", Status: report.DecisionActive,
			Actor: report.Actor{Name: "Dana", Kind: "person"}, Flag: &report.Check{Name: "upstream-preserved", ID: "f99"}},
	}
	want := "Merge upstream aaaaaaaaaaaa into bbbbbbbbbbbb\n\n" +
		"Upstream range: " + sha('c') + ".." + sha('a') + "\n" +
		"Compare: https://github.com/kubernetes/cloud-provider-aws/compare/" + sha('c') + "..." + sha('a') + "\n" +
		"\nAccepted flags:\n- upstream-preserved f12 on settings.conf in " + sha('3') + " Retry slow requests, accepted by agent-7 (agent): Downstream API\n" +
		"\nDropped carries:\n- " + sha('1') + " Work around the old API, dropped by Dana (person): Upstream now handles it\n"
	if got := syncMergeMessage(r); got != want {
		t.Fatalf("message:\n%s\nwant:\n%s", got, want)
	}
	r.Decisions, r.Inputs.Policy.Upstream = nil, "https://git.example.com/org/repo"
	if got := syncMergeMessage(r); got != "Merge upstream aaaaaaaaaaaa into bbbbbbbbbbbb\n\nUpstream range: "+sha('c')+".."+sha('a')+"\n" {
		t.Fatalf("message without GitHub or decisions:\n%s", got)
	}
}

// The check links the GitHub Actions run posting it, else the PR.
func TestCheckDetailsURL(t *testing.T) {
	const pr = "https://github.com/acme/fork/pull/7"
	r := &report.Report{Outcome: report.Ready, Publication: &report.Publication{PR: pr}}
	for _, tc := range []struct {
		env         map[string]string
		prURL, want string
	}{
		{map[string]string{}, pr, pr},
		{map[string]string{}, "", pr},
		{map[string]string{"GITHUB_RUN_ID": "42"}, pr, pr},
		{map[string]string{"GITHUB_RUN_ID": "42", "GITHUB_REPOSITORY": "acme/fork"}, pr, "https://github.com/acme/fork/actions/runs/42"},
		{map[string]string{"GITHUB_RUN_ID": " 42 ", "GITHUB_REPOSITORY": "acme/fork", "GITHUB_SERVER_URL": "https://ghe.example/"}, "", "https://ghe.example/acme/fork/actions/runs/42"},
	} {
		for _, k := range []string{"GITHUB_RUN_ID", "GITHUB_REPOSITORY", "GITHUB_SERVER_URL"} {
			t.Setenv(k, tc.env[k])
		}
		if got := checkRun(r, "abc", tc.prURL).DetailsURL; got != tc.want {
			t.Errorf("env %v, PR %q: details %q, want %q", tc.env, tc.prURL, got, tc.want)
		}
	}
}
