package replay

import (
	"bufio"
	"errors"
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

// Picker replays single changes with one long-lived `git merge-tree
// --stdin` process. It sends one request and reads the full response before
// sending the next, so neither pipe can fill up and block.
type Picker struct {
	g    git.Repo
	proc *git.Process
	r    *bufio.Reader
	objs *objects
}

// Pick is Git's replay of one change.
type Pick struct {
	Clean     bool
	Tree      string
	Conflicts []report.Conflict
}

// NewPicker starts a picker.
func NewPicker(g git.Repo) (*Picker, error) { return newPicker(g, &objects{g: g}) }

// newPicker starts a picker that uses objs and closes them with itself.
func newPicker(g git.Repo, objs *objects) (*Picker, error) {
	args := []string{}
	for _, o := range MergeOptions {
		args = append(args, "-c", o)
	}
	args = append(args, "merge-tree", "--write-tree", "--stdin", "-z", "--messages", "--allow-unrelated-histories")
	proc, err := g.Start(args...)
	if err != nil {
		return nil, err
	}
	return &Picker{g: g, proc: proc, r: bufio.NewReader(proc.Out), objs: objs}, nil
}

// Close stops the picker.
func (p *Picker) Close() error { return errors.Join(p.proc.Close(), p.objs.close()) }

// request runs one merge: "<base> -- <ours> <theirs>" applies base→theirs onto
// ours, and "<ours> <theirs>" merges two commits from their merge bases.
func (p *Picker) request(line string) (Pick, error) {
	if _, err := io.WriteString(p.proc.In, line+"\n"); err != nil {
		return Pick{}, p.fail(err)
	}
	status, err := p.field()
	if err != nil {
		return Pick{}, err
	}
	tree, err := p.field()
	if err != nil {
		return Pick{}, err
	}
	res := Pick{Clean: status == "1", Tree: tree}
	if status != "0" && status != "1" {
		return res, p.fail(fmt.Errorf("unexpected merge status %q", status))
	}
	byPath := map[string]*report.Conflict{}
	var order []string
	for {
		f, err := p.field()
		if err != nil {
			return res, err
		}
		if f == "" {
			break
		}
		meta, path, ok := strings.Cut(f, "\t")
		parts := strings.Fields(meta)
		if !ok || len(parts) != 3 {
			return res, p.fail(fmt.Errorf("unexpected conflict entry %q", f))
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
		f, err := p.field()
		if err != nil {
			return res, err
		}
		if f == "" {
			break
		}
		n, err := strconv.Atoi(f)
		if err != nil {
			return res, p.fail(fmt.Errorf("unexpected message count %q", f))
		}
		paths := make([]string, n)
		for i := range paths {
			if paths[i], err = p.field(); err != nil {
				return res, err
			}
		}
		typ, err := p.field()
		if err != nil {
			return res, err
		}
		if _, err := p.field(); err != nil {
			return res, err
		}
		if !strings.HasPrefix(typ, "CONFLICT") {
			continue
		}
		for _, path := range paths {
			c := byPath[path]
			if c == nil {
				c = &report.Conflict{Path: path}
				byPath[path] = c
				order = append(order, path)
			}
			c.Types = AppendNew(c.Types, typ)
		}
	}
	for _, path := range order {
		res.Conflicts = append(res.Conflicts, *byPath[path])
	}
	if res.Clean {
		// A clean merge has no conflicted path. Git may still name a file
		// that a directory replaced in a conflict message.
		if staged {
			return res, p.fail(fmt.Errorf("clean merge reported conflicts"))
		}
		res.Conflicts = nil
	}
	if !res.Clean && len(res.Conflicts) == 0 {
		return res, p.fail(fmt.Errorf("conflicted merge reported no conflicted paths"))
	}
	return res, nil
}

func (p *Picker) field() (string, error) {
	s, err := p.r.ReadString(0)
	if err != nil {
		if err == io.EOF {
			return "", p.fail(fmt.Errorf("merge-tree ended early"))
		}
		return "", p.fail(err)
	}
	return s[:len(s)-1], nil
}

func (p *Picker) fail(err error) error {
	return fmt.Errorf("git merge-tree: %w: %s", err, strings.TrimSpace(p.proc.Stderr()))
}

// Pick applies base→theirs onto ours. All three are trees. l names the
// sides of any conflict markers.
func (p *Picker) Pick(base, ours, theirs string, l Labels) (Pick, error) {
	pick, err := p.Try(base, ours, theirs)
	if err == nil && !pick.Clean {
		pick.Tree, err = relabel(p.objs, pick.Tree, base, ours, theirs, l, pick.Conflicts)
	}
	return pick, err
}

// Try is Pick for a caller that only asks what happens: the markers of a
// conflicted tree keep Git's own labels.
func (p *Picker) Try(base, ours, theirs string) (Pick, error) {
	return p.merge(fmt.Sprintf("%s -- %s %s", base, ours, theirs))
}

// Commits is Git's merge of two commits from their merge bases, or from
// nothing where they share no history.
func (p *Picker) Commits(ours, theirs string) (Pick, error) { return p.merge(ours + " " + theirs) }

func (p *Picker) merge(request string) (Pick, error) {
	pick, err := p.request(request)
	if err == nil && !pick.Clean {
		err = p.nameBinary(pick)
	}
	return pick, err
}

// binaryType is what Git reports for a file it could not merge as text. It
// leaves our side in the tree.
const binaryType = "CONFLICT (binary)"

// nameBinary adds binaryType to the conflicts of files that have it. Git
// leaves it out when a driver was to merge the file. Our side in the tree
// tells: a conflict of text has markers there.
func (p *Picker) nameBinary(pick Pick) error {
	var paths []string
	for _, c := range pick.Conflicts {
		if slices.Contains(c.Types, "CONFLICT (contents)") {
			paths = append(paths, c.Path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	kept, err := entries(p.g, pick.Tree, paths)
	if err != nil {
		return err
	}
	for i, c := range pick.Conflicts {
		ours, ok := stages(c)[2]
		ok = ok && ours.Mode != "160000" // A submodule has no text.
		if ok && strings.HasSuffix(kept[c.Path], " "+ours.OID) && slices.Contains(paths, c.Path) && !slices.Contains(c.Types, binaryType) {
			pick.Conflicts[i].Types = append([]string{binaryType}, c.Types...)
		}
	}
	return nil
}
