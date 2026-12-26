package verify

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// objects reads the content of Git objects through one long-lived
// `git cat-file` process.
type objects struct {
	batch *git.Process
	out   *bufio.Reader
}

func openObjects(g git.Repo) (*objects, error) {
	batch, err := g.Start("cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	return &objects{batch: batch, out: bufio.NewReader(batch.Out)}, nil
}

func (o *objects) close() error { return o.batch.Close() }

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
	if _, err := fmt.Fprintf(o.batch.In, "%s\n", e.oid); err != nil {
		return nil, err
	}
	head, err := o.out.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w: %s", err, o.batch.Stderr())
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
	if _, err := io.ReadFull(o.out, buf); err != nil {
		return nil, err
	}
	return buf[:n], nil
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

// renamed holds the files Git finds renamed between two trees: to by old
// path, from by new path. When the new tree adds the same content under
// several names, any of them may be the rename, so to lists them all. When
// several old files had that content, from holds the first of them by name.
type renamed struct {
	to   map[string][]string
	from map[string]string
}

func renames(g git.Repo, a, b string) (*renamed, error) {
	out, err := g.Run(nil, []string{"diff-tree", "-r", "-z", "--find-renames", "--no-rename-empty", "-l7000", "--diff-filter=AR", "--raw", a, b})
	if err != nil {
		return nil, err
	}
	r := &renamed{to: map[string][]string{}, from: map[string]string{}}
	added, content := map[string][]string{}, map[string]string{}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(fields[i])
		if len(meta) != 5 {
			return nil, fmt.Errorf("git diff-tree: unexpected record %q", fields[i])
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
	return r, nil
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
