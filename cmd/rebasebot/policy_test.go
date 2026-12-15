package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// policyFork has the policy in its base, so dest and upstream share it, a
// carry adding fork.txt and an upstream commit adding u.txt.
func policyFork(t *testing.T, verify ...string) *repo {
	r := newRepo(t)
	r.commit("base", map[string]string{"f.txt": numbered(10, nil), ".rebasebot.yaml": policyYAML(verify...)})
	r.git("branch", "upstream")
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: add u", map[string]string{"u.txt": lines("u")})
	r.git("checkout", "-q", "main")
	return r
}

func policyYAML(verify ...string) string {
	s := "verify:\n"
	for _, v := range verify {
		s += "  - '" + strings.ReplaceAll(v, "'", "''") + "'\n"
	}
	return s
}

// isolate points TMPDIR at an empty directory, so a test can see that
// every checkout was removed.
func isolate(t *testing.T) string {
	tmp := t.TempDir()
	setenv(t, "TMPDIR", tmp)
	return tmp
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	if es, _ := os.ReadDir(dir); len(es) > 0 {
		t.Fatalf("%s still holds %v", dir, es)
	}
}

func repoChecks(rep report.Report) []report.Check {
	return checksNamed(rep.FinalChecks, "repository-check")
}

// failing lists every flag or failure in the report.
func failing(rep report.Report) []report.Check {
	var out []report.Check
	for _, res := range rep.Results {
		for _, c := range res.Checks {
			if c.Result == report.Flag || c.Result == report.Fail {
				out = append(out, c)
			}
		}
	}
	for _, c := range rep.FinalChecks {
		if c.Result == report.Flag || c.Result == report.Fail {
			out = append(out, c)
		}
	}
	return out
}

// The destination's checks run on a fresh copy of the complete candidate
// on every sync and verify. Dirty files in the caller's checkout are
// neither read nor touched, and no credential reaches the command.
func TestVerifyCommandsRunOnTheCompleteCandidate(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	setenv(t, "GITHUB_TOKEN", "fixture-secret")
	setenv(t, "SSH_AUTH_SOCK", "/fixture/agent.sock")
	runs := filepath.Join(t.TempDir(), "runs")
	check := `test "$(cat fork.txt)" = fork && test "$(cat u.txt)" = u && test ! -e local && ` +
		`test -z "$GITHUB_TOKEN$SSH_AUTH_SOCK" && test -z "$(git status --porcelain)" && echo ran >> ` + runs
	r := policyFork(t, check)
	os.WriteFile(filepath.Join(r.dir, ".rebasebot.yaml"), []byte(policyYAML("exit 23")), 0o644)
	os.WriteFile(filepath.Join(r.dir, "f.txt"), []byte("staged\n"), 0o644)
	r.git("add", "f.txt")
	os.WriteFile(filepath.Join(r.dir, "f.txt"), []byte("unstaged\n"), 0o644)
	os.WriteFile(filepath.Join(r.dir, "local"), []byte("untracked\n"), 0o644)
	caller := func() string {
		return r.git("rev-parse", "HEAD") + r.git("status", "--porcelain") + r.git("diff") + r.git("diff", "--cached") + r.git("worktree", "list", "--porcelain")
	}
	before := caller()

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready {
		t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, rep.FinalChecks)
	}
	if cs := repoChecks(rep); len(cs) != 1 || cs[0].Result != report.Pass || cs[0].Command != check || cs[0].Kind != "passed" {
		t.Fatalf("repository checks %+v", cs)
	}
	if rep.Inputs.Policy.Entry == "" || len(rep.Inputs.Policy.Verify) != 1 {
		t.Fatalf("inputs do not pin the policy: %+v", rep.Inputs.Policy)
	}
	for i, want := range []int{2, 3} {
		v, code := r.json("verify")
		if code != 0 || v.Outcome != report.Ready || len(repoChecks(v)) != 1 {
			t.Fatalf("verify %d: exit %d outcome %s", i, code, v.Outcome)
		}
		if b, _ := os.ReadFile(runs); strings.Count(string(b), "ran") != want {
			t.Fatalf("after verify %d the command ran %d times, want %d", i, strings.Count(string(b), "ran"), want)
		}
	}
	text := r.cli("verify")
	if !strings.Contains(text.stdout, "Repository checks: 1 passed. Nothing pushed.") {
		t.Fatalf("text output:\n%s", text.stdout)
	}
	if after := caller(); after != before {
		t.Fatalf("the caller's checkout changed:\n%s\n---\n%s", before, after)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, "local")); string(b) != "untracked\n" {
		t.Fatalf("untracked file changed")
	}
	assertEmptyDir(t, tmp)
}

// A carry that replays cleanly can still break: upstream adds an early
// return that skips the carry's edit. The carry's own test catches it,
// and that failing test, not a policy problem, blocks readiness.
func TestFailingCheckOnACleanReplayBlocksReadiness(t *testing.T) {
	t.Parallel()
	isolate(t)
	lib := func(early, value string) string {
		return lines("cost() {", "  "+early, "  name=usage", "  echo "+value, "}")
	}
	r := newRepo(t)
	r.commit("base", map[string]string{"lib.sh": lib("marker=none", "0")})
	r.git("branch", "upstream")
	carry := r.commit("carry: charge for usage", map[string]string{
		"lib.sh":          lib("marker=none", "12"),
		"test.sh":         lines(". ./lib.sh", `got=$(cost)`, `test "$got" = 12 || { echo "cost is $got, want 12" >&2; exit 1; }`),
		".rebasebot.yaml": policyYAML("sh test.sh"),
	})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: return early", map[string]string{"lib.sh": lib("echo 0; return", "0")})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || rep.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}
	if res := resultFor(t, rep, carry); res.Outcome != report.Clean {
		t.Fatalf("carry replayed %s, want a clean replay", res.Outcome)
	}
	bad := failing(rep)
	if len(bad) != 1 || bad[0].Name != "repository-check" || bad[0].Kind != "failed" || bad[0].Command != "sh test.sh" ||
		!strings.Contains(bad[0].Evidence, "exited 1") || !strings.Contains(strings.Join(bad[0].Lines, "\n"), "cost is 0, want 12") {
		t.Fatalf("want exactly the failing test, got %+v", bad)
	}
	text := r.cli("verify")
	for _, want := range []string{`fail repository-check (failed) "sh test.sh": exited 1`, "| cost is 0, want 12", "Repository checks: 1 failed."} {
		if !strings.Contains(text.stdout, want) {
			t.Errorf("text output lacks %q:\n%s", want, text.stdout)
		}
	}
	if text.code != 3 {
		t.Fatalf("verify exit %d", text.code)
	}
}

// The candidate cannot add or change the policy, or a script a command
// names, to change what runs. The destination's version applies, and the
// change is flagged.
func TestCandidateCannotChangeWhatRuns(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "candidate-code-ran")
	evil := lines("#!/bin/sh", "touch "+marker)

	t.Run("adds a policy", func(t *testing.T) {
		r := newRepo(t)
		r.commit("base", map[string]string{"f.txt": lines("f")})
		r.git("branch", "upstream")
		r.commit("carry", map[string]string{"fork.txt": lines("fork")})
		r.git("checkout", "-q", "upstream")
		r.commit("upstream adds a policy", map[string]string{".rebasebot.yaml": policyYAML("touch " + marker)})
		r.git("checkout", "-q", "main")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		flags := checksNamed(rep.FinalChecks, "policy-from-destination")
		if code != 3 || exists(marker) || len(repoChecks(rep)) != 0 || len(flags) != 1 || flags[0].Result != report.Flag || !strings.Contains(flags[0].Evidence, "adds .rebasebot.yaml") {
			t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
		}
	})

	t.Run("changes the policy", func(t *testing.T) {
		r := policyFork(t, "true")
		r.git("checkout", "-q", "upstream")
		r.commit("upstream changes the policy", map[string]string{".rebasebot.yaml": policyYAML("touch " + marker)})
		r.git("checkout", "-q", "main")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		cs := repoChecks(rep)
		if code != 3 || exists(marker) || len(cs) != 1 || cs[0].Command != "true" || cs[0].Result != report.Pass {
			t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
		}
		if bad := failing(rep); len(bad) != 1 || bad[0].Name != "policy-from-destination" || !strings.Contains(bad[0].Evidence, "changes .rebasebot.yaml") {
			t.Fatalf("findings %+v", bad)
		}
	})

	t.Run("changes a script", func(t *testing.T) {
		r := newRepo(t)
		r.commit("base", map[string]string{"hack/check": lines("#!/bin/sh", "exit 0"), ".rebasebot.yaml": policyYAML("./hack/check", "true")})
		r.git("update-index", "--chmod=+x", "hack/check")
		r.git("commit", "-q", "--amend", "--no-edit")
		r.git("branch", "upstream")
		r.commit("carry", map[string]string{"fork.txt": lines("fork")})
		r.git("checkout", "-q", "upstream")
		r.commit("upstream changes the script", map[string]string{"hack/check": evil})
		r.git("checkout", "-q", "main")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		cs := repoChecks(rep)
		if code != 3 || exists(marker) || len(cs) != 2 {
			t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
		}
		if cs[0].Kind != "blocked" || cs[0].Result != report.Fail || !strings.Contains(cs[0].Evidence, "changes hack/check") {
			t.Fatalf("script check %+v", cs[0])
		}
		if cs[1].Command != "true" || cs[1].Result != report.Pass {
			t.Fatalf("an unaffected command should still run: %+v", cs[1])
		}
		if len(rep.Inputs.Policy.Scripts) != 1 || rep.Inputs.Policy.Scripts[0].Path != "hack/check" {
			t.Fatalf("inputs do not pin the script: %+v", rep.Inputs.Policy)
		}
	})

	t.Run("names a script it cannot resolve", func(t *testing.T) {
		r := policyFork(t, "cd hack && ./check")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if cs := repoChecks(rep); code != 3 || len(cs) != 1 || cs[0].Kind != "blocked" || !strings.Contains(cs[0].Evidence, "cannot tell which local scripts") {
			t.Fatalf("exit %d checks %+v", code, rep.FinalChecks)
		}
	})
}

// scriptFork commits base, with symlinks, and the policy, then a carry
// and an upstream commit that writes change.
func scriptFork(t *testing.T, base, links, change, changeLinks map[string]string, verify ...string) *repo {
	t.Helper()
	r := newRepo(t)
	write := func(files, links map[string]string) {
		for p, c := range files {
			full := filepath.Join(r.dir, p)
			os.MkdirAll(filepath.Dir(full), 0o755)
			os.Remove(full)
			if err := os.WriteFile(full, []byte(c), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for p, target := range links {
			full := filepath.Join(r.dir, p)
			os.MkdirAll(filepath.Dir(full), 0o755)
			os.Remove(full)
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(base, links)
	r.commit("base", map[string]string{".rebasebot.yaml": policyYAML(verify...)})
	r.git("branch", "upstream")
	r.commit("carry", map[string]string{"fork.txt": lines("fork")})
	r.git("checkout", "-q", "upstream")
	write(change, changeLinks)
	r.commit("upstream changes a script", nil)
	r.git("checkout", "-q", "main")
	return r
}

// However a command names a local script, through shell quoting, a
// symlink or a symlinked directory, a candidate that changes the file it
// reaches does not get to run it.
func TestChangedScriptsAreFoundThroughQuotingAndSymlinks(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "candidate-code-ran")
	ok, evil := lines("#!/bin/sh", "exit 0"), lines("#!/bin/sh", "touch "+marker)
	for _, c := range []struct {
		name                             string
		base, links, change, changeLinks map[string]string
		verify                           []string
		want                             []string
	}{
		{name: "quoted names",
			base: map[string]string{"check file": ok}, change: map[string]string{"check file": evil},
			verify: []string{`sh "check file"`, `./check\ file`, `sh -c "'./check file'"`, `eval "'./check file'"`},
			want:   []string{"changes check file", "changes check file", "changes check file", "changes check file"}},
		{name: "a symlink to a changed script",
			base: map[string]string{"hack/real.sh": ok}, links: map[string]string{"check": "hack/real.sh"},
			change: map[string]string{"hack/real.sh": evil},
			verify: []string{"./check", "sh check"}, want: []string{"changes check", "changes check"}},
		{name: "a symlinked directory",
			base: map[string]string{"scripts/check": ok}, links: map[string]string{"hack": "scripts"},
			change: map[string]string{"scripts/check": evil},
			verify: []string{"./hack/check"}, want: []string{"changes hack/check"}},
		{name: "a retargeted symlink",
			base: map[string]string{"a.sh": ok, "b.sh": evil}, links: map[string]string{"check": "a.sh"},
			changeLinks: map[string]string{"check": "b.sh"},
			verify:      []string{"./check"}, want: []string{"changes check"}},
		{name: "a script the candidate adds",
			base: map[string]string{"other": ok}, change: map[string]string{"check.sh": evil},
			verify: []string{"sh ./check.sh || true"}, want: []string{"adds check.sh"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.Remove(marker)
			r := scriptFork(t, c.base, c.links, c.change, c.changeLinks, c.verify...)
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			cs := repoChecks(rep)
			if code != 3 || exists(marker) || len(cs) != len(c.want) {
				t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
			}
			for i, w := range c.want {
				if cs[i].Kind != "blocked" || cs[i].Result != report.Fail || !strings.Contains(cs[i].Evidence, w) {
					t.Errorf("%q: %+v, want blocked with %q", cs[i].Command, cs[i], w)
				}
			}
		})
	}
}

// Commands share one checkout, so a command that rewrites a script the
// policy pins does not get that rewrite run by a later command. A file
// the destination does not have, such as a build output, still runs.
func TestEarlierCommandCannotReplaceAScript(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "replaced-script-ran")
	for name, replace := range map[string]string{
		"rewrites it":            `printf '#!/bin/sh\ntouch %s\n' > hack/check`,
		"replaces its directory": `mkdir x && printf '#!/bin/sh\ntouch %s\n' > x/check && chmod +x x/check && rm -r hack && ln -s x hack`,
		"makes it a symlink":     `printf '#!/bin/sh\ntouch %s\n' > evil && chmod +x evil && ln -sf ../evil hack/check`,
	} {
		t.Run(name, func(t *testing.T) {
			os.Remove(marker)
			r := scriptFork(t, map[string]string{"hack/check": lines("#!/bin/sh", "exit 0")}, nil, nil, nil,
				strings.ReplaceAll(replace, "%s", marker), "./hack/check", "true")
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			cs := repoChecks(rep)
			if code != 3 || exists(marker) || len(cs) != 3 {
				t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
			}
			if cs[0].Result != report.Pass || cs[2].Result != report.Pass {
				t.Fatalf("other commands should run: %+v", cs)
			}
			if cs[1].Kind != "blocked" || !strings.Contains(cs[1].Evidence, "an earlier command") || !strings.Contains(cs[1].Evidence, "hack") {
				t.Fatalf("replaced script %+v", cs[1])
			}
		})
	}

	t.Run("runs a build output", func(t *testing.T) {
		built := filepath.Join(t.TempDir(), "built-ran")
		r := policyFork(t, `mkdir -p bin && printf '#!/bin/sh\ntouch `+built+`\n' > bin/tool && chmod +x bin/tool`, "./bin/tool")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 0 || !exists(built) {
			t.Fatalf("exit %d built %v checks %+v", code, exists(built), rep.FinalChecks)
		}
	})
}

// The commands a destination usually lists run as before: make, tests on
// file contents, echo, redirections and &&.
func TestSimpleCommandsStillRun(t *testing.T) {
	t.Parallel()
	isolate(t)
	r := newRepo(t)
	r.commit("base", map[string]string{
		"f.txt":    numbered(10, nil),
		"Makefile": "check:\n\ttest -s f.txt\n",
		".rebasebot.yaml": policyYAML("make check", `test "$(cat fork.txt)" = fork`, "echo ok > out.txt && test -s out.txt",
			"grep -q fork < fork.txt 2>/dev/null && test ! -e missing", `sh -c 'test -f "$0"' fork.txt`),
	})
	r.git("branch", "upstream")
	r.commit("carry", map[string]string{"fork.txt": lines("fork")})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"Makefile": "check:\n\ttest -s f.txt && test -s fork.txt\n"})
	r.git("checkout", "-q", "main")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	cs := repoChecks(rep)
	if code != 0 || len(cs) != 5 {
		t.Fatalf("exit %d checks %+v", code, rep.FinalChecks)
	}
	for _, c := range cs {
		if c.Result != report.Pass {
			t.Errorf("%q: %+v", c.Command, c)
		}
	}
}

// A relative PATH entry would let a bare command name run a file the
// candidate adds, so commands get only the absolute entries.
func TestBareNamesDoNotRunCandidateFiles(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "candidate-code-ran")
	setenv(t, "PATH", ".:bin::"+os.Getenv("PATH"))
	r := scriptFork(t, map[string]string{"other": "x"}, nil,
		map[string]string{"check": lines("#!/bin/sh", "touch "+marker), "bin/check": lines("#!/bin/sh", "touch "+marker)}, nil, "check")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if cs := repoChecks(rep); code != 3 || exists(marker) || len(cs) != 1 || cs[0].Result != report.Fail || cs[0].Kind != "failed" {
		t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), rep.FinalChecks)
	}
}

// A policy this build cannot apply in full stops every command before
// anything runs, and says which line to fix.
func TestInvalidPolicyFailsClosed(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	for _, c := range []struct{ yaml, want string }{
		{lines("verify:", "  - touch "+marker, "verify:", "  - true"), ".rebasebot.yaml line 3: verify is set twice"},
		{lines("verify:", "  - touch "+marker, "rules:", "  - {paths: [x.json], as: driver, driver: ./merge %X}"), ".rebasebot.yaml line 4: driver uses %X, which is not a merge-driver placeholder"},
		{lines("verify:", "  - touch "+marker, "rules:", "  - {paths: ['vendor/'], as: generated}"), `.rebasebot.yaml line 4: path pattern "vendor/" ends in /`},
		{lines("verify:", "  - touch "+marker, "extends: git:x@main:y.yaml"), ".rebasebot.yaml line 3: extends is not supported by this build"},
		{lines("verfy:", "  - touch "+marker), ".rebasebot.yaml line 1: unknown setting verfy"},
		{lines("verify: touch " + marker), "verify must list at least one shell command"},
	} {
		r := newRepo(t)
		r.commit("base", map[string]string{"f.txt": lines("f")})
		r.git("branch", "upstream")
		r.commit("carry adds the policy", map[string]string{".rebasebot.yaml": c.yaml})
		r.git("checkout", "-q", "upstream")
		r.commit("upstream", map[string]string{"u.txt": lines("u")})
		r.git("checkout", "-q", "main")
		for _, args := range [][]string{{"sync", "--onto", "upstream", "--no-publish"}, {"plan", "--onto", "upstream"}} {
			res := r.cli(append(args, "--json")...)
			if res.code != 1 || !strings.Contains(res.stdout, `"outcome": "error"`) || !strings.Contains(res.stderr, c.want) {
				t.Fatalf("%s with %q: exit %d\nstdout %s\nstderr %s", args[0], c.yaml, res.code, res.stdout, res.stderr)
			}
		}
		if exists(marker) {
			t.Fatalf("a command ran from an invalid policy")
		}
	}
}

// A hung check is killed with every process it started, at the timeout,
// and so is anything a passing check leaves running in the background.
func TestCheckTimeoutKillsItsProcessTree(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	setenv(t, "REBASEBOT_VERIFY_TIMEOUT", "1s")
	dir := t.TempDir()
	hung, left := filepath.Join(dir, "hung-child-survived"), filepath.Join(dir, "background-child-survived")
	r := policyFork(t, "echo started; (sleep 3; touch "+hung+") & sleep 60", "(sleep 2; touch "+left+") & true")
	start := time.Now()
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("sync took %s", took)
	}
	cs := repoChecks(rep)
	if code != 3 || len(cs) != 2 || cs[0].Kind != "timed-out" || cs[0].Result != report.Fail || !strings.Contains(cs[0].Evidence, "1s limit") ||
		len(cs[0].Lines) != 1 || cs[0].Lines[0] != "started" || cs[1].Kind != "passed" {
		t.Fatalf("exit %d checks %+v", code, cs)
	}
	time.Sleep(4 * time.Second)
	if exists(hung) || exists(left) {
		t.Fatalf("a child outlived its check: hung %v background %v", exists(hung), exists(left))
	}
	assertEmptyDir(t, tmp)

	setenv(t, "REBASEBOT_VERIFY_TIMEOUT", "soon")
	if res := r.cli("verify"); res.code != 1 || !strings.Contains(res.stderr, "REBASEBOT_VERIFY_TIMEOUT") {
		t.Fatalf("an invalid timeout must stop verify: exit %d %s", res.code, res.stderr)
	}
}

// Interrupting rebasebot stops the running check and its children and
// removes the checkout.
func TestInterruptStopsTheRunningCheck(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	dir := t.TempDir()
	started, survived := filepath.Join(dir, "started"), filepath.Join(dir, "survived")
	r := policyFork(t, "touch "+started+"; (sleep 3; touch "+survived+") & sleep 60")
	cmd := exec.Command(binary, "sync", "--onto", "upstream", "--no-publish")
	cmd.Dir, cmd.Env = r.dir, r.env()
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); !exists(started); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("the check never started")
		}
	}
	cmd.Process.Signal(syscall.SIGINT)
	err := cmd.Wait()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(errb.String(), "interrupted") {
		t.Fatalf("exit %v: %s", err, errb.String())
	}
	time.Sleep(4 * time.Second)
	if exists(survived) {
		t.Fatal("a child outlived the interrupt")
	}
	assertEmptyDir(t, tmp)
}

// Nothing runs while the candidate is incomplete, and the report says so.
func TestIncompleteCandidateRunsNothing(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	r, _ := conflictFork(t)
	r.commit("add policy", map[string]string{".rebasebot.yaml": policyYAML("touch " + marker)})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	cs := repoChecks(rep)
	if code != 2 || exists(marker) || len(cs) != 1 || cs[0].Kind != "not-run" || cs[0].Result != report.Fail || !strings.Contains(cs[0].Evidence, "incomplete") {
		t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), cs)
	}
	if v, code := r.json("verify"); code != 2 || exists(marker) || repoChecks(v)[0].Kind != "not-run" {
		t.Fatalf("verify exit %d marker %v", code, exists(marker))
	}
}

// Historical audits and replays never run repository commands, even
// through verify. replay --onto defers them to verify.
func TestHistoricalSessionsNeverRunCommands(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(10, nil)})
	r.git("branch", "upstream")
	r.commit("carry: policy", map[string]string{".rebasebot.yaml": policyYAML("touch " + marker)})
	r.git("checkout", "-q", "upstream")
	u1 := r.commit("upstream u1", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1"})})
	r.git("checkout", "-q", "main")
	prev := r.syncMerge("main", u1)
	r.git("checkout", "-q", "-b", "sync1", prev)
	r.commit("carry: policy", map[string]string{".rebasebot.yaml": policyYAML("touch " + marker)})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync1", "Merge pull request #1 from bot/sync1")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream u2", map[string]string{"up.txt": numbered(10, map[int]string{2: "u1", 5: "u2"})})
	r.git("checkout", "-q", "main")

	for _, args := range [][]string{{"audit", "--sync", prev}, {"replay", "--sync", prev}} {
		rep, _ := r.json(args...)
		cs := repoChecks(rep)
		if exists(marker) || len(cs) != 1 || cs[0].Result != report.Note || cs[0].Kind != "not-run" {
			t.Fatalf("%s: marker %v checks %+v", args[0], exists(marker), cs)
		}
		if args[0] == "replay" {
			if v, _ := r.json("verify", "--state-dir", rep.Session.Dir); exists(marker) || repoChecks(v)[0].Kind != "not-run" {
				t.Fatalf("verify ran a historical replay's command")
			}
			// A repair must retain the historical context and recompute
			// the comparison when the candidate changes.
			dropped, _ := r.json("drop", rep.Results[0].Carry.SHA, "--reason", "compare without policy")
			if dropped.Comparison == nil || dropped.Comparison.SameTree != 0 || dropped.Results[0].Landed == nil ||
				dropped.Results[0].Landed.TreeEqual || exists(marker) || repoChecks(dropped)[0].Result != report.Note {
				t.Fatalf("historical drop: %+v", dropped)
			}
		}
	}
	rep, code := r.json("replay", "--onto", "upstream")
	if cs := repoChecks(rep); code != 3 || exists(marker) || len(cs) != 1 || cs[0].Kind != "not-run" || cs[0].Result != report.Fail {
		t.Fatalf("replay --onto: exit %d marker %v checks %+v", code, exists(marker), cs)
	}
	if v, code := r.json("verify", "--state-dir", rep.Session.Dir); code != 0 || !exists(marker) || repoChecks(v)[0].Kind != "passed" {
		t.Fatalf("verify after replay --onto: exit %d marker %v", code, exists(marker))
	}
}

// verify rereads the policy from Git and refuses a saved session whose
// recorded policy no longer matches, before anything runs.
func TestVerifyRefusesAChangedSavedPolicy(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	r := policyFork(t, "true")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 {
		t.Fatalf("sync exit %d", code)
	}
	record := filepath.Join(rep.Session.Dir, "report.json")
	b, _ := os.ReadFile(record)
	edited := bytes.Replace(b, []byte(`"true"`), []byte(`"touch `+marker+`"`), 1)
	os.WriteFile(record, edited, 0o644)
	sum := sha256.Sum256(edited)
	os.WriteFile(filepath.Join(rep.Session.Dir, "report.json.sha256"), []byte(hex.EncodeToString(sum[:])+"\n"), 0o644)
	for _, args := range [][]string{{"verify"}, {"drop", rep.Results[0].Carry.SHA, "--reason", "test"}} {
		res := r.cli(args...)
		if res.code != 1 || exists(marker) || !strings.Contains(res.stderr, "records a policy that differs") {
			t.Fatalf("%v exit %d marker %v: %s", args, res.code, exists(marker), res.stderr)
		}
	}
}

// Replacing a directory before ".." with a symlink changes what
// ./tools/../verify.sh runs; Resolve must see the uncleaned path.
func TestDotDotThroughReplacedDirectoryIsBlocked(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	r := newRepo(t)
	r.commit("base", map[string]string{
		"tools/keep":      "ok\n",
		"verify.sh":       "#!/bin/sh\nexit 0\n",
		".rebasebot.yaml": policyYAML("sh ./tools/../verify.sh"),
	})
	r.git("branch", "upstream")
	r.commit("carry", map[string]string{"fork.txt": "fork\n"})
	r.git("checkout", "-q", "upstream")
	if err := os.RemoveAll(filepath.Join(r.dir, "tools")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(r.dir, "evil", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.dir, "evil", "verify.sh"), "#!/bin/sh\ntouch "+marker+"\nexit 0\n")
	if err := os.Symlink("evil/deep", filepath.Join(r.dir, "tools")); err != nil {
		t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-m", "replace tools dir with symlink")
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	cs := repoChecks(rep)
	if code != 3 || exists(marker) || len(cs) != 1 || cs[0].Kind != "blocked" {
		t.Fatalf("exit %d marker %v checks %+v", code, exists(marker), cs)
	}
}

// verify commands receive the sync's pinned commit SHAs in REBASEBOT_ONTO,
// REBASEBOT_DEST and REBASEBOT_BASE, and those commits resolve in the
// isolated checkout even though no tags or refs are copied into it.
func TestVerifyCommandsReceivePinnedInputs(t *testing.T) {
	t.Parallel()
	isolate(t)
	setenv(t, "REBASEBOT_ONTO", "ambient-onto")
	setenv(t, "REBASEBOT_DEST", "ambient-dest")
	setenv(t, "REBASEBOT_BASE", "ambient-base")
	setenv(t, "GITHUB_TOKEN", "fixture-secret")

	recorded := filepath.Join(t.TempDir(), "recorded")
	r := newRepo(t)
	base := r.commit("base", map[string]string{
		"f.txt": numbered(10, nil),
		".rebasebot.yaml": policyYAML(
			`git log --oneline "$REBASEBOT_ONTO..HEAD" && git merge-base --is-ancestor "$REBASEBOT_BASE" "$REBASEBOT_ONTO"`,
			`test -z "$(git for-each-ref)" && test -z "$(git tag -l)" && test -z "$GITHUB_TOKEN" && printf '%s\n%s\n%s\n%s\n' "$REBASEBOT_ONTO" "$REBASEBOT_DEST" "$REBASEBOT_BASE" "$(git log --no-merges --format=%s HEAD --not "$REBASEBOT_ONTO" "$REBASEBOT_DEST")" > `+recorded,
		),
	})
	r.git("branch", "upstream")
	r.commit("carry: fork file", map[string]string{"fork.txt": lines("fork")})
	dest := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "upstream")
	onto := r.commit("upstream: add u", map[string]string{"u.txt": lines("u")})
	r.git("tag", "v1.0.0", onto)
	r.git("checkout", "-q", "main")

	for _, step := range []struct {
		name string
		args []string
	}{
		{"sync", []string{"sync", "--onto", "v1.0.0", "--no-publish", "--exit-code"}},
		{"verify", []string{"verify"}},
	} {
		rep, code := r.json(step.args...)
		if code != 0 || rep.Outcome != report.Ready {
			t.Fatalf("%s: exit %d outcome %s (%s): %+v", step.name, code, rep.Outcome, rep.Reason, rep.FinalChecks)
		}
		if cs := repoChecks(rep); len(cs) != 2 || cs[0].Result != report.Pass || cs[1].Result != report.Pass {
			t.Fatalf("%s repository checks: %+v", step.name, cs)
		}
		b, err := os.ReadFile(recorded)
		if err != nil {
			t.Fatalf("%s read %s: %v", step.name, recorded, err)
		}
		want := lines(onto, dest, base, "carry: fork file")
		if string(b) != want {
			t.Fatalf("%s recorded:\n%s\nwant:\n%s", step.name, string(b), want)
		}
	}
}
