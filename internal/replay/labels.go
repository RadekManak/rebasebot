package replay

import (
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Labels name the sides of a conflict in the markers Git writes, for
// people: Ours is what the change lands on, Base what it was made on, and
// Theirs the change. Git labels each side with the tree ID it was given.
type Labels struct{ Ours, Base, Theirs string }

// maxLanes bounds the files relabel works on at once. Git spends most of
// the time compressing them, so each lane has its own processes.
const maxLanes = 8

// relabel rewrites the marker labels in tree's conflicted files from the
// tree IDs base, ours and theirs to l's names, and returns the new tree.
func relabel(o *objects, tree, base, ours, theirs string, l Labels, conflicts []report.Conflict) (string, error) {
	sides := map[byte][2]string{'<': {ours, l.Ours}, '|': {base, l.Base}, '>': {theirs, l.Theirs}}
	root := &node{mode: "40000", oid: tree}
	var paths []string
	var blobs []*node
	for _, c := range conflicts {
		n, err := o.lookup(root, c.Path)
		if err != nil {
			return "", err
		}
		if n.isFile() {
			paths = append(paths, c.Path)
			blobs = append(blobs, n)
		}
	}
	entries := make([]string, len(blobs))
	errs := make([]error, len(blobs))
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := range min(len(blobs), runtime.GOMAXPROCS(0), maxLanes) {
		lane := o.lane(w)
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(blobs); i = int(next.Add(1)) - 1 {
				b, err := lane.ReadBlob(blobs[i].oid)
				if err != nil {
					errs[i] = err
					continue
				}
				nb, changed := relabelMarkers(b, sides)
				if !changed {
					continue
				}
				oid, err := lane.WriteBlob(nb)
				entries[i], errs[i] = fmt.Sprintf("%s %s\t%s\x00", blobs[i].mode, oid, paths[i]), err
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}
	info := strings.Join(entries, "")
	if info == "" {
		return tree, nil
	}
	return o.updateTree(tree, []byte(info))
}

// relabelMarkers replaces the label of each marker line, a run of one
// marker character, a space and that side's tree ID, optionally followed
// by ":<path>" as Git writes for a renamed file.
func relabelMarkers(b []byte, sides map[byte][2]string) ([]byte, bool) {
	var out bytes.Buffer
	changed := false
	copied := 0
	for pos := 0; pos < len(b); {
		end := bytes.IndexByte(b[pos:], '\n')
		if end < 0 {
			end = len(b)
		} else {
			end = pos + end + 1
		}
		l := b[pos:end]
		if len(l) > 0 {
			if side, ok := sides[l[0]]; ok {
				k := 1
				for k < len(l) && l[k] == l[0] {
					k++
				}
				if len(l) > k && l[k] == ' ' && bytes.HasPrefix(l[k+1:], []byte(side[0])) {
					rest := l[k+1+len(side[0]):]
					if len(rest) == 0 || rest[0] == ':' || rest[0] == '\n' || rest[0] == '\r' {
						if !changed {
							out.Grow(len(b) + 64)
							changed = true
						}
						out.Write(b[copied : pos+k+1])
						out.WriteString(side[1])
						copied = end - len(rest)
					}
				}
			}
		}
		pos = end
	}
	if !changed {
		return b, false
	}
	out.Write(b[copied:])
	return out.Bytes(), true
}
