package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func (r *repo) initJSON(args ...string) (report.InitResult, result) {
	r.t.Helper()
	args = append([]string{"init", "--json"}, args...)
	res := r.cli(args...)
	var got report.InitResult
	if res.code == 0 {
		decodeOne(r.t, args, res, &got)
	}
	return got, res
}

// init previews, then writes a skeleton that this build parses as an
// empty policy, from any directory of the worktree, and touches nothing
// else. Committed, it is a policy every command accepts.
func TestInitWritesAParsableSkeleton(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	if err := os.Mkdir(filepath.Join(r.dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.dir, ".rebasebot.yaml")
	status := r.git("status", "--porcelain")

	preview, res := r.initJSON("--dry-run")
	if res.code != 0 || !preview.DryRun || preview.Written || preview.Path != path || !strings.Contains(preview.Summary[0], "Would write") {
		t.Fatalf("dry run exit %d: %+v", res.code, preview)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("init --dry-run wrote the file")
	}
	text := r.cli("init", "--dry-run")
	for _, want := range []string{"    # verify:", "    # classify:", "    # rules:", "    # subjects:", "Nothing changed."} {
		if text.code != 0 || !strings.Contains(text.stdout, want) {
			t.Fatalf("dry run text exit %d missing %q:\n%s", text.code, want, text.stdout)
		}
	}

	args := []string{"init", "--json"}
	cmd := r.in(filepath.Join(r.dir, "sub"), args...)
	if cmd.code != 0 {
		t.Fatalf("init from a subdirectory: exit %d", cmd.code)
	}
	var wrote report.InitResult
	decodeOne(t, args, cmd, &wrote)
	if !wrote.Written || wrote.Replaced || wrote.Path != path || wrote.Content != preview.Content || r.read(path) != wrote.Content {
		t.Fatalf("wrote %+v", wrote)
	}
	p, err := policy.Parse([]byte(wrote.Content))
	if err != nil || p.Upstream != "" || p.Onto != "" || len(p.Verify) != 0 || p.Strategy != "" {
		t.Fatalf("skeleton parses to %+v, %v", p, err)
	}
	if got := r.git("status", "--porcelain"); got != strings.TrimSpace(status+"\n?? .rebasebot.yaml") {
		t.Fatalf("init changed more than the policy file:\n%s", got)
	}
	for _, a := range wrote.NextActions {
		if strings.HasPrefix(a.Command, "git -C") {
			if out := r.sh(a.Command); out.code != 0 {
				t.Fatalf("%q: exit %d\n%s", a.Command, out.code, out.stderr)
			}
		}
	}
	if r.git("log", "-1", "--format=%s") != "Add rebasebot policy" || r.git("show", "--name-only", "--format=", "HEAD") != ".rebasebot.yaml" {
		t.Fatal("the suggested commit did not commit only the policy")
	}
	if rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 2 || rep.Inputs.Policy.Entry == "" {
		t.Fatalf("sync with the committed skeleton: exit %d (%s)", code, rep.Reason)
	}
}

// An existing policy is kept unless --force replaces it. --force writes
// the given values exactly, however YAML would read them unquoted.
func TestInitRefusesToOverwriteWithoutForce(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x": lines("base")})
	path := filepath.Join(r.dir, ".rebasebot.yaml")
	r.write(path, "verify:\n  - make test\n")

	got, code := r.json("init")
	if code != 1 || got.Outcome != report.Error || !strings.Contains(got.Reason, "already exists") || len(got.NextActions) != 2 ||
		!strings.Contains(got.NextActions[1].Command, "rebasebot init --force") {
		t.Fatalf("exit %d: %+v", code, got)
	}
	if r.read(path) != "verify:\n  - make test\n" {
		t.Fatal("refused init changed the file")
	}
	if _, code := r.json("init", "--dry-run"); code != 1 {
		t.Fatalf("a dry run must refuse what the real run refuses; exit %d", code)
	}

	onto := "latest-branch:*-stable"
	up := "https://example.com/org/repo"
	preview, res := r.initJSON("--force", "--dry-run", "--upstream", up, "--onto", onto)
	if res.code != 0 || !preview.Replaced || preview.Written || r.read(path) != "verify:\n  - make test\n" {
		t.Fatalf("force dry run exit %d: %+v", res.code, preview)
	}
	wrote, res := r.initJSON("--force", "--upstream", up, "--onto", onto)
	if res.code != 0 || !wrote.Replaced || !wrote.Written {
		t.Fatalf("force exit %d: %+v\n%s", res.code, wrote, res.stderr)
	}
	p, err := policy.Parse([]byte(r.read(path)))
	if err != nil || p.Upstream != up || p.Onto != onto {
		t.Fatalf("written policy %+v, %v", p, err)
	}
	if !strings.Contains(r.cli("init", "--force", "--dry-run").stdout, "Would replace") {
		t.Fatal("text preview does not say it would replace")
	}
}

// --force replaces a symlink itself, never the file it points to, and
// never replaces a directory.
func TestInitForceNeverWritesThroughALink(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x": lines("base")})
	outside := filepath.Join(t.TempDir(), "elsewhere.yaml")
	r.write(outside, "keep\n")
	path := filepath.Join(r.dir, ".rebasebot.yaml")
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, res := r.initJSON("--force"); res.code != 0 {
		t.Fatalf("exit %d: %s", res.code, res.stderr)
	}
	if r.read(outside) != "keep\n" {
		t.Fatal("init wrote through the symlink")
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the link was not replaced by a file: %v", err)
	}

	os.Remove(path)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, code := r.json("init", "--force"); code != 1 || !strings.Contains(got.Reason, "is a directory") {
		t.Fatalf("directory: exit %d (%s)", code, got.Reason)
	}
}

// Values that cannot be one YAML line, and a directory outside any
// worktree, are refused before anything is written.
func TestInitRefusesBadInput(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"x": lines("base")})
	for _, args := range [][]string{{"--onto", "a\nverify: [x]"}, {"--upstream", "   "}} {
		got, code := r.json(append([]string{"init"}, args...)...)
		if code != 1 || got.Outcome != report.Error {
			t.Fatalf("%q: exit %d (%s)", args, code, got.Reason)
		}
	}
	if _, err := os.Lstat(filepath.Join(r.dir, ".rebasebot.yaml")); !os.IsNotExist(err) {
		t.Fatal("refused init wrote the file")
	}
	if res := r.cli("init", "extra"); res.code != 1 || !strings.Contains(res.stderr, "unexpected argument") {
		t.Fatalf("positional argument: exit %d\n%s", res.code, res.stderr)
	}
	if res := r.in(t.TempDir(), "init"); res.code != 1 {
		t.Fatalf("outside a worktree: exit %d", res.code)
	}
}

// init refuses to write into a temporary repair worktree and points to the
// main worktree. Without --onto, the follow-up keeps the placeholder bare.
func TestInitRefusesARepairWorktree(t *testing.T) {
	t.Parallel()
	f := newFoldFork(t, "", lines("1", "TWO", "3"))
	rep, code := f.json("edit", f.one[:8])
	if code != 0 || rep.Repair == nil {
		t.Fatalf("edit exit %d (%s)", code, rep.Reason)
	}
	wt := rep.Repair.Worktree
	before := f.git("-C", wt, "status", "--porcelain", "--untracked-files=all")
	for _, args := range [][]string{{"init"}, {"init", "--onto", "upstream", "--force"}, {"init", "--dry-run"}} {
		cmd := exec.Command(binary, args...)
		cmd.Dir, cmd.Env = wt, f.env()
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%v: %v", args, err)
		}
		res := result{out.String(), errb.String(), ee.ExitCode()}
		want := "cd " + f.dir + " && rebasebot " + strings.Join(args, " ")
		if res.code != 1 || res.stdout != "" || !strings.Contains(res.stderr, "repair worktree") || !strings.Contains(res.stderr, want) {
			t.Fatalf("%v in the repair worktree: exit %d\n%s%s", args, res.code, res.stdout, res.stderr)
		}
	}
	if exists(filepath.Join(wt, ".rebasebot.yaml")) || exists(filepath.Join(f.dir, ".rebasebot.yaml")) ||
		f.git("-C", wt, "status", "--porcelain", "--untracked-files=all") != before {
		t.Fatal("a refused init changed files")
	}

	got, res := f.initJSON("--dry-run")
	if res.code != 0 || got.Written {
		t.Fatalf("init from the main worktree: exit %d\n%s", res.code, res.stderr)
	}
	written, res := f.initJSON()
	if res.code != 0 || written.NextActions[1].Command != "rebasebot plan --onto <upstream> --explain" {
		t.Fatalf("exit %d actions %v", res.code, written.NextActions)
	}
	forced, res := f.initJSON("--force", "--onto", "refs/remotes/upstream/main")
	if res.code != 0 || forced.NextActions[1].Command != "rebasebot plan --onto refs/remotes/upstream/main --explain" {
		t.Fatalf("exit %d actions %v", res.code, forced.NextActions)
	}
}
