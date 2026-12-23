package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// auditedFork has an upstream that changed a line of a.go since the fork
// left it, and a branch sync with Git's own merge of it.
func auditedFork(t *testing.T) *repo {
	t.Helper()
	r := newRepo(t)
	r.commit("base", map[string]string{"a.go": numbered(20, nil)})
	r.git("branch", "upstream")
	r.commit("fork", map[string]string{"b.go": lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5"})})
	r.git("checkout", "-q", "-b", "sync", "main")
	r.git("merge", "-q", "--no-ff", "-m", "Merge upstream", "upstream")
	return r
}

// The pull request that landed the sync conflicted with another one, and
// whoever merged it lost upstream's line. The branch no longer has it, so
// the audit of that sync cannot pass.
func TestAuditChecksTheMergeThatLandedTheSync(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	m := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "main")
	r.commit("another pull request", map[string]string{"c.go": lines("c")})
	r.git("merge", "-q", "--no-commit", "--no-ff", "sync")
	r.commit("Merge pull request #1 from dev/sync", map[string]string{"a.go": numbered(20, nil)})

	if rep, code := r.json("audit", "--sync", m, "--onto", "upstream"); rep.Outcome == report.Ready {
		t.Errorf("the landing merge lost upstream's line: exit %d, outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
}

// Main took upstream twice: once from the branch the audit is told of, and
// once from a release branch, where the merge lost the release's fix. The
// audit cannot check the second without its upstream, so it has to name it.
func TestAuditNamesAMergeOfAnotherUpstreamBranch(t *testing.T) {
	t.Parallel()
	r := auditedFork(t)
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--ff-only", "sync")
	r.git("checkout", "-q", "-b", "release", "upstream")
	r.commit("release fix", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5", 15: "release 15"})})
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--no-commit", "--no-ff", "release")
	m := r.commit("Merge upstream's release", map[string]string{"a.go": numbered(20, map[int]string{5: "upstream 5"})})
	r.commit("later work", map[string]string{"c.go": lines("c")})

	if out := r.cli("audit", "--onto", "upstream").stdout; !strings.Contains(out, m[:7]) {
		t.Errorf("the audit does not name %s:\n%s", m[:7], out)
	}
}
