package engine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// withRemote gives dir a new remote beside it.
func withRemote(t *testing.T, dir string) {
	t.Helper()
	remote := filepath.Join(filepath.Dir(dir), "origin.git")
	run(t, dir, nil, "init", "-q", "--bare", "-b", "main", remote)
	run(t, dir, nil, "remote", "add", "origin", remote)
	run(t, dir, nil, "push", "-q", "origin", "main", "upstream")
}

// checkout is another clone of the remote beside dir.
func checkout(t *testing.T, dir, name string) string {
	t.Helper()
	run(t, filepath.Dir(dir), nil, "clone", "-q", "origin.git", name)
	c := filepath.Join(filepath.Dir(dir), name)
	run(t, c, nil, "branch", "upstream", "origin/upstream")
	return c
}

// scheduled is the job's command: sync --onto upstream --to origin/sync.
func scheduled(t *testing.T, dir string) *report.Report {
	t.Helper()
	r, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{Publish: &engine.PublishOptions{To: "origin/sync", Base: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// onRemote reads an object of the remote beside dir.
func onRemote(t *testing.T, dir, object string) string {
	t.Helper()
	return run(t, filepath.Join(filepath.Dir(dir), "origin.git"), nil, "cat-file", "-p", object)
}

const session = "refs/rebasebot/heads/sync:manifest.json"

// accept accepts carry's findings.
func accept(t *testing.T, dir, carry, reason string) {
	t.Helper()
	var ids []string
	for _, res := range must(t, dir, "verify").Results {
		for _, c := range res.Checks {
			if res.Carry.SHA == carry && c.Open() {
				ids = append(ids, c.ID)
			}
		}
	}
	if _, err := engine.Accept(dir, "", carry, "", ids, reason, false); err != nil {
		t.Fatal(err)
	}
}

// A resolver pushed a resolved sync with rebasebot push, or publish
// stopped before it opened the PR. The scheduled sync must not replace
// that work with conflict markers.
func TestSyncKeepsResolverWorkPushedWithoutAPR(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	withRemote(t, dir)
	resolved(t, dir)
	if _, err := engine.Publish(dir, "", engine.PublishOptions{To: "origin/sync", Base: "main", PushOnly: true}); err != nil {
		t.Fatal(err)
	}
	r := scheduled(t, checkout(t, dir, "ci"))
	if got := onRemote(t, dir, "refs/heads/sync:a.txt"); strings.Contains(got, "<<<<<<<") {
		t.Errorf("the branch held a resolved sync, and the scheduled sync replaced it with conflict markers: %q", r.Summary)
	}
}

// The scheduled sync opened a PR with a finding. A person accepted it and
// published, and the forge failed before the PR was updated. An acceptance
// leaves the head as it is, so only the session on the remote holds it.
func TestSyncKeepsAnAcceptanceWhosePRUpdateFailed(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	run(t, dir, nil, "checkout", "-q", "main")
	writeFile(t, filepath.Join(dir, ".rebasebot.yaml"), "rules:\n- {paths: [a.txt], as: prefer-fork}\n")
	run(t, dir, nil, "add", ".rebasebot.yaml")
	run(t, dir, nil, "commit", "-qm", "Add a policy")
	withRemote(t, dir)
	if r := scheduled(t, checkout(t, dir, "ci1")); r.Outcome != report.VerificationFailed {
		t.Fatalf("the first sync is %s (%s), want a finding to accept", r.Outcome, r.Reason)
	}
	r := must(t, dir, "resume")
	for _, res := range r.Results {
		for _, c := range res.Checks {
			if c.Open() {
				accept(t, dir, res.Carry.SHA, "checked by a person")
				break
			}
		}
	}
	// PushOnly stops where the failing forge does.
	if _, err := engine.Publish(dir, "", engine.PublishOptions{PushOnly: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(onRemote(t, dir, session), "checked by a person") {
		t.Fatal("the acceptance was not pushed")
	}
	r = scheduled(t, checkout(t, dir, "ci2"))
	if !strings.Contains(onRemote(t, dir, session), "checked by a person") {
		t.Errorf("the scheduled sync replaced the person's acceptance: %q", r.Summary)
	}
}

// Two people accept different findings of one published session. Neither
// moves the head, so the second publish has to see the first one's
// session.
func TestPublishKeepsAnAcceptancePublishedMeanwhile(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	withRemote(t, dir)
	r := must(t, dir, "sync")
	one, three := r.Results[0].Carry.SHA, r.Results[2].Carry.SHA
	write(t, must(t, dir, "next"), map[int]string{5: "upstream five"})
	must(t, dir, "continue")
	n, err := engine.Next(dir, "", three, false, "edit")
	if err != nil {
		t.Fatal(err)
	}
	write(t, n, map[int]string{5: "upstream five", 30: "something else"})
	must(t, dir, "continue")
	must(t, dir, "publish")

	other := checkout(t, dir, "other")
	must(t, other, "resume")
	accept(t, other, one, "checked by the first person")
	must(t, other, "publish")
	accept(t, dir, three, "checked by the second person")
	r, err = command(dir, "publish")
	if err != nil {
		t.Logf("refused, as it should be: %v", err)
	}
	if !strings.Contains(onRemote(t, dir, session), "checked by the first person") {
		t.Errorf("the second publish replaced the first person's acceptance: %q", r.Summary)
	}
}

// racingGit runs $RACE once, just before the leased push.
const racingGit = `#!/bin/sh
PATH=$REBASEBOT_TEST_PATH
case " $* " in *" --atomic "*) [ -e "$RACED" ] || { : > "$RACED"; sh -c "$RACE"; };; esac
exec git "$@"
`

// Another PR into the same base publishes its review notes, or a person
// pushes to the branch, between publish's read and its push. The lease
// holds. The message must not claim that the branch was deleted.
func TestLostLeaseSaysWhatMoved(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ ref, want string }{
		"notes of another PR": {"refs/notes/rebasebot/main", "another PR into main updated the review notes they share"},
		"branch":              {"refs/heads/sync", "changed while this command ran"},
	} {
		ref := c.ref
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := crashFork(t)
			published(t, dir)
			must(t, dir, "drop", must(t, dir, "verify").Results[1].Carry.SHA)
			tmp, remote := t.TempDir(), filepath.Join(filepath.Dir(dir), "origin.git")
			program(t, filepath.Join(tmp, "git"), racingGit)
			before := run(t, remote, nil, "rev-parse", ref)
			race := "c=$(git -C " + remote + " commit-tree " + ref + "^{tree} -p " + ref + " -m moved) && git -C " + remote + " update-ref " + ref + " $c"
			p := start(t, dir, []string{"RACE=" + race, "RACED=" + filepath.Join(tmp, "raced"), "REBASEBOT_TEST_PATH=" + os.Getenv("PATH"),
				"PATH=" + tmp + string(os.PathListSeparator) + os.Getenv("PATH")}, "publish")
			if err := p.Wait(); err == nil {
				t.Fatal("the push did not lose its lease")
			}
			want := c.want
			if name == "branch" {
				want += " (" + before[:12] + ", now " + run(t, remote, nil, "rev-parse", ref)[:12] + ")"
			}
			if got := p.out.String(); !strings.Contains(got, want) {
				t.Errorf("%s moved, want %q in: %s", ref, want, got)
			}
		})
	}
}

// The checkout that opened the PR with conflicts starts over with sync
// --no-publish and then publishes to the same branch. Meanwhile someone
// else resolved the conflicts and published them there.
func TestPublishToABranchKeepsWorkPublishedMeanwhile(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	withRemote(t, dir)
	must(t, dir, "sync")
	must(t, dir, "publish")
	other := checkout(t, dir, "other")
	resolveFive(t, func() *report.Report { must(t, other, "resume"); return must(t, other, "next") }())
	must(t, other, "continue")
	must(t, other, "publish")

	must(t, dir, "sync")
	r, err := command(dir, "publish")
	if err != nil {
		t.Logf("refused, as it should be: %v", err)
	}
	if got := onRemote(t, dir, "refs/heads/sync:a.txt"); strings.Contains(got, "<<<<<<<") {
		t.Errorf("publish replaced the resolution on the branch with conflict markers: %q", r.Summary)
	}
}
