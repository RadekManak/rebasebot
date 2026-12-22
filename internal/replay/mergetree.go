package replay

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// MergeOptions are the git configuration pinned for every replay merge.
var MergeOptions = []string{"merge.conflictStyle=diff3", "merge.renames=true"}

// merger is one long-lived `git merge-tree --stdin` process. It sends one
// request and reads the full response before sending the next, so neither
// pipe can fill up and block.
type merger struct {
	p *git.Process
	r *bufio.Reader
}

// Pick is Git's replay of one change.
type Pick struct {
	Clean     bool
	Tree      string
	Conflicts []report.Conflict
}

func startMerger(g git.Repo) (*merger, error) {
	args := []string{}
	for _, o := range MergeOptions {
		args = append(args, "-c", o)
	}
	args = append(args, "merge-tree", "--write-tree", "--stdin", "-z", "--messages")
	p, err := g.Start(args...)
	if err != nil {
		return nil, err
	}
	return &merger{p: p, r: bufio.NewReader(p.Out)}, nil
}

func (m *merger) close() error { return m.p.Close() }

// merge applies the change base→theirs onto ours. All three are trees.
func (m *merger) merge(base, ours, theirs string) (Pick, error) {
	if _, err := fmt.Fprintf(m.p.In, "%s -- %s %s\n", base, ours, theirs); err != nil {
		return Pick{}, m.fail(err)
	}
	status, err := m.field()
	if err != nil {
		return Pick{}, err
	}
	tree, err := m.field()
	if err != nil {
		return Pick{}, err
	}
	res := Pick{Clean: status == "1", Tree: tree}
	if status != "0" && status != "1" {
		return res, m.fail(fmt.Errorf("unexpected merge status %q", status))
	}
	byPath := map[string]*report.Conflict{}
	var order []string
	for {
		f, err := m.field()
		if err != nil {
			return res, err
		}
		if f == "" {
			break
		}
		meta, path, ok := strings.Cut(f, "\t")
		parts := strings.Fields(meta)
		if !ok || len(parts) != 3 {
			return res, m.fail(fmt.Errorf("unexpected conflict entry %q", f))
		}
		stage, _ := strconv.Atoi(parts[2])
		c := byPath[path]
		if c == nil {
			c = &report.Conflict{Path: path}
			byPath[path] = c
			order = append(order, path)
		}
		c.Stages = append(c.Stages, report.Stage{Stage: stage, Mode: parts[0], OID: parts[1]})
	}
	staged := len(order) > 0
	for {
		f, err := m.field()
		if err != nil {
			return res, err
		}
		if f == "" {
			break
		}
		n, err := strconv.Atoi(f)
		if err != nil {
			return res, m.fail(fmt.Errorf("unexpected message count %q", f))
		}
		paths := make([]string, n)
		for i := range paths {
			if paths[i], err = m.field(); err != nil {
				return res, err
			}
		}
		typ, err := m.field()
		if err != nil {
			return res, err
		}
		if _, err := m.field(); err != nil {
			return res, err
		}
		if !strings.HasPrefix(typ, "CONFLICT") {
			continue
		}
		for _, p := range paths {
			c := byPath[p]
			if c == nil {
				c = &report.Conflict{Path: p}
				byPath[p] = c
				order = append(order, p)
			}
			if !slices.Contains(c.Types, typ) {
				c.Types = append(c.Types, typ)
			}
		}
	}
	for _, p := range order {
		res.Conflicts = append(res.Conflicts, *byPath[p])
	}
	if res.Clean {
		// A clean merge has no conflicted path. Git may still name a file
		// that a directory replaced in a conflict message.
		if staged {
			return res, m.fail(fmt.Errorf("clean merge reported conflicts"))
		}
		res.Conflicts = nil
	}
	if !res.Clean && len(res.Conflicts) == 0 {
		return res, m.fail(fmt.Errorf("conflicted merge reported no conflicted paths"))
	}
	return res, nil
}

func (m *merger) field() (string, error) {
	s, err := m.r.ReadString(0)
	if err != nil {
		if err == io.EOF {
			return "", m.fail(fmt.Errorf("merge-tree ended early"))
		}
		return "", m.fail(err)
	}
	return s[:len(s)-1], nil
}

func (m *merger) fail(err error) error {
	return fmt.Errorf("git merge-tree: %w: %s", err, strings.TrimSpace(m.p.Stderr()))
}

// Picker replays single changes with one long-lived Git process.
type Picker struct {
	g git.Repo
	m *merger
}

// NewPicker starts a picker.
func NewPicker(g git.Repo) (*Picker, error) {
	m, err := startMerger(g)
	return &Picker{g: g, m: m}, err
}

// Pick applies base→theirs onto ours. All three are trees. l names the
// sides of any conflict markers.
func (p *Picker) Pick(base, ours, theirs string, l Labels) (Pick, error) {
	pick, err := p.m.merge(base, ours, theirs)
	if err == nil && !pick.Clean {
		pick.Tree, err = relabel(p.g, pick.Tree, base, ours, theirs, l, pick.Conflicts)
	}
	return pick, err
}

// Try is Pick for a caller that only asks what happens: the markers of a
// conflicted tree keep Git's own labels.
func (p *Picker) Try(base, ours, theirs string) (Pick, error) { return p.m.merge(base, ours, theirs) }

// Close stops the picker.
func (p *Picker) Close() error { return p.m.close() }
