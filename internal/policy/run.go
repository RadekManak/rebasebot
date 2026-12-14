package policy

import (
	"context"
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
	// Broken means the command could not run at all.
	Broken Status = "error"
)

// Result is one verify command's run.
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

// Run checks out commit fresh into a temporary directory outside the
// repository and runs each command there in order with sh -c, each under
// timeout. The checkout and everything the commands leave in it are
// removed before Run returns.
func Run(g git.Repo, commit string, commands []string, timeout time.Duration) ([]Result, error) {
	root, err := os.MkdirTemp("", "rebasebot-verify-")
	if err != nil {
		return broken(commands, "cannot create a temporary directory: "+err.Error()), nil
	}
	defer removeAll(root)
	src, tmp := filepath.Join(root, "src"), filepath.Join(root, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return broken(commands, err.Error()), nil
	}
	if err := checkout(g, commit, src); err != nil {
		return broken(commands, "cannot check out "+commit+" in isolation: "+err.Error()), nil
	}
	var out []Result
	for _, c := range commands {
		res, err := run(c, src, filepath.Join(root, "output"), tmp, timeout)
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

func broken(commands []string, detail string) []Result {
	var out []Result
	for _, c := range commands {
		out = append(out, Result{Command: c, Status: Broken, ExitCode: -1, Detail: detail})
	}
	return out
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
