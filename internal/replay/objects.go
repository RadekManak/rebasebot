package replay

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// objects reads and writes a repository's blobs and trees through git
// processes that start on first use and stay until close, so a replay does
// not start one for each file. It is safe for concurrent use.
type objects struct {
	g       git.Repo
	mu      sync.Mutex
	catFile *pipe
	hash    *pipe
	mktree  *pipe
	// dir holds the file that hash reads the next blob from.
	dir     string
	hashLen int
	// lanes are more objects of the same repository, for work that one
	// process of each kind would hold up.
	lanes []*objects
}

type pipe struct {
	proc *git.Process
	r    *bufio.Reader
}

// close stops the processes. The next call starts them again.
func (o *objects) close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	var errs []error
	for _, p := range []**pipe{&o.catFile, &o.hash, &o.mktree} {
		if *p != nil {
			errs = append(errs, (*p).proc.Close())
			*p = nil
		}
	}
	if o.dir != "" {
		errs = append(errs, os.RemoveAll(o.dir))
		o.dir = ""
	}
	for _, l := range o.lanes {
		errs = append(errs, l.close())
	}
	o.lanes = nil
	return errors.Join(errs...)
}

// lane returns o for 0, and for each other i objects with processes of
// their own, which stay until o closes.
func (o *objects) lane(i int) *objects {
	if i == 0 {
		return o
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for len(o.lanes) < i {
		o.lanes = append(o.lanes, &objects{g: o.g})
	}
	return o.lanes[i-1]
}

// ask sends one request to the process in p, starting it with args when
// there is none, and returns its answer up to the end of a line. The
// process reads the whole request before it answers, so neither pipe can
// fill up and block.
func (o *objects) ask(p **pipe, request []byte, args ...string) (string, error) {
	if *p == nil {
		proc, err := o.g.Start(args...)
		if err != nil {
			return "", err
		}
		*p = &pipe{proc, bufio.NewReader(proc.Out)}
	}
	_, err := (*p).proc.In.Write(request)
	line := ""
	if err == nil {
		line, err = (*p).r.ReadString('\n')
	}
	if err != nil {
		return "", o.fail(p, args[0], err)
	}
	return strings.TrimSuffix(line, "\n"), nil
}

// fail stops the broken process in p, and says what it reported.
func (o *objects) fail(p **pipe, name string, err error) error {
	if closed := (*p).proc.Close(); closed != nil {
		err = closed
	}
	*p = nil
	return fmt.Errorf("git %s: %w", name, err)
}

// info returns an object's resolved ID, its type ("missing" when absent),
// and its size.
func (o *objects) info(command, oid string) (string, string, int, error) {
	line, err := o.ask(&o.catFile, []byte(command+" "+oid+"\n"), "cat-file", "--batch-command")
	if err != nil {
		return "", "", 0, err
	}
	f := strings.Fields(line)
	if len(f) == 2 && f[1] == "missing" {
		return "", "missing", 0, nil
	}
	if len(f) == 3 {
		if size, err := strconv.Atoi(f[2]); err == nil {
			return f[0], f[1], size, nil
		}
	}
	return "", "", 0, o.fail(&o.catFile, "cat-file", fmt.Errorf("unexpected answer %q for %s", line, oid))
}

// read returns the resolved object ID and content of an object that must
// have type typ.
func (o *objects) read(typ, oid string) (string, []byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id, got, size, err := o.info("contents", oid)
	if err != nil {
		return "", nil, err
	}
	if got == "missing" {
		return "", nil, fmt.Errorf("git cat-file: %s %s is missing", typ, oid)
	}
	b := make([]byte, size+1)
	if _, err := io.ReadFull(o.catFile.r, b); err != nil {
		return "", nil, o.fail(&o.catFile, "cat-file", err)
	}
	if got != typ {
		return "", nil, fmt.Errorf("git cat-file: %s is a %s, not a %s", oid, got, typ)
	}
	return id, b[:size], nil
}

// ReadBlob returns a blob's content.
func (o *objects) ReadBlob(oid string) ([]byte, error) {
	_, b, err := o.read("blob", oid)
	return b, err
}

// HasBlob reports whether the repository has the blob oid.
func (o *objects) HasBlob(oid string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, typ, _, err := o.info("info", oid)
	return typ == "blob", err
}

// hasTree reports whether the repository has the tree oid.
func (o *objects) hasTree(oid string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, typ, _, err := o.info("info", oid)
	return typ == "tree", err
}

// WriteBlob writes b as a blob, byte for byte, and returns its ID.
// If the blob already exists in the object store, it returns the ID without
// touching disk or running hash-object.
func (o *objects) WriteBlob(b []byte) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.hashLen == 0 {
		if empty, err := o.g.EmptyTree(); err == nil {
			o.hashLen = len(empty)
		}
	}
	if o.hashLen == 40 || o.hashLen == 64 {
		oid := blobOID(b, o.hashLen)
		if _, typ, _, err := o.info("info", oid); err == nil && typ == "blob" {
			return oid, nil
		}
	}
	if o.dir == "" {
		dir, err := os.MkdirTemp("", "rebasebot-blob-")
		if err != nil {
			return "", err
		}
		o.dir = dir
	}
	file := filepath.Join(o.dir, "blob")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		return "", err
	}
	return o.ask(&o.hash, []byte(file+"\n"), "hash-object", "-w", "--no-filters", "--stdin-paths")
}

func blobOID(b []byte, hexLen int) string {
	h := sha1.New()
	if hexLen == 64 {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// node is one entry of a tree that updateTree changes. entries is nil
// until something below it changes.
type node struct {
	mode, oid string
	entries   map[string]*node
}

func (n *node) isTree() bool { return n != nil && n.mode == "40000" }

// isFile is false for a submodule.
func (n *node) isFile() bool { return n != nil && !n.isTree() && n.mode != "160000" }

// entry is one entry of a tree, with its mode in octal.
type entry struct{ mode, name, oid string }

func (e entry) isTree() bool { return e.mode == "40000" }

// list returns the entries of a tree in Git's order. Modes become those an
// index can hold, as git write-tree writes them.
func (o *objects) list(tree string) ([]entry, error) {
	id, b, err := o.read("tree", tree)
	if err != nil {
		return nil, err
	}
	raw := len(id) / 2
	var es []entry
	for len(b) > 0 {
		meta, rest, ok := bytes.Cut(b, []byte{0})
		mode, name, named := strings.Cut(string(meta), " ")
		bits, err := strconv.ParseUint(mode, 8, 32)
		if !ok || !named || err != nil || len(rest) < raw {
			return nil, fmt.Errorf("tree %s is damaged", tree)
		}
		switch bits & 0o170000 {
		case 0o100000:
			bits = 0o100644 | bits&0o100>>6*0o111
		case 0o120000, 0o040000:
			bits &= 0o170000
		default:
			bits = 0o160000
		}
		es = append(es, entry{strconv.FormatUint(bits, 8), name, hex.EncodeToString(rest[:raw])})
		b = rest[raw:]
	}
	return es, nil
}

// load reads the entries of n.
func (o *objects) load(n *node) error {
	if n.entries != nil {
		return nil
	}
	var es []entry
	if n.oid != "" {
		var err error
		if es, err = o.list(n.oid); err != nil {
			return err
		}
	}
	n.entries = make(map[string]*node, len(es))
	for _, e := range es {
		n.entries[e.name] = &node{mode: e.mode, oid: e.oid}
	}
	return nil
}

// treeChanges lists what turns tree a into tree b, as git diff-tree -r
// --raw --no-renames does and in its order. It reads only the directories
// that differ.
func (o *objects) treeChanges(a, b string) ([]change, error) {
	var cs []change
	err := o.diff("", a, b, &cs)
	return cs, err
}

// diff appends to cs what turns tree a, whose path is the prefix dir, into
// tree b. Either is "" for a directory that is not there.
func (o *objects) diff(dir, a, b string, cs *[]change) error {
	if a == b {
		return nil
	}
	var old, now []entry
	var err error
	if a != "" {
		if old, err = o.list(a); err != nil {
			return err
		}
	}
	if b != "" {
		if now, err = o.list(b); err != nil {
			return err
		}
	}
	// Git sorts a directory as if its name ended in a slash, so a file and
	// a directory of one name are two entries.
	key := func(e entry) string {
		if e.isTree() {
			return e.name + "/"
		}
		return e.name
	}
	for len(old) > 0 || len(now) > 0 {
		order := 0
		switch {
		case len(old) == 0:
			order = 1
		case len(now) == 0:
			order = -1
		case old[0] != now[0]:
			order = strings.Compare(key(old[0]), key(now[0]))
		}
		var was, is entry
		if order <= 0 {
			was, old = old[0], old[1:]
		}
		if order >= 0 {
			is, now = now[0], now[1:]
		}
		if was == is {
			continue
		}
		if was.isTree() || is.isTree() {
			if err := o.diff(dir+cmp.Or(was.name, is.name)+"/", was.oid, is.oid, cs); err != nil {
				return err
			}
			continue
		}
		c := change{path: dir + cmp.Or(was.name, is.name), status: "M", oldMode: was.mode, newMode: is.mode, newOID: is.oid}
		switch {
		case order > 0:
			c.status, c.oldMode = "A", "000000"
		case order < 0:
			c.status, c.newMode, c.newOID = "D", "000000", strings.Repeat("0", len(was.oid))
		case was.mode[:3] != is.mode[:3]:
			c.status = "T"
		}
		*cs = append(*cs, c)
	}
	return nil
}

// lookup returns the entry at path below n, or nil when there is none.
func (o *objects) lookup(n *node, path string) (*node, error) {
	for name := range strings.SplitSeq(path, "/") {
		if !n.isTree() {
			return nil, nil
		}
		if err := o.load(n); err != nil {
			return nil, err
		}
		n = n.entries[name]
	}
	return n, nil
}

// store writes the trees below n that changed, deepest first, and n
// itself. A directory left without files is dropped, as Git keeps none.
func (o *objects) store(n *node) error {
	if n.entries == nil {
		return nil
	}
	var s bytes.Buffer
	for name, e := range n.entries {
		typ := "blob"
		switch e.mode {
		case "40000":
			typ = "tree"
			if err := o.store(e); err != nil {
				return err
			}
			if e.entries != nil && len(e.entries) == 0 {
				delete(n.entries, name)
				continue
			}
		case "160000":
			typ = "commit"
		}
		fmt.Fprintf(&s, "%s %s %s\t%s\x00", e.mode, typ, e.oid, name)
	}
	s.WriteByte(0)
	o.mu.Lock()
	defer o.mu.Unlock()
	oid, err := o.ask(&o.mktree, s.Bytes(), "mktree", "-z", "--batch")
	n.oid = oid
	return err
}

// updateTree writes tree with the entries in info, in git update-index
// --index-info -z form, and returns the new tree. It gives what read-tree,
// update-index and write-tree give, but reads only the directories that
// change. As there, a file takes the place of a directory at its path and
// of a file at one of its parents, and mode 0 removes a file only.
func (o *objects) updateTree(tree string, info []byte) (string, error) {
	root := &node{mode: "40000", oid: tree}
	if err := o.load(root); err != nil {
		return "", err
	}
	for rec := range strings.SplitSeq(string(info), "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		mode, oid, ok2 := strings.Cut(meta, " ")
		parts := strings.Split(path, "/")
		if !ok || !ok2 || slices.ContainsFunc(parts, func(p string) bool {
			return p == "" || p == "." || p == ".." || strings.EqualFold(p, ".git")
		}) {
			return "", fmt.Errorf("cannot write the tree entry %q", rec)
		}
		if err := o.set(root, parts, mode, oid); err != nil {
			return "", err
		}
	}
	err := o.store(root)
	return root.oid, err
}

// set puts one entry at the path parts below n, or removes the file there
// when mode is 0.
func (o *objects) set(n *node, parts []string, mode, oid string) error {
	for _, dir := range parts[:len(parts)-1] {
		if err := o.load(n); err != nil {
			return err
		}
		if !n.entries[dir].isTree() {
			if mode == "0" {
				return nil
			}
			n.entries[dir] = &node{mode: "40000"}
		}
		n = n.entries[dir]
	}
	if err := o.load(n); err != nil {
		return err
	}
	name := parts[len(parts)-1]
	switch {
	case mode != "0":
		n.entries[name] = &node{mode: mode, oid: oid}
	case !n.entries[name].isTree():
		delete(n.entries, name)
	}
	return nil
}
