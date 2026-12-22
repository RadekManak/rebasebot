package main

import (
	"slices"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Upstream moves a package the fork patched into a module of its own and
// vendors it. Regenerate writes the module as released, so the patch to
// hand-written code is gone. The new path is generated, but the file the
// fork changed was not, so this needs a decision and not a note.
func TestPatchLostWhenItsFileBecomesGeneratedIsFlagged(t *testing.T) {
	t.Parallel()
	released := numbered(20, nil)
	r := newRepo(t)
	r.commit("base", map[string]string{"api/a.go": released, "released": released, ".rebasebot.yaml": lines(
		"rules:",
		"  - {paths: ['vendor/**'], as: generated}",
		"regenerate:",
		"  run: 'cp released vendor/api/a.go'",
		"  outputs: ['vendor/**']")})
	r.git("branch", "upstream")
	r.commit("carry: patch the API", map[string]string{"api/a.go": numbered(20, map[int]string{5: "fork 5"})})
	r.git("checkout", "-q", "upstream")
	r.git("rm", "-q", "api/a.go")
	r.commit("vendor the API", map[string]string{"vendor/api/a.go": released})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish")
	if !slices.ContainsFunc(failing(rep), func(c report.Check) bool { return slices.Contains(c.Lines, "fork 5") }) {
		t.Errorf("the fork's patch is gone: exit %d, outcome %s (%s), final checks %+v", code, rep.Outcome, rep.Reason, rep.FinalChecks)
	}
}

// Both sides edit a file, and upstream moves it to a path the policy calls
// generated. The rule settles the conflict with upstream's version, and
// regenerate does not write that file, so nothing rebuilds it.
func TestEditOfAFileMovedToAGeneratedPathIsNotLostQuietly(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"src/a.txt": numbered(20, nil), "gen/made.txt": lines("made"), ".rebasebot.yaml": lines(
		"rules:",
		"  - {paths: ['gen/**'], as: generated}",
		"regenerate:",
		"  run: 'echo made > gen/made.txt'",
		"  outputs: ['gen/**']")})
	r.git("branch", "upstream")
	r.commit("carry: edit a", map[string]string{"src/a.txt": numbered(20, map[int]string{5: "fork 5"}), "fork.txt": lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.git("mv", "src/a.txt", "gen/a.txt")
	r.commit("move and edit a", map[string]string{"gen/a.txt": numbered(20, map[int]string{5: "upstream 5"})})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish")
	if !slices.ContainsFunc(failing(rep), func(c report.Check) bool { return slices.Contains(c.Lines, "fork 5") }) {
		t.Errorf("the fork's line is gone: exit %d, outcome %s (%s), final checks %+v", code, rep.Outcome, rep.Reason, rep.FinalChecks)
	}
}
