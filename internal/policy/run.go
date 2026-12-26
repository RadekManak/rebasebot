package policy

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/pathmatch"
)

// DefaultTimeout bounds each repository command. REBASEBOT_VERIFY_TIMEOUT
// overrides it with a Go duration such as 45m.
const DefaultTimeout = 30 * time.Minute

// Timeout reads REBASEBOT_VERIFY_TIMEOUT. An invalid value is an error,
// so a typo never removes the bound.
func Timeout() (time.Duration, error) {
	v := os.Getenv("REBASEBOT_VERIFY_TIMEOUT")
	if v == "" {
		return DefaultTimeout, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("REBASEBOT_VERIFY_TIMEOUT=%q is not a positive duration such as 45m", v)
	}
	return d, nil
}

// Status is how a repository command ended.
type Status string

const (
	Passed   Status = "passed"
	Failed   Status = "failed"
	TimedOut Status = "timed-out"
	// Blocked means the command did not run because a script it names
	// changed in the checkout.
	Blocked Status = "blocked"
	// Broken means the command could not run at all.
	Broken Status = "error"
)

// Result is one command's run.
type Result struct {
	Command  string
	Status   Status
	ExitCode int
	Duration time.Duration
	// Output holds the last lines of combined stdout and stderr.
	Output []string
	// Detail says why a command could not run or how it was stopped.
	Detail string
}

// ErrInterrupted reports that the caller was interrupted while a command
// ran. The command's process group was killed and its checkout removed.
var ErrInterrupted = errors.New("interrupted while running a repository command; its processes were stopped")

// env is the whole environment a command gets: enough to find tools and
// caches. Variables that carry credentials, Git's location or a session
// such as SSH_AUTH_SOCK are left out so that no command uses them by
// accident. That is no barrier: the command runs as the caller's user and
// can read the caller's files and processes.
var env = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TZ", "TERM",
	"XDG_CACHE_HOME", "GOPATH", "GOCACHE", "GOMODCACHE", "GOTOOLCHAIN", "GOFLAGS"}

// Passes reports whether commands get the caller's variable of this name.
func Passes(name string) bool { return slices.Contains(env, name) }

const (
	outputBytes = 64 << 10
	outputLines = 20
	lineBytes   = 400
)

// Step is one command and the scripts it runs directly, as the
// destination pins them.
type Step struct {
	Command string
	Scripts []Script
}

// Inputs are what every command on a candidate gets from the sync: its
// pinned commits, in the environment, and its Git identity, in the
// checkout's configuration. Empty fields are omitted. Each commit must be
// a full SHA that resolves in the isolated checkout.
type Inputs struct {
	// Onto is the pinned upstream commit (REBASEBOT_ONTO).
	Onto string
	// Dest is the pinned destination tip (REBASEBOT_DEST).
	Dest string
	// Base is the previous upstream commit the plan reproduced on
	// (REBASEBOT_BASE).
	Base string
	// Name and Email are the caller's Git identity, for a command that
	// commits in its checkout.
	Name, Email string
}

func (in Inputs) vars() [][2]string {
	var out [][2]string
	for _, kv := range [][2]string{
		{"REBASEBOT_ONTO", in.Onto},
		{"REBASEBOT_DEST", in.Dest},
		{"REBASEBOT_BASE", in.Base},
	} {
		if kv[1] != "" {
			out = append(out, kv)
		}
	}
	return out
}

// Run checks out commit fresh into a temporary directory outside the
// repository and runs each step there in order with sh -c, each under
// timeout. Non-empty fields of in are passed as REBASEBOT_ONTO,
// REBASEBOT_DEST and REBASEBOT_BASE after verifying each resolves as a
// commit in the isolated checkout. Commands share the checkout, so
// before each one Run checks that its scripts on disk still match their
// pinned chains, and refuses to run a script an earlier command
// replaced. The checkout and everything the commands leave in it are
// removed before Run returns.
func Run(g git.Repo, commit string, steps []Step, in Inputs, timeout time.Duration) ([]Result, error) {
	box, why := isolate(g, commit, in)
	defer box.remove()
	if why != "" {
		return broken(steps, why), nil
	}
	var out []Result
	for _, st := range steps {
		res, err := box.run(g, st, timeout)
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

// Written is what a preparation command left in its checkout.
type Written struct {
	// Tree holds its files. It is empty unless the command passed.
	Tree string
	// Ignored are the files in Tree that .gitignore matches, taken because
	// the command declares them as outputs.
	Ignored []string
	// LeftOut are files that .gitignore matches and no output names, so
	// they are not in Tree. Only those that look meant for the repository
	// are listed: the command added them to Git itself, or they lie in a
	// directory with files of the tree. A build cache or a tool's directory
	// is neither.
	LeftOut []string
}

// Prepare checks out commit fresh into a temporary directory outside the
// repository, runs one preparation step there as Run does, and records
// the files the command leaves as a tree in g's object store. outputs are
// the path patterns the command declares. The checkout is removed before
// Prepare returns.
func Prepare(g git.Repo, commit string, st Step, outputs []string, in Inputs, timeout time.Duration) (Result, Written, error) {
	box, why := isolate(g, commit, in)
	defer box.remove()
	if why != "" {
		return broken([]Step{st}, why)[0], Written{}, nil
	}
	res, err := box.run(g, st, timeout)
	if err != nil || res.Status != Passed {
		return res, Written{}, err
	}
	w, err := box.snapshot(g, commit, outputs)
	if err != nil {
		res.Status, res.ExitCode = Broken, -1
		res.Detail = "exited 0, but its files could not be recorded: " + err.Error()
		return res, Written{}, nil
	}
	return res, w, nil
}

// sandbox is one isolated checkout: src holds the files, tmp is the
// commands' TMPDIR, and extra holds the pinned input environment
// variables.
type sandbox struct {
	root, src, tmp string
	extra          []string
}

// isolate makes a sandbox with a fresh checkout of commit, or explains
// why it cannot.
func isolate(g git.Repo, commit string, in Inputs) (sandbox, string) {
	var extra []string
	for _, kv := range in.vars() {
		if !git.IsObjectID(kv[1]) {
			return sandbox{}, fmt.Sprintf("%s=%q is not a full commit SHA", kv[0], kv[1])
		}
		extra = append(extra, kv[0]+"="+kv[1])
	}
	root, err := os.MkdirTemp("", "rebasebot-verify-")
	if err != nil {
		return sandbox{}, "cannot create a temporary directory: " + err.Error()
	}
	box := sandbox{root: root, src: filepath.Join(root, "src"), tmp: filepath.Join(root, "tmp"), extra: extra}
	if err := os.Mkdir(box.tmp, 0o700); err != nil {
		return box, err.Error()
	}
	if err := checkout(g, commit, box.src, in); err != nil {
		return box, "cannot check out " + commit + " in isolation: " + err.Error()
	}
	return box, ""
}

func (b sandbox) remove() {
	if b.root != "" {
		removeAll(b.root)
	}
}

// run runs one step in the sandbox, unless a script it names no longer
// matches its pinned chain on disk.
func (b sandbox) run(g git.Repo, st Step, timeout time.Duration) (Result, error) {
	if why, err := onDisk(g, b.src, st.Scripts); err != nil {
		return Result{}, err
	} else if why != "" {
		return Result{Command: st.Command, Status: Blocked, ExitCode: -1, Detail: why}, nil
	}
	return run(context.Background(), st.Command, b.src, filepath.Join(b.root, "output"), b.tmp, b.extra, timeout)
}

// snapshot writes the checkout's files as a tree into g's own object
// store. It starts from commit's index, so a command that changed the
// checkout's index or HEAD cannot hide a file, and reads no global
// configuration, excludes or attributes, so the tree holds the bytes the
// command left. A file the checkout's .gitignore ignores stays out, unless
// commit tracks it or one of outputs names it.
func (b sandbox) snapshot(g git.Repo, commit string, outputs []string) (Written, error) {
	objects, err := g.Out("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return Written{}, err
	}
	empty, err := g.EmptyTree()
	if err != nil {
		return Written{}, err
	}
	quiet := []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	env := append(slices.Clone(quiet), "GIT_OBJECT_DIRECTORY="+objects,
		"GIT_DIR="+filepath.Join(b.src, ".git"), "GIT_WORK_TREE="+b.src, "GIT_INDEX_FILE="+filepath.Join(b.root, "index"))
	co := git.Repo{Dir: b.src, AttrSource: empty}
	noExcludes := []string{"-c", "core.excludesFile=" + os.DevNull}
	list := func(env []string, args ...string) ([]string, error) {
		out, err := co.RunEnv(env, nil, args)
		if err != nil || len(out) == 0 {
			return nil, err
		}
		return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
	}
	for _, args := range [][]string{
		{"read-tree", commit},
		append(slices.Clone(noExcludes), "add", "-A", "--", "."),
	} {
		if _, err := co.RunEnv(env, nil, args); err != nil {
			return Written{}, err
		}
	}
	ignored, err := list(env, append(slices.Clone(noExcludes), "ls-files", "-z", "--others", "--ignored", "--exclude-standard")...)
	if err != nil {
		return Written{}, err
	}
	var w Written
	var rest []string
	named := namesPath(outputs)
	for _, p := range ignored {
		if pathmatch.Any(named, p) {
			w.Ignored = append(w.Ignored, p)
		} else {
			rest = append(rest, p)
		}
	}
	if len(w.Ignored) > 0 {
		add := []string{"add", "--force", "--pathspec-from-file=-", "--pathspec-file-nul"}
		if _, err := co.RunEnv(env, []byte(strings.Join(w.Ignored, "\x00")), add); err != nil {
			return Written{}, err
		}
	}
	if len(rest) > 0 {
		meant := map[string]bool{}
		taken, err := list(env, "ls-files", "-z")
		if err != nil {
			return Written{}, err
		}
		for _, p := range taken {
			meant[path.Dir(p)+"/"] = true
		}
		// What the command added to Git itself is in its index or its HEAD.
		// Either may be gone or damaged, which hides nothing from the tree.
		staged, _ := list(quiet, "ls-files", "-z")
		committed, _ := list(quiet, "ls-tree", "-r", "-z", "--name-only", "HEAD")
		for _, p := range append(staged, committed...) {
			meant[p] = true
		}
		for _, p := range rest {
			if meant[p] || meant[path.Dir(p)+"/"] {
				w.LeftOut = append(w.LeftOut, p)
			}
		}
	}
	out, err := co.RunEnv(env, nil, []string{"write-tree"})
	if err != nil {
		return Written{}, err
	}
	w.Tree = strings.TrimSpace(string(out))
	return w, nil
}

// namesPath returns the patterns that name something. One made of
// wildcards alone, such as **, allows the command to change anything, but
// taking every ignored file for it would commit caches and built tools.
func namesPath(patterns []string) []string {
	return slices.DeleteFunc(slices.Clone(patterns), func(p string) bool { return strings.Trim(p, "*?/") == "" })
}

func broken(steps []Step, detail string) []Result {
	var out []Result
	for _, st := range steps {
		out = append(out, Result{Command: st.Command, Status: Broken, ExitCode: -1, Detail: detail})
	}
	return out
}

// onDisk explains how the checkout no longer matches a script's pinned
// chain, or returns empty. A path the tree does not have may be created
// by an earlier command, such as a binary make builds.
func onDisk(g git.Repo, src string, scripts []Script) (string, error) {
	for _, sc := range scripts {
		for _, l := range sc.Chain {
			if l.Mode == "absent" || l.Mode == "outside" {
				break
			}
			full := filepath.Join(src, filepath.FromSlash(l.Path))
			fi, err := os.Lstat(full)
			changed := "an earlier command replaced " + l.Path + ", which this command runs through " + sc.Path
			if err != nil {
				return "an earlier command removed " + l.Path + ", which this command runs through " + sc.Path, nil
			}
			switch l.Mode {
			case "040000":
				if !fi.IsDir() {
					return changed, nil
				}
			case "120000":
				want, err := g.Run(nil, []string{"cat-file", "blob", l.OID})
				if err != nil {
					return "", err
				}
				if got, err := os.Readlink(full); err != nil || got != string(want) {
					return changed, nil
				}
			default:
				if !fi.Mode().IsRegular() || (fi.Mode()&0o100 != 0) != (l.Mode == "100755") {
					return changed, nil
				}
				b, err := os.ReadFile(full)
				if err != nil || blobID(b, len(l.OID)) != l.OID {
					return changed, nil
				}
			}
		}
	}
	return "", nil
}

// blobID hashes content as a Git blob with the repository's hash, which
// the length of its object IDs names.
func blobID(b []byte, hexLen int) string {
	h := sha1.New()
	if hexLen == 64 {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// checkout makes dst a new repository that borrows the caller's objects
// through alternates, detaches HEAD at commit and writes its files. The
// global and system config are off and attributes come from the empty
// tree, so no filter, hook or line-ending conversion runs and the files
// are the committed bytes. The commands can use Git and resolve the
// pinned input commits in in by SHA, and commit with the identity in in.
// None of the caller's refs, tags or other config are copied in.
func checkout(g git.Repo, commit, dst string, in Inputs) error {
	objects, err := g.Out("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	empty, err := g.EmptyTree()
	if err != nil {
		return err
	}
	quiet := []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	if _, err := (git.Repo{Dir: filepath.Dir(dst)}).RunEnv(quiet, nil, []string{"init", "-q", "--template=", dst}); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dst, ".git", "objects", "info", "alternates"), []byte(objects+"\n"), 0o644); err != nil {
		return err
	}
	co := git.Repo{Dir: dst, AttrSource: empty}
	for _, kv := range in.vars() {
		if _, err := co.RunEnv(quiet, nil, []string{"cat-file", "-e", kv[1] + "^{commit}"}); err != nil {
			return fmt.Errorf("%s=%s does not resolve as a commit in the isolated checkout: %w", kv[0], kv[1], err)
		}
	}
	for _, kv := range [][2]string{{"user.name", in.Name}, {"user.email", in.Email}} {
		if kv[1] == "" {
			continue
		}
		if _, err := co.RunEnv(quiet, nil, []string{"config", kv[0], kv[1]}); err != nil {
			return err
		}
	}
	if _, err := co.RunEnv(quiet, nil, []string{"update-ref", "--no-deref", "HEAD", commit}); err != nil {
		return err
	}
	_, err = co.RunEnv(quiet, nil, []string{"-c", "checkout.workers=0", "read-tree", "--reset", "-u", "HEAD"})
	return err
}

// passed is the caller's part of a command's environment.
func passed() []string {
	var out []string
	for _, k := range env {
		if v, ok := os.LookupEnv(k); ok {
			if k == "PATH" {
				v = absolutePath(v)
			}
			out = append(out, k+"="+v)
		}
	}
	return out
}

// run runs command with sh -c in dir and keeps its output in outPath. The
// end of parent interrupts it, as a signal to the caller does.
func run(parent context.Context, command, dir, outPath, tmp string, extra []string, timeout time.Duration) (Result, error) {
	res := Result{Command: command, ExitCode: -1}
	out, err := os.Create(outPath)
	if err != nil {
		res.Status, res.Detail = Broken, err.Error()
		return res, nil
	}
	defer out.Close()
	sigCtx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(sigCtx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Env = append([]string{"TMPDIR=" + tmp, "GIT_TERMINAL_PROMPT=0"}, passed()...)
	cmd.Env = append(cmd.Env, extra...)
	git.Group(cmd)
	start := time.Now()
	err = cmd.Start()
	if err != nil {
		res.Status, res.Detail = Broken, err.Error()
		return res, nil
	}
	err = cmd.Wait()
	res.Duration = time.Since(start).Round(time.Millisecond)
	git.KillGroup(cmd)
	res.Output = tail(outPath)
	var ee *exec.ExitError
	switch {
	case sigCtx.Err() != nil:
		return res, ErrInterrupted
	case ctx.Err() == context.DeadlineExceeded:
		res.Status, res.Detail = TimedOut, fmt.Sprintf("ran past the %s limit; its process group was killed", timeout)
	case err == nil:
		res.Status, res.ExitCode = Passed, 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		res.Status, res.ExitCode = Failed, ee.ExitCode()
	case errors.As(err, &ee):
		res.Status, res.Detail = Failed, "stopped by "+ee.String()
	default:
		res.Status, res.Detail = Broken, err.Error()
	}
	return res, nil
}

// tail returns the last lines of a command's output, each bounded.
func tail(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > outputBytes {
		f.Seek(-outputBytes, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, outputBytes))
	text := strings.ToValidUTF8(strings.TrimRight(string(b), "\n"), "�")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > outputLines {
		lines = lines[len(lines)-outputLines:]
	}
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		if len(l) > lineBytes {
			l = strings.ToValidUTF8(l[:lineBytes], "") + "…"
		}
		lines[i] = l
	}
	return lines
}

// removeAll deletes dir even when a command left read-only directories in
// it, as Go's module cache does. Large checkouts (such as src/) have their
// top-level children deleted in parallel so cleanup scales with CPU cores.
func removeAll(dir string) {
	parallelRemoveChildren(filepath.Join(dir, "src"))
	if os.RemoveAll(dir) == nil {
		return
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	parallelRemoveChildren(filepath.Join(dir, "src"))
	os.RemoveAll(dir)
}

func parallelRemoveChildren(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= 1 {
		return
	}
	// Expand one level deeper for subdirectories with many top-level packages
	// (e.g. apps/, packages/) while keeping a bounded job list.
	var targets []string
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() && e.Name() != ".git" {
			if sub, serr := os.ReadDir(p); serr == nil && len(sub) > 1 {
				for _, se := range sub {
					targets = append(targets, filepath.Join(p, se.Name()))
				}
				continue
			}
		}
		targets = append(targets, p)
	}
	workers := min(len(targets), max(1, min(runtime.NumCPU(), 8)))
	ch := make(chan string, len(targets))
	for _, t := range targets {
		ch <- t
	}
	close(ch)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range ch {
				_ = os.RemoveAll(p)
			}
		}()
	}
	wg.Wait()
}

// absolutePath drops empty and relative PATH entries, which would let a
// bare command name such as check run a file from the candidate's
// checkout that no pin covers.
func absolutePath(v string) string {
	var keep []string
	for _, d := range filepath.SplitList(v) {
		if filepath.IsAbs(d) {
			keep = append(keep, d)
		}
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}
