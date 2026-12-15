package plan

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func scratch(t *testing.T) (git.Repo, func(args ...string) string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir, "XDG_CONFIG_HOME="+dir,
			"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com",
			"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	return git.Repo{Dir: dir}, run
}

// absorbedPRs batches its --grep arguments, so a PR past the first batch
// is still found, and it reads only onto's history.
func TestAbsorbedPRsBatchesAndReadsOnlyOnto(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	run("commit", "-q", "--allow-empty", "-m", "base")
	run("commit", "-q", "--allow-empty", "-m", "feat: early (#7)")
	early := run("rev-parse", "HEAD")
	// The subject's trailing spaces are trimmed before matching.
	run("commit", "-q", "--allow-empty", "--cleanup=verbatim", "-m", "feat: late (#1250)  ")
	late := run("rev-parse", "HEAD")
	run("commit", "-q", "--allow-empty", "-m", "feat: newer fix\n\nmentions (#99)")
	onto := run("rev-parse", "HEAD")
	run("checkout", "-q", "-b", "side")
	run("commit", "-q", "--allow-empty", "-m", "feat: side (#99)")

	var prs []int
	for n := 1001; n <= 1250; n++ {
		prs = append(prs, n)
	}
	prs = append(prs, 7, 99)
	found, err := absorbedPRs(g, onto, prs)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || found[7] != early || found[1250] != late {
		t.Fatalf("found %v, want 7 -> %s and 1250 -> %s", found, early, late)
	}
	if found, err := absorbedPRs(git.Repo{Dir: "/nonexistent"}, onto, nil); err != nil || len(found) != 0 {
		t.Fatalf("no PRs ran git: %v %v", found, err)
	}
}

// Classify reads trailers in one batch for commit carries only, and a
// recovered merge's message is never matched by trailer.
func TestClassifyReadsCommitTrailers(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	run("commit", "-q", "--allow-empty", "-m", "base")
	run("commit", "-q", "--allow-empty", "-m", "fork: one\n\nUpstream-PR: 12, #34\nSigned-off-by: Dev <dev@example.com>")
	tagged := run("rev-parse", "HEAD")
	run("commit", "-q", "--allow-empty", "-m", "fork: two\n\nUpstream-PR: none")
	none := run("rev-parse", "HEAD")
	pol, err := policy.Parse([]byte("classify:\n  - {trailer: Upstream-PR, as: upstream-pr}\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := report.Plan{Carries: []report.Carry{
		{SHA: tagged, Subject: "fork: one", Kind: report.KindCommit},
		{SHA: none, Subject: "fork: two", Kind: report.KindCommit},
		{SHA: tagged, Subject: "changes made in merge", Kind: report.KindRecovered},
	}}
	if err := Classify(g, &p, pol); err != nil {
		t.Fatal(err)
	}
	if c := p.Carries[0]; c.Tag != policy.TagUpstreamPR || !slices.Equal(c.PRs, []int{12, 34}) {
		t.Fatalf("tagged carry %+v", c)
	}
	if c := p.Carries[1]; c.Tag != policy.TagUntagged || c.Classified != "no classify entry matches" {
		t.Fatalf("carry without a PR number %+v", c)
	}
	if c := p.Carries[2]; c.Tag != policy.TagUntagged {
		t.Fatalf("recovered merge matched a trailer: %+v", c)
	}
}
