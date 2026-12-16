package replay

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Labels name the sides of a conflict in the markers Git writes, for
// people: Ours is what the change lands on, Base what it was made on, and
// Theirs the change. Git labels each side with the tree ID it was given.
// An empty name keeps that ID.
type Labels struct{ Ours, Base, Theirs string }

// relabel rewrites the marker labels in tree's conflicted files from the
// tree IDs base, ours and theirs to l's names, and returns the new tree.
func relabel(g git.Repo, tree, base, ours, theirs string, l Labels, conflicts []report.Conflict) (string, error) {
	if l == (Labels{}) || len(conflicts) == 0 {
		return tree, nil
	}
	sides := map[byte][2]string{'<': {ours, l.Ours}, '|': {base, l.Base}, '>': {theirs, l.Theirs}}
	args := []string{"ls-tree", "-z", "--full-tree", tree, "--"}
	for _, c := range conflicts {
		args = append(args, c.Path)
	}
	out, err := g.Run(nil, args)
	if err != nil {
		return "", err
	}
	var info bytes.Buffer
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || f[1] != "blob" {
			continue
		}
		b, err := g.Run(nil, []string{"cat-file", "blob", f[2]})
		if err != nil {
			return "", err
		}
		nb, changed := relabelMarkers(b, sides)
		if !changed {
			continue
		}
		oid, err := g.Run(nb, []string{"hash-object", "-w", "--stdin"})
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", f[0], strings.TrimSpace(string(oid)), path)
	}
	if info.Len() == 0 {
		return tree, nil
	}
	return updateTree(g, tree, info.Bytes())
}

// relabelMarkers replaces the label of each marker line, a run of one
// marker character, a space and that side's tree ID, optionally followed
// by ":<path>" as Git writes for a renamed file.
func relabelMarkers(b []byte, sides map[byte][2]string) ([]byte, bool) {
	ls := bytes.SplitAfter(b, []byte("\n"))
	changed := false
	for i, l := range ls {
		if len(l) == 0 {
			continue
		}
		side, ok := sides[l[0]]
		if !ok || side[0] == "" || side[1] == "" {
			continue
		}
		k := 0
		for k < len(l) && l[k] == l[0] {
			k++
		}
		rest, ok := bytes.CutPrefix(l[k:], []byte(" "+side[0]))
		if !ok || len(rest) > 0 && rest[0] != ':' && rest[0] != '\n' && rest[0] != '\r' {
			continue
		}
		nl := append([]byte{}, l[:k]...)
		nl = append(nl, " "+side[1]...)
		ls[i] = append(nl, rest...)
		changed = true
	}
	if !changed {
		return b, false
	}
	return bytes.Join(ls, nil), true
}
