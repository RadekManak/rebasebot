// Package local is a forge over a bare Git repository on this machine. It
// stores pull requests and checks as files, so tests and dry runs publish
// without a network or credentials.
package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/git"
)

// Scheme starts every local PR URL, as in local:///srv/fork.git/pull/1.
const Scheme = "local://"

// DirName is the forge directory inside the bare repository when no
// other directory is given.
const DirName = "rebasebot-forge"

// Forge stores PRs under Dir for the bare repository Repo.
type Forge struct {
	Repo string
	Dir  string
}

// Open returns the forge for repo. An empty dir means repo/rebasebot-forge.
func Open(repo, dir string) (*Forge, error) {
	if !IsBare(repo) {
		return nil, fmt.Errorf("%s is not a bare Git repository", repo)
	}
	if dir == "" {
		dir = filepath.Join(repo, DirName)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Forge{Repo: repo, Dir: dir}, nil
}

// IsBare reports whether path is a bare Git repository.
func IsBare(path string) bool {
	for _, p := range []string{"HEAD", "objects", "refs"} {
		if _, err := os.Stat(filepath.Join(path, p)); err != nil {
			return false
		}
	}
	_, err := os.Stat(filepath.Join(path, ".git"))
	return errors.Is(err, os.ErrNotExist)
}

// RepoPath returns the bare repository a remote URL names, for a plain
// path or a file:// URL. base resolves a relative path. It returns false
// for any other URL.
func RepoPath(url, base string) (string, bool) {
	p := url
	if rest, ok := strings.CutPrefix(url, "file://"); ok {
		p = rest
	} else if strings.Contains(url, "://") || strings.Contains(strings.SplitN(url, "/", 2)[0], ":") && !filepath.IsAbs(url) {
		return "", false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	p = filepath.Clean(p)
	if e, err := filepath.EvalSymlinks(p); err == nil {
		p = e
	}
	if !IsBare(p) {
		return "", false
	}
	return p, true
}

// URL is the stable URL of PR n in repo.
func URL(repo string, n int) string {
	return Scheme + repo + "/pull/" + strconv.Itoa(n)
}

// ParseURL splits a local PR URL into its repository and number.
func ParseURL(u string) (string, int, error) {
	rest, ok := strings.CutPrefix(u, Scheme)
	if i := strings.LastIndex(rest, "/pull/"); ok && i >= 0 {
		repo := rest[:i]
		n, err := strconv.Atoi(rest[i+len("/pull/"):])
		if err == nil && n > 0 && filepath.IsAbs(repo) {
			return filepath.Clean(repo), n, nil
		}
	}
	return "", 0, fmt.Errorf("%q is not a local PR URL; this build reads %s<bare-repo>/pull/<n>", u, Scheme)
}

func (f *Forge) pullPath(n int) string {
	return filepath.Join(f.Dir, "pulls", strconv.Itoa(n)+".json")
}

func (f *Forge) checkPath(head, name string) string {
	return filepath.Join(f.Dir, "checks", head, name+".json")
}

func (f *Forge) read(n int) (*forge.PR, error) {
	b, err := os.ReadFile(f.pullPath(n))
	if err != nil {
		return nil, err
	}
	var pr forge.PR
	if err := json.Unmarshal(b, &pr); err != nil {
		return nil, fmt.Errorf("local forge PR %s is damaged: %w", f.pullPath(n), err)
	}
	if pr.State == forge.Open {
		// An open PR's head is whatever its branch holds now, or empty when
		// the branch is gone.
		pr.HeadSHA, _ = git.Repo{Dir: f.Repo}.Out("rev-parse", "--verify", "-q", "refs/heads/"+pr.HeadBranch)
	}
	return &pr, nil
}

func (f *Forge) write(pr forge.PR) error {
	if pr.Labels == nil {
		pr.Labels = []string{}
	}
	b, _ := json.MarshalIndent(pr, "", "  ")
	if err := WriteAtomic(f.pullPath(pr.Number), append(b, '\n'), nil); err != nil {
		return err
	}
	// The body also lands as Markdown for people reading the directory.
	return WriteAtomic(strings.TrimSuffix(f.pullPath(pr.Number), ".json")+".md", []byte(pr.Title+"\n\n"+pr.Body), nil)
}

func (f *Forge) numbers() ([]int, error) {
	es, err := os.ReadDir(filepath.Join(f.Dir, "pulls"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ns []int
	for _, e := range es {
		if s, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			if n, err := strconv.Atoi(s); err == nil && n > 0 {
				ns = append(ns, n)
			}
		}
	}
	slices.Sort(ns)
	return ns, nil
}

func (f *Forge) PRs(repo, branch string) ([]forge.PR, error) {
	ns, err := f.numbers()
	if err != nil {
		return nil, err
	}
	var out []forge.PR
	for _, n := range ns {
		pr, err := f.read(n)
		if err != nil {
			return nil, err
		}
		if pr.HeadRepo == repo && pr.HeadBranch == branch {
			out = append(out, *pr)
		}
	}
	return out, nil
}

func (f *Forge) Get(url string) (*forge.PR, error) {
	repo, n, err := ParseURL(url)
	if err != nil {
		return nil, err
	}
	if repo != f.Repo {
		return nil, fmt.Errorf("%s belongs to %s, not %s", url, repo, f.Repo)
	}
	pr, err := f.read(n)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no PR #%d in the local forge %s", n, f.Dir)
	}
	return pr, err
}

// Create opens a PR with the next free number.
func (f *Forge) Create(pr forge.PR) (*forge.PR, error) {
	if err := os.MkdirAll(filepath.Join(f.Dir, "pulls"), 0o755); err != nil {
		return nil, err
	}
	ns, err := f.numbers()
	if err != nil {
		return nil, err
	}
	pr.Number = 1
	if len(ns) > 0 {
		pr.Number = ns[len(ns)-1] + 1
	}
	pr.URL = URL(f.Repo, pr.Number)
	pr.State = forge.Open
	// O_EXCL claims the number, so two writers never share one.
	fh, err := os.OpenFile(f.pullPath(pr.Number), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot claim PR #%d in %s: %w", pr.Number, f.Dir, err)
	}
	fh.Close()
	if err := f.write(pr); err != nil {
		return nil, err
	}
	return f.read(pr.Number)
}

func (f *Forge) Update(was, want forge.PR) (*forge.PR, error) {
	cur, err := f.read(want.Number)
	if err != nil {
		return nil, err
	}
	if cur.State != forge.Open {
		return nil, fmt.Errorf("PR #%d is %s; rebasebot never reopens it", want.Number, cur.State)
	}
	if want.Title != was.Title {
		cur.Title = want.Title
	}
	if want.Body != was.Body {
		cur.Body = want.Body
	}
	if want.Draft != was.Draft {
		cur.Draft = want.Draft
	}
	cur.Labels = forge.Added(forge.Added(want.Labels, was.Labels), cur.Labels)
	cur.Labels = append(cur.Labels, forge.Added(cur.Labels, forge.Added(was.Labels, want.Labels))...)
	if err := f.write(*cur); err != nil {
		return nil, err
	}
	return f.read(want.Number)
}

// SetState closes or merges a PR, as a person would on a real forge. A
// closed PR keeps the head it had.
func (f *Forge) SetState(n int, s forge.State) error {
	cur, err := f.read(n)
	if err != nil {
		return err
	}
	cur.State = s
	return f.write(*cur)
}

func (f *Forge) Check(head, name string) (*forge.CheckRun, error) {
	b, err := os.ReadFile(f.checkPath(head, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c forge.CheckRun
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("local forge check %s is damaged: %w", f.checkPath(head, name), err)
	}
	return &c, nil
}

func (f *Forge) PostCheck(c forge.CheckRun) error {
	p := f.checkPath(c.HeadSHA, c.Name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return WriteAtomic(p, append(b, '\n'), nil)
}

// WriteAtomic writes through a unique temporary file in the same directory
// and renames it into place, so concurrent writers never share a temporary
// file. beforeRename, which may be nil, runs between the two.
func WriteAtomic(path string, data []byte, beforeRename func(path string)) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		if beforeRename != nil {
			beforeRename(path)
		}
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
