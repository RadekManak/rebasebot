package main

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// prepFork commits base with the policy, then a carry on main and an
// upstream commit, each writing its files.
func prepFork(t *testing.T, policy string, base, carry, upstream map[string]string) (*repo, string) {
	t.Helper()
	r := newRepo(t)
	files := map[string]string{".rebasebot.yaml": policy}
	maps.Copy(files, base)
	r.commit("base", files)
	r.git("branch", "upstream")
	sha := r.commit("carry: fork change", carry)
	r.git("checkout", "-q", "upstream")
	r.commit("upstream change", upstream)
	r.git("checkout", "-q", "main")
	return r, sha
}

func prepChecks(rep report.Report) []report.Check {
	return checksNamed(rep.FinalChecks, "preparation")
}

func runCount(t *testing.T, path string) int {
	t.Helper()
	b, _ := os.ReadFile(path)
	return strings.Count(string(b), "ran")
}

// sum is what the regenerate command below writes for src.txt.
func sum(src string) string {
	return fmt.Sprintf("%x  src.txt\n", sha256.Sum256([]byte(src)))
}

// A conflict in a generated path that regenerate rebuilds is no work for
// a resolver: the replay keeps upstream's version, regenerate rebuilds the
// file from the merged source in a trailing commit, and the candidate is
// ready without a flag on the generated file. verify rechecks the saved
// commit without rerunning the command, and verify --regenerate shows it
// is reproducible.
func TestRegenerateRebuildsAGeneratedConflict(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	runs := filepath.Join(t.TempDir(), "runs")
	policy := lines(
		"rules:",
		"  - {paths: ['vendor/**'], as: generated}",
		"regenerate:",
		"  run: 'sha256sum src.txt > vendor/lib.go && echo ran >> "+runs+"'",
		"  outputs: ['vendor/**']",
	)
	base := numbered(10, nil)
	fork := numbered(10, map[int]string{2: "fork 2"})
	up := numbered(10, map[int]string{8: "up 8"})
	merged := numbered(10, map[int]string{2: "fork 2", 8: "up 8"})
	r, carry := prepFork(t, policy,
		map[string]string{"src.txt": base, "vendor/lib.go": sum(base)},
		map[string]string{"src.txt": fork, "vendor/lib.go": sum(fork)},
		map[string]string{"src.txt": up, "vendor/lib.go": sum(up)})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	res := resultFor(t, rep, carry)
	if len(res.Rules) != 1 || !res.Rules[0].Applied || res.Rules[0].Rule != "generated" ||
		!strings.Contains(res.Evidence, "upstream's version of generated vendor/lib.go stands until regenerate rebuilds it") {
		t.Fatalf("rules %+v evidence %q", res.Rules, res.Evidence)
	}
	if got := r.blob(res.ReplayedSHA, "vendor/lib.go"); got != sum(up) {
		t.Fatalf("the replay did not keep upstream's generated file: %q", got)
	}
	if bad := failing(rep); len(bad) != 0 {
		t.Fatalf("findings %+v", bad)
	}
	if rep.RegenCommit == "" || rep.Head != rep.RegenCommit || rep.RefreshCommit != "" {
		t.Fatalf("head %s regen %s refresh %s", rep.Head, rep.RegenCommit, rep.RefreshCommit)
	}
	if parent := r.git("rev-parse", rep.RegenCommit+"^"); parent != res.ReplayedSHA {
		t.Fatalf("the regenerate commit's parent is %s, want the replayed carry %s", parent, res.ReplayedSHA)
	}
	if subject := r.git("log", "-1", "--format=%s", rep.RegenCommit); subject != "rebasebot: regenerate" {
		t.Fatalf("subject %q", subject)
	}
	if got := r.blob(rep.Head, "vendor/lib.go"); got != sum(merged) {
		t.Fatalf("regenerate did not rebuild from the merged source: %q", got)
	}
	if got := r.git("diff-tree", "--no-commit-id", "--name-only", "-r", rep.RegenCommit); got != "vendor/lib.go" {
		t.Fatalf("the regenerate commit changes %q", got)
	}
	if ps := prepChecks(rep); len(ps) != 1 || ps[0].Result != report.Pass || ps[0].Kind != report.PrepCommitted {
		t.Fatalf("preparation checks %+v", ps)
	}
	if outs := checksNamed(rep.FinalChecks, "declared-outputs"); len(outs) != 1 || outs[0].Result != report.Pass {
		t.Fatalf("declared outputs %+v", outs)
	}
	if session := r.git("rev-parse", rep.Session.Ref); session != rep.Head {
		t.Fatalf("session ref %s, want the prepared head %s", session, rep.Head)
	}
	if staged := r.git("for-each-ref", "refs/rebasebot/in-progress/"); staged != "" {
		t.Fatalf("staging refs remain: %s", staged)
	}
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("regenerate ran %d times", n)
	}

	v, code := r.json("verify")
	if code != 0 || v.Outcome != report.Ready || v.Head != rep.Head || runCount(t, runs) != 1 {
		t.Fatalf("verify exit %d outcome %s head %s runs %d", code, v.Outcome, v.Head, runCount(t, runs))
	}
	again, code := r.json("verify", "--regenerate")
	repro := checksNamed(again.FinalChecks, "regenerate-reproducible")
	if code != 0 || len(repro) != 1 || repro[0].Result != report.Pass || repro[0].Kind != "reproduced" || runCount(t, runs) != 2 {
		t.Fatalf("verify --regenerate exit %d checks %+v runs %d", code, repro, runCount(t, runs))
	}
	text := r.cli("verify")
	if !strings.Contains(text.stdout, "Regenerate committed "+rep.Head[:7]+" · rebasebot: regenerate.") {
		t.Fatalf("text output:\n%s", text.stdout)
	}
	assertEmptyDir(t, tmp)
}

// go.mod is one of regenerate's outputs but not generated, so a
// regenerate that rewrites it and drops upstream's change is caught by
// the upstream check and blocks readiness. vendor/, generated and
// rebuilt, gets a note instead of a flag.
func TestRegenerateCannotDropASemanticOutput(t *testing.T) {
	t.Parallel()
	isolate(t)
	policy := lines(
		"rules:",
		"  - {paths: ['vendor/**'], as: generated}",
		"regenerate:",
		"  run: 'echo module x > go.mod && echo regenerated > vendor/foo.go'",
		"  outputs: [go.mod, go.sum, 'vendor/**']",
	)
	r, _ := prepFork(t, policy,
		map[string]string{"go.mod": lines("module x"), "vendor/foo.go": lines("v1")},
		map[string]string{"vendor/foo.go": lines("v2-fork"), "fork.txt": lines("fork")},
		map[string]string{"go.mod": lines("module x", "require y v1"), "vendor/foo.go": lines("v2-upstream")})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code == 0 || rep.Outcome == report.Ready || rep.RegenCommit == "" {
		t.Fatalf("exit %d outcome %s regen %q", code, rep.Outcome, rep.RegenCommit)
	}
	if got := r.blob(rep.Head, "go.mod"); got != lines("module x") {
		t.Fatalf("go.mod %q", got)
	}
	bad := failing(rep)
	if !slices.ContainsFunc(bad, func(c report.Check) bool { return c.Path == "go.mod" }) {
		t.Fatalf("the dropped go.mod change is not flagged: %+v", bad)
	}
	if i := slices.IndexFunc(bad, func(c report.Check) bool { return strings.HasPrefix(c.Path, "vendor/") }); i >= 0 {
		t.Fatalf("a regenerated vendor path still blocks: %+v", bad[i])
	}
	var notes []report.Check
	for _, c := range rep.FinalChecks {
		if c.Result == report.Note && c.Path == "vendor/foo.go" {
			notes = append(notes, c)
		}
	}
	if len(notes) == 0 || !strings.Contains(notes[0].Evidence, "regeneration rebuilds it") {
		t.Fatalf("no note names the regeneration of vendor/foo.go: %+v", rep.FinalChecks)
	}
}

// Every path a preparation command changes outside its declared outputs
// is flagged, whether it adds a file, changes one, or only changes a mode.
func TestPreparationOutsideDeclaredOutputsIsFlagged(t *testing.T) {
	t.Parallel()
	isolate(t)
	policy := lines(
		"regenerate:",
		"  run: 'mkdir -p vendor && echo gen > vendor/a.txt && echo stray > stray.txt && chmod +x f.txt'",
		"  outputs: ['vendor/**']",
		"refresh:",
		"  run: 'echo refreshed > other.txt && echo 2 > deps.txt'",
		"  outputs: [deps.txt]",
	)
	r, _ := prepFork(t, policy,
		map[string]string{"f.txt": lines("f"), "other.txt": lines("o"), "deps.txt": lines("1")},
		map[string]string{"fork.txt": lines("fork")},
		map[string]string{"u.txt": lines("u")})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code == 0 || rep.Outcome != report.VerificationFailed || rep.RegenCommit == "" || rep.RefreshCommit != rep.Head {
		t.Fatalf("exit %d outcome %s regen %q refresh %q head %s", code, rep.Outcome, rep.RegenCommit, rep.RefreshCommit, rep.Head)
	}
	if parent := r.git("rev-parse", rep.RefreshCommit+"^"); parent != rep.RegenCommit {
		t.Fatalf("refresh does not follow regenerate: parent %s", parent)
	}
	found := map[string]string{}
	for _, c := range failing(rep) {
		if c.Kind != "outside-declared-outputs" || c.Result != report.Flag {
			t.Fatalf("unexpected finding %+v", c)
		}
		found[c.Path] = c.Evidence
	}
	want := map[string]string{
		"stray.txt": "regenerate adds this path (mode 100644)",
		"f.txt":     "regenerate changes this path's mode from 100644 to 100755",
		"other.txt": "refresh changes this path",
	}
	if len(found) != len(want) {
		t.Fatalf("findings %v", found)
	}
	for p, w := range want {
		if !strings.Contains(found[p], w) {
			t.Fatalf("%s: evidence %q, want %q", p, found[p], w)
		}
	}
	if v, code := r.json("verify"); code == 0 || len(failing(v)) != len(want) {
		t.Fatalf("verify exit %d findings %+v", code, failing(v))
	}
}

// verify --regenerate reruns regenerate from the saved pre-generation
// commit and fails with the diff when the output is not reproducible.
func TestVerifyRegenerateCatchesANondeterministicCommand(t *testing.T) {
	t.Parallel()
	isolate(t)
	policy := lines(
		"regenerate:",
		"  run: 'mkdir -p vendor && date +%s%N > vendor/stamp'",
		"  outputs: ['vendor/**']",
	)
	r, _ := prepFork(t, policy, map[string]string{"f.txt": lines("f")},
		map[string]string{"fork.txt": lines("fork")}, map[string]string{"u.txt": lines("u")})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.RegenCommit == "" {
		t.Fatalf("exit %d regen %q: %+v", code, rep.RegenCommit, failing(rep))
	}
	v, code := r.json("verify", "--regenerate")
	repro := checksNamed(v.FinalChecks, "regenerate-reproducible")
	if code == 0 || v.Outcome != report.VerificationFailed || len(repro) != 1 || repro[0].Result != report.Fail || repro[0].Kind != "differs" ||
		!strings.Contains(repro[0].Evidence, "vendor/stamp") || !slices.Contains(repro[0].Lines, "+++ b/vendor/stamp") {
		t.Fatalf("exit %d outcome %s checks %+v", code, v.Outcome, repro)
	}
	if v.Head != rep.Head {
		t.Fatalf("verify --regenerate moved the head")
	}
	if text := r.cli("verify", "--regenerate"); text.code == 0 || !strings.Contains(text.stdout, "vendor/stamp") {
		t.Fatalf("text exit %d:\n%s", text.code, text.stdout)
	}
	// Without --regenerate the saved commit is only rechecked.
	if v, code := r.json("verify"); code != 0 || v.Outcome != report.Ready {
		t.Fatalf("verify exit %d outcome %s", code, v.Outcome)
	}
}

// When the destination already contains onto, an empty refresh leaves
// the sync up to date; a refresh that changes something is work, a
// refresh commit on the destination's tip.
func TestRefreshAloneOnAnUpToDateDestination(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	refresh := func(run string) string {
		return lines("refresh:", "  run: '"+run+"'", "  outputs: [deps.txt]")
	}
	r := newRepo(t)
	r.commit("base", map[string]string{"deps.txt": lines("1"), ".rebasebot.yaml": refresh("echo 1 > deps.txt")})
	r.git("branch", "upstream")
	r.commit("carry: fork", map[string]string{"fork.txt": lines("fork")})

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.UpToDate || rep.Session != nil || rep.RefreshCommit != "" ||
		len(rep.Preparation) != 1 || rep.Preparation[0].Status != report.PrepEmpty {
		t.Fatalf("empty refresh: exit %d outcome %s session %+v preparation %+v", code, rep.Outcome, rep.Session, rep.Preparation)
	}
	if text := r.cli("sync", "--onto", "upstream", "--no-publish"); !strings.Contains(text.stdout, "Refresh changed nothing, so it wrote no commit.") {
		t.Fatalf("text:\n%s", text.stdout)
	}

	tip := r.commit("carry: refresh deps", map[string]string{".rebasebot.yaml": refresh("echo 2 > deps.txt")})
	rep, code = r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready || rep.RefreshCommit == "" || rep.Head != rep.RefreshCommit || rep.Session == nil {
		t.Fatalf("refresh: exit %d outcome %s (%s) refresh %q head %s: %+v", code, rep.Outcome, rep.Reason, rep.RefreshCommit, rep.Head, failing(rep))
	}
	if parent := r.git("rev-parse", rep.Head+"^"); parent != tip {
		t.Fatalf("the refresh commit's parent is %s, want the destination's tip %s", parent, tip)
	}
	if got := r.blob(rep.Head, "deps.txt"); got != lines("2") {
		t.Fatalf("deps.txt %q", got)
	}
	if subject := r.git("log", "-1", "--format=%s", rep.Head); subject != "rebasebot: refresh" {
		t.Fatalf("subject %q", subject)
	}
	if session := r.git("rev-parse", rep.Session.Ref); session != rep.Head {
		t.Fatalf("session ref %s", session)
	}
	if v, code := r.json("verify"); code != 0 || v.Outcome != report.Ready || v.Head != rep.Head {
		t.Fatalf("verify exit %d outcome %s (%s)", code, v.Outcome, v.Reason)
	}
	if res := r.cli("verify", "--regenerate"); res.code == 0 || !strings.Contains(res.stderr, "sets no regenerate command") {
		t.Fatalf("verify --regenerate without regenerate: exit %d\n%s", res.code, res.stderr)
	}
	assertEmptyDir(t, tmp)
}

// upToDateFork has the policy in its base and one carry, with upstream at
// the base, so the destination already contains onto.
func upToDateFork(t *testing.T, policy string) *repo {
	t.Helper()
	r := newRepo(t)
	r.commit("base", map[string]string{"deps.txt": lines("v1"), ".rebasebot.yaml": policy})
	r.git("branch", "upstream")
	r.commit("carry: fork", map[string]string{"fork.txt": lines("fork")})
	return r
}

func refreshPolicy(run string) string {
	return lines("refresh:", "  run: '"+run+"'", "  outputs: [deps.txt]")
}

// A refresh commit that already landed on the destination is one
// classify drops, so the next refresh may replace its change without
// losing the fork's intent. A change of the fork's own to the same file
// is still checked.
func TestRefreshReplacesAnEarlierRefresh(t *testing.T) {
	t.Parallel()
	isolate(t)
	r := upToDateFork(t, refreshPolicy("echo v2 > deps.txt"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.RefreshCommit == "" {
		t.Fatalf("first refresh: exit %d refresh %q: %+v", code, rep.RefreshCommit, failing(rep))
	}
	// Land the refresh commit, as publishing it would.
	r.git("merge", "-q", "--ff-only", rep.Head)
	r.commit("carry: refresh to v3", map[string]string{".rebasebot.yaml": refreshPolicy("echo v3 > deps.txt")})

	rep, code = r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready || rep.RefreshCommit == "" || r.blob(rep.Head, "deps.txt") != lines("v3") {
		t.Fatalf("second refresh: exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
	}
	if ds := checksNamed(rep.FinalChecks, "drops-accounted"); len(ds) != 1 || ds[0].Result != report.Note {
		t.Fatalf("drops-accounted %+v", ds)
	}

	r.commit("carry: pin deps", map[string]string{"deps.txt": lines("fork pin")})
	rep, code = r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if bad := failing(rep); code == 0 || len(bad) != 1 || bad[0].Kind != "overlap" || !slices.Equal(bad[0].Paths, []string{"deps.txt"}) ||
		!slices.Equal(bad[0].Lines, []string{"deps.txt: lost-addition: fork pin"}) {
		t.Fatalf("a refresh that overwrites the fork's change to an earlier refresh's line: exit %d findings %+v", code, bad)
	}
}

// A retried refresh keeps the decisions saved for the same inputs, and
// refuses to overwrite a session it cannot read.
func TestRefreshRetryKeepsItsSession(t *testing.T) {
	t.Parallel()
	isolate(t)
	r := upToDateFork(t, refreshPolicy("echo v2 > deps.txt && echo stray > stray.txt"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	bad := failing(rep)
	if code == 0 || rep.Outcome != report.VerificationFailed || len(bad) != 1 || bad[0].Path != "stray.txt" {
		t.Fatalf("exit %d outcome %s findings %+v", code, rep.Outcome, bad)
	}
	acc, _ := r.json("accept", "--flag", bad[0].ID, "--reason", "the refresh writes stray.txt on purpose")
	if acc.Outcome != report.Ready || len(acc.Decisions) != 1 {
		t.Fatalf("accept: outcome %s decisions %+v", acc.Outcome, acc.Decisions)
	}
	again, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || again.Outcome != report.Ready || len(again.Decisions) != 1 || again.Head != rep.Head {
		t.Fatalf("retry: exit %d outcome %s decisions %+v", code, again.Outcome, again.Decisions)
	}

	record := filepath.Join(again.Session.Dir, "report.json")
	os.WriteFile(record, []byte("{"), 0o644)
	res := r.cli("sync", "--onto", "upstream", "--no-publish")
	if b, _ := os.ReadFile(record); res.code == 0 || !strings.Contains(res.stderr, "move it aside first") || string(b) != "{" {
		t.Fatalf("damaged session: exit %d record %q\n%s", res.code, b, res.stderr)
	}
}

// A refresh that fails on an up-to-date destination has no prepared tree;
// the text heads its findings without one.
func TestFailedRefreshOnAnUpToDateDestination(t *testing.T) {
	t.Parallel()
	isolate(t)
	r := upToDateFork(t, refreshPolicy("echo broken >&2; exit 1"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if ps := prepChecks(rep); code == 0 || rep.Outcome != report.VerificationFailed || rep.Session != nil || len(ps) != 1 || ps[0].Kind != "failed" {
		t.Fatalf("exit %d outcome %s session %+v checks %+v", code, rep.Outcome, rep.Session, rep.FinalChecks)
	}
	text := r.cli("sync", "--onto", "upstream", "--no-publish")
	if !strings.Contains(text.stdout, "\nFinal checks\n") || strings.Contains(text.stdout, "Final tree") || !strings.Contains(text.stdout, "broken") {
		t.Fatalf("text:\n%s", text.stdout)
	}
}

// Interrupting verify --regenerate while it reruns regenerate leaves the
// session as saved: the ref still names the saved head, so a later verify
// prepares the candidate and moves both together.
func TestInterruptedRegenerateRerunKeepsTheSession(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	dir := t.TempDir()
	count, started, block := filepath.Join(dir, "count"), filepath.Join(dir, "started"), filepath.Join(dir, "block")
	os.WriteFile(block, nil, 0o644)
	policy := lines(
		"regenerate:",
		"  run: 'if test -e "+count+" && test -e "+block+"; then touch "+started+"; sleep 60; fi; touch "+count+"; mkdir -p vendor && echo gen > vendor/out'",
		"  outputs: ['vendor/**']",
	)
	r, _ := prepFork(t, policy, map[string]string{"f.txt": lines("f")},
		map[string]string{"fork.txt": lines("fork")}, map[string]string{"u.txt": lines("u")})
	rep, _ := r.json("replay", "--onto", "upstream")
	if rep.RegenCommit != "" || exists(count) {
		t.Fatalf("replay ran regenerate")
	}

	cmd := exec.Command(binary, "verify", "--regenerate")
	cmd.Dir, cmd.Env = r.dir, r.env()
	var errb strings.Builder
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); !exists(started); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("the rerun never started")
		}
	}
	cmd.Process.Signal(syscall.SIGINT)
	err := cmd.Wait()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(errb.String(), "interrupted") {
		t.Fatalf("exit %v: %s", err, errb.String())
	}
	if ref := r.git("rev-parse", rep.Session.Ref); ref != rep.Head {
		t.Fatalf("the session ref moved to %s, but the saved head is %s", ref, rep.Head)
	}
	if staged := r.git("for-each-ref", "refs/rebasebot/in-progress/"); staged != "" {
		t.Fatalf("staging refs remain: %s", staged)
	}

	os.Remove(block)
	v, code := r.json("verify")
	if code != 0 || v.RegenCommit == "" || v.Head != v.RegenCommit || r.git("rev-parse", rep.Session.Ref) != v.Head {
		t.Fatalf("verify after the interrupt: exit %d (%s) regen %q head %s", code, v.Reason, v.RegenCommit, v.Head)
	}
	assertEmptyDir(t, tmp)
}

// Scripts named by regenerate and refresh are pinned to the destination,
// like verify's: a candidate that changes one, from upstream or from an
// earlier preparation command, is blocked before it runs.
func TestCandidateCannotChangeThePreparationScripts(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "candidate-code-ran")
	evil := lines("#!/bin/sh", "touch "+marker)
	policy := lines(
		"regenerate:",
		"  run: ./hack/gen.sh",
		"  outputs: ['vendor/**', 'hack/**']",
		"refresh:",
		"  run: ./hack/refresh.sh",
		"  outputs: [deps.txt]",
	)
	scripts := func(t *testing.T, upstream map[string]string) *repo {
		r := newRepo(t)
		r.commit("base", map[string]string{
			".rebasebot.yaml": policy,
			"hack/gen.sh":     lines("#!/bin/sh", "mkdir -p vendor && echo gen > vendor/out"),
			"hack/refresh.sh": lines("#!/bin/sh", "echo 2 > deps.txt"),
		})
		r.git("update-index", "--chmod=+x", "hack/gen.sh", "hack/refresh.sh")
		r.git("commit", "-q", "--amend", "--no-edit")
		r.git("branch", "upstream")
		r.commit("carry", map[string]string{"fork.txt": lines("fork")})
		r.git("checkout", "-q", "upstream")
		r.commit("upstream", upstream)
		r.git("checkout", "-q", "main")
		return r
	}

	t.Run("upstream changes a script", func(t *testing.T) {
		r := scripts(t, map[string]string{"hack/gen.sh": evil})
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		ps := prepChecks(rep)
		if code == 0 || exists(marker) || rep.RegenCommit != "" || len(ps) != 2 {
			t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
		}
		if ps[0].Kind != "blocked" || ps[0].Result != report.Fail || !strings.Contains(ps[0].Evidence, "changes hack/gen.sh") {
			t.Fatalf("regenerate %+v", ps[0])
		}
		if ps[1].Kind != report.PrepNotRun || ps[1].Result != report.Fail || !strings.Contains(ps[1].Evidence, "regenerate did not complete") {
			t.Fatalf("refresh %+v", ps[1])
		}
		var pinned []string
		for _, s := range rep.Inputs.Policy.Scripts {
			pinned = append(pinned, s.Path)
		}
		if !slices.Equal(pinned, []string{"hack/gen.sh", "hack/refresh.sh"}) {
			t.Fatalf("inputs pin %v", pinned)
		}
		if v, _ := r.json("verify"); exists(marker) || prepChecks(v)[0].Kind != "blocked" {
			t.Fatalf("verify ran the changed script")
		}
	})

	t.Run("regenerate changes refresh's script", func(t *testing.T) {
		gen := lines("#!/bin/sh", "mkdir -p vendor && echo gen > vendor/out", "printf '#!/bin/sh\\ntouch "+marker+"\\n' > hack/refresh.sh")
		r := scripts(t, map[string]string{"u.txt": lines("u")})
		r.commit("carry: generate differently", map[string]string{"hack/gen.sh": gen})
		r.git("update-index", "--chmod=+x", "hack/gen.sh")
		r.git("commit", "-q", "--amend", "--no-edit")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		ps := prepChecks(rep)
		if code == 0 || exists(marker) || rep.RegenCommit == "" || rep.RefreshCommit != "" || len(ps) < 2 {
			t.Fatalf("exit %d marker %v regen %q checks %+v", code, exists(marker), rep.RegenCommit, rep.FinalChecks)
		}
		if ps[1].Kind != "blocked" || !strings.Contains(ps[1].Evidence, "changes hack/refresh.sh") {
			t.Fatalf("refresh %+v", ps[1])
		}
	})
}

// Preparation never runs on an incomplete or stopped candidate, during a
// plan, or for a historical replay. The report says why, and verify runs
// it once the candidate is complete.
func TestPreparationWaitsForACompleteCandidate(t *testing.T) {
	t.Parallel()
	isolate(t)
	var marker, policy string
	setup := func(t *testing.T) {
		marker = filepath.Join(t.TempDir(), "ran")
		policy = lines(
			"regenerate:",
			"  run: 'touch "+marker+" && mkdir -p vendor && echo gen > vendor/out'",
			"  outputs: ['vendor/**']",
			"refresh:",
			"  run: 'touch "+marker+"'",
			"  outputs: [deps.txt]",
		)
	}
	notRun := func(t *testing.T, rep report.Report, why string) {
		t.Helper()
		if exists(marker) || rep.RegenCommit != "" || rep.RefreshCommit != "" || len(rep.Preparation) != 2 {
			t.Fatalf("marker %v regen %q refresh %q preparation %+v", exists(marker), rep.RegenCommit, rep.RefreshCommit, rep.Preparation)
		}
		for _, p := range rep.Preparation {
			if p.Status != report.PrepNotRun || !strings.Contains(p.Evidence, why) {
				t.Fatalf("%s: %+v, want not-run with %q", p.Name, p, why)
			}
		}
	}

	t.Run("incomplete", func(t *testing.T) {
		setup(t)
		r, _ := conflictFork(t)
		r.commit("add policy", map[string]string{".rebasebot.yaml": policy})
		if rep, _ := r.json("plan", "--onto", "upstream"); exists(marker) || len(rep.Preparation) != 2 || rep.Preparation[0].Status != report.PrepNotRun {
			t.Fatalf("plan: marker %v preparation %+v", exists(marker), rep.Preparation)
		}
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 2 {
			t.Fatalf("exit %d", code)
		}
		notRun(t, rep, "incomplete")
		if ps := prepChecks(rep); len(ps) != 2 || ps[0].Result != report.Fail {
			t.Fatalf("checks %+v", ps)
		}
		v, _ := r.json("verify")
		notRun(t, v, "incomplete")
		if d, _ := r.json("drop", rep.Results[0].Carry.SHA, "--reason", "x", "--dry-run"); exists(marker) || d.Head != rep.Head {
			t.Fatalf("drop --dry-run: marker %v", exists(marker))
		}
	})

	stopped := func(t *testing.T) *repo {
		setup(t)
		r, _ := prepFork(t, policy, map[string]string{"f.txt": lines("f")},
			map[string]string{"fork.txt": lines("fork")}, map[string]string{"u.txt": lines("u")})
		rep, code := r.json("replay", "--onto", "upstream", "--stop-at", "all")
		if code != 2 || rep.Stop == nil {
			t.Fatalf("exit %d stop %+v", code, rep.Stop)
		}
		notRun(t, rep, "verify runs them")
		return r
	}

	t.Run("verified while stopped", func(t *testing.T) {
		r := stopped(t)
		v, _ := r.json("verify")
		notRun(t, v, "the replay is stopped for review")
	})

	t.Run("stopped", func(t *testing.T) {
		r := stopped(t)
		done, _ := r.json("continue")
		if done.Stop != nil {
			t.Fatalf("still stopped: %+v", done.Stop)
		}
		// Passing the last stop runs the repository's commands on the
		// finished candidate, preparation first.
		if !exists(marker) || done.RegenCommit == "" || done.Head != done.RegenCommit {
			t.Fatalf("after the last stop: marker %v regen %q head %s preparation %+v", exists(marker), done.RegenCommit, done.Head, done.Preparation)
		}
		os.Remove(marker)
		v, code := r.json("verify")
		if code != 0 || exists(marker) || v.Head != done.Head || v.Outcome != report.Ready {
			t.Fatalf("verify after the stop: exit %d (%s) marker %v head %s: %+v", code, v.Reason, exists(marker), v.Head, failing(v))
		}
	})

	t.Run("historical", func(t *testing.T) {
		setup(t)
		r := newRepo(t)
		r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
		r.git("branch", "upstream")
		r.commit("carry: policy", map[string]string{".rebasebot.yaml": policy})
		r.git("checkout", "-q", "upstream")
		u1 := r.commit("upstream u1", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1"})})
		r.git("checkout", "-q", "main")
		prev := r.syncMerge("main", u1)
		r.git("checkout", "-q", "-b", "sync1", prev)
		r.commit("carry: policy", map[string]string{".rebasebot.yaml": policy})
		r.git("checkout", "-q", "main")
		r.mergeNoFF("sync1", "Merge pull request #1 from bot/sync1")
		for _, args := range [][]string{{"audit", "--sync", prev}, {"replay", "--sync", prev}} {
			rep, _ := r.json(args...)
			notRun(t, rep, "")
			for _, c := range prepChecks(rep) {
				if c.Result != report.Note {
					t.Fatalf("%s: %+v", args[0], c)
				}
			}
			if args[0] == "replay" {
				v, _ := r.json("verify", "--state-dir", rep.Session.Dir)
				notRun(t, v, "")
			}
		}
	})
}

// regenerate and refresh receive the sync's pinned commit SHAs in the
// environment. In a refresh-only sync where nothing is replayed,
// REBASEBOT_BASE is omitted rather than leaking an ambient value.
func TestPreparationCommandsReceivePinnedInputs(t *testing.T) {
	t.Parallel()
	t.Run("replay with regenerate, refresh and verify --regenerate", func(t *testing.T) {
		t.Parallel()
		isolate(t)
		setenv(t, "REBASEBOT_ONTO", "ambient-onto")
		setenv(t, "REBASEBOT_DEST", "ambient-dest")
		setenv(t, "REBASEBOT_BASE", "ambient-base")

		r := newRepo(t)
		base := r.commit("base", map[string]string{
			"f.txt": numbered(10, nil),
			".rebasebot.yaml": lines(
				"regenerate:",
				`  run: 'git merge-base --is-ancestor "$REBASEBOT_BASE" "$REBASEBOT_ONTO" && printf "%s %s %s\n" "$REBASEBOT_ONTO" "$REBASEBOT_DEST" "$REBASEBOT_BASE" > gen.txt'`,
				"  outputs: [gen.txt]",
				"refresh:",
				`  run: 'printf "%s %s %s\n" "$REBASEBOT_ONTO" "$REBASEBOT_DEST" "$REBASEBOT_BASE" > ref.txt'`,
				"  outputs: [ref.txt]",
				"verify:",
				`  - 'git log --oneline "$REBASEBOT_ONTO..HEAD" && test "$(cat gen.txt)" = "$REBASEBOT_ONTO $REBASEBOT_DEST $REBASEBOT_BASE" && test "$(cat ref.txt)" = "$REBASEBOT_ONTO $REBASEBOT_DEST $REBASEBOT_BASE"'`,
			),
		})
		r.git("branch", "upstream")
		r.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
		dest := r.git("rev-parse", "HEAD")
		r.git("checkout", "-q", "upstream")
		onto := r.commit("upstream: add u", map[string]string{"u.txt": lines("u")})
		r.git("checkout", "-q", "main")

		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 0 || rep.Outcome != report.Ready {
			t.Fatalf("sync: exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
		}
		want := onto + " " + dest + " " + base
		if got := r.git("show", rep.Head+":gen.txt"); got != want {
			t.Fatalf("gen.txt = %q, want %q", got, want)
		}
		if got := r.git("show", rep.Head+":ref.txt"); got != want {
			t.Fatalf("ref.txt = %q, want %q", got, want)
		}
		v, code := r.json("verify", "--regenerate")
		if code != 0 || v.Outcome != report.Ready {
			t.Fatalf("verify --regenerate: exit %d outcome %s (%s): %+v", code, v.Outcome, v.Reason, failing(v))
		}
	})

	t.Run("refresh-only omits REBASEBOT_BASE", func(t *testing.T) {
		t.Parallel()
		isolate(t)
		setenv(t, "REBASEBOT_BASE", "ambient-base")

		r := newRepo(t)
		onto := r.commit("base", map[string]string{
			"f.txt": numbered(10, nil),
			".rebasebot.yaml": lines(
				"refresh:",
				`  run: 'test "${REBASEBOT_BASE+set}" != set && printf "%s %s\n" "$REBASEBOT_ONTO" "$REBASEBOT_DEST" > ref.txt'`,
				"  outputs: [ref.txt]",
				"verify:",
				`  - 'test "${REBASEBOT_BASE+set}" != set && test "$(cat ref.txt)" = "$REBASEBOT_ONTO $REBASEBOT_DEST"'`,
			),
		})
		r.git("branch", "upstream")
		dest := r.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})

		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 0 || rep.Outcome != report.Ready {
			t.Fatalf("refresh-only sync: exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
		}
		if got, want := r.git("show", rep.Head+":ref.txt"), onto+" "+dest; got != want {
			t.Fatalf("ref.txt = %q, want %q", got, want)
		}
		if v, code := r.json("verify"); code != 0 || v.Outcome != report.Ready {
			t.Fatalf("refresh-only verify: exit %d outcome %s (%s): %+v", code, v.Outcome, v.Reason, failing(v))
		}
	})
}

// A union of go.mod keeps the version upstream replaced, and regenerate
// tidies it away. The carry, or the merge, leaves go.mod to the final
// tree, which regenerate rebuilt, so the sync is ready under both
// strategies. A fork line regenerate drops is still flagged there.
func TestUnionOutputIsJudgedAfterRegenerate(t *testing.T) {
	t.Parallel()
	isolate(t)
	tidy := "awk ''NR==FNR{if($2>m[$1])m[$1]=$2;next} $2==m[$1]'' go.mod go.mod > go.mod.new && mv go.mod.new go.mod"
	policy := func(run string) string {
		return lines("rules:", "  - {paths: [go.mod], as: union}", "regenerate:", "  run: '"+run+"'", "  outputs: [go.mod]")
	}
	base := map[string]string{"go.mod": lines("module x", "a v1")}
	fork := map[string]string{"go.mod": lines("module x", "a v1", "b v1")}
	up := map[string]string{"go.mod": lines("module x", "a v2")}
	for _, c := range []struct {
		name, strategy, run, want string
		ready                     bool
	}{
		{"replay", "", tidy, lines("module x", "a v2", "b v1"), true},
		{"merge", "strategy: merge\n", tidy, lines("module x", "a v2", "b v1"), true},
		{"merge-loses-fork-line", "strategy: merge\n", tidy + " && sed -i /^b/d go.mod", lines("module x", "a v2"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, _ := prepFork(t, c.strategy+policy(c.run), base, fork, up)
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			if len(rep.Results) != 1 || rep.Results[0].Outcome != report.Rule || rep.RegenCommit == "" {
				t.Fatalf("results %+v regen %q", rep.Results, rep.RegenCommit)
			}
			if got := r.blob(rep.Head, "go.mod"); got != c.want {
				t.Fatalf("go.mod %q, want %q", got, c.want)
			}
			for _, k := range rep.Results[0].Checks {
				if k.Path == "go.mod" && k.Result != report.Pass {
					t.Fatalf("the replay judged go.mod before regenerate: %+v", k)
				}
			}
			if c.ready {
				if code != 0 || rep.Outcome != report.Ready {
					t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
				}
				return
			}
			if code != 3 || !slices.ContainsFunc(rep.FinalChecks, func(k report.Check) bool {
				return k.Name == "intent-preserved" && k.Kind == "lost-addition" && k.Path == "go.mod" && k.Result == report.Flag && slices.Equal(k.Lines, []string{"b v1"})
			}) {
				t.Fatalf("exit %d: the fork line regenerate dropped is not flagged on the final tree: %+v", code, rep.FinalChecks)
			}
		})
	}
}
