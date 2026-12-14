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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// DefaultTimeout bounds each verify command. REBASEBOT_VERIFY_TIMEOUT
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

// Status is how a verify command ended.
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
var ErrInterrupted = errors.New("interrupted while running a verify command; its processes were stopped")

// env is the whole environment a command gets: enough to find tools and
// caches, and nothing that carries credentials, Git's location or a
// session such as SSH_AUTH_SOCK.
var env = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TZ", "TERM",
	"XDG_CACHE_HOME", "GOPATH", "GOCACHE", "GOMODCACHE", "GOTOOLCHAIN", "GOFLAGS"}

const (
	outputBytes = 64 << 10
	outputLines = 20
	lineBytes   = 400
)

// Step is one verify, regenerate or refresh command and the scripts it
// runs directly, as the destination pins them.
type Step struct {
	Command string
	Scripts []Script
}

// Run checks out commit fresh into a temporary directory outside the
// repository and runs each step there in order with sh -c, each under
// timeout. Commands share the checkout, so before each one Run checks
// that its scripts on disk still match their pinned chains, and refuses
// to run a script an earlier command replaced. The checkout and
// everything the commands leave in it are removed before Run returns.
func Run(g git.Repo, commit string, steps []Step, timeout time.Duration) ([]Result, error) {
	box, why := isolate(g, commit)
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

// Prepare checks out commit fresh into a temporary directory outside the
// repository, runs one preparation step there as Run does, and records
// every file the command leaves as a tree in g's object store. It returns
// the tree only when the command passed. The checkout is removed before
// Prepare returns.
func Prepare(g git.Repo, commit string, st Step, timeout time.Duration) (Result, string, error) {
	box, why := isolate(g, commit)
	defer box.remove()
	if why != "" {
		return broken([]Step{st}, why)[0], "", nil
	}
	res, err := box.run(g, st, timeout)
	if err != nil || res.Status != Passed {
		return res, "", err
	}
	tree, err := box.snapshot(g, commit)
	if err != nil {
		res.Status, res.ExitCode = Broken, -1
		res.Detail = "exited 0, but its files could not be recorded: " + err.Error()
		return res, "", nil
	}
	return res, tree, nil
}

// sandbox is one isolated checkout: src holds the files and tmp is the
// commands' TMPDIR.
type sandbox struct {
	root, src, tmp string
}

// isolate makes a sandbox with a fresh checkout of commit, or explains
// why it cannot.
func isolate(g git.Repo, commit string) (sandbox, string) {
	root, err := os.MkdirTemp("", "rebasebot-verify-")
	if err != nil {
		return sandbox{}, "cannot create a temporary directory: " + err.Error()
	}
	box := sandbox{root: root, src: filepath.Join(root, "src"), tmp: filepath.Join(root, "tmp")}
	if err := os.Mkdir(box.tmp, 0o700); err != nil {
		return box, err.Error()
	}
	if err := checkout(g, commit, box.src); err != nil {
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
	return run(st.Command, b.src, filepath.Join(b.root, "output"), b.tmp, timeout)
}

// snapshot writes the checkout's files as a tree into g's own object
// store. It starts from commit's index, so a command that changed the
// checkout's index or HEAD cannot hide a file, and reads no global
// configuration, excludes or attributes, so the tree holds the bytes the
// command left. Files the checkout's committed .gitignore ignores stay
// out, unless commit tracks them.
func (b sandbox) snapshot(g git.Repo, commit string) (string, error) {
	objects, err := g.Out("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", err
	}
	empty, err := g.EmptyTree()
	if err != nil {
		return "", err
	}
	env := []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_OBJECT_DIRECTORY=" + objects,
		"GIT_DIR=" + filepath.Join(b.src, ".git"), "GIT_WORK_TREE=" + b.src, "GIT_INDEX_FILE=" + filepath.Join(b.root, "index")}
	co := git.Repo{Dir: b.src, AttrSource: empty}
	for _, args := range [][]string{
		{"read-tree", commit},
		{"-c", "core.excludesFile=" + os.DevNull, "add", "-A", "--", "."},
	} {
		if _, err := co.RunEnv(env, nil, args); err != nil {
			return "", err
		}
	}
	out, err := co.RunEnv(env, nil, []string{"write-tree"})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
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
	header := fmt.Sprintf("blob %d\x00", len(b))
	if hexLen == 64 {
		h := sha256.New()
		h.Write([]byte(header))
		h.Write(b)
		return hex.EncodeToString(h.Sum(nil))
	}
	h := sha1.New()
	h.Write([]byte(header))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// checkout makes dst a new repository that borrows the caller's objects
// through alternates, detaches HEAD at commit and writes its files. The
// global and system config are off and attributes come from the empty
// tree, so no filter, hook or line-ending conversion runs and the files
// are the committed bytes. The commands can use Git, but none of its refs
// or config belong to the caller.
func checkout(g git.Repo, commit, dst string) error {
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
	if _, err := co.RunEnv(quiet, nil, []string{"update-ref", "--no-deref", "HEAD", commit}); err != nil {
		return err
	}
	_, err = co.RunEnv(quiet, nil, []string{"read-tree", "--reset", "-u", "HEAD"})
	return err
}

func run(command, dir, outPath, tmp string, timeout time.Duration) (Result, error) {
	res := Result{Command: command, ExitCode: -1}
	out, err := os.Create(outPath)
	if err != nil {
		res.Status, res.Detail = Broken, err.Error()
		return res, nil
	}
	defer out.Close()
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(sigCtx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Env = []string{"TMPDIR=" + tmp, "GIT_TERMINAL_PROMPT=0"}
	for _, k := range env {
		if v, ok := os.LookupEnv(k); ok {
			if k == "PATH" {
				v = absolutePath(v)
			}
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	group(cmd)
	start := time.Now()
	err = cmd.Start()
	if err != nil {
		res.Status, res.Detail = Broken, err.Error()
		return res, nil
	}
	err = cmd.Wait()
	res.Duration = time.Since(start).Round(time.Millisecond)
	killGroup(cmd)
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
// it, as Go's module cache does.
func removeAll(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	os.RemoveAll(dir)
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
