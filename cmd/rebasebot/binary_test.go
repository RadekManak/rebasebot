package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// A binary conflict stays pending with the carry's blob in its commit.
// Git's own merge, which keeps upstream's blob, stays as evidence, and
// the conflict lists every stage.
func TestBinaryConflictKeepsTheCarrysBlob(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"blob": "\x00base"})
	r.git("branch", "upstream")
	carry := r.commit("carry: change blob", map[string]string{"blob": "\x00fork"})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: change blob", map[string]string{"blob": "\x00release"})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 || rep.Outcome != report.NeedsResolver {
		t.Fatalf("exit %d outcome %s (%s), want needs-resolver", code, rep.Outcome, rep.Reason)
	}
	res := resultFor(t, rep, carry)
	if res.Outcome != report.Pending || len(res.Conflicts) != 1 || res.Conflicts[0].Path != "blob" {
		t.Fatalf("result %+v, want one pending conflict in blob", res)
	}
	var stages []int
	for _, s := range res.Conflicts[0].Stages {
		stages = append(stages, s.Stage)
	}
	if len(stages) != 3 || stages[0] != 1 || stages[1] != 2 || stages[2] != 3 {
		t.Fatalf("stages %v, want 1 2 3", stages)
	}
	if got := r.git("show", res.ReplayedSHA+":blob"); got != "\x00fork" {
		t.Fatalf("pending blob %q, want the carry's", got)
	}
	if res.GitTree == "" || res.GitTree == res.FinalTree {
		t.Fatalf("git_tree %q final %q, want Git's merge kept apart", res.GitTree, res.FinalTree)
	}
	if got := r.git("show", res.GitTree+":blob"); got != "\x00release" {
		t.Fatalf("Git's merge blob %q, want upstream's", got)
	}
	text := r.cli("report").stdout
	if !strings.Contains(text, "binary blob") {
		t.Fatalf("report text lacks the binary evidence:\n%s", text)
	}
}
