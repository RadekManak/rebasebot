package verify

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// objects reads Git objects through two long-lived `git cat-file`
// processes: one resolves paths to object ids in bulk, the other reads
// content by id.
type objects struct {
	check, batch *git.Process
	checkOut     *bufio.Reader
	batchOut     *bufio.Reader
}

func openObjects(g git.Repo) (*objects, error) {
	check, err := g.Start("cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	batch, err := g.Start("cat-file", "--batch")
	if err != nil {
		check.Close()
		return nil, err
	}
	return &objects{check: check, batch: batch, checkOut: bufio.NewReader(check.Out), batchOut: bufio.NewReader(batch.Out)}, nil
}

func (o *objects) close() error {
	return errors.Join(o.check.Close(), o.batch.Close())
}

// entry is what a tree holds at a path. A missing path has no oid.
type entry struct {
	oid, typ string
}

// resolve looks up tree:path for every spec in one pipelined pass.
func (o *objects) resolve(specs []string) ([]entry, error) {
	for _, s := range specs {
		if strings.ContainsAny(s, "\n") {
			return nil, fmt.Errorf("path %q contains a newline", s)
		}
	}
	werr := make(chan error, 1)
	go func() {
		w := bufio.NewWriter(o.check.In)
		for _, s := range specs {
			if _, err := w.WriteString(s + "\n"); err != nil {
				werr <- err
				return
			}
		}
		werr <- w.Flush()
	}()
	out := make([]entry, len(specs))
	for i := range specs {
		line, err := o.checkOut.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("git cat-file: %w: %s", err, o.check.Stderr())
		}
		line = strings.TrimSuffix(line, "\n")
		if strings.HasSuffix(line, " missing") || strings.HasSuffix(line, " ambiguous") {
			continue
		}
		oid, typ, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("git cat-file: unexpected line %q", line)
		}
		out[i] = entry{oid: oid, typ: typ}
	}
	return out, <-werr
}

// content returns the bytes of a blob. A submodule or tree counts as one
// line naming it.
func (o *objects) content(e entry) ([]byte, error) {
	if e.typ != "blob" {
		return []byte(e.typ + " " + e.oid + "\n"), nil
	}
	if _, err := fmt.Fprintf(o.batch.In, "%s\n", e.oid); err != nil {
		return nil, err
	}
	head, err := o.batchOut.ReadString('\n')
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
	if _, err := io.ReadFull(o.batchOut, buf); err != nil {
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

// gitMerge applies base→theirs onto ours with plain Git, no rules or
// drivers. It returns the tree, whether Git merged cleanly and the
// conflicted paths.
func gitMerge(g git.Repo, base, ours, theirs string) (string, bool, []string, error) {
	out, err := g.Run(nil, []string{"-c", "merge.conflictStyle=diff3", "-c", "merge.renames=true",
		"merge-tree", "--write-tree", "-z", "--name-only", "--no-messages", "--merge-base=" + base, ours, theirs}, 1)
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
