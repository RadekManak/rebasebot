package verify

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// objects reads the content of Git objects through long-lived `git cat-file`
// processes: one for each goroutine that reads at the same time as others.
type objects struct {
	g    git.Repo
	mu   sync.Mutex
	idle []*reader
}

// reader is one of those processes, which answers one request at a time.
type reader struct {
	batch *git.Process
	out   *bufio.Reader
}

// openObjects starts the first process, so that a failure shows at once.
func openObjects(g git.Repo) (*objects, error) {
	o := &objects{g: g}
	r, err := o.take()
	if err != nil {
		return nil, err
	}
	o.give(r)
	return o, nil
}

// take returns a reader that nobody else uses until give gets it back.
func (o *objects) take() (*reader, error) {
	o.mu.Lock()
	if n := len(o.idle); n > 0 {
		r := o.idle[n-1]
		o.idle = o.idle[:n-1]
		o.mu.Unlock()
		return r, nil
	}
	o.mu.Unlock()
	batch, err := o.g.Start("cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	return &reader{batch: batch, out: bufio.NewReader(batch.Out)}, nil
}

func (o *objects) give(r *reader) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.idle = append(o.idle, r)
}

// close stops the processes. No read may be under way.
func (o *objects) close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	var errs []error
	for _, r := range o.idle {
		errs = append(errs, r.batch.Close())
	}
	o.idle = nil
	return errors.Join(errs...)
}

// File modes as Git writes them.
const (
	modeNone    = "000000"
	modeExec    = "100755"
	modeLink    = "120000"
	modeProject = "160000"
	modeTree    = "040000"
)

// entry is the file a tree holds at a path. The zero entry is no file.
type entry struct {
	mode, oid string
}

func entryOf(mode, oid string) entry {
	if mode == modeNone || mode == modeTree {
		return entry{}
	}
	return entry{mode, oid}
}

// file reports whether e has content of its own: a submodule has none.
func (e entry) file() bool { return e.oid != "" && e.mode != modeProject }

// text is e with only what decides its lines: not whether it can be run.
func (e entry) text() entry {
	if e.file() {
		e.mode = ""
	}
	return e
}

// kind says what e is.
func (e entry) kind() string {
	switch e.mode {
	case "":
		return "no file"
	case modeExec:
		return "an executable file"
	case modeLink:
		return "a symlink"
	case modeProject:
		return "a submodule"
	}
	return "a regular file"
}

// entries looks up each path in tree. A directory is no file.
func entries(g git.Repo, tree string, paths []string) ([]entry, error) {
	got, err := g.Entries(tree, paths)
	if err != nil {
		return nil, err
	}
	out := make([]entry, len(paths))
	for i, p := range paths {
		if f := strings.Fields(got[p]); len(f) == 3 {
			out[i] = entryOf(f[0], f[2])
		}
	}
	return out, nil
}

// content returns the bytes of a file. A submodule counts as one line
// naming its commit.
func (o *objects) content(e entry) ([]byte, error) {
	if !e.file() {
		return []byte("commit " + e.oid + "\n"), nil
	}
	r, err := o.take()
	if err != nil {
		return nil, err
	}
	defer o.give(r)
	if _, err := fmt.Fprintf(r.batch.In, "%s\n", e.oid); err != nil {
		return nil, err
	}
	head, err := r.out.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w: %s", err, r.batch.Stderr())
	}
	f := strings.Fields(head)
	if len(f) != 3 || f[0] != e.oid {
		return nil, fmt.Errorf("git cat-file: unexpected header %q for %s", head, e.oid)
	}
	n, err := strconv.Atoi(f[2])
	if err != nil {
		return nil, err
	}
	buf := make([]byte, n+1)
	if _, err := io.ReadFull(r.out, buf); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// commitHeader reads a commit object's tree and parent SHAs through the
// open cat-file --batch process. It returns ok=false if the object is not
// a commit or cannot be parsed, letting the caller fall back to git CLI.
func (o *objects) commitHeader(sha string) (tree string, parents []string, ok bool, err error) {
	r, err := o.take()
	if err != nil {
		return "", nil, false, err
	}
	defer o.give(r)
	if _, err := fmt.Fprintf(r.batch.In, "%s\n", sha); err != nil {
		return "", nil, false, err
	}
	head, err := r.out.ReadString('\n')
	if err != nil {
		return "", nil, false, fmt.Errorf("git cat-file: %w: %s", err, r.batch.Stderr())
	}
	f := strings.Fields(head)
	if len(f) != 3 || f[0] != sha {
		return "", nil, false, nil
	}
	n, err := strconv.Atoi(f[2])
	if err != nil {
		return "", nil, false, err
	}
	buf := make([]byte, n+1)
	if _, err := io.ReadFull(r.out, buf); err != nil {
		return "", nil, false, err
	}
	if f[1] != "commit" {
		return "", nil, false, nil
	}
	for _, line := range strings.Split(string(buf[:n]), "\n") {
		if line == "" {
			break
		}
		if t, found := strings.CutPrefix(line, "tree "); found {
			tree = t
		} else if p, found := strings.CutPrefix(line, "parent "); found {
			parents = append(parents, p)
		}
	}
	return tree, parents, tree != "", nil
}

// change is one path that differs between two trees.
type change struct {
	Path           string
	OldOID, NewOID string
	OldMode        string
	NewMode        string
}

// changes lists paths that differ between two trees, without rename
// detection, so each side of a rename is its own path.
func changes(g git.Repo, a, b string) ([]change, error) {
	out, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--no-renames", "--raw", a, b})
	if err != nil {
		return nil, err
	}
	var cs []change
	fields := bytes.Split(out, []byte{0})
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(string(fields[i]), ":"))
		if len(meta) != 5 {
			return nil, fmt.Errorf("git diff-tree: unexpected record %q", fields[i])
		}
		cs = append(cs, change{Path: string(fields[i+1]), OldMode: meta[0], NewMode: meta[1], OldOID: meta[2], NewOID: meta[3]})
	}
	return cs, nil
}

// changes is the function of that name, which it asks once for two trees.
// The caller owns the list.
func (v *Verifier) changes(a, b string) ([]change, error) {
	key := [2]string{a, b}
	if cs, ok := v.listings.get(key); ok {
		return slices.Clone(cs), nil
	}
	cs, err := changes(v.g, a, b)
	if err == nil && fixed(a, b) {
		size := 0
		for _, c := range cs {
			size += 256 + len(c.Path)
		}
		v.listings.put(key, slices.Clone(cs), size)
	}
	return cs, err
}

// fixed reports whether each rev is an object ID, which always names the
// same object.
func fixed(revs ...string) bool {
	return !slices.ContainsFunc(revs, func(r string) bool { return !git.IsObjectID(r) })
}

// renamed holds the files Git finds renamed between two trees: to by old
// path, from by new path. When the new tree adds the same content under
// several names, any of them may be the rename, so to lists them all. When
// several old files had that content, from holds the first of them by name.
type renamed struct {
	to   map[string][]string
	from map[string]string
}

// renames is the function of that name, which it asks once for two trees.
func (v *Verifier) renames(a, b string) (*renamed, error) {
	key := [2]string{a, b}
	if r, ok := v.moves.get(key); ok {
		return r, nil
	}
	r, size, err := renames(v.g, a, b)
	if err == nil && fixed(a, b) {
		v.moves.put(key, r, size)
	}
	return r, err
}

// renames also returns about how many bytes its answer keeps in memory.
func renames(g git.Repo, a, b string) (*renamed, int, error) {
	out, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--find-renames", "--no-rename-empty", "-l7000", "--diff-filter=AR", "--raw", a, b})
	if err != nil {
		return nil, 0, err
	}
	r := &renamed{to: map[string][]string{}, from: map[string]string{}}
	added, content := map[string][]string{}, map[string]string{}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(fields[i])
		if len(meta) != 5 {
			return nil, 0, fmt.Errorf("git diff-tree: unexpected record %q", fields[i])
		}
		oid := meta[3]
		if meta[4] == "A" {
			added[oid] = append(added[oid], fields[i+1])
			continue
		}
		i++
		r.to[fields[i]], content[fields[i]] = []string{fields[i+1]}, oid
	}
	for from, oid := range content {
		r.to[from] = append(r.to[from], added[oid]...)
	}
	for _, from := range slices.Sorted(maps.Keys(r.to)) {
		for _, name := range r.to[from] {
			if _, ok := r.from[name]; !ok {
				r.from[name] = from
			}
		}
	}
	return r, len(out) + 128*(len(r.to)+len(r.from)), nil
}

// merges runs gitMerge's merges in one long-lived `git merge-tree --stdin`
// process. It reads each answer in full before it sends the next request,
// so neither pipe can fill up and block.
type merges struct {
	proc *git.Process
	out  *bufio.Reader
}

func openMerges(g git.Repo) (*merges, error) {
	proc, err := g.Start("merge-tree", "--write-tree", "--stdin", "-z", "--name-only", "--no-messages", "--allow-unrelated-histories")
	if err != nil {
		return nil, err
	}
	return &merges{proc: proc, out: bufio.NewReader(proc.Out)}, nil
}

// merge asks for one merge. Git answers with 1 for a clean merge or 0, the
// tree, the conflicted paths and an empty field, each ended by a NUL. It
// exits at a merge that it cannot do.
func (m *merges) merge(base, ours, theirs string) (tree string, clean bool, conflicted []string, err error) {
	if _, err := fmt.Fprintf(m.proc.In, "%s -- %s %s\n", base, ours, theirs); err != nil {
		return "", false, nil, err
	}
	var fields []string
	for len(fields) < 3 || fields[len(fields)-1] != "" {
		f, err := m.out.ReadString(0)
		if err != nil {
			return "", false, nil, err
		}
		fields = append(fields, f[:len(f)-1])
	}
	if status := fields[0]; status != "0" && status != "1" {
		return "", false, nil, fmt.Errorf("git merge-tree: unexpected status %q", status)
	}
	if names := fields[2 : len(fields)-1]; len(names) > 0 {
		conflicted = names
	}
	return fields[1], fields[0] == "1", conflicted, nil
}

// merge is gitMerge through the verifier's own process. When that fails, for
// a missing object or because it ran into git.Timeout, gitMerge gives the
// answer or the error, and the next merge starts another process.
func (v *Verifier) merge(base, ours, theirs string) (string, bool, []string, error) {
	if !fixed(base, ours, theirs) {
		return gitMerge(v.g, base, ours, theirs)
	}
	if v.merges == nil {
		m, err := openMerges(v.g)
		if err != nil {
			return "", false, nil, err
		}
		v.merges = m
	}
	tree, clean, conflicted, err := v.merges.merge(base, ours, theirs)
	if err != nil {
		v.merges.proc.Close()
		v.merges = nil
		return gitMerge(v.g, base, ours, theirs)
	}
	return tree, clean, conflicted, nil
}

// gitMerge applies base→theirs onto ours with plain Git, no rules or
// drivers. It returns the tree, whether Git merged cleanly and the
// conflicted paths.
func gitMerge(g git.Repo, base, ours, theirs string) (string, bool, []string, error) {
	out, err := g.Run(nil, []string{"merge-tree", "--write-tree", "-z", "--name-only", "--no-messages", "--merge-base=" + base, ours, theirs}, 1)
	if err != nil && git.ExitCode(err) != 1 {
		return "", false, nil, err
	}
	fields := strings.Split(string(out), "\x00")
	tree := fields[0]
	var conflicted []string
	for _, f := range fields[1:] {
		if f == "" {
			break
		}
		conflicted = append(conflicted, f)
	}
	return tree, err == nil, conflicted, nil
}
