package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func attachBareRemote(t *testing.T, r *repo) *publishFork {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "fork.git")
	r.git("init", "-q", "--bare", "-b", "main", remote)
	remote, _ = filepath.EvalSymlinks(remote)
	r.git("remote", "add", "origin", remote)
	r.git("push", "-q", "origin", "main", "upstream")
	return &publishFork{
		repairFork: &repairFork{repo: r},
		remote:     remote,
		url:        local.URL(remote, 1),
	}
}

// A sync that hands a generated conflict to regenerate publishes the
// trailing regenerate commit with its review note, resumes cleanly in a
// fresh checkout so verify --regenerate passes, and keeps the regenerate
// commit (and its review note) on a linear push.
func TestPublishResumeWithRegenerateAndLinearShape(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	pol := lines(
		"rules:",
		"  - paths: [vendor/**]",
		"    as: generated",
		"regenerate:",
		"  run: 'mkdir -p vendor && printf \"%s+%s\\n\" \"$(cat go.mod)\" \"$(cat fork.txt)\" > vendor/gen.txt'",
		"  outputs: [vendor/**]",
	)
	r.commit("base", map[string]string{
		".rebasebot.yaml": pol,
		"go.mod":          lines("mod v1"),
		"fork.txt":        lines("base"),
		"vendor/gen.txt":  lines("base-gen"),
	})
	r.git("checkout", "-q", "-b", "upstream")
	r.commit("upstream bump", map[string]string{
		"go.mod":         lines("mod v2"),
		"vendor/gen.txt": lines("upstream-gen"),
	})
	r.git("checkout", "-q", "main")
	r.commit("carry: fork change", map[string]string{"fork.txt": lines("fork")})
	r.commit("carry: fork vendor", map[string]string{"vendor/gen.txt": lines("fork-gen")})
	f := attachBareRemote(t, r)

	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 0 || pub.Outcome != report.Ready || pub.RegenCommit == "" || pub.Publish == nil || pub.Publish.PR == nil || pub.Publish.PR.Draft {
		t.Fatalf("sync --to with regenerate: exit %d outcome %s regen %q publish %+v findings %+v", code, pub.Outcome, pub.RegenCommit, pub.Publish, failing(pub))
	}
	if got := f.blob(pub.Head, "vendor/gen.txt"); got != lines("mod v2+fork") {
		t.Fatalf("regenerated content = %q", got)
	}
	pr := f.pr(1)
	if !strings.Contains(pr.Body, "Preparation:") || !strings.Contains(pr.Body, pub.RegenCommit[:12]) {
		t.Fatalf("PR body misses regenerate commit:\n%s", pr.Body)
	}
	if note := f.bare("notes", "--ref", "rebasebot/main", "show", pub.RegenCommit); !strings.Contains(note, "rebasebot: regenerate") {
		t.Fatalf("regenerate commit lacks review note:\n%s", note)
	}
	if chk := f.check(pub.Head); chk == nil || chk.Conclusion != forge.Pass {
		t.Fatalf("check on published head: %+v", chk)
	}

	b := f.clone()
	res, code := b.json("resume", pr.URL)
	if code != 0 || res.RegenCommit != pub.RegenCommit || len(res.Preparation) != 1 {
		t.Fatalf("resume in fresh clone: exit %d regen %q prep %+v", code, res.RegenCommit, res.Preparation)
	}
	ver, code := b.json("verify", "--regenerate")
	if code != 0 || ver.Outcome != report.Ready {
		t.Fatalf("verify --regenerate after resume: exit %d outcome %s findings %+v", code, ver.Outcome, failing(ver))
	}
	if cs := checksNamed(ver.FinalChecks, "regenerate-reproducible"); len(cs) != 1 || cs[0].Result != report.Pass {
		t.Fatalf("regenerate-reproducible check: %+v", cs)
	}

	lin, code := b.json("push", "--to", "origin/linear-regen", "--shape", "linear")
	if code != 0 || lin.Publish.Action != "pushed" {
		t.Fatalf("push --shape linear: exit %d publish %+v", code, lin.Publish)
	}
	head := f.bare("rev-parse", "refs/heads/linear-regen")
	onto := f.git("rev-parse", "upstream")
	if merges := f.bare("rev-list", "--merges", onto+".."+head); merges != "" {
		t.Fatalf("linear push has merges: %s", merges)
	}
	if f.bare("rev-parse", head+"^{tree}") != f.git("rev-parse", pub.Head+"^{tree}") {
		t.Fatalf("linear push tree differs from synthetic head (regenerated files dropped?)")
	}
	if got := f.bare("show", head+":vendor/gen.txt"); got != "mod v2+fork" {
		t.Fatalf("linear head vendor/gen.txt = %q", got)
	}
	for _, c := range strings.Fields(f.bare("rev-list", onto+".."+head)) {
		if note := f.bare("notes", "--ref", "rebasebot/main", "show", c); !strings.Contains(note, "rebasebot: ") {
			t.Fatalf("linear commit %s has no review note:\n%s", c, note)
		}
	}
}

// sync --to on an up-to-date destination with refresh publishes the
// refresh commit, respects --dry-run, resumes cleanly in another checkout,
// and keeps the destination history on --shape linear.
func TestSyncToPublishesRefreshOnlyAndDryRun(t *testing.T) {
	t.Parallel()
	r := upToDateFork(t, refreshPolicy("echo v2 > deps.txt"))
	f := attachBareRemote(t, r)

	beforeRemote := f.remoteState()
	beforeRefs := f.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/")
	dry, code := f.json("sync", "--onto", "upstream", "--to", "origin/refresh-main", "--dry-run", "--exit-code")
	if code != 0 || dry.RefreshCommit == "" || dry.Publish == nil || !dry.Publish.DryRun || dry.Publish.PR == nil || dry.Publish.PR.Action != "created" {
		t.Fatalf("sync --to --dry-run refresh: exit %d refresh %q publish %+v", code, dry.RefreshCommit, dry.Publish)
	}
	if f.remoteState() != beforeRemote {
		t.Fatal("refresh dry-run changed the remote or forge")
	}
	if got := f.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/"); got != beforeRefs {
		t.Fatalf("refresh dry-run changed local refs: %s", got)
	}

	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/refresh-main", "--exit-code")
	if code != 0 || pub.Outcome != report.Ready || pub.RefreshCommit == "" || pub.Publish == nil || pub.Publish.Action != "pushed" || pub.Publish.PR == nil || pub.Publish.PR.Draft {
		t.Fatalf("sync --to refresh: exit %d outcome %s refresh %q publish %+v", code, pub.Outcome, pub.RefreshCommit, pub.Publish)
	}
	pr := f.pr(1)
	if pr.Title != "Refresh main" || !strings.Contains(pr.Body, "Refreshes ") || strings.Contains(pr.Body, "Replays 0 carries") {
		t.Fatalf("refresh PR title/body:\nTitle: %s\n%s", pr.Title, pr.Body)
	}
	if note := f.bare("notes", "--ref", "rebasebot/main", "show", pub.RefreshCommit); !strings.Contains(note, "rebasebot: refresh") {
		t.Fatalf("refresh commit lacks review note:\n%s", note)
	}

	b := f.clone()
	res, code := b.json("resume", pr.URL)
	if code != 0 || res.RefreshCommit != pub.RefreshCommit || res.Outcome != report.Ready {
		t.Fatalf("resume refresh PR: exit %d outcome %s refresh %q", code, res.Outcome, res.RefreshCommit)
	}
	lin, code := b.json("push", "--to", "origin/refresh-linear", "--shape", "linear")
	if code != 0 || lin.Publish.Action != "pushed" {
		t.Fatalf("linear push on refresh-only session: exit %d publish %+v", code, lin.Publish)
	}
	linHead := f.bare("rev-parse", "refs/heads/refresh-linear")
	if linHead != pub.RefreshCommit {
		t.Fatalf("linear push on refresh-only session rewrote head: got %s want %s", linHead, pub.RefreshCommit)
	}
}

// Resuming the PR of a refresh again, after accepting its finding here,
// keeps the refresh commit, the acceptance and the fork's files.
func TestResumeAgainKeepsAnAcceptedRefresh(t *testing.T) {
	t.Parallel()
	f := attachBareRemote(t, upToDateFork(t, refreshPolicy("echo v2 > deps.txt && echo stray > stray.txt")))
	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/refresh-main")
	if code != 0 || pub.RefreshCommit == "" || pub.Publish == nil || pub.Publish.PR == nil {
		t.Fatalf("sync: exit %d (%s) refresh %q publish %+v", code, pub.Reason, pub.RefreshCommit, pub.Publish)
	}
	b := f.clone()
	res, _ := b.json("resume", f.url)
	bad := failing(res)
	if len(bad) != 1 || bad[0].Path != "stray.txt" {
		t.Fatalf("resume: outcome %s findings %+v", res.Outcome, bad)
	}
	acc, _ := b.json("accept", "--flag", bad[0].ID, "--reason", "the refresh writes stray.txt on purpose")
	if acc.Outcome != report.Ready || acc.Head != pub.Head {
		t.Fatalf("accept: outcome %s head %s, want ready at %s", acc.Outcome, acc.Head, pub.Head)
	}

	again, _ := b.json("resume", f.url)
	if again.Outcome != report.Ready || again.Head != pub.Head || len(again.Decisions) != 1 || again.Decisions[0].Status != report.DecisionActive {
		t.Fatalf("resume again: outcome %s (%s) head %s, want ready at %s; decisions %+v", again.Outcome, again.Reason, again.Head, pub.Head, again.Decisions)
	}
	if done, code := b.json("publish"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("publish: exit %d outcome %s (%s)", code, done.Outcome, done.Reason)
	}
	if got := f.bare("show", "refresh-main:fork.txt"); got != "fork" {
		t.Fatalf("the published branch holds fork.txt = %q", got)
	}
}

// A drop or an arrangement that was made here does not apply to a refresh,
// which replays no carry. It is no work of a resolver on that PR, and applies
// again once the PR moves to an upstream that the carries replay onto.
func TestResumeOfARefreshSetsOlderChoicesAside(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{report.DecisionDrop, report.DecisionArrange} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"deps.txt": lines("v1"), ".rebasebot.yaml": refreshPolicy("echo v2 > deps.txt")})
			r.git("branch", "upstream")
			one := r.commit("carry: one", map[string]string{"one": lines("1")})
			two := r.commit("carry: two", map[string]string{"two": lines("2")})
			r.upstreamHas("upstream: u", map[string]string{"u": lines("u")})
			f := attachBareRemote(t, r)
			f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
			b := f.clone()
			b.json("resume", f.url)
			args := []string{"drop", two, "--reason", "not now"}
			if kind == report.DecisionArrange {
				todo := filepath.Join(t.TempDir(), "todo")
				b.write(todo, lines("pick "+one, "squash "+two))
				args = []string{"arrange", "--file", todo}
			}
			if rep, code := b.json(args...); code != 0 {
				t.Fatalf("%v: exit %d (%s)", args, code, rep.Reason)
			}

			f.git("merge", "-q", "-m", "Merge upstream", "upstream")
			f.git("push", "-q", "origin", "main")
			if pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || pub.RefreshCommit == "" || pub.SyncMerge != "" {
				t.Fatalf("sync after the merge: exit %d (%s) refresh %q", code, pub.Reason, pub.RefreshCommit)
			}
			status := func(rep report.Report) string {
				t.Helper()
				if len(rep.Decisions) != 1 || rep.Decisions[0].Kind != kind {
					t.Fatalf("want one %s, got %+v", kind, rep.Decisions)
				}
				return string(rep.Decisions[0].Status)
			}
			res, _ := b.json("resume", f.url)
			if got := status(res); res.Outcome != report.Ready || got != string(report.DecisionStale) || strings.Contains(strings.Join(res.Summary, " "), "Reapplied") {
				t.Errorf("resume: outcome %s, the %s is %s, summary %q", res.Outcome, kind, got, res.Summary)
			}
			b.json("publish")
			if pr := f.pr(1); record(t, pr).HasResolverWork {
				t.Errorf("the PR of a refresh holds resolver work:\n%s", pr.Body)
			}

			moved, _ := b.json("resume", f.url, "--onto", f.advanceUpstream())
			if got := status(moved); got != string(report.DecisionActive) || len(moved.Results) != 2 {
				t.Fatalf("resume --onto: the %s is %s with %d carries, summary %q", kind, got, len(moved.Results), moved.Summary)
			}
			if last := resultFor(t, moved, two); last.Outcome != report.Dropped && last.SquashedInto == "" {
				t.Errorf("resume --onto did not apply the %s: %+v", kind, last)
			}
		})
	}
}

// A resolution that was made here for a sync of the same branch does not
// apply to the refresh that has replaced that sync there.
func TestResumeOfARefreshSetsAnOlderResolutionAside(t *testing.T) {
	t.Parallel()
	r, carry := conflictingFork(t, map[string]string{"deps.txt": lines("v1"), ".rebasebot.yaml": refreshPolicy("echo v2 > deps.txt")})
	f := attachBareRemote(t, r)
	if s, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || s.Outcome != report.NeedsResolver {
		t.Fatalf("sync: exit %d outcome %s (%s)", code, s.Outcome, s.Reason)
	}
	b := f.clone()
	b.json("resume", f.url)
	b.resolve(carry, map[string]string{"x": lines("both")})

	f.git("merge", "-q", "-X", "ours", "-m", "Merge upstream", "upstream")
	f.git("push", "-q", "origin", "main")
	pub, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || pub.RefreshCommit == "" || pub.SyncMerge != "" {
		t.Fatalf("sync after the merge: exit %d (%s) refresh %q merge %q", code, pub.Reason, pub.RefreshCommit, pub.SyncMerge)
	}
	res, _ := b.json("resume", f.url)
	applies := func(d report.Decision) bool { return d.Status != report.DecisionStale }
	if res.Outcome != report.Ready || res.Head != pub.Head || len(res.Decisions) == 0 || slices.ContainsFunc(res.Decisions, applies) {
		t.Fatalf("resume: outcome %s (%s) head %s, want ready at %s; decisions %+v", res.Outcome, res.Reason, res.Head, pub.Head, res.Decisions)
	}
}
