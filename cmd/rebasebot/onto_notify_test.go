package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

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
// means upstream's main rather than the destination's.
func TestOntoLiteralRef(t *testing.T) {
	r, up := ontoFork(t, "upstream: ../up.git\nonto: main\n")
	r.git("remote", "add", "up", filepath.Join(r.dir, "..", "up.git"))
	r.git("update-ref", "refs/remotes/up/main", up)
	rep, code := r.json("plan")
	if code != 0 || rep.Inputs.Onto != up || rep.Inputs.OntoArg != "refs/remotes/up/main" {
		t.Fatalf("plan: exit %d (%s) onto %s arg %q", code, rep.Reason, rep.Inputs.Onto, rep.Inputs.OntoArg)
	}
}

// Neither --onto nor onto: names upstream: the error lists the
// remote-tracking branches with runnable commands.
func TestOntoMissingListsRefs(t *testing.T) {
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
	r, _ := ontoFork(t, "onto: latest-tags:v*\n")
	if res := r.cli("plan"); res.code != 1 || !strings.Contains(res.stderr, ".rebasebot.yaml line 1") || !strings.Contains(res.stderr, "no selector") {
		t.Fatalf("exit %d\n%s", res.code, res.stderr)
	}
}
