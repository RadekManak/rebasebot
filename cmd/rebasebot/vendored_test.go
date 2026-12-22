package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// moduleA are the files the tests vendor from example.com/a.
var moduleA = []string{"vendor/example.com/a/a.go", "vendor/example.com/a/b.go", "vendor/example.com/a/c.go"}

const patched = "vendor/example.com/b/b.go"

// vendoring is a repository's go.mod and vendor directory with
// example.com/a at the version and example.com/b always at v1.0.0.
func vendoring(a string, more map[string]string) map[string]string {
	files := map[string]string{
		"go.mod": lines("module example.com/fork", "", "require (", "\texample.com/a "+a, "\texample.com/b v1.0.0", ")"),
		"vendor/modules.txt": lines("# example.com/a "+a, "## explicit", "example.com/a",
			"# example.com/b v1.0.0", "## explicit", "example.com/b"),
		patched: lines("package b", "", "func B() {}"),
	}
	for _, p := range moduleA {
		files[p] = lines("package a", "", "// "+p+" is as released in "+a+".")
	}
	for p, c := range more {
		files[p] = c
	}
	return files
}

// wantGrouped checks that one flag holds the files of the module that
// moved, and that each of the real losses beside it has its own.
func wantGrouped(t *testing.T, where string, cs []report.Check, losses ...string) {
	t.Helper()
	groups := checksNamed(cs, "vendored-modules")
	if len(groups) != 1 || groups[0].Result != report.Flag || !slices.Equal(groups[0].Paths, moduleA) || !strings.Contains(groups[0].Evidence, "3 files") {
		t.Errorf("%s: groups %+v", where, groups)
	}
	for _, p := range losses {
		if !slices.ContainsFunc(cs, func(c report.Check) bool { return c.Path == p && c.Result == report.Flag }) {
			t.Errorf("%s: %s is not flagged by itself: %+v", where, p, cs)
		}
	}
	for _, c := range cs {
		if slices.Contains(moduleA, c.Path) {
			t.Errorf("%s: %s is flagged twice: %+v", where, c.Path, c)
		}
	}
}

// Someone took upstream by hand and vendored a module again at another
// version. The merge also lost an upstream line and a fork's patch to a
// module that did not move.
func TestAuditGroupsWhatAMergeVendoredAgain(t *testing.T) {
	t.Parallel()
	fork := lines("package b", "", "func B() { fix() }")
	f := newPastFork(t, vendoring("v1.0.0", map[string]string{"main.go": numbered(12, nil)}),
		map[string]string{patched: fork, "main.go": numbered(12, map[int]string{2: "fork 2"})},
		vendoring("v1.1.0", map[string]string{"main.go": numbered(12, map[int]string{10: "up 10"})}))
	landed := vendoring("v1.2.0", map[string]string{"main.go": numbered(12, map[int]string{2: "fork 2"})})
	m := f.mergeTree("sync", "Merge upstream/main into main", landed, "main", "upstream")
	pr := f.land("sync", "Merge pull request #1 from dev/sync")

	rep, code := f.json("audit", "--sync", m, "--onto", "upstream")
	if code != 3 {
		t.Fatalf("exit %d %s", code, rep.Reason)
	}
	res := wantMergeAudit(t, rep, m, f.dest, f.onto)
	wantGrouped(t, "the merge", res.Checks, "main.go", patched)
	text := f.cli("audit", "--sync", m, "--onto", "upstream").stdout
	for _, want := range []string{"vendored-modules", "example.com/a v1.2.0", "(lost) main.go", patched} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in the text:\n%s", want, text)
		}
	}
	h, _ := f.history("--onto", "upstream")
	if len(h.Syncs) != 1 || h.Syncs[0].Landing == nil || h.Syncs[0].Landing.Merge != pr {
		t.Fatalf("history %+v", h)
	}
	s := h.Syncs[0]
	open := 0
	for _, c := range append(res.Checks, rep.FinalChecks...) {
		if c.Open() {
			open++
		}
	}
	if s.Findings != open || s.VendoredFiles != len(moduleA) || !slices.Contains(s.Flagged, "main.go") || !slices.Contains(s.Flagged, patched) || slices.Contains(s.Flagged, moduleA[0]) {
		t.Errorf("%d findings, want %d, in %v and %d vendored files", s.Findings, open, s.Flagged, s.VendoredFiles)
	}
	if out := f.cli("audit", "--onto", "upstream").stdout; !strings.Contains(out, "3 vendored files") {
		t.Errorf("no count of vendored files:\n%s", out)
	}
}

// A replay sync landed the fork's vendor commit with the module at
// upstream's new version. The landed commit also lost the fork's patch to
// a module that did not move, and a line of a script.
func TestAuditGroupsWhatALandedCarryVendoredAgain(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	gomod := func(v string) map[string]string { return map[string]string{"go.mod": vendoring(v, nil)["go.mod"]} }
	r.commit("base", gomod("v1.0.0"))
	r.git("branch", "upstream")
	carry := r.commit("UPSTREAM: <carry>: vendor", vendoring("v1.0.0", map[string]string{
		patched: lines("package b", "", "func B() { fix() }"), "hack/build.sh": lines("one", "two", "three")}))
	r.git("checkout", "-q", "upstream")
	r.commit("Move to a v1.1.0", gomod("v1.1.0"))
	r.git("checkout", "-q", "main")
	m := r.syncMerge("main", "upstream")
	r.git("checkout", "-q", "-b", "sync", m)
	landed := r.commit("UPSTREAM: <carry>: vendor", vendoring("v1.1.0", map[string]string{"hack/build.sh": lines("one", "three")}))
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync", "Merge pull request #3 from bot/sync")

	rep, code := r.json("audit", "--sync", m)
	res := resultFor(t, rep, carry)
	if code != 3 || res.Landed == nil || res.Landed.SHA != landed {
		t.Fatalf("exit %d %+v", code, res)
	}
	wantGrouped(t, "the landed carry", res.Checks, patched, "hack/build.sh")
	if len(checksNamed(rep.FinalChecks, "vendored-modules")) > 0 {
		wantGrouped(t, "the final tree", rep.FinalChecks, patched, "hack/build.sh")
	}
	for _, c := range rep.FinalChecks {
		if slices.Contains(moduleA, c.Path) {
			t.Errorf("%s is flagged by itself on the final tree: %s", c.Path, fmt.Sprintf("%+v", c))
		}
	}
}
