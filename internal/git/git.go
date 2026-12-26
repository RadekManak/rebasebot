// Package git runs git commands against one repository. It knows how to
// start a process and return its output, nothing about merges or checks.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// Timeout bounds every git command and long-lived git process. A process
// that runs past it is killed with its children. REBASEBOT_GIT_TIMEOUT
// overrides it with a Go duration such as 90s. Supported refuses an invalid
// value, so a typo never goes unnoticed.
var Timeout = 20 * time.Minute

var errTimeout error

func init() {
	if v := os.Getenv("REBASEBOT_GIT_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errTimeout = fmt.Errorf("REBASEBOT_GIT_TIMEOUT=%q is not a positive duration such as 90s", v)
			return
		}
		Timeout = d
	}
}

// plainDriver stands in for every merge driver the caller configured. It
// is Git's own text merge, so a path marked merge=<name> merges as if the
// driver did not exist. The diff algorithm can decide whether there is a
// conflict, and Git's merge and merge-file have different defaults. Git
// gives up on the whole merge when a driver exits with more than 128, as
// merge-file does for binary files, where Git itself reports a conflict.
const plainDriver = "git merge-file --diff-algorithm=histogram --marker-size=%L -L %X -L %S -L %Y %A %O %B || exit 1"

// driverEnv holds plainDriver, and the stand-in for a configured driver named
// binary, which would replace Git's own. Options name them with --config-env,
// because Git ends the key of -c at the first "=", and the name of a driver
// can have one.
var driverEnv = []string{"REBASEBOT_PLAIN_DRIVER=" + plainDriver, "REBASEBOT_BINARY_DRIVER=exit 1"}

var (
	plainMu    sync.Mutex
	plainCache = map[string][]string{}
)

// pinned are Git's own defaults for the settings that change what a merge
// produces, what a diff lists or how a command prints it. A sync must not
// depend on who runs it.
var pinned = []string{
	"merge.default=text", "merge.conflictStyle=merge", "merge.renames=true", "merge.directoryRenames=conflict",
	"merge.renameLimit=7000", "merge.renormalize=false", "merge.verbosity=2",
	"diff.algorithm=default", "diff.renames=true", "diff.renameLimit=1000", "diff.context=3", "diff.interHunkContext=0",
	"diff.indentHeuristic=true", "diff.noprefix=false", "diff.mnemonicPrefix=false", "diff.srcPrefix=a/", "diff.dstPrefix=b/",
	"diff.relative=false", "diff.submodule=short", "diff.suppressBlankEmpty=false", "diff.orderFile=" + os.DevNull,
	"log.showRoot=true", "log.showSignature=false", "color.ui=false",
	"i18n.commitEncoding=UTF-8", "i18n.logOutputEncoding=UTF-8",
	"core.autocrlf=false", "core.safecrlf=false", "core.eol=lf", "core.attributesFile=" + os.DevNull, "core.hooksPath=" + os.DevNull,
	"diff.ignoreSubmodules=none", "submodule.recurse=false",
}

// listsChanges are the commands that leave out a submodule whose ignore
// setting says so, in the configuration or in .gitmodules.
var listsChanges = map[string]bool{"diff": true, "diff-tree": true, "log": true, "show": true, "status": true}

// readsObjects are the commands that match .gitattributes patterns and
// never touch a working tree. Git turns core.ignoreCase on by itself in a
// clone on a case-insensitive disk, which these must not follow: *.txt
// would match A.TXT there and nowhere else. Commands on a working tree
// need the setting as Git chose it.
var readsObjects = map[string]bool{"merge-tree": true, "check-attr": true, "diff-tree": true}

// pin adds the options that one command needs to answer the same
// everywhere.
func pin(args []string) []string {
	i := 0
	for i+1 < len(args) && args[i] == "-c" {
		i += 2
	}
	name := args[i]
	out := slices.Clone(args)
	if listsChanges[name] {
		out = slices.Insert(out, i+1, "--ignore-submodules=none")
	}
	if readsObjects[name] {
		out = slices.Insert(out, i, "-c", "core.ignoreCase=false")
	}
	return out
}

// plain returns the options that keep the caller's environment out of
// every command: the pinned settings hold, configured merge drivers become
// Git's own merge, and hooks do not run.
func (r Repo) plain() ([]string, error) {
	plainMu.Lock()
	defer plainMu.Unlock()
	if opts, ok := plainCache[r.Dir]; ok {
		return opts, nil
	}
	var opts []string
	for _, o := range pinned {
		opts = append(opts, "-c", o)
	}
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--null", "--get-regexp", `^merge\..+\.driver$`)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("git config: reading merge drivers: timed out after %s", Timeout)
	}
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && ee.ExitCode() == 1) {
		return nil, fmt.Errorf("git config: reading merge drivers: %w", err)
	}
	// Git's union driver keeps both sides of a conflict and calls the merge
	// clean, and nobody would look at what it made.
	seen := map[string]bool{"merge.union.driver": true}
	opts = append(opts, "--config-env=merge.union.driver=REBASEBOT_PLAIN_DRIVER")
	for _, rec := range strings.Split(string(out), "\x00") {
		key, _, _ := strings.Cut(rec, "\n")
		if key != "" && !seen[key] {
			seen[key] = true
			env := "REBASEBOT_PLAIN_DRIVER"
			if key == "merge.binary.driver" {
				env = "REBASEBOT_BINARY_DRIVER"
			}
			opts = append(opts, "--config-env="+key+"="+env)
		}
	}
	plainCache[r.Dir] = opts
	return opts, nil
}

// Repo is a local repository. Dir may be a worktree or a bare repository.
type Repo struct {
	Dir string
	// AttrSource pins .gitattributes lookups to a commit, so merges ignore
	// attribute files in the working tree and in the carries.
	AttrSource string
}

// Error is a failed git invocation with its stderr.
type Error struct {
	Args   []string
	Code   int
	Stderr string
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.Code, strings.TrimSpace(e.Stderr))
}

// ExitCode returns the exit code of a failed git command, or -1.
func ExitCode(err error) int {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return -1
}

// command builds a git command with the options every invocation shares.
func (r Repo) command(ctx context.Context, env []string, args ...string) (*exec.Cmd, error) {
	plain, err := r.plain()
	if err != nil {
		return nil, err
	}
	full := append([]string{"-c", "gc.auto=0", "-c", "core.quotePath=false", "-c", "commit.gpgSign=false"}, plain...)
	if r.AttrSource != "" {
		full = append(full, "--attr-source="+r.AttrSource)
	}
	full = append(full, pin(args)...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = r.Dir
	cmd.Env = append(append(os.Environ(), "GIT_LITERAL_PATHSPECS=1", "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1"), append(slices.Clone(driverEnv), env...)...)
	Group(cmd)
	return cmd, nil
}

// Run executes git with optional stdin and returns stdout. A non-zero exit
// is an *Error. For a code listed in ok, stdout comes with it.
func (r Repo) Run(stdin []byte, args []string, ok ...int) ([]byte, error) {
	return r.RunEnv(nil, stdin, args, ok...)
}

// RunEnv is Run with extra environment variables.
func (r Repo) RunEnv(env []string, stdin []byte, args []string, ok ...int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	cmd, err := r.command(ctx, env, args...)
	if err != nil {
		return nil, err
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err = cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("git %s: timed out after %s", strings.Join(args, " "), Timeout)
	}
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		code := ee.ExitCode()
		if slices.Contains(ok, code) {
			return out.Bytes(), &Error{Args: args, Code: code, Stderr: errb.String()}
		}
		return nil, &Error{Args: args, Code: code, Stderr: errb.String()}
	}
	return out.Bytes(), nil
}

// Autocrlf is core.autocrlf as whoever runs rebasebot set it, or "false".
// Every command here runs without it, but that person's own Git may have
// written a file with it, and then only the same setting reads it back.
func (r Repo) Autocrlf() (string, error) {
	out, err := r.RunEnv([]string{"GIT_CONFIG_NOSYSTEM=" + os.Getenv("GIT_CONFIG_NOSYSTEM")}, nil,
		[]string{"config", "--show-scope", "--null", "--get-all", "core.autocrlf"})
	if err != nil {
		return "", err
	}
	set := "false"
	for f := strings.Split(string(out), "\x00"); len(f) > 1; f = f[2:] {
		// The command scope holds the pinned setting.
		if f[0] != "command" {
			set = f[1]
		}
	}
	return set, nil
}

// Out runs git and returns trimmed stdout.
func (r Repo) Out(args ...string) (string, error) {
	b, err := r.Run(nil, args)
	return strings.TrimSpace(string(b)), err
}

// Text is b as the saved record can hold it: a byte that is not UTF-8,
// which a commit message may have, becomes the replacement character.
func Text(b []byte) string { return string([]rune(string(b))) }

// Lines runs git and splits stdout into non-empty lines.
func (r Repo) Lines(args ...string) ([]string, error) {
	s, err := r.Out(args...)
	if err != nil || s == "" {
		return nil, err
	}
	return strings.Split(s, "\n"), nil
}

// Commit resolves a revision to a full commit ID.
func (r Repo) Commit(rev string) (string, error) {
	return r.Out("rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
}

var (
	treeMu    sync.Mutex
	treeCache = map[[2]string]string{}
)

// Tree resolves a revision to a full tree ID. A full object ID, alone or
// followed by ^ steps, always names the same tree, so its answer is kept
// for the rest of the process.
func (r Repo) Tree(rev string) (string, error) {
	key := [2]string{r.Dir, rev}
	fixed := IsObjectID(strings.TrimRight(rev, "^"))
	if fixed {
		treeMu.Lock()
		tree, ok := treeCache[key]
		treeMu.Unlock()
		if ok {
			return tree, nil
		}
	}
	tree, err := r.Out("rev-parse", "--verify", "--end-of-options", rev+"^{tree}")
	if err == nil && fixed {
		treeMu.Lock()
		treeCache[key] = tree
		treeMu.Unlock()
	}
	return tree, err
}

// Branch returns the name of the checked-out branch, or "" when HEAD is
// detached. Git's own short name is heads/<name> beside a tag of that name.
func (r Repo) Branch() string {
	ref, _ := r.Out("symbolic-ref", "-q", "HEAD")
	return strings.TrimPrefix(ref, "refs/heads/")
}

// IsObjectID reports whether s is a full SHA-1 or SHA-256 object ID.
func IsObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

var (
	ancestorMu    sync.Mutex
	ancestorCache = map[[3]string]bool{}
)

// IsAncestor reports whether a is an ancestor of b.
func (r Repo) IsAncestor(a, b string) (bool, error) {
	fixed := IsObjectID(a) && IsObjectID(b)
	key := [3]string{r.Dir, a, b}
	if fixed {
		ancestorMu.Lock()
		ok, found := ancestorCache[key]
		ancestorMu.Unlock()
		if found {
			return ok, nil
		}
	}
	_, err := r.Run(nil, []string{"merge-base", "--is-ancestor", a, b}, 1)
	if err == nil {
		if fixed {
			ancestorMu.Lock()
			ancestorCache[key] = true
			ancestorMu.Unlock()
		}
		return true, nil
	}
	if ExitCode(err) == 1 {
		if fixed {
			ancestorMu.Lock()
			ancestorCache[key] = false
			ancestorMu.Unlock()
		}
		return false, nil
	}
	return false, err
}

// MergeBase returns the one merge base of a and b. No common history, or
// more than one base, is an error that names the bases.
func (r Repo) MergeBase(a, b string) (string, error) {
	bs, err := r.Lines("merge-base", "--all", a, b)
	if err != nil && ExitCode(err) != 1 {
		return "", err
	}
	switch len(bs) {
	case 0:
		return "", fmt.Errorf("%s and %s share no history", Short(a), Short(b))
	case 1:
		return bs[0], nil
	}
	for i := range bs {
		bs[i] = Short(bs[i])
	}
	return "", fmt.Errorf("%s and %s have %d merge bases: %s", Short(a), Short(b), len(bs), strings.Join(bs, ", "))
}

// Short cuts a commit ID to the twelve characters that messages show.
func Short(s string) string { return s[:min(12, len(s))] }

// Entries returns the "<mode> <type> <id>" entry of each path that tree
// has. A path it lacks is absent from the map.
func (r Repo) Entries(tree string, paths []string) (map[string]string, error) {
	got := map[string]string{}
	paths = slices.Compact(slices.Sorted(slices.Values(paths)))
	for len(paths) > 0 {
		n, size := 0, 0
		for n < len(paths) && n < 500 && size < 64<<10 {
			size += len(paths[n])
			n++
		}
		batch := paths[:n]
		paths = paths[n:]
		out, err := r.Run(nil, append([]string{"ls-tree", "-z", "--full-tree", tree, "--"}, batch...))
		if err != nil {
			return nil, err
		}
		for _, rec := range strings.Split(string(out), "\x00") {
			meta, name, ok := strings.Cut(rec, "\t")
			if _, found := slices.BinarySearch(batch, name); ok && found {
				got[name] = meta
			}
		}
	}
	return got, nil
}

var (
	emptyTreeMu    sync.Mutex
	emptyTreeCache = map[string]string{}
)

// EmptyTree returns the empty tree ID for the repository's hash.
func (r Repo) EmptyTree() (string, error) {
	emptyTreeMu.Lock()
	if id, ok := emptyTreeCache[r.Dir]; ok {
		emptyTreeMu.Unlock()
		return id, nil
	}
	emptyTreeMu.Unlock()
	b, err := r.Run([]byte{}, []string{"hash-object", "-t", "tree", "--stdin"})
	id := strings.TrimSpace(string(b))
	if err == nil && id != "" {
		emptyTreeMu.Lock()
		emptyTreeCache[r.Dir] = id
		emptyTreeMu.Unlock()
	}
	return id, err
}

// Shallow reports whether this clone lacks the older part of its history.
func (r Repo) Shallow() (bool, error) {
	out, err := r.Out("rev-parse", "--is-shallow-repository")
	return out == "true", err
}

// GitDir returns the absolute common git directory, shared by worktrees.
func (r Repo) GitDir() (string, error) {
	return r.Out("rev-parse", "--path-format=absolute", "--git-common-dir")
}

// WorktreeGitDir returns the absolute git directory of this worktree
// alone. A linked worktree has its own, which Git removes with the
// worktree; the main worktree's is the common git directory.
func (r Repo) WorktreeGitDir() (string, error) {
	return r.Out("rev-parse", "--path-format=absolute", "--git-dir")
}

// Process is a long-lived git process with pipes on both ends. It is
// killed with its children once it outlives Timeout.
type Process struct {
	cmd    *exec.Cmd
	ctx    context.Context
	cancel context.CancelFunc
	In     io.WriteCloser
	Out    io.Reader
	stderr lockedBuffer
}

// Start launches a long-lived git process.
func (r Repo) Start(args ...string) (*Process, error) {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	cmd, err := r.command(ctx, nil, args...)
	if err != nil {
		cancel()
		return nil, err
	}
	p := &Process{cmd: cmd, ctx: ctx, cancel: cancel}
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	p.In, p.Out = in, out
	return p, nil
}

// Close ends input and waits for the process.
func (p *Process) Close() error {
	defer p.cancel()
	p.In.Close()
	err := p.cmd.Wait()
	if p.ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("%s: timed out after %s", strings.Join(p.cmd.Args, " "), Timeout)
	}
	if err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(p.cmd.Args, " "), err, strings.TrimSpace(p.stderr.String()))
	}
	return nil
}

// Stderr returns what the process has written to stderr so far, and says
// so when the process was killed for running too long.
func (p *Process) Stderr() string {
	if p.ctx.Err() == context.DeadlineExceeded {
		return fmt.Sprintf("timed out after %s; %s", Timeout, p.stderr.String())
	}
	return p.stderr.String()
}

// lockedBuffer is a buffer the process writes while the caller reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
