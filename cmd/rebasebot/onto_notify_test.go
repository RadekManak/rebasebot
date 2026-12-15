package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// ontoFork is firstRun with the policy committed on the destination.
func ontoFork(t *testing.T, policy string) (*repo, string) {
	r, up, _ := firstRun(t)
	r.commit("carry: add policy", map[string]string{".rebasebot.yaml": policy})
	return r, up
}

// latest-tag: picks the highest matching version, peels an annotated
// tag, and names the tag in the report. An explicit --onto wins.
func TestOntoLatestTag(t *testing.T) {
	t.Parallel()
	r, up := ontoFork(t, "onto: latest-tag:v*\npr:\n  title: 'Sync {{.Onto.Ref}} into {{.Dest.Branch}}'\n")
	older := r.git("rev-parse", "upstream~1")
	r.git("tag", "v1.9.0", older)
	r.git("tag", "-a", "-m", "release", "v1.10.0", up)
	r.git("tag", "v1.10.0-rc.1", older)
	r.git("tag", "other-99", older)

	rep, code := r.json("sync", "--no-publish")
	if code != 0 || rep.Inputs.Onto != up || rep.Inputs.OntoArg != "refs/tags/v1.10.0" {
		t.Fatalf("sync: exit %d (%s) onto %s arg %q, want %s from refs/tags/v1.10.0", code, rep.Reason, rep.Inputs.Onto, rep.Inputs.OntoArg, up)
	}
	if text := r.cli("sync", "--no-publish"); text.code != 0 || !strings.Contains(text.stdout, "onto refs/tags/v1.10.0 ("+up[:7]+")") {
		t.Fatalf("sync text: exit %d\n%s%s", text.code, text.stdout, text.stderr)
	}
	bare := filepath.Join(t.TempDir(), "fork.git")
	r.git("init", "-q", "--bare", "-b", "main", bare)
	r.git("remote", "add", "origin", bare)
	r.git("push", "-q", "origin", "main")
	pub, code := r.json("sync", "--to", "origin/rebase-main")
	if code != 0 || pub.Publish == nil || pub.Publish.PR == nil || pub.Publish.PR.Title != "Sync v1.10.0 into main" {
		t.Fatalf("sync --to: exit %d (%s) publish %+v", code, pub.Reason, pub.Publish)
	}
	explicit, code := r.json("sync", "--no-publish", "--onto", older)
	if code != 0 || explicit.Inputs.Onto != older || explicit.Inputs.OntoArg != older {
		t.Fatalf("--onto %s: exit %d onto %s arg %q", older, code, explicit.Inputs.Onto, explicit.Inputs.OntoArg)
	}

	r.git("tag", "-d", "v1.9.0", "v1.10.0", "v1.10.0-rc.1")
	if res := r.cli("sync", "--no-publish"); res.code != 1 || !strings.Contains(res.stderr, "matches no local tag") {
		t.Fatalf("no matching tag: exit %d\n%s", res.code, res.stderr)
	}
	if res := r.cli("sync", "--no-publish", "--force-rebase"); res.code != 1 || !strings.Contains(res.stderr, "--force-rebase needs an explicit --onto") {
		t.Fatalf("--force-rebase without --onto: exit %d\n%s", res.code, res.stderr)
	}
}

// latest-branch: reads the remote-tracking branches of the remote whose
// URL is upstream:, over any transport. Without upstream: it fails closed
// when several remotes have matching branches.
func TestOntoLatestBranch(t *testing.T) {
	t.Parallel()
	policy := "upstream: git@github.com:Kubernetes/cloud-provider-aws\nonto: latest-branch:release-*\n"
	r, up := ontoFork(t, policy)
	older := r.git("rev-parse", "upstream~1")
	r.git("remote", "add", "upstream", "https://github.com/kubernetes/cloud-provider-aws.git")
	r.git("remote", "add", "origin", "https://github.com/acme/fork.git")
	r.git("update-ref", "refs/remotes/upstream/release-4.9", older)
	r.git("update-ref", "refs/remotes/upstream/release-4.20", up)
	r.git("update-ref", "refs/remotes/upstream/main", older)
	r.git("update-ref", "refs/remotes/origin/release-4.30", older)

	rep, code := r.json("plan")
	if code != 0 || rep.Inputs.Onto != up || rep.Inputs.OntoArg != "refs/remotes/upstream/release-4.20" {
		t.Fatalf("plan: exit %d (%s) onto %s arg %q", code, rep.Reason, rep.Inputs.Onto, rep.Inputs.OntoArg)
	}

	r.commit("carry: policy without upstream", map[string]string{".rebasebot.yaml": "onto: latest-branch:release-*\n"})
	res := r.cli("sync", "--no-publish", "--json")
	var out struct {
		Outcome     string          `json:"outcome"`
		Reason      string          `json:"reason"`
		NextActions []report.Action `json:"next_actions"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil {
		t.Fatal(err)
	}
	if res.code != 1 || out.Outcome != "error" || !strings.Contains(out.Reason, "ambiguous") || len(out.NextActions) != 2 ||
		out.NextActions[0].Command != "rebasebot sync --no-publish --onto refs/remotes/origin/release-4.30" ||
		out.NextActions[1].Command != "rebasebot sync --no-publish --onto refs/remotes/upstream/release-4.20" {
		t.Fatalf("ambiguous remotes: exit %d %+v", res.code, out)
	}

	r.commit("carry: policy with a missing upstream", map[string]string{".rebasebot.yaml": "upstream: https://example.com/other.git\nonto: latest-branch:release-*\n"})
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, "no remote has the URL of upstream: https://example.com/other.git") ||
		!strings.Contains(res.stderr, "git remote add upstream https://example.com/other.git && git fetch upstream") {
		t.Fatalf("missing upstream remote: exit %d\n%s", res.code, res.stderr)
	}
}

// A literal onto: is looked up on the upstream remote first, so main
// means upstream's main rather than the destination's, and never silently
// falls back to the local destination branch when upstream is missing or
// ambiguous.
func TestOntoLiteralRef(t *testing.T) {
	t.Parallel()
	r, up := ontoFork(t, "upstream: ../up.git\nonto: main\n")
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, "no remote has the URL of upstream:") {
		t.Fatalf("missing upstream remote for onto: main: exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	r.git("remote", "add", "up", filepath.Join(r.dir, "..", "up.git"))
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, "matches no branch on remote up") {
		t.Fatalf("unfetched upstream remote for onto: main: exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	r.git("update-ref", "refs/remotes/up/main", up)
	rep, code := r.json("plan")
	if code != 0 || rep.Inputs.Onto != up || rep.Inputs.OntoArg != "refs/remotes/up/main" {
		t.Fatalf("plan: exit %d (%s) onto %s arg %q", code, rep.Reason, rep.Inputs.Onto, rep.Inputs.OntoArg)
	}
	r.git("remote", "add", "up2", filepath.Join(r.dir, "..", "up.git"))
	r.git("update-ref", "refs/remotes/up2/main", up)
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, "matches branches on 2 remotes") {
		t.Fatalf("ambiguous upstream remotes for onto: main: exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
}

// Neither --onto nor onto: names upstream: the error lists the
// remote-tracking branches with runnable commands.
func TestOntoMissingListsRefs(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	r.git("remote", "add", "upstream", "https://example.com/up.git")
	r.git("update-ref", "refs/remotes/upstream/feature", "upstream")
	r.git("update-ref", "refs/remotes/upstream/main", "upstream")
	res := r.cli("sync", "--to", "origin/rebase-main")
	if res.code != 1 || !strings.Contains(res.stderr, "no upstream to replay onto") {
		t.Fatalf("exit %d\n%s", res.code, res.stderr)
	}
	first := strings.Index(res.stderr, "rebasebot sync --to origin/rebase-main --onto refs/remotes/upstream/main")
	second := strings.Index(res.stderr, "rebasebot sync --to origin/rebase-main --onto refs/remotes/upstream/feature")
	if first < 0 || second < first {
		t.Fatalf("choices do not lead with upstream/main:\n%s", res.stderr)
	}
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, "rebasebot plan --onto refs/remotes/upstream/main") {
		t.Fatalf("plan: exit %d\n%s", res.code, res.stderr)
	}
}

// A bad onto: fails with its line before anything runs.
func TestOntoInvalidPolicy(t *testing.T) {
	t.Parallel()
	r, _ := ontoFork(t, "onto: latest-tags:v*\n")
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, ".rebasebot.yaml line 1") || !strings.Contains(res.stderr, "no selector") {
		t.Fatalf("exit %d\n%s", res.code, res.stderr)
	}
	if res := r.cli("init", "--force", "--onto", "latest-tag"); res.code != 1 || !strings.Contains(res.stderr, "needs a glob") ||
		!strings.Contains(r.read(filepath.Join(r.dir, ".rebasebot.yaml")), "latest-tags:v*") {
		t.Fatalf("init wrote an invalid onto: exit %d\n%s", res.code, res.stderr)
	}
}

// withBare adds a bare origin holding main, for sync --to.
func withBare(t *testing.T, r *repo) {
	bare := filepath.Join(t.TempDir(), "fork.git")
	r.git("init", "-q", "--bare", "-b", "main", bare)
	r.git("remote", "add", "origin", bare)
	r.git("push", "-q", "origin", "main")
}

func readReport(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("notify command wrote nothing: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("notify stdin is not one JSON report: %v\n%s", err, b)
	}
	return m
}

// Each --notify command gets the JSON report on stdin after the sync, in
// text mode too. A failing one is a warning that names it by position
// and leaves the exit code and stdout alone.
func TestNotifyRunsAfterSync(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	out := t.TempDir()
	first, second := filepath.Join(out, "first.json"), filepath.Join(out, "second.json")
	res := r.cli("sync", "--onto", "upstream", "--no-publish",
		"--notify", "cat > "+first, "--notify", "echo from-notify; exit 7", "--notify", "cat > "+second)
	if res.code != 0 || strings.Contains(res.stdout, "from-notify") || !strings.Contains(res.stderr, "from-notify") {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, "warning: notify command 2 of 3 failed: exit status 7; the exit code is unchanged") {
		t.Fatalf("no warning for the failing command:\n%s", res.stderr)
	}
	for _, p := range []string{first, second} {
		if m := readReport(t, p); m["outcome"] != "ready" || m["command"] != "sync" {
			t.Fatalf("%s: outcome %v command %v", p, m["outcome"], m["command"])
		}
	}

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code", "--notify", "cat > "+first)
	if m := readReport(t, first); code != 0 || m["outcome"] != string(rep.Outcome) || m["head"] != rep.Head {
		t.Fatalf("--json: exit %d notify got %v %v, stdout has %s %s", code, m["outcome"], m["head"], rep.Outcome, rep.Head)
	}
}

// A sync that cannot run still notifies, with the error report.
func TestNotifyOnError(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	got := filepath.Join(t.TempDir(), "report.json")
	res := r.cli("sync", "--no-publish", "--notify", "cat > "+got)
	m := readReport(t, got)
	if res.code != 1 || m["outcome"] != "error" || !strings.Contains(m["reason"].(string), "no upstream to replay onto") {
		t.Fatalf("exit %d notify got %v\n%s", res.code, m, res.stderr)
	}
	usage := filepath.Join(t.TempDir(), "usage.json")
	if res := r.cli("sync", "--onto", "upstream", "--notify", "cat > "+usage); res.code != 1 || readReport(t, usage)["outcome"] != "error" {
		t.Fatalf("usage error: exit %d\n%s", res.code, res.stderr)
	}
}

// A notify command that outlives REBASEBOT_NOTIFY_TIMEOUT is killed with
// its children, and the sync keeps its exit code.
func TestNotifyTimeout(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	setenv(t, "REBASEBOT_NOTIFY_TIMEOUT", "500ms")
	start := time.Now()
	res := r.cli("sync", "--onto", "upstream", "--no-publish", "--notify", "sleep 30 & sleep 30")
	if res.code != 0 || !strings.Contains(res.stderr, "notify command 1 of 1 timed out after 500ms") || time.Since(start) > 15*time.Second {
		t.Fatalf("exit %d after %s\n%s", res.code, time.Since(start), res.stderr)
	}
	setenv(t, "REBASEBOT_NOTIFY_TIMEOUT", "soon")
	if res := r.cli("sync", "--onto", "upstream", "--no-publish", "--notify", "true"); res.code != 0 || !strings.Contains(res.stderr, `REBASEBOT_NOTIFY_TIMEOUT="soon" is not a positive duration`) {
		t.Fatalf("bad timeout: exit %d\n%s", res.code, res.stderr)
	}
}

// A dry run sends no notifications.
func TestNotifyDryRunSendsNone(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	withBare(t, r)
	marker := filepath.Join(t.TempDir(), "sent")
	res := r.cli("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--dry-run", "--notify", "touch "+marker)
	if _, err := os.Stat(marker); res.code != 0 || err == nil || !strings.Contains(res.stderr, "--dry-run sends no notifications; skipping 1 notify command") {
		t.Fatalf("exit %d, marker %v\n%s", res.code, err, res.stderr)
	}
}

// resume reads the CI results on the PR head, other than rebasebot's
// own check. status and next name the failing and pending ones until a
// publish moves the head; a token that cannot read check runs still
// gets the commit statuses.
func TestPRChecksOnResume(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || a.Outcome != report.NeedsResolver || a.Publish == nil || a.Publish.PR == nil {
		t.Fatalf("sync: exit %d (%s)", code, a.Reason)
	}
	f.gh.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "ci/unit", HeadSHA: a.Head, Conclusion: "failure", Title: "2 tests failed", DetailsURL: "https://ci.example/unit/1"})
	f.gh.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "ci/e2e", HeadSHA: a.Head, Status: "in_progress"})
	f.gh.AddCheckRun(githubtest.CheckRun{Repo: "acme/fork", Name: "ci/old", HeadSHA: "0123456789012345678901234567890123456789", Conclusion: "failure"})
	f.gh.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: a.Head, Context: "lint", State: "success"})
	f.gh.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: a.Head, Context: "tide", State: "pending", Description: "Not mergeable."})

	b := f.clone()
	b.git("config", "url."+f.remote+".insteadOf", ghRemote)
	f.gh.Set(func(s *githubtest.Server) { s.ChecksReadForbidden = true })
	res, code := b.json("resume", ghPR)
	if code != 0 || res.Publication == nil || res.Publication.PRChecksHead != a.Head || res.Publication.PRChecksError != "" ||
		strings.Join(checkNames(res.Publication.PRChecks), ",") != "lint,tide" {
		t.Fatalf("resume without checks:read: exit %d (%s) publication %+v", code, res.Reason, res.Publication)
	}

	f.gh.Set(func(s *githubtest.Server) { s.ChecksReadForbidden = false })
	res, code = b.json("resume", ghPR)
	if code != 0 || res.Publication == nil || strings.Join(checkNames(res.Publication.PRChecks), ",") != "ci/e2e,ci/unit,lint,tide" {
		t.Fatalf("resume: exit %d (%s) publication %+v", code, res.Reason, res.Publication)
	}
	for _, c := range res.Publication.PRChecks {
		if c.Name == "ci/unit" && (!c.Failed() || c.Summary != "2 tests failed" || c.URL != "https://ci.example/unit/1") ||
			c.Name == "ci/e2e" && !c.Pending() || c.Name == "lint" && (c.Failed() || c.Pending()) {
			t.Fatalf("check %+v", c)
		}
	}
	failingAt := func(n int) string {
		return "CI check ci/unit failed (failure) on the PR head " + a.Head[:n] + ": 2 tests failed. https://ci.example/unit/1"
	}
	failing := failingAt(7)
	running := "2 CI checks still running on the PR head " + a.Head[:7] + ": ci/e2e, tide."
	text := b.cli("resume", ghPR).stdout
	if !strings.Contains(text, failing) || !strings.Contains(text, running) {
		t.Fatalf("resume text does not name the checks:\n%s", text)
	}
	if st := b.cli("status").stdout; !strings.Contains(st, failing) || !strings.Contains(st, running) || strings.Contains(st, "lint") {
		t.Fatalf("status text does not name the checks:\n%s", st)
	}
	opened, code := b.json("next")
	if code != 0 || opened.Publication == nil || len(opened.Publication.CurrentPRChecks()) != 4 || !slices.Contains(opened.Summary, failingAt(12)) {
		t.Fatalf("next --json: exit %d summary %q publication %+v", code, opened.Summary, opened.Publication)
	}
	if nt := b.cli("next").stdout; !strings.Contains(nt, failing) {
		t.Fatalf("next text does not name the failing check:\n%s", nt)
	}

	b.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	if done, code := b.json("continue"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	if pub, code := b.json("publish"); code != 0 || pub.Publish.Action != "pushed" {
		t.Fatalf("publish: exit %d (%s)", code, pub.Reason)
	}
	if st := b.cli("status").stdout; strings.Contains(st, "ci/unit") || strings.Contains(st, "CI check") {
		t.Fatalf("status shows checks from the replaced head:\n%s", st)
	}
}

func checkNames(cs []report.PRCheck) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name)
	}
	slices.Sort(out)
	return out
}
