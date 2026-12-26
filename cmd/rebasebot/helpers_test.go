package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/report"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "rebasebot-bin")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "rebasebot")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// repo is a scratch Git repository with deterministic commit dates.
type repo struct {
	t    *testing.T
	dir  string
	home string
	tick int
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	r := &repo{t: t, dir: t.TempDir(), home: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

// testEnv holds each test's environment overrides for the commands its
// repos run, keyed by test name, so tests can run in parallel without
// touching the process environment the way t.Setenv does.
var (
	testEnvMu sync.Mutex
	testEnv   = map[string][]string{}
)

// setenv sets k=v for every git and rebasebot command that a repo owned
// by t or one of its subtests runs, from now until t ends. It is
// t.Setenv for subprocesses only.
func setenv(t *testing.T, k, v string) {
	t.Helper()
	name := t.Name()
	testEnvMu.Lock()
	defer testEnvMu.Unlock()
	if _, ok := testEnv[name]; !ok {
		t.Cleanup(func() {
			testEnvMu.Lock()
			delete(testEnv, name)
			testEnvMu.Unlock()
		})
	}
	testEnv[name] = append(testEnv[name], k+"="+v)
}

// overrides returns the variables set for t and its parent tests,
// outermost first, so the innermost setting wins.
func overrides(t *testing.T) []string {
	testEnvMu.Lock()
	defer testEnvMu.Unlock()
	var out []string
	parts := strings.Split(t.Name(), "/")
	for i := 1; i <= len(parts); i++ {
		out = append(out, testEnv[strings.Join(parts[:i], "/")]...)
	}
	return out
}

// env is the process environment with t's overrides and the repo's
// identity on top. exec keeps the last value of a repeated key.
func (r *repo) env() []string {
	date := fmt.Sprintf("%d +0000", 1700000000+r.tick*60)
	return append(append(os.Environ(), overrides(r.t)...),
		"HOME="+r.home, "XDG_CONFIG_HOME="+r.home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=Bot", "GIT_COMMITTER_EMAIL=bot@example.com", "GIT_COMMITTER_DATE="+date)
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = r.env()
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files (empty content deletes) and commits them on the
// current branch.
func (r *repo) commit(msg string, files map[string]string) string {
	r.t.Helper()
	r.tick++
	for p, c := range files {
		full := filepath.Join(r.dir, p)
		if c == "" {
			os.Remove(full)
			continue
		}
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// upstreamHas commits files on upstream and goes back to main.
func (r *repo) upstreamHas(msg string, files map[string]string) string {
	r.t.Helper()
	r.git("checkout", "-q", "upstream")
	sha := r.commit(msg, files)
	r.git("checkout", "-q", "main")
	return sha
}

// syncMerge writes a synthetic sync merge: dest and upstream as parents,
// upstream's tree.
func (r *repo) syncMerge(dest, upstream string) string {
	r.t.Helper()
	r.tick++
	return r.git("commit-tree", upstream+"^{tree}", "-p", dest, "-p", upstream, "-m", "merge upstream into main")
}

// mergeNoFF merges branch into the current branch with a merge commit.
func (r *repo) mergeNoFF(branch, msg string) string {
	r.t.Helper()
	r.tick++
	r.git("merge", "-q", "--no-ff", "-m", msg, branch)
	return r.git("rev-parse", "HEAD")
}

type result struct {
	stdout, stderr string
	code           int
}

func (r *repo) cli(args ...string) result {
	r.t.Helper()
	return r.run(exec.Command(binary, args...))
}

// run runs cmd, by default in the repo's directory and environment.
func (r *repo) run(cmd *exec.Cmd) result {
	r.t.Helper()
	if cmd.Dir == "" {
		cmd.Dir = r.dir
	}
	if cmd.Env == nil {
		cmd.Env = r.env()
	}
	var out, errb bytes.Buffer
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

// refuses requires that the CLI exits 1 and says want on stderr.
func (r *repo) refuses(want string, args ...string) {
	r.t.Helper()
	if res := r.cli(args...); res.code != 1 || !strings.Contains(res.stderr, want) {
		r.t.Errorf("rebasebot %v: exit %d, want 1 and %q\n%s%s", args, res.code, want, res.stdout, res.stderr)
	}
}

// interrupt runs the CLI, sends it SIGINT once the file started exists, and
// requires that it says so and exits 1.
func (r *repo) interrupt(started string, args ...string) {
	r.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir, cmd.Env = r.dir, r.env()
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); !exists(started); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			r.t.Fatalf("rebasebot %v never created %s", args, started)
		}
	}
	cmd.Process.Signal(syscall.SIGINT)
	err := cmd.Wait()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(errb.String(), "interrupted") {
		r.t.Fatalf("rebasebot %v after an interrupt: %v: %s", args, err, errb.String())
	}
}

// json runs the CLI with --json --full and decodes the single full
// report on stdout.
func (r *repo) json(args ...string) (report.Report, int) {
	r.t.Helper()
	var rep report.Report
	res := r.cli(append(args, "--json", "--full")...)
	decodeOne(r.t, args, res, &rep)
	return rep, res.code
}

// compactJSON runs the CLI with --json alone and decodes the single
// compact report on stdout.
func (r *repo) compactJSON(args ...string) (report.CompactReport, int) {
	r.t.Helper()
	c, _, code := r.compactRaw(args...)
	return c, code
}

// compactRaw is compactJSON that also returns the report's top-level
// JSON object, so a test can see which keys it holds.
func (r *repo) compactRaw(args ...string) (report.CompactReport, map[string]json.RawMessage, int) {
	r.t.Helper()
	var c report.CompactReport
	var raw map[string]json.RawMessage
	res := r.cli(append(args, "--json")...)
	decodeOne(r.t, args, res, &c)
	decodeOne(r.t, args, res, &raw)
	return c, raw, res.code
}

// decodeOne decodes stdout as exactly one JSON value with no unknown
// fields.
func decodeOne(t *testing.T, args []string, res result, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(res.stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("rebasebot %v: stdout is not one report: %v\nstdout:\n%s\nstderr:\n%s", args, err, res.stdout, res.stderr)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		t.Fatalf("rebasebot %v: more than one JSON value on stdout", args)
	}
}

func lines(ls ...string) string { return strings.Join(ls, "\n") + "\n" }

// numbered returns n lines "line 1".."line n" with overrides by 1-based index.
func numbered(n int, over map[int]string) string {
	var ls []string
	for i := 1; i <= n; i++ {
		if s, ok := over[i]; ok {
			ls = append(ls, s)
		} else {
			ls = append(ls, fmt.Sprintf("line %d", i))
		}
	}
	return lines(ls...)
}

func checksNamed(cs []report.Check, name string) []report.Check {
	var out []report.Check
	for _, c := range cs {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

func resultFor(t *testing.T, rep report.Report, sha string) report.Result {
	t.Helper()
	for _, r := range rep.Results {
		if r.Carry.SHA == sha {
			return r
		}
	}
	t.Fatalf("no result for %s in %+v", sha, rep.Results)
	return report.Result{}
}

func subjects(cs []report.Carry) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Subject)
	}
	return out
}
