package engine_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// This file kills a command before each of its lasting changes: every ref
// update, worktree change, push and session file it writes. The states a
// crash can leave are the prefixes of that list, so the tests cover each.
// With REBASEBOT_CRASHES=all, TestCrashRecovery runs every command it knows.

// childCommand makes the test binary run the command it holds, a JSON
// list, in the current directory instead of the tests.
const childCommand = "REBASEBOT_TEST_COMMAND"

// crashAt and crashLog number the lasting changes of a child: it is killed
// before the change crashAt names, and crashLog lists the ones before.
const (
	crashAt  = "REBASEBOT_TEST_CRASH_AT"
	crashLog = "REBASEBOT_TEST_CRASH_LOG"
)

// crashGit stands in for git. It counts the commands that change refs,
// worktrees or remotes and kills its caller before the chosen one.
const crashGit = `#!/bin/sh
PATH=$REBASEBOT_TEST_PATH
case " $* " in
*" update-ref "*|*" fast-import "*|*" worktree add "*|*" worktree remove "*|*" read-tree --reset -u "*|*" update-index -z --index-info "*|*" push "*|*" fetch "*)
	echo "git $*" >> "$REBASEBOT_TEST_CRASH_LOG"
	if [ "$(wc -l < "$REBASEBOT_TEST_CRASH_LOG")" -eq "$REBASEBOT_TEST_CRASH_AT" ]; then
		kill -9 $PPID
		exit 1
	fi;;
esac
exec git "$@"
`

// child runs the command a test asked for under the settings of its
// environment.
func child() int {
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(childCommand)), &args); err != nil {
		panic(err)
	}
	hooks := []func(string){countWrites(), pauseWrites(), refuseWrites()}
	engine.OnWrite(func(path string) {
		for _, h := range hooks {
			h(path)
		}
	})
	lockAsAsked()
	if _, err := command(".", args...); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// countWrites counts session writes with the Git commands crashGit counts.
func countWrites() func(string) {
	log := os.Getenv(crashLog)
	if log == "" {
		return func(string) {}
	}
	at, _ := strconv.Atoi(os.Getenv(crashAt))
	return func(path string) {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(f, "write %s\n", filepath.Base(path))
		f.Close()
		if b, _ := os.ReadFile(log); strings.Count(string(b), "\n") == at {
			if p, err := os.FindProcess(os.Getpid()); err == nil {
				p.Kill()
			}
			select {}
		}
	}
}

// command runs one rebasebot command on the current session.
func command(dir string, args ...string) (*report.Report, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	switch args[0] {
	case "sync":
		o := engine.SyncOptions{}
		if len(args) > 1 {
			o.StopAt = args[1]
		}
		return engine.Sync(dir, "upstream", "sync", o)
	case "next":
		return engine.Next(dir, "", "", len(args) > 1, "next")
	case "continue":
		return engine.Continue(dir, "", true)
	case "accept":
		return engine.Accept(dir, "", "", args[1], nil, "on purpose", false)
	case "drop":
		return engine.Drop(dir, "", args[1], "not wanted", false, false)
	case "undrop":
		return engine.Drop(dir, "", args[1], "", true, false)
	case "arrange":
		return engine.Arrange(dir, "", engine.ArrangeOptions{Todo: &args[1]})
	case "verify":
		return engine.Verify(dir, "", false)
	case "publish":
		return engine.Publish(dir, "", engine.PublishOptions{To: "origin/sync", Base: "main"})
	case "resume":
		o := engine.ResumeOptions{}
		if len(args) > 1 {
			o.Onto = args[1]
		}
		return engine.Resume(dir, local.URL(filepath.Join(filepath.Dir(dir), "origin.git"), 1), o)
	}
	return nil, fmt.Errorf("no command %q", args)
}

// process is a command that runs in a process of its own.
type process struct {
	*exec.Cmd
	out *strings.Builder
}

func start(t *testing.T, dir string, env []string, args ...string) process {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	p := process{exec.Command(os.Args[0]), &strings.Builder{}}
	p.Dir, p.Stdout, p.Stderr = dir, p.out, p.out
	p.Env = append(append(os.Environ(), childCommand+"="+string(b)), env...)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	return p
}

// program writes an executable for a test to run. No process may start while
// the file is open for writing: it would hold the file open until it runs its
// own program, and Linux refuses to run a file that a process can write to
// ("text file busy"). Tests that run in parallel start processes at any time.
func program(t *testing.T, path, text string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

func inProgress(t *testing.T, dir string) string {
	t.Helper()
	return run(t, dir, nil, "for-each-ref", "refs/rebasebot/in-progress")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// settings are the options every Git command of rebasebot starts with.
var settings = regexp.MustCompile(` (-c \S+|--attr-source=\S+)`)

// lasting runs args in a child on dir, killed before its nth lasting
// change, and returns the changes it reached. n 0 lets it finish.
func lasting(t *testing.T, dir string, n int, args ...string) []string {
	t.Helper()
	tmp := t.TempDir()
	program(t, filepath.Join(tmp, "git"), crashGit)
	log := filepath.Join(tmp, "log")
	p := start(t, dir, []string{crashAt + "=" + strconv.Itoa(n), crashLog + "=" + log,
		"REBASEBOT_TEST_PATH=" + os.Getenv("PATH"), "PATH=" + tmp + string(os.PathListSeparator) + os.Getenv("PATH"), "TMPDIR=" + tmp}, args...)
	err := p.Wait()
	var ee *exec.ExitError
	switch {
	case n == 0 && err != nil:
		t.Fatalf("%q: %v\n%s", args, err, p.out)
	case n > 0 && (!errors.As(err, &ee) || ee.ExitCode() != -1):
		t.Fatalf("%q was not killed before change %d: %v\n%s", args, n, err, p.out)
	}
	b, _ := os.ReadFile(log)
	changes := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	for i, c := range changes {
		changes[i] = settings.ReplaceAllString(c, "")
	}
	return changes
}

// digest is what a finished command leaves behind that a second run of it
// must reproduce.
func digest(r *report.Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "head %s outcome %s\n", r.Head, r.Outcome)
	for _, d := range r.Decisions {
		fmt.Fprintf(&b, "decision %s %s %s %s %s\n", d.ID, d.Kind, d.Status, d.Carry, d.Tree)
	}
	for _, res := range r.Results {
		fmt.Fprintf(&b, "result %s %s %s\n", res.Carry.SHA, res.Outcome, res.FinalTree)
	}
	if r.Repair != nil {
		fmt.Fprintf(&b, "repair %s %s\n", r.Repair.Carry, r.Repair.InitialTree)
	}
	if r.Stop != nil {
		fmt.Fprintf(&b, "stop %s\n", r.Stop.At)
	}
	if r.Publication != nil {
		fmt.Fprintf(&b, "published %s\n", r.Publication.PublishedHead)
	}
	return b.String()
}

// mine is what belongs to the user: their branches, index and files.
func mine(t *testing.T, dir string) string {
	t.Helper()
	c := &checker{t: t, dir: dir}
	return c.user()
}

// crashFork is a fork with three carries. The first conflicts with
// upstream, the second applies cleanly and the third edits the file the
// first one does.
func crashFork(t *testing.T) string {
	t.Helper()
	base := tree{"a.txt": text("a", 40, nil), "b.txt": text("b", 20, nil), "c.txt": text("c", 20, nil)}
	one := base.with(tree{"a.txt": text("a", 40, map[int]string{5: "fork five"})})
	two := one.with(tree{"b.txt": text("b", 20, map[int]string{3: "fork three"})})
	three := two.with(tree{"a.txt": text("a", 40, map[int]string{5: "fork five", 30: "fork thirty"})})
	up := base.with(tree{"a.txt": text("a", 40, map[int]string{5: "upstream five"}), "c.txt": text("c", 20, map[int]string{9: "upstream nine"})})
	return repository(t, base, []tree{up}, []tree{one, two, three})
}

// must runs a command that has to work.
func must(t *testing.T, dir string, args ...string) *report.Report {
	t.Helper()
	r, err := command(dir, args...)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	return r
}

// write replaces a.txt in the open repair worktree.
func write(t *testing.T, r *report.Report, edits map[int]string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.Repair.Worktree, "a.txt"), []byte(text("a", 40, edits).data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// published is dir's sync with its conflict resolved, published to a new
// remote beside it.
func published(t *testing.T, dir string) {
	t.Helper()
	remote := filepath.Join(filepath.Dir(dir), "origin.git")
	run(t, dir, nil, "init", "-q", "--bare", "-b", "main", remote)
	run(t, dir, nil, "remote", "add", "origin", remote)
	run(t, dir, nil, "push", "-q", "origin", "main", "upstream")
	must(t, dir, "sync")
	resolveFive(t, must(t, dir, "next"))
	must(t, dir, "continue")
	must(t, dir, "publish")
}

// newerUpstream gives upstream one more commit.
func newerUpstream(t *testing.T, dir string) {
	t.Helper()
	c := run(t, dir, []byte("upstream 2\n"), "commit-tree", "upstream^{tree}", "-p", "upstream")
	run(t, dir, nil, "update-ref", "refs/heads/upstream", strings.TrimSpace(c))
}

// pushed is what the remote beside dir shows of a publication: its
// branches and how many PRs and checks its forge holds.
func pushed(t *testing.T, dir string) string {
	t.Helper()
	remote := filepath.Join(filepath.Dir(dir), "origin.git")
	if !exists(remote) {
		return ""
	}
	out := run(t, remote, nil, "for-each-ref", "refs/heads")
	for _, kind := range []string{"pulls", "checks"} {
		n := 0
		filepath.WalkDir(filepath.Join(remote, local.DirName, kind), func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return nil
		})
		out += fmt.Sprintln(kind, n)
	}
	return out
}

func resolveFive(t *testing.T, r *report.Report) {
	write(t, r, map[int]string{5: "upstream five\nfork five"})
}

func TestCrashRecovery(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// setup prepares the repository and returns the command to kill.
		setup func(t *testing.T, dir string) []string
		// edit is text a repair worktree holds before the command, which
		// no crash may lose.
		edit string
		// short keeps the command in the normal suite. The others save
		// the way one of those does.
		short bool
	}{
		{"first sync", func(t *testing.T, dir string) []string { return []string{"sync"} }, "", true},
		{"sync again with a decision", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			resolveFive(t, must(t, dir, "next"))
			must(t, dir, "continue")
			return []string{"sync"}
		}, "", false},
		{"stopping replay", func(t *testing.T, dir string) []string { return []string{"sync", "all"} }, "", false},
		{"next", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			return []string{"next"}
		}, "", true},
		{"next --reset", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			resolveFive(t, must(t, dir, "next"))
			return []string{"next", "--reset"}
		}, "upstream five\nfork five", true},
		{"continue", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			resolveFive(t, must(t, dir, "next"))
			return []string{"continue"}
		}, "upstream five\nfork five", true},
		{"continue with a finding", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			write(t, must(t, dir, "next"), map[int]string{5: "upstream five"})
			return []string{"continue"}
		}, "", false},
		{"continue past the last stop", func(t *testing.T, dir string) []string {
			resolveFive(t, must(t, dir, "sync", "conflicts"))
			return []string{"continue"}
		}, "upstream five\nfork five", false},
		{"accept", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			write(t, must(t, dir, "next"), map[int]string{5: "upstream five"})
			must(t, dir, "continue")
			return []string{"accept", "intent-preserved"}
		}, "", false},
		{"drop", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			r := must(t, dir, "next")
			return []string{"drop", r.Repair.Carry}
		}, "", true},
		{"undo a drop", func(t *testing.T, dir string) []string {
			r := must(t, dir, "sync")
			must(t, dir, "drop", r.Results[0].Carry.SHA)
			return []string{"undrop", r.Results[0].Carry.SHA}
		}, "", false},
		{"arrange", func(t *testing.T, dir string) []string {
			r := must(t, dir, "sync")
			resolveFive(t, must(t, dir, "next"))
			must(t, dir, "continue")
			return []string{"arrange", fmt.Sprintf("pick %s\nfixup %s\npick %s\n", r.Results[0].Carry.SHA, r.Results[2].Carry.SHA, r.Results[1].Carry.SHA)}
		}, "", true},
		{"verify", func(t *testing.T, dir string) []string {
			must(t, dir, "sync")
			return []string{"verify"}
		}, "", true},
		{"publish", func(t *testing.T, dir string) []string {
			published(t, dir)
			r := must(t, dir, "sync")
			must(t, dir, "drop", r.Results[1].Carry.SHA)
			return []string{"publish"}
		}, "", false},
		{"publish over an older session", func(t *testing.T, dir string) []string {
			published(t, dir)
			newerUpstream(t, dir)
			must(t, dir, "sync")
			resolveFive(t, must(t, dir, "next"))
			must(t, dir, "continue")
			return []string{"publish"}
		}, "", true},
		{"resume in a fresh clone", func(t *testing.T, dir string) []string {
			published(t, dir)
			run(t, filepath.Dir(dir), nil, "clone", "-q", "origin.git", "clone")
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(filepath.Dir(dir), "clone"), dir); err != nil {
				t.Fatal(err)
			}
			return []string{"resume"}
		}, "", true},
		{"resume onto a newer upstream", func(t *testing.T, dir string) []string {
			published(t, dir)
			newerUpstream(t, dir)
			return []string{"resume", "upstream"}
		}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if !c.short && os.Getenv("REBASEBOT_CRASHES") != "all" {
				t.Skip("runs with REBASEBOT_CRASHES=all")
			}
			dir := crashFork(t)
			args := c.setup(t, dir)
			checkCrashes(t, dir, args, c.edit)
		})
	}
}

// checkCrashes kills args on dir before each lasting change and checks
// what the next commands find.
func checkCrashes(t *testing.T, dir string, args []string, edit string) {
	t.Helper()
	root, snaps := filepath.Dir(dir), t.TempDir()
	snap, crashed := filepath.Join(snaps, "before"), filepath.Join(snaps, "crashed")
	// copyTo makes to a copy of from, times included, as Git's index needs.
	copyTo := func(from, to string) {
		t.Helper()
		if out, err := exec.Command("sh", "-c", `rm -rf "$2" && cp -a "$1" "$2"`, "sh", from, to).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	copyTo(root, snap)
	user := mine(t, dir)
	was, _ := engine.LoadReport(dir, "")
	changes := lasting(t, dir, 0, args...)
	t.Logf("changes:\n%s", strings.Join(changes, "\n"))
	want := digest(must(t, dir, "verify")) + pushed(t, dir)
	for n := range changes {
		copyTo(snap, root)
		done := lasting(t, dir, n+1, args...)
		at := fmt.Sprintf("killed before %q", done[len(done)-1])
		// Whatever no ref keeps may be collected before anyone returns.
		run(t, dir, nil, "prune", "--expire=now")
		copyTo(root, crashed)

		got, err := engine.LoadReport(dir, "")
		switch {
		case err != nil && was != nil:
			t.Errorf("%s: the session cannot be read: %v", at, err)
		case err != nil && !strings.Contains(err.Error(), "no saved session"):
			t.Errorf("%s: %v", at, err)
		case err == nil:
			if was != nil && len(got.Decisions) < len(was.Decisions) {
				t.Errorf("%s: %d decisions, had %d", at, len(got.Decisions), len(was.Decisions))
			}
			if v, err := command(dir, "verify"); err != nil {
				t.Errorf("%s: verify: %v", at, err)
			} else if digest(v) != digest(got) {
				t.Errorf("%s: verify changed the session\n%s\nto\n%s", at, digest(got), digest(v))
			}
			copyTo(crashed, root)
		}
		if got == nil || digest(got)+pushed(t, dir) != want {
			if _, err := command(dir, args...); err != nil {
				t.Errorf("%s: rerun: %v", at, err)
			}
		}
		if v, err := command(dir, "verify"); err != nil {
			t.Errorf("%s: verify after the rerun: %v", at, err)
		} else if again := digest(v) + pushed(t, dir); again != want {
			t.Errorf("%s: the rerun gave\n%swant\n%s", at, again, want)
		}
		if refs := run(t, dir, nil, "for-each-ref", "refs/rebasebot/in-progress"); refs != "" {
			t.Errorf("%s: left %s", at, refs)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, ".git/rebasebot/*/.*.tmp")); len(left) > 0 {
			t.Errorf("%s: left %v", at, left)
		}
		if after := mine(t, dir); after != user {
			t.Errorf("%s: the user's checkout changed from\n%s\nto\n%s", at, user, after)
		}
		if edit != "" && !keeps(t, dir, edit) {
			t.Errorf("%s: %q is in no worktree, decision or backup", at, edit)
		}
	}
}

// keeps reports whether a.txt holds text in a repair worktree or a commit
// under refs/rebasebot.
func keeps(t *testing.T, dir, text string) bool {
	t.Helper()
	for _, ref := range strings.Fields(run(t, dir, nil, "for-each-ref", "--format=%(refname)", "refs/rebasebot")) {
		if b, err := try(dir, nil, "show", ref+":a.txt"); err == nil && strings.Contains(b, text) {
			return true
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, ".rebasebot/wt/*/*/a.txt"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), text) {
			return true
		}
	}
	return false
}
