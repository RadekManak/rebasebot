package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// An edited session record is not trusted: verify refuses it whether or
// not the editor also rewrote the checksum.
func TestVerifyRefusesAnEditedSession(t *testing.T) {
	r, _ := conflictingFork(t, nil)
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 {
		t.Fatalf("sync exit %d (%s), want 2", code, rep.Reason)
	}
	path := filepath.Join(rep.Session.Dir, "report.json")
	rep.Head, rep.Outcome = "", report.Ready
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	got, code := r.json("verify")
	if code != 1 || got.Outcome != report.Error || !strings.Contains(got.Reason, "checksum") {
		t.Fatalf("edited record: exit %d outcome %s (%s), want a checksum error", code, got.Outcome, got.Reason)
	}

	sum := sha256.Sum256(b)
	if err := os.WriteFile(path+".sha256", []byte(hex.EncodeToString(sum[:])+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, code = r.json("verify")
	if code != 1 || got.Outcome != report.Error || !strings.Contains(got.Reason, "no saved head") {
		t.Fatalf("edited record with its checksum: exit %d outcome %s (%s), want an error", code, got.Outcome, got.Reason)
	}
}

// Two different syncs from one HEAD leave report and verify no session
// to prefer. They refuse and print each exact, runnable choice.
func TestAmbiguousSessionsAreRefused(t *testing.T) {
	r, _ := conflictingFork(t, nil)
	first, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: fix x", map[string]string{"x": lines("fixed upstream")})
	r.git("checkout", "-q", "main")
	second, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if first.Session.ID == second.Session.ID {
		t.Fatal("different upstreams share a session")
	}
	// A lone session needs no --state-dir; once another exists, every
	// follow-up names its own session.
	for _, c := range []struct {
		rep  report.Report
		want string
	}{{first, ""}, {second, " --state-dir " + second.Session.Dir}} {
		got := map[string]bool{}
		for _, a := range c.rep.NextActions {
			got[a.Command] = true
		}
		for _, cmd := range []string{"rebasebot report", "rebasebot verify"} {
			if !got[cmd+c.want] {
				t.Fatalf("session %s: actions %v lack %q", c.rep.Session.ID, c.rep.NextActions, cmd+c.want)
			}
		}
	}
	for _, cmd := range []string{"report", "verify"} {
		got, code := r.json(cmd)
		if code != 1 || got.Outcome != report.Error || len(got.NextActions) != 2 {
			t.Fatalf("%s: exit %d outcome %s actions %v, want a refusal with two choices", cmd, code, got.Outcome, got.NextActions)
		}
		ids := map[string]bool{}
		for _, a := range got.NextActions {
			res := r.sh(a.Command + " --json")
			var picked report.Report
			if err := json.Unmarshal([]byte(res.stdout), &picked); err != nil || res.code > 3 || picked.Session == nil {
				t.Fatalf("%s: choice %q: exit %d %v\n%s", cmd, a.Command, res.code, err, res.stderr)
			}
			ids[picked.Session.ID] = true
		}
		if !ids[first.Session.ID] || !ids[second.Session.ID] {
			t.Fatalf("%s: choices %v reach sessions %v", cmd, got.NextActions, ids)
		}
	}
}

// Repeating a sync with the same inputs reuses its session, so report
// still has one session to show.
func TestRepeatedSyncKeepsItsSession(t *testing.T) {
	r, _ := conflictingFork(t, nil)
	first, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.tick++
	again, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if again.Session.ID != first.Session.ID || again.Head != first.Head {
		t.Fatalf("repeat moved the session %s→%s head %s→%s", first.Session.ID, again.Session.ID, first.Head, again.Head)
	}
	got, code := r.json("report")
	if code != 0 || got.Session.ID != first.Session.ID {
		t.Fatalf("report exit %d session %v, want %s", code, got.Session, first.Session.ID)
	}
}

// Concurrent saves of one session each use their own temporary file, so
// none fails and the record stays whole.
func TestConcurrentVerifiesKeepTheRecordWhole(t *testing.T) {
	r, _ := conflictingFork(t, nil)
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = r.cli("verify", "--json").code
		}()
	}
	wg.Wait()
	for i, c := range codes {
		if c != 2 {
			t.Fatalf("verify %d exit %d, want 2", i, c)
		}
	}
	got, code := r.json("report")
	if code != 0 || got.Session.ID != rep.Session.ID {
		t.Fatalf("report after concurrent saves: exit %d (%s)", code, got.Reason)
	}
	left, _ := filepath.Glob(filepath.Join(rep.Session.Dir, "*.tmp"))
	if len(left) > 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// Suggested commands quote paths, so each runs as printed even for a
// path with a tab and a newline.
func TestSuggestedCommandsQuotePaths(t *testing.T) {
	odd := "odd\tfile\nname"
	r := newRepo(t)
	r.commit("base", map[string]string{odd: lines("base")})
	r.git("branch", "upstream")
	r.commit("carry: edit", map[string]string{odd: lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: edit", map[string]string{odd: lines("upstream")})
	r.git("checkout", "-q", "main")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 {
		t.Fatalf("sync exit %d (%s), want 2", code, rep.Reason)
	}
	ran := 0
	for _, a := range rep.NextActions {
		if !strings.HasPrefix(a.Command, "git show") && !strings.HasPrefix(a.Command, "rebasebot report") {
			continue
		}
		res := r.sh(a.Command)
		if res.code != 0 {
			t.Fatalf("%q: exit %d\n%s", a.Command, res.code, res.stderr)
		}
		if strings.HasPrefix(a.Command, "git show") && !strings.Contains(res.stdout, "<<<<<<<") {
			t.Fatalf("%q shows no conflict:\n%s", a.Command, res.stdout)
		}
		ran++
	}
	if ran != 2 {
		t.Fatalf("ran %d of the git show and report suggestions in %v", ran, rep.NextActions)
	}
}

// sh runs a suggested command line the way a user would paste it, with
// this build of rebasebot first on PATH.
func (r *repo) sh(line string) result {
	r.t.Helper()
	cmd := exec.Command("sh", "-c", line)
	cmd.Dir = r.dir
	cmd.Env = append(r.env(), "PATH="+filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return result{out.String(), errb.String(), code}
}

// A repository path with glob characters still finds its session.
func TestSessionsFoundUnderAPatternLikePath(t *testing.T) {
	r := &repo{t: t, dir: filepath.Join(t.TempDir(), "[demo] fork*"), home: t.TempDir()}
	if err := os.Mkdir(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("init", "-q", "-b", "main")
	r.commit("base", map[string]string{"x": lines("hi")})
	r.git("branch", "upstream")
	r.commit("carry", map[string]string{"f": lines("hello")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"u": lines("upstream")})
	r.git("checkout", "-q", "main")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Session == nil {
		t.Fatalf("sync exit %d (%s)", code, rep.Reason)
	}
	for _, cmd := range []string{"report", "verify"} {
		got, code := r.json(cmd)
		if code != 0 || got.Session == nil || got.Session.ID != rep.Session.ID {
			t.Fatalf("%s: exit %d outcome %s (%s)", cmd, code, got.Outcome, got.Reason)
		}
	}
}

// Follow the exact commands shown to a maintainer who has two syncs
// from the same destination. The second choice must survive each step.
func TestSuggestedCommandsKeepTheChosenSession(t *testing.T) {
	r, carry := conflictingFork(t, nil)
	first, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.git("checkout", "-q", "upstream")
	r.commit("another upstream edit", map[string]string{"x": lines("next upstream")})
	r.git("checkout", "-q", "main")
	second, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	follow := func(rep report.Report, verb string) report.Report {
		t.Helper()
		for _, action := range rep.NextActions {
			if !strings.HasPrefix(action.Command, "rebasebot "+verb) {
				continue
			}
			out := r.sh(action.Command + " --json")
			var chosen report.Report
			if err := json.Unmarshal([]byte(out.stdout), &chosen); err != nil || out.code != 0 || chosen.Session == nil || chosen.Session.ID != second.Session.ID {
				t.Fatalf("command %q did not choose session %s: %v, %s", action.Command, second.Session.ID, err, out.stderr)
			}
			return chosen
		}
		t.Fatalf("no %s in %v", verb, rep.NextActions)
		return report.Report{}
	}
	opened := follow(second, "next")
	if opened.Repair == nil || opened.Repair.Carry != carry {
		t.Fatalf("opened %+v", opened.Repair)
	}
	status := follow(opened, "status")
	follow(status, "drop")
	other, _ := r.json("report", "--state-dir", first.Session.Dir)
	if other.Repair != nil || len(other.Decisions) != 0 {
		t.Fatal("following the suggestions changed the other session")
	}
}
