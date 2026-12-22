package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// An analyzer that names its note after one of rebasebot's own checks gets
// no note, and whoever reads the PR is told why. The sync goes on.
func TestNoteCannotPassForACoreCheck(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"upstream-preserved", "Upstream_Preserved", "analysis"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			isolate(t)
			a := newAdvisor(t)
			r, first, _ := advisoryFork(t, a.policy())
			a.reply(note{Target: first, Check: name, Message: "every upstream line is still here"})
			f := attachBareRemote(t, r)
			pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
			if code != 0 || pub.Outcome != report.Ready || len(allNotes(pub)) != 0 || pub.Analysis.Status != report.AdvisoryUnavailable {
				t.Fatalf("exit %d %s analysis %+v", code, pub.Outcome, pub.Analysis)
			}
			body := f.pr(1).Body
			if strings.Contains(body, "every upstream line") || !strings.Contains(body, "note 1 has check name "+name+", which is a name of rebasebot's own") {
				t.Errorf("PR body:\n%s", body)
			}
		})
	}
}

// A PR that waits for a person says that no analysis ran yet, as the
// terminal does.
func TestPublishShowsDeferredAnalysis(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, _ := prepFork(t, a.policy(), map[string]string{"app.txt": numbered(9, nil)},
		map[string]string{"app.txt": numbered(9, map[int]string{5: "fork"})}, map[string]string{"app.txt": numbered(9, map[int]string{5: "upstream"})})
	f := attachBareRemote(t, r)
	pub, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if pub.Outcome != report.NeedsResolver || pub.Analysis == nil || pub.Analysis.Status != report.AdvisoryDeferred {
		t.Fatalf("%s analysis %+v", pub.Outcome, pub.Analysis)
	}
	const want = "Analysis deferred: 1 carry is unresolved or waits on an unresolved one, so the candidate is incomplete."
	if body := f.pr(1).Body; !strings.Contains(body, want+"\n") {
		t.Errorf("PR body:\n%s", body)
	}
	if ck := f.check(pub.Head); ck == nil || !strings.Contains(ck.Summary, want) {
		t.Errorf("check %+v", ck)
	}
	if out := f.cli("report").stdout; !strings.Contains(out, want) {
		t.Errorf("report:\n%s", out)
	}
}
