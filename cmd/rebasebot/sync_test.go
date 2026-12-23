package main

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// firstRun builds a fork with no previous sync: three clean carries on a
// base that upstream has since changed elsewhere.
func firstRun(t *testing.T) (*repo, string, []string) {
	r := newRepo(t)
	r.commit("base", map[string]string{"f.txt": numbered(20, nil), "g.txt": lines("x")})
	r.git("branch", "upstream")
	carries := []string{
		r.commit("carry: add fork file", map[string]string{"fork.txt": lines("fork")}),
		r.commit("carry: extend g", map[string]string{"g.txt": lines("x", "y")}),
		r.commit("carry: edit f line 18", map[string]string{"f.txt": numbered(20, map[int]string{18: "fork 18"})}),
	}
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: edit f line 2", map[string]string{"f.txt": numbered(20, map[int]string{2: "up 2"})})
	up := r.commit("upstream: add u", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "main")
	return r, up, carries
}

func TestSyncFirstRunReplaysCleanCarries(t *testing.T) {
	t.Parallel()
	r, up, carries := firstRun(t)
	dest := r.git("rev-parse", "HEAD")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s), want ready", code, rep.Outcome, rep.Reason)
	}
	if rep.Version != 1 || rep.Plan.SourceNew != up || rep.Plan.DestTip != dest {
		t.Fatalf("plan pins %s onto %s, want %s onto %s", rep.Plan.DestTip, rep.Plan.SourceNew, dest, up)
	}
	for i, c := range carries {
		res := rep.Results[i]
		if res.Carry.SHA != c || res.Outcome != report.Clean || res.ReplayedSHA == "" {
			t.Fatalf("result %d = %+v, want clean replay of %s", i, res, c)
		}
		if w := report.Worst(res.Checks); w != report.Pass {
			t.Fatalf("result %d checks %+v", i, res.Checks)
		}
	}
	// The chain is a synthetic merge with upstream's tree, then the carries.
	merge := r.git("rev-parse", rep.Head+"~3")
	if merge != rep.SyncMerge || r.git("rev-parse", merge+"^1") != dest || r.git("rev-parse", merge+"^2") != up {
		t.Fatalf("synthetic merge %s has wrong parents", merge)
	}
	if r.git("rev-parse", merge+"^{tree}") != r.git("rev-parse", up+"^{tree}") {
		t.Fatalf("synthetic merge tree differs from upstream")
	}
	if got := r.git("show", rep.Head+":f.txt"); got != strings.TrimSpace(numbered(20, map[int]string{2: "up 2", 18: "fork 18"})) {
		t.Fatalf("final f.txt =\n%s", got)
	}
	if r.git("rev-parse", "HEAD") != dest || r.git("status", "--porcelain") != "" {
		t.Fatalf("sync moved the checkout")
	}
	if r.git("rev-parse", rep.Session.Ref) != rep.Head {
		t.Fatalf("session ref does not keep the head")
	}
	if _, err := os.Stat(filepath.Join(rep.Session.Dir, "report.json")); err != nil {
		t.Fatalf("no saved session: %v", err)
	}

	text := r.cli("sync", "--onto", "upstream", "--no-publish")
	for _, want := range []string{"main (" + dest[:7] + ") → onto upstream (" + up[:7] + ")  [3 carries, oldest → newest: 3 clean]", "Outcome: ready", "Nothing pushed", "rebasebot report"} {
		if !strings.Contains(text.stdout, want) {
			t.Errorf("text output lacks %q:\n%s", want, text.stdout)
		}
	}
	for _, done := range []string{"rebasebot next", "rebasebot continue", "rebasebot resume"} {
		if strings.Contains(text.stdout, done) {
			t.Errorf("a finished sync suggests %q:\n%s", done, text.stdout)
		}
	}
	// A finished local sync says how to publish it and how to apply it,
	// each command alone on its line.
	for _, want := range []string{"\n    rebasebot publish --to <remote>/rebase-main\n", "\n    git merge --ff-only " + rep.Session.Ref + "\n"} {
		if !strings.Contains(text.stdout, want) {
			t.Errorf("text output lacks %q:\n%s", want, text.stdout)
		}
	}
}

func TestSyncIsDeterministicAcrossClones(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	a, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	b, _ := r.json("sync", "--onto", "upstream", "--no-publish")

	clone := &repo{t: t, dir: t.TempDir(), home: r.home}
	clone.git("clone", "-q", "--no-local", r.dir, ".")
	clone.git("branch", "upstream", "origin/upstream")
	clone.tick = r.tick + 100 // a later wall clock must not change commits
	c, _ := clone.json("sync", "--onto", "upstream", "--no-publish")

	if a.Head != b.Head || a.Head != c.Head || a.Head == "" {
		t.Fatalf("heads differ: %s %s %s", a.Head, b.Head, c.Head)
	}
}

func TestSyncWithoutNoPublishRefusesAndChangesNothing(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	res := r.cli("sync", "--onto", "upstream")
	if res.code != 1 || !strings.Contains(res.stderr, "--no-publish") {
		t.Fatalf("exit %d stderr %q", res.code, res.stderr)
	}
	if out := r.git("for-each-ref", "refs/rebasebot"); out != "" {
		t.Fatalf("refused sync wrote refs: %s", out)
	}
	rep, code := r.json("sync", "--onto", "upstream")
	if code != 1 || rep.Outcome != report.Error {
		t.Fatalf("json error report: exit %d outcome %s", code, rep.Outcome)
	}
}

func TestSyncUpToDate(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	rep, code := r.json("sync", "--onto", "main~1", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.UpToDate {
		t.Fatalf("exit %d outcome %s", code, rep.Outcome)
	}
}

// conflictFork has carry A conflicting with upstream on f.txt line 5,
// carry B editing f.txt line 15 after it, and an unrelated carry C.
func conflictFork(t *testing.T) (*repo, [3]string) {
	r := newRepo(t)
	r.commit("base", map[string]string{"f.txt": numbered(20, nil)})
	r.git("branch", "upstream")
	a := r.commit("carry A", map[string]string{"f.txt": numbered(20, map[int]string{5: "fork 5"})})
	b := r.commit("carry B", map[string]string{"f.txt": numbered(20, map[int]string{5: "fork 5", 15: "fork 15"})})
	c := r.commit("carry C", map[string]string{"other.txt": lines("other")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream edits line 5", map[string]string{"f.txt": numbered(20, map[int]string{5: "up 5"})})
	r.git("checkout", "-q", "main")
	return r, [3]string{a, b, c}
}

func TestSyncReplaysPastConflictsAndRecordsDependencies(t *testing.T) {
	t.Parallel()
	r, c := conflictFork(t)
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish")
	if code != 0 || rep.Outcome != report.NeedsResolver {
		t.Fatalf("exit %d outcome %s, want 0 and needs-resolver", code, rep.Outcome)
	}
	a := resultFor(t, rep, c[0])
	if a.Outcome != report.Pending || len(a.Conflicts) != 1 || a.Conflicts[0].Path != "f.txt" || a.ReplayedSHA == "" {
		t.Fatalf("carry A = %+v", a)
	}
	if !strings.Contains(r.git("show", a.ReplayedSHA+":f.txt"), "<<<<<<<") {
		t.Fatalf("pending commit has no markers")
	}
	if fails := checksNamed(a.Checks, "no-new-markers"); len(fails) == 0 || fails[0].Result != report.Fail {
		t.Fatalf("marker check on A = %+v", a.Checks)
	}
	b := resultFor(t, rep, c[1])
	if !slices.Equal(b.BlockedBy, []string{c[0]}) {
		t.Fatalf("carry B blocked_by %v, want [%s]", b.BlockedBy, c[0])
	}
	cc := resultFor(t, rep, c[2])
	if cc.Outcome != report.Clean || len(cc.BlockedBy) != 0 || report.Worst(cc.Checks) != report.Pass {
		t.Fatalf("carry C = %+v", cc)
	}
	if fin := checksNamed(rep.FinalChecks, "no-new-markers"); len(fin) == 0 || fin[0].Result != report.Fail {
		t.Fatalf("final marker check = %+v", rep.FinalChecks)
	}

	if _, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 2 {
		t.Fatalf("--exit-code gave %d, want 2", code)
	}
	if _, code := r.json("replay", "--onto", "upstream"); code != 2 {
		t.Fatalf("replay gave %d, want 2", code)
	}
	text := r.cli("sync", "--onto", "upstream", "--no-publish")
	for _, want := range []string{"Pending " + c[0][:7], "conflict in f.txt", "  1/3 ! " + c[0][:7] + " carry A  [conflict: f.txt]\n", "Outcome: needs-resolver", "git show " + a.ReplayedSHA[:12] + ":f.txt"} {
		if !strings.Contains(text.stdout, want) {
			t.Errorf("text lacks %q:\n%s", want, text.stdout)
		}
	}
}

func TestReportAndVerifyReadTheSavedSession(t *testing.T) {
	t.Parallel()
	r, _ := conflictFork(t)
	synced, _ := r.json("sync", "--onto", "upstream", "--no-publish")

	saved, code := r.json("report")
	if code != 0 || saved.Head != synced.Head || saved.Outcome != synced.Outcome {
		t.Fatalf("report: exit %d head %s outcome %s", code, saved.Head, saved.Outcome)
	}
	verified, code := r.json("verify")
	if code != 2 || verified.Outcome != report.NeedsResolver || len(verified.Results) != len(synced.Results) {
		t.Fatalf("verify: exit %d outcome %s", code, verified.Outcome)
	}
	if !reflect.DeepEqual(verified.Results, synced.Results) || !reflect.DeepEqual(verified.FinalChecks, synced.FinalChecks) {
		t.Fatalf("verify from the saved commits disagrees with sync")
	}

	r.git("update-ref", synced.Session.Ref, "HEAD")
	if res := r.cli("verify"); res.code != 1 || !strings.Contains(res.stderr, "no longer points") {
		t.Fatalf("verify after moving the session ref: exit %d %s", res.code, res.stderr)
	}
}

func TestEmptyCarryNamesTheUpstreamCommit(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"f.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	carry := r.commit("fix line 3", map[string]string{"f.txt": numbered(10, map[int]string{3: "fixed"})})
	r.git("checkout", "-q", "upstream")
	fix := r.commit("upstream: same fix", map[string]string{"f.txt": numbered(10, map[int]string{3: "fixed"})})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 0 || res.Outcome != report.Empty || res.ReplayedSHA != "" || !strings.Contains(res.Evidence, fix) {
		t.Fatalf("exit %d result %+v", code, res)
	}
	if e := checksNamed(res.Checks, "empty-replay"); len(e) != 1 || e[0].Result != report.Pass {
		t.Fatalf("empty check %+v", res.Checks)
	}
}

// Every verify command in the policy is a check in the report, and one
// that fails blocks readiness.
func TestPolicyFileIsNeverSilentlyIgnored(t *testing.T) {
	t.Parallel()
	isolate(t)
	r, _, _ := firstRun(t)
	r.commit("add policy", map[string]string{".rebasebot.yaml": lines("verify:", "  - make test")})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d outcome %s", code, rep.Outcome)
	}
	if cs := repoChecks(rep); len(cs) != 1 || cs[0].Command != "make test" || cs[0].Result != report.Fail || cs[0].Kind != "failed" {
		t.Fatalf("final checks %+v", rep.FinalChecks)
	}
}

// Polling again after a sync landed is up to date: no refs appear or move,
// and every saved session file stays the same. The first poll adds only the
// mark that keeps publish from taking the session that landed, and the next
// one changes nothing.
func TestPollAfterLandingChangesNothing(t *testing.T) {
	t.Parallel()
	r, _, _ := firstRun(t)
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 {
		t.Fatalf("sync exit %d (%s)", code, rep.Reason)
	}
	r.mergeNoFF(rep.Head, "land sync")
	mark := filepath.Join(rep.Session.Dir, "set-aside")
	state := func() map[string]string {
		files := map[string]string{"refs": r.git("for-each-ref", "--format=%(objectname) %(refname)")}
		filepath.WalkDir(filepath.Join(r.dir, ".git", "rebasebot"), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			files[p] = string(b)
			return err
		})
		return files
	}
	want := state()
	for i := range 2 {
		r.tick++
		again, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 0 || again.Outcome != report.UpToDate || again.Head != "" || again.Session != nil {
			t.Fatalf("poll after landing: exit %d outcome %s head %q session %v", code, again.Outcome, again.Head, again.Session)
		}
		got := state()
		if i == 0 {
			if _, was := want[mark]; was || got[mark] == "" {
				t.Fatalf("the mark was there before (%t) or the poll left none: %q", was, got[mark])
			}
			want[mark] = got[mark]
		}
		if !maps.Equal(got, want) {
			t.Fatalf("poll %d changed refs or saved state:\nbefore:\n%v\nafter:\n%v", i+1, want, got)
		}
	}
}
