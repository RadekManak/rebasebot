package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// These histories are reduced from past syncs of the Python rebasebot
// whose result differs from this one's.

// Upstream keeps editing a file the fork deleted. Git cannot merge that,
// so it waits for a person, unless the policy says the path is the fork's.
func TestForkDeletionWaitsUnlessThePathIsOwned(t *testing.T) {
	t.Parallel()
	for name, policy := range map[string]string{
		"undeclared": "",
		"owned":      lines("rules:", "  - {paths: [ci.yaml], as: owned}"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			files := map[string]string{"ci.yaml": lines("a", "b"), "up.txt": lines("u")}
			if policy != "" {
				files[".rebasebot.yaml"] = policy
			}
			r.commit("base", files)
			r.git("branch", "upstream")
			carry := r.commit("carry: remove upstream's CI", map[string]string{"ci.yaml": ""})
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: edit CI", map[string]string{"ci.yaml": lines("a", "b2")})
			r.git("checkout", "-q", "main")

			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			res := resultFor(t, rep, carry)
			if policy == "" {
				if code != 2 || rep.Outcome != report.NeedsResolver || len(res.Conflicts) != 1 || !slices.Contains(res.Conflicts[0].Types, "CONFLICT (modify/delete)") {
					t.Fatalf("exit %d outcome %s conflicts %+v", code, rep.Outcome, res.Conflicts)
				}
				return
			}
			if code != 0 || rep.Outcome != report.Ready {
				t.Fatalf("exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
			}
			if got := r.git("ls-tree", "--name-only", rep.Head, "ci.yaml"); got != "" {
				t.Fatal("upstream's file came back")
			}
		})
	}
}

// Python squashed the commits of its bots' addresses into one, which
// moved them past the people's commits between them and lost some. Every
// carry keeps its own commit, author and place.
func TestCarriesOfOneBotStaySeparate(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"conf.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	bot := func(msg string, over map[int]string) {
		r.commit(msg, map[string]string{"conf.txt": numbered(10, over)})
		r.git("commit", "-q", "--amend", "--no-edit", "--author", "sync bot <bot@example.com>")
	}
	bot("carry: image 1", map[int]string{2: "image 1"})
	r.commit("carry: image by hand", map[string]string{"conf.txt": numbered(10, map[int]string{2: "image by hand"})})
	bot("carry: image 3", map[int]string{2: "image 3", 6: "gate off"})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: line 10", map[string]string{"conf.txt": numbered(10, map[int]string{10: "up"})})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
	got := r.git("log", "--reverse", "--no-merges", "--format=%s %ae", rep.Head, "^main", "^upstream")
	if want := "carry: image 1 bot@example.com\ncarry: image by hand dev@example.com\ncarry: image 3 bot@example.com"; got != want {
		t.Fatalf("commits\n%s", got)
	}
	if got, want := r.blob(rep.Head, "conf.txt"), numbered(10, map[int]string{2: "image 3", 6: "gate off", 10: "up"}); got != want {
		t.Fatalf("conf.txt\n%s", got)
	}
}

// The fork removed a carry before its last sync, which left it out. Its
// commits are still in the fork's history, and Python replayed them.
func TestACarryRemovedBeforeTheLastSyncStaysRemoved(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": lines("u")})
	r.git("branch", "upstream")
	r.commit("carry: add helper", map[string]string{"helper.txt": lines("h")})
	r.commit("carry: own file", map[string]string{"fork.txt": lines("f")})
	r.commit("carry: remove helper", map[string]string{"helper.txt": ""})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"up.txt": lines("u1")})
	r.git("checkout", "-q", "-b", "bot", r.syncMerge("main", "upstream"))
	r.commit("carry: own file", map[string]string{"fork.txt": lines("f")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("bot", "Merge pull request #1 from bot")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u2", map[string]string{"up.txt": lines("u2")})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
	if got := subjects(rep.Plan.Carries); !slices.Equal(got, []string{"carry: own file"}) {
		t.Fatalf("carries %q", got)
	}
	if got := r.git("ls-tree", "--name-only", rep.Head); got != "fork.txt\nup.txt" {
		t.Fatalf("files %q", got)
	}
}

// Upstream drops a parameter that the block a carry added next to the
// rewritten lines still uses. Git merges that cleanly and every line of
// both sides is there, so only the repository's own check can tell.
func TestOnlyVerifyCatchesACleanMergeThatBreaksTheCode(t *testing.T) {
	t.Parallel()
	guard := func(sig, exit, block string) string {
		return lines("guard(async ("+sig+") => {", "  if (login) {", exit, "  }", "") + block + lines("  if (auth) {", exit, "  }", "});")
	}
	const old = "    return next('/files');"
	block := lines("  if (hidden) {", "    return next('/home');", "  }", "")
	for name, want := range map[string]struct {
		policy  string
		outcome report.Outcome
		code    int
	}{
		"without": {"", report.Ready, 0},
		"with":    {lines("verify:", "  - if grep -q next router.ts; then grep -q 'from, next' router.ts; fi"), report.VerificationFailed, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			base := map[string]string{"router.ts": guard("to, from, next", old, "")}
			if want.policy != "" {
				base[".rebasebot.yaml"] = want.policy
			}
			r.commit("base", base)
			r.git("branch", "upstream")
			r.commit("carry: hide the profile page", map[string]string{"router.ts": guard("to, from, next", old, block)})
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: guards return the route", map[string]string{"router.ts": guard("to, from", "    return '/files';", "")})
			r.git("checkout", "-q", "main")

			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			if code != want.code || rep.Outcome != want.outcome || len(rep.Results) != 1 || rep.Results[0].Outcome != report.Clean {
				t.Fatalf("exit %d outcome %s (%s) results %+v", code, rep.Outcome, rep.Reason, rep.Results)
			}
			if got, want := r.blob(rep.Head, "router.ts"), guard("to, from", "    return '/files';", block); got != want {
				t.Fatalf("router.ts\n%s", got)
			}
		})
	}
}

// parallelCarries is a fork that merged two branches which rebuilt the
// same file from the same parent. The merge kept the second one's version.
func parallelCarries(t *testing.T) (r *repo, second string) {
	t.Helper()
	r = newRepo(t)
	r.commit("base", map[string]string{"go.sum": numbered(6, nil), "up.txt": lines("u")})
	r.git("branch", "upstream")
	r.git("checkout", "-q", "-b", "bot")
	second = r.commit("UPSTREAM: <drop>: Update modules", map[string]string{"go.sum": numbered(6, map[int]string{3: "second"})})
	r.git("checkout", "-q", "main")
	r.commit("UPSTREAM: <drop>: Update modules", map[string]string{"go.sum": numbered(6, map[int]string{3: "first"})})
	r.git("checkout", "-q", "bot")
	r.tick++
	r.git("merge", "-q", "-X", "ours", "-m", "Merge branch 'main' into bot", "main")
	r.git("checkout", "-q", "main")
	r.mergeNoFF("bot", "Merge pull request #2 from bot")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"up.txt": lines("u1")})
	r.git("checkout", "-q", "main")
	return r, second
}

// A fork synced from one release branch of upstream and then merged another
// by hand. No one upstream has all of what the fork's tree holds, so nothing
// tells which part of it is the fork's, and the sync stops before replaying.
func TestAForkWithTwoReleaseBranchesStopsThePlan(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(9, nil)})
	r.git("branch", "upstream")
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	r.git("checkout", "-q", "-b", "release-1", "upstream")
	r.commit("release 1", map[string]string{"up.txt": numbered(9, map[int]string{2: "one"})})
	r.git("checkout", "-q", "-b", "sync", r.botSync("main", "release-1"))
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	r.git("checkout", "-q", "main")
	r.landTree("sync", "Merge pull request #1 from bot/sync")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u1", map[string]string{"up.txt": numbered(9, map[int]string{8: "u1"})})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("upstream", "Merge upstream")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: u2", map[string]string{"new.txt": lines("u2")})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 || rep.Outcome != report.NeedsResolver || rep.Head != "" || rep.Plan.Reproduction.Result != report.Fail {
		t.Fatalf("exit %d outcome %s head %q %+v", code, rep.Outcome, rep.Head, rep.Plan.Reproduction)
	}
	if last := rep.Plan.Explain[len(rep.Plan.Explain)-1]; !strings.Contains(strings.Join(rep.Plan.Explain, "\n"), "No folded plan either: the destination has commits of upstream after") {
		t.Fatalf("explain ends with %q", last)
	}
}

// The merge settled what cannot be picked in any order, so its commits are
// one carry.
func TestParallelCarriesThatConflictBecomeOneCarry(t *testing.T) {
	t.Parallel()
	r, second := parallelCarries(t)
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
	if got, want := r.blob(rep.Head, "go.sum"), numbered(6, map[int]string{3: "second"}); got != want {
		t.Fatalf("go.sum\n%s", got)
	}
	last := rep.Plan.Carries[len(rep.Plan.Carries)-1]
	if folds := last.FoldedCommits(); last.Kind != report.KindFolded || len(folds) != 1 || folds[0].SHA != second {
		t.Fatalf("the last carry is %+v, want one that folds %s", last, second)
	}
	r.acceptMerge(rep, last.SHA, "go.sum: lost from "+r.git("rev-parse", last.SHA+"^2")[:12]+": +first")
}
