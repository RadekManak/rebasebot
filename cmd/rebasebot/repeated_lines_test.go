package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// syncConflict syncs a fork whose one carry conflicts in notes, and
// resolves it with resolved as the content of path.
func syncConflict(t *testing.T, path, base, fork, upstream, resolved string) report.Report {
	t.Helper()
	r := newRepo(t)
	r.commit("base", map[string]string{path: base, "notes": lines("one", "two", "three")})
	r.git("branch", "upstream")
	carry := r.commit("carry", map[string]string{path: fork, "notes": lines("one", "fork", "three")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{path: upstream, "notes": lines("one", "upstream", "three")})
	r.git("checkout", "-q", "main")
	r.json("sync", "--onto", "upstream", "--no-publish")
	return r.resolve(carry, map[string]string{path: resolved, "notes": lines("one", "upstream", "fork", "three")})
}

func wantFlagged(t *testing.T, rep report.Report, line string) {
	t.Helper()
	for _, cs := range [][]report.Check{rep.Results[0].Checks, rep.FinalChecks} {
		if slices.ContainsFunc(cs, func(c report.Check) bool { return c.Open() && slices.Contains(c.Lines, line) }) {
			return
		}
	}
	t.Errorf("no finding names %q: outcome %s (%s)", line, rep.Outcome, rep.Reason)
}

// The carry deletes a host port and the privilege that came with it.
// Upstream adds a line between the two, and the resolution takes out only
// the port, so the container is privileged again.
func TestHalfOfADeletionComesBack(t *testing.T) {
	t.Parallel()
	const privileged = "  privileged: true"
	pod := func(manager ...string) string {
		return lines(slices.Concat([]string{"manager:"}, manager, []string{"proxy:", privileged, "agent:", privileged})...)
	}
	rep := syncConflict(t, "pod.yaml",
		pod("  hostPort: 8080", privileged),
		pod(),
		pod("  hostPort: 8080", "  hostIP: 10.0.0.1", privileged),
		pod("  hostIP: 10.0.0.1", privileged))
	wantFlagged(t, rep, privileged)
}

// The carry adds a block that returns an error. The resolution has that
// block, and drops the same line from a function neither side changed.
func TestAddedLineDoesNotStandInForALostOne(t *testing.T) {
	t.Parallel()
	const ret = "\t\treturn err"
	call := func(name string, more ...string) []string {
		return slices.Concat([]string{"\tif err := " + name + "(); err != nil {"}, more, []string{"\t}"})
	}
	code := func(parts ...[]string) string { return strings.TrimPrefix(lines(slices.Concat(parts...)...), "\n") }
	one, two, three := call("one", ret), call("two", ret), call("three", ret)
	middle := []string{"\treturn nil", "}", "", "func b() error {", "\tx := 1"}
	base := code(one, middle, three)
	rep := syncConflict(t, "p.go", base, code(one, middle, two, three), base, code(call("one"), middle, two, three))
	wantFlagged(t, rep, ret)
}
