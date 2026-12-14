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
		{"long table", false, []string{"| Carry | Outcome | Replayed |", "more carries are not shown", "rebasebot resume " + url + " and then rebasebot report list them all"}},
		{"long resolver list", true, []string{"Paths needing a resolver", "more characters are not shown", "more carries are not shown"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := prText(build(c.pending), url)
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
