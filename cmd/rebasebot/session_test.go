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
	t.Parallel()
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

// Two different syncs from one HEAD leave a fresh worktree no session
// to prefer. report and verify there refuse and print each exact,
// runnable choice. The worktree that ran the syncs is bound to the last
// one, and a command there on the other session names it.
func TestAmbiguousSessionsAreRefused(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	first, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: fix x", map[string]string{"x": lines("fixed upstream")})
	r.git("checkout", "-q", "main")
	second, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if first.Session.ID == second.Session.ID {
		t.Fatal("different upstreams share a session")
	}
	// The bound session needs no --state-dir; another session's
	// follow-ups name it.
	bound, _ := r.json("report")
	if bound.Session == nil || bound.Session.ID != second.Session.ID {
		t.Fatalf("report in the bound worktree: session %v (%s), want %s", bound.Session, bound.Reason, second.Session.ID)
	}
	other, _ := r.json("report", "--state-dir", first.Session.Dir)
	for _, c := range []struct {
		rep  report.Report
		cmds []string
		want string
	}{
		{first, []string{"rebasebot report", "rebasebot verify"}, ""},
		{second, []string{"rebasebot report", "rebasebot verify"}, ""},
		{bound, []string{"rebasebot verify"}, ""},
		{other, []string{"rebasebot verify"}, " --state-dir " + first.Session.Dir},
	} {
		if !hasCommands(c.rep.NextActions, c.cmds, c.want) {
			t.Fatalf("session %s: actions %v lack %q with %q", c.rep.Session.ID, c.rep.NextActions, c.cmds, c.want)
		}
	}

	w := r.worktree()
	for _, cmd := range []string{"report", "verify"} {
		got, code := w.json(cmd)
		if code != 1 || got.Outcome != report.Error || len(got.NextActions) != 2 {
			t.Fatalf("%s: exit %d outcome %s actions %v, want a refusal with two choices", cmd, code, got.Outcome, got.NextActions)
		}
		ids := map[string]bool{}
		for _, a := range got.NextActions {
			res := w.sh(a.Command + " --json")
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

// hasCommands reports whether as holds each of cmds followed by suffix
// exactly, and no rebasebot command in as names a --state-dir that
// suffix does not.
func hasCommands(as []report.Action, cmds []string, suffix string) bool {
	got := map[string]bool{}
	for _, a := range as {
		got[a.Command] = true
		if suffix == "" && strings.HasPrefix(a.Command, "rebasebot ") && strings.Contains(a.Command, " --state-dir ") {
			return false
		}
	}
	for _, c := range cmds {
		if !got[c+suffix] {
			return false
		}
	}
	return true
}

// worktree adds a linked worktree of r at its HEAD, detached, and
// returns it as a repo sharing r's git directory and sessions.
func (r *repo) worktree() *repo {
	r.t.Helper()
	dir := filepath.Join(r.t.TempDir(), "wt")
	r.git("worktree", "add", "-q", "--detach", dir, "HEAD")
	return &repo{t: r.t, dir: dir, home: r.home, tick: r.tick}
}

// Two linked worktrees sharing one git directory each work on the
// session they synced without --state-dir, and their follow-ups name
// none. A third, unbound worktree at the same destination has no
// session to prefer and lists both.
func TestWorktreesKeepTheirOwnSessions(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	a := r.worktree()
	b := r.worktree()
	first, _ := a.json("sync", "--onto", "upstream", "--no-publish")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: fix x", map[string]string{"x": lines("fixed upstream")})
	r.git("checkout", "-q", "main")
	second, _ := b.json("sync", "--onto", "upstream", "--no-publish")
	if first.Session.ID == second.Session.ID {
		t.Fatal("different upstreams share a session")
	}
	for _, c := range []struct {
		w    *repo
		want string
	}{{a, first.Session.ID}, {b, second.Session.ID}} {
		for _, cmd := range []string{"status", "report", "verify"} {
			got, code := c.w.json(cmd)
			if code > 3 || got.Session == nil || got.Session.ID != c.want {
				t.Fatalf("%s in %s: exit %d session %v (%s), want %s", cmd, c.w.dir, code, got.Session, got.Reason, c.want)
			}
			if !hasCommands(got.NextActions, nil, "") || len(got.NextActions) == 0 {
				t.Fatalf("%s in %s: actions %v name a --state-dir", cmd, c.w.dir, got.NextActions)
			}
		}
	}

	// Explicitly choosing the other session keeps its follow-ups on it.
	got, _ := a.json("report", "--state-dir", second.Session.Dir)
	if got.Session.ID != second.Session.ID || !hasCommands(got.NextActions, []string{"rebasebot verify"}, " --state-dir "+second.Session.Dir) {
		t.Fatalf("report --state-dir in a bound worktree: session %s actions %v", got.Session.ID, got.NextActions)
	}

	fresh := r.worktree()
	reason, actions := failure(t, fresh.cli("report", "--json"))
	if !strings.Contains(reason, "2 saved sessions match") || len(actions) != 2 ||
		!hasAction(actions, "rebasebot report --state-dir "+first.Session.Dir) || !hasAction(actions, "rebasebot report --state-dir "+second.Session.Dir) {
		t.Fatalf("unbound worktree: %s %v", reason, actions)
	}
}

// A worktree bound to a session that is gone, or holding a pointer that
// names no session, falls back as if it were unbound.
func TestStaleSessionBindingFallsBack(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	first, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: fix x", map[string]string{"x": lines("fixed upstream")})
	r.git("checkout", "-q", "main")
	second, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: fix x again", map[string]string{"x": lines("fixed upstream again")})
	r.git("checkout", "-q", "main")
	third, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	pointer := filepath.Join(r.git("rev-parse", "--path-format=absolute", "--git-dir"), "rebasebot-session")
	if got := strings.TrimSpace(r.read(pointer)); got != third.Session.ID {
		t.Fatalf("pointer holds %q, want %s", got, third.Session.ID)
	}
	if err := os.RemoveAll(third.Session.Dir); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{third.Session.ID + "\n", "not a session\n", ""} {
		r.write(pointer, content)
		reason, actions := failure(t, r.cli("report", "--json"))
		if !strings.Contains(reason, "2 saved sessions match") || len(actions) != 2 {
			t.Fatalf("pointer %q: %s %v", content, reason, actions)
		}
	}
	if err := os.RemoveAll(second.Session.Dir); err != nil {
		t.Fatal(err)
	}
	r.write(pointer, third.Session.ID+"\n")
	if got, code := r.json("report"); code > 3 || got.Session == nil || got.Session.ID != first.Session.ID {
		t.Fatalf("report with one session left: exit %d session %v (%s)", code, got.Session, got.Reason)
	}
}

// Repeating a sync with the same inputs reuses its session, so report
// still has one session to show.
func TestRepeatedSyncKeepsItsSession(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

	text := r.cli("sync", "--onto", "upstream", "--no-publish").stdout
	if strings.Contains(text, "file\nname") || !strings.Contains(text, `conflict: odd	file\nname`) || !strings.Contains(text, `:odd\tfile\nname'`) {
		t.Fatalf("the file name breaks a line of the report, or is not there:\n%s", text)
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
	t.Parallel()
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
	t.Parallel()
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
