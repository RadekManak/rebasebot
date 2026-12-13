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
	"strings"
)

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

// Command builds a git command with the options every invocation shares.
func (r Repo) Command(ctx context.Context, args ...string) *exec.Cmd {
	full := []string{"-c", "gc.auto=0", "-c", "core.quotePath=false", "-c", "commit.gpgSign=false"}
	if r.AttrSource != "" {
		full = append(full, "--attr-source="+r.AttrSource)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_LITERAL_PATHSPECS=1", "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	return cmd
}

// Run executes git with optional stdin and returns stdout. A non-zero exit
// is an *Error, unless the code is listed in ok.
func (r Repo) Run(stdin []byte, args []string, ok ...int) ([]byte, error) {
	cmd := r.Command(context.Background(), args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return nil, err
		}
		code := ee.ExitCode()
		for _, c := range ok {
			if c == code {
				return out.Bytes(), &Error{Args: args, Code: code, Stderr: errb.String()}
			}
		}
		return nil, &Error{Args: args, Code: code, Stderr: errb.String()}
	}
	return out.Bytes(), nil
}

// Out runs git and returns trimmed stdout.
func (r Repo) Out(args ...string) (string, error) {
	b, err := r.Run(nil, args)
	return strings.TrimSpace(string(b)), err
}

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

// Tree resolves a revision to a full tree ID.
func (r Repo) Tree(rev string) (string, error) {
	return r.Out("rev-parse", "--verify", "--end-of-options", rev+"^{tree}")
}

// IsAncestor reports whether a is an ancestor of b.
func (r Repo) IsAncestor(a, b string) (bool, error) {
	_, err := r.Run(nil, []string{"merge-base", "--is-ancestor", a, b}, 1)
	if err == nil {
		return true, nil
	}
	if ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// EmptyTree returns the empty tree ID for the repository's hash.
func (r Repo) EmptyTree() (string, error) {
	b, err := r.Run([]byte{}, []string{"hash-object", "-t", "tree", "--stdin"})
	return strings.TrimSpace(string(b)), err
}

// GitDir returns the absolute common git directory, shared by worktrees.
func (r Repo) GitDir() (string, error) {
	return r.Out("rev-parse", "--path-format=absolute", "--git-common-dir")
}

// Process is a long-lived git process with pipes on both ends.
type Process struct {
	cmd    *exec.Cmd
	In     io.WriteCloser
	Out    io.Reader
	stderr bytes.Buffer
}

// Start launches a long-lived git process.
func (r Repo) Start(args ...string) (*Process, error) {
	cmd := r.Command(context.Background(), args...)
	p := &Process{cmd: cmd}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p.In, p.Out = in, out
	return p, nil
}

// Close ends input and waits for the process.
func (p *Process) Close() error {
	p.In.Close()
	if err := p.cmd.Wait(); err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(p.cmd.Args, " "), err, strings.TrimSpace(p.stderr.String()))
	}
	return nil
}

// Stderr returns what the process has written to stderr so far.
func (p *Process) Stderr() string { return p.stderr.String() }
