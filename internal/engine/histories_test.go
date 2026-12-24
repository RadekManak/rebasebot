package engine_test

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// This file builds small random Git histories: an upstream, a fork of it
// and a new upstream. One seed gives one history, commit for commit.

// Entry modes, as Git writes them.
const (
	modeFile = "100644"
	modeExec = "100755"
	modeLink = "120000"
	modeSub  = "160000"
)

// file is one tree entry. data is the blob, or a submodule's commit ID.
type file struct{ mode, data string }

func (f file) regular() bool { return f.mode == modeFile || f.mode == modeExec }

func (f file) binary() bool { return strings.Contains(f.data[:min(len(f.data), 8000)], "\x00") }

func (f file) text() bool { return f.regular() && !f.binary() }

// tree maps a path to its entry. No path is a directory of another.
type tree map[string]file

// put sets p and removes whatever Git could not hold beside it: a file
// at one of p's directories, and anything below p.
func (t tree) put(p string, f file) {
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		delete(t, d)
	}
	for q := range t {
		if strings.HasPrefix(q, p+"/") {
			delete(t, q)
		}
	}
	t[p] = f
}

func (t tree) paths(keep func(file) bool) []string {
	var ps []string
	for _, p := range slices.Sorted(maps.Keys(t)) {
		if keep(t[p]) {
			ps = append(ps, p)
		}
	}
	return ps
}

// node is one commit of a history.
type node struct {
	parents []*node
	tree    tree
	message string
	// latin1 writes the message in ISO-8859-1 with an encoding header.
	latin1 bool
	mark   int
	sha    string
	// from is the commit this one copies, whose author date it keeps.
	from *node
}

// history is a generated upstream and fork.
type history struct {
	seed   uint64
	policy string
	// shapes counts what the history holds, by name.
	shapes map[string]int
	log    []string
	nodes  []*node
	// oldUp is the upstream the fork last synced with, and undone a carry
	// that the fork reverted. base is the upstream whose text the fork has,
	// when a plan could take another commit for it.
	dest, onto, oldUp, undone, base *node
	// left is the last sync's upstream commit when the new upstream does
	// not descend from it.
	left *node
	// replaced is the fork's tip that the last sync replaced with its copies.
	replaced *node
	// mixed is the fork's commit that brings in or takes out what upstream
	// changed: the last sync squashed, its revert, or its copy of a commit
	// that upstream then reverted.
	mixed *node
	// crossed is the commit of the fork that upstream merged, and crossing
	// that merge. It can be in the last sync's upstream.
	crossed, crossing *node
	// landing is how the fork took upstream before, one of landings, or
	// empty when it never did.
	landing string
	// fixes are the carries that wait for upstream's pull request 7. fixed says
	// that upstream has it, and merged is the commit that brought it there.
	fixes  []*node
	fixed  bool
	merged *node
	// patched is the file, and the line of it, that the fork patched and
	// that upstream then edits and moves into a generated directory.
	patched     string
	patchedLine int
	// copied is the last sync's own merge, which leaves what the fork had to
	// the copies on top of it.
	copied *node

	rng    *rand.Rand
	tokens int
	// hot is where both sides prefer to edit, so that they collide.
	hot     string
	hotLine int
	// ops are the edits this history draws from.
	ops []op
}

// op changes t in place as one side, "u" for upstream or "f" for the
// fork, and reports whether it found something to change.
type op struct {
	name string
	run  func(h *history, t tree, side string) bool
}

var ops = []op{
	{"replace-line", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string {
			return slices.Replace(ls, i, min(i+1+h.rng.IntN(2), len(ls)), h.line(s))
		})
	}},
	{"insert-lines", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string { return slices.Insert(ls, i, h.lines(s, 1+h.rng.IntN(3))...) })
	}},
	{"delete-lines", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string { return slices.Delete(ls, i, min(i+1+h.rng.IntN(3), len(ls))) })
	}},
	{"append-line", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, _ int) []string { return append(ls, h.line(s)) })
	}},
	{"move-block", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string {
			n := min(1+h.rng.IntN(3), len(ls)-i)
			block := slices.Clone(ls[i : i+n])
			rest := slices.Delete(ls, i, i+n)
			return slices.Insert(rest, h.rng.IntN(len(rest)+1), block...)
		})
	}},
	{"repeated-lines", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string {
			dup := []string{"}", "", "common line", ls[i]}[h.rng.IntN(4)]
			return slices.Insert(ls, h.rng.IntN(len(ls)+1), dup, h.line(s), dup)
		})
	}},
	{"blank-lines", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string { return slices.Insert(ls, i, "", "  ") })
	}},
	{"crlf", func(h *history, t tree, s string) bool {
		return h.rewrite(t, func(d string) string {
			if strings.Contains(d, "\r\n") {
				return strings.ReplaceAll(d, "\r\n", "\n")
			}
			return strings.ReplaceAll(d, "\n", "\r\n")
		})
	}},
	{"final-newline", func(h *history, t tree, s string) bool {
		return h.rewrite(t, func(d string) string {
			if strings.HasSuffix(d, "\n") {
				return strings.TrimSuffix(d, "\n")
			}
			return d + "\n"
		})
	}},
	{"marker-text", func(h *history, t tree, s string) bool {
		n := []int{7, 7, 10, 32}[h.rng.IntN(4)]
		run := func(c string) string { return strings.Repeat(c, n) }
		return h.edit(t, func(ls []string, i int) []string {
			// Half a block may stay behind when someone deletes a line of it.
			if at := slices.IndexFunc(ls, func(l string) bool { return strings.HasPrefix(l, "<<<<<<<") || strings.HasPrefix(l, ">>>>>>>") }); at >= 0 && h.rng.IntN(2) == 0 {
				h.saw("marker-text-cut")
				return slices.Delete(ls, at, at+1)
			}
			if h.rng.IntN(3) == 0 {
				return slices.Insert(ls, i, h.line(s), run("="))
			}
			return slices.Insert(ls, i, run("<")+" HEAD", h.line(s), run("="), h.line(s), run(">")+" topic")
		})
	}},
	{"marker-size", func(h *history, t tree, s string) bool {
		return h.attributes(t, fmt.Sprintf("*.txt conflict-marker-size=%d", []int{1, 3, 10, 32, 1000}[h.rng.IntN(5)]))
	}},
	{"merge-attributes", func(h *history, t tree, s string) bool {
		return h.attributes(t, []string{"*.txt merge=union", "*.txt -merge", "*.txt text eol=crlf", "*.txt binary", "*.txt merge=nosuch"}[h.rng.IntN(5)])
	}},
	{"long-line", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string {
			return slices.Insert(ls, i, h.line(s)+strings.Repeat(" long", 40_000))
		})
	}},
	{"latin1-content", func(h *history, t tree, s string) bool {
		return h.edit(t, func(ls []string, i int) []string { return slices.Insert(ls, i, h.line(s)+" caf\xe9 \xff\xfe") })
	}},
	{"add-file", func(h *history, t tree, s string) bool {
		t.put(h.newPath(), file{modeFile, h.body(s, 4+h.rng.IntN(10))})
		return true
	}},
	{"add-same-path", func(h *history, t tree, s string) bool {
		t.put("shared/new.txt", file{modeFile, h.body(s, 5)})
		return true
	}},
	{"empty-file", func(h *history, t tree, s string) bool {
		if ps := t.paths(func(f file) bool { return f.regular() && f.data == "" }); len(ps) > 0 && h.rng.IntN(2) == 0 {
			delete(t, h.pick(ps))
			return true
		}
		t.put(h.newPath(), file{modeFile, ""})
		return true
	}},
	{"truncate", func(h *history, t tree, s string) bool {
		return h.rewrite(t, func(string) string { return "" })
	}},
	{"delete-file", func(h *history, t tree, s string) bool {
		p := h.target(t, file.regular)
		delete(t, p)
		return p != ""
	}},
	{"rename", func(h *history, t tree, s string) bool { return h.rename(t, h.newPath()) }},
	{"rename-and-edit", func(h *history, t tree, s string) bool {
		to := h.newPath()
		if !h.rename(t, to) {
			return false
		}
		f := t[to]
		f.data += h.line(s) + "\n"
		t[to] = f
		return true
	}},
	{"case-rename", func(h *history, t tree, s string) bool {
		p := h.target(t, file.regular)
		to := path.Join(path.Dir(p), strings.ToUpper(path.Base(p)))
		if p == "" || to == p {
			return false
		}
		f := t[p]
		delete(t, p)
		t.put(to, f)
		return true
	}},
	{"copy", func(h *history, t tree, s string) bool {
		p := h.target(t, file.regular)
		if p == "" {
			return false
		}
		t.put(h.newPath(), t[p])
		return true
	}},
	{"rename-directory", func(h *history, t tree, s string) bool {
		var dirs []string
		for _, p := range t.paths(func(file) bool { return true }) {
			if d := path.Dir(p); d != "." && !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
		if len(dirs) == 0 {
			return false
		}
		from, to := h.pick(dirs), fmt.Sprintf("moved%d", h.rng.IntN(3))
		for _, p := range t.paths(func(file) bool { return true }) {
			if rest, ok := strings.CutPrefix(p, from+"/"); ok {
				f := t[p]
				delete(t, p)
				t.put(to+"/"+rest, f)
			}
		}
		return true
	}},
	{"add-in-directory", func(h *history, t tree, s string) bool {
		t.put(fmt.Sprintf("dir/%s%d.txt", s, h.rng.IntN(100)), file{modeFile, h.body(s, 5)})
		return true
	}},
	{"mode", func(h *history, t tree, s string) bool { return h.chmod(t) != "" }},
	{"mode-and-edit", func(h *history, t tree, s string) bool {
		p := h.chmod(t)
		if p == "" || !t[p].text() {
			return p != ""
		}
		f := t[p]
		f.data = h.line(s) + "\n" + f.data
		t[p] = f
		return true
	}},
	{"file-to-symlink", func(h *history, t tree, s string) bool {
		p := h.target(t, file.regular)
		if p == "" {
			return false
		}
		t[p] = file{modeLink, "to-" + h.token(s)}
		return true
	}},
	{"symlink-to-file", func(h *history, t tree, s string) bool {
		p := h.target(t, func(f file) bool { return f.mode == modeLink })
		if p == "" {
			return false
		}
		t[p] = file{modeFile, h.body(s, 4)}
		return true
	}},
	{"symlink-target", func(h *history, t tree, s string) bool {
		p := h.target(t, func(f file) bool { return f.mode == modeLink })
		if p == "" {
			p = "link"
		}
		t.put(p, file{modeLink, "to-" + h.token(s)})
		return true
	}},
	{"submodule-add", func(h *history, t tree, s string) bool {
		t.put(fmt.Sprintf("mods/%d", h.rng.IntN(4)), h.submodule())
		return true
	}},
	{"submodule-bump", func(h *history, t tree, s string) bool {
		return h.onSubmodule(t, func(p string) { t[p] = h.submodule() })
	}},
	{"submodule-move", func(h *history, t tree, s string) bool {
		return h.onSubmodule(t, func(p string) {
			f := t[p]
			delete(t, p)
			t.put(fmt.Sprintf("mods/moved%d", h.rng.IntN(3)), f)
		})
	}},
	{"submodule-remove", func(h *history, t tree, s string) bool {
		return h.onSubmodule(t, func(p string) { delete(t, p) })
	}},
	{"submodule-to-directory", func(h *history, t tree, s string) bool {
		return h.onSubmodule(t, func(p string) { t.put(p+"/vendored.txt", file{modeFile, h.body(s, 5)}) })
	}},
	{"file-to-directory", func(h *history, t tree, s string) bool {
		p := h.target(t, file.regular)
		if p == "" {
			return false
		}
		t.put(p+"/inner.txt", file{modeFile, h.body(s, 5)})
		return true
	}},
	{"directory-to-file", func(h *history, t tree, s string) bool {
		if len(t.paths(func(file) bool { return true })) < 4 {
			return false
		}
		t.put("dir", file{modeFile, h.body(s, 5)})
		return true
	}},
	{"binary", func(h *history, t tree, s string) bool {
		p := h.target(t, func(f file) bool { return f.regular() && f.binary() })
		if p == "" || h.rng.IntN(4) == 0 {
			p = h.newPath() + ".bin"
		}
		t.put(p, file{modeFile, "\x00\x01" + h.token(s) + "\xff"})
		return true
	}},
	{"odd-path", func(h *history, t tree, s string) bool {
		p := h.pick(oddPaths)
		if f, ok := t[p]; ok && f.text() {
			f.data += h.line(s) + "\n"
			t[p] = f
			return true
		}
		t.put(p, file{modeFile, h.body(s, 6)})
		return true
	}},
}

var oddPaths = []string{
	"with space.txt", " leading.txt", "trailing ", `quo"te.txt`, "it's.txt", "new\nline.txt", "tab\there.txt", `back\slash.txt`,
	"-dash.txt", "--option", "naïve/ünï.txt", "latin\xe9.txt", ":colon", ":(top)magic", "glob[1]*.txt", "?", "tree missing", "dir/a~HEAD", "$(x).txt",
}

func opNamed(name string) op {
	for _, o := range ops {
		if o.name == name {
			return o
		}
	}
	panic("no operation named " + name)
}

func (h *history) pick(xs []string) string { return xs[h.rng.IntN(len(xs))] }

// token is a word no other line of the history has.
func (h *history) token(side string) string {
	h.tokens++
	return fmt.Sprintf("T%s%dT", side, h.tokens)
}

var tokenRE = regexp.MustCompile(`T[buf]\d+T`)

func (h *history) line(side string) string {
	words := []string{"alpha", "beta", "gamma", "delta", "return", "value", "config", "retry"}
	return h.token(side) + " " + h.pick(words) + " " + h.pick(words)
}

func (h *history) lines(side string, n int) []string {
	var ls []string
	for range n {
		ls = append(ls, h.line(side))
	}
	return ls
}

func (h *history) body(side string, n int) string {
	return strings.Join(h.lines(side, n), "\n") + "\n"
}

func (h *history) newPath() string {
	return fmt.Sprintf("%snew%d.txt", h.pick([]string{"", "", "dir/", "lib/"}), h.rng.IntN(1000))
}

func (h *history) submodule() file {
	return file{modeSub, fmt.Sprintf("%040x", h.rng.Uint64()|1)}
}

// target picks a path whose entry satisfies keep, usually the hot one.
func (h *history) target(t tree, keep func(file) bool) string {
	if f, ok := t[h.hot]; ok && keep(f) && h.rng.IntN(3) > 0 {
		return h.hot
	}
	ps := t.paths(func(f file) bool { return keep(f) })
	ps = slices.DeleteFunc(ps, func(p string) bool {
		return slices.Contains([]string{".gitattributes", ".rebasebot.yaml", "change.log", "asset.own"}, p)
	})
	if len(ps) == 0 {
		return ""
	}
	return h.pick(ps)
}

// rewrite replaces a text file's content.
func (h *history) rewrite(t tree, change func(string) string) bool {
	p := h.target(t, func(f file) bool { return f.text() && f.data != "" })
	if p == "" {
		return false
	}
	f := t[p]
	f.data = change(f.data)
	t[p] = f
	return true
}

// edit changes a text file's lines at a position, usually near the hot
// line. A file's line endings and missing final newline are kept.
func (h *history) edit(t tree, change func(ls []string, i int) []string) bool {
	return h.rewrite(t, func(d string) string {
		eol := "\n"
		if strings.Contains(d, "\r\n") {
			eol = "\r\n"
		}
		body, final := strings.CutSuffix(d, eol)
		ls := strings.Split(body, eol)
		i := h.rng.IntN(len(ls))
		if h.rng.IntN(2) == 0 {
			i = min(h.hotLine+h.rng.IntN(3), len(ls)-1)
		}
		out := strings.Join(change(ls, i), eol)
		if final && out != "" {
			out += eol
		}
		return out
	})
}

func (h *history) rename(t tree, to string) bool {
	p := h.target(t, file.regular)
	if p == "" || p == to {
		return false
	}
	f := t[p]
	delete(t, p)
	t.put(to, f)
	return true
}

func (h *history) chmod(t tree) string {
	p := h.target(t, file.regular)
	if p == "" {
		return ""
	}
	f := t[p]
	f.mode = map[string]string{modeFile: modeExec, modeExec: modeFile}[f.mode]
	t[p] = f
	return p
}

func (h *history) onSubmodule(t tree, change func(p string)) bool {
	p := h.target(t, func(f file) bool { return f.mode == modeSub })
	if p == "" {
		return false
	}
	change(p)
	return true
}

func (h *history) attributes(t tree, line string) bool {
	f := t[".gitattributes"]
	t.put(".gitattributes", file{modeFile, f.data + line + "\n"})
	return true
}

// commit adds a commit whose tree is t, on parents.
func (h *history) commit(message string, t tree, parents ...*node) *node {
	n := &node{parents: parents, tree: maps.Clone(t), message: message, mark: len(h.nodes) + 1}
	h.nodes = append(h.nodes, n)
	return n
}

func (h *history) saw(shape string) { h.shapes[shape]++ }

// change commits one to three edits on parent as side.
func (h *history) change(side string, parent *node) *node {
	t := maps.Clone(parent.tree)
	var did []string
	for range 1 + h.rng.IntN(3) {
		o := h.ops[h.rng.IntN(len(h.ops))]
		if o.run(h, t, side) {
			h.saw(o.name)
			did = append(did, o.name)
		}
	}
	name := map[string]string{"u": "upstream", "f": "carry"}[side]
	n := h.commit(fmt.Sprintf("%s %d: %s\n\nBody of %d.\n", name, len(h.nodes)+1, strings.Join(did, ", "), len(h.nodes)+1), t, parent)
	switch h.rng.IntN(30) {
	case 0:
		n.message = ""
		h.saw("empty-message")
	case 1:
		n.message, n.latin1 = "caf\xe9 "+n.message, true
		h.saw("latin1-message")
	case 2:
		n.message = "naïve \"quoted\" 'subject' $(x) <tag> " + n.message
	}
	return n
}

// combine merges theirs into ours path by path. Where both changed a
// path it takes one side, as a hand-made merge may.
func (h *history) combine(base, ours, theirs tree) tree {
	out := maps.Clone(ours)
	all := maps.Clone(base)
	maps.Copy(all, theirs)
	for _, p := range slices.Sorted(maps.Keys(all)) {
		b, inBase := base[p]
		th, inTheirs := theirs[p]
		if inBase == inTheirs && b == th {
			continue
		}
		if o, inOurs := ours[p]; (inOurs != inBase || o != b) && h.rng.IntN(2) == 0 {
			continue
		}
		if !inTheirs {
			delete(out, p)
			continue
		}
		out.put(p, th)
	}
	return out
}

// merge commits a two-parent merge of side into onto, both from base.
func (h *history) merge(message string, base, onto, side *node) *node {
	return h.commit(message, h.combine(base.tree, onto.tree, side.tree), onto, side)
}

// generate builds the history of seed. A third of the seeds draw from one
// operation at a time, a third from a few and the rest from all of them.
func generate(seed uint64) *history {
	h := &history{seed: seed, shapes: map[string]int{}, rng: rand.New(rand.NewPCG(seed, 0x7265626173)), hotLine: 3}
	switch seed % 3 {
	case 0:
		o := ops[seed/3%uint64(len(ops))]
		h.ops = []op{o, o, opNamed("replace-line"), opNamed("insert-lines")}
	case 1:
		for range 4 {
			h.ops = append(h.ops, ops[h.rng.IntN(len(ops))])
		}
	default:
		h.ops = ops
	}
	if _, ok := h.united(); ok && seed/44%2 == 0 {
		h.ops = []op{opNamed("add-file")} // Nothing else conflicts.
	}
	if seed%2 == 0 {
		h.landing = landings[seed/2%uint64(len(landings))]
	} else {
		h.landing = h.pick([]string{"", "", h.pick(landings)})
	}
	first := h.commit("base\n", h.baseTree())
	up := first
	for range h.rng.IntN(3) {
		up = h.change("u", up)
	}
	h.oldUp = up
	var fork *node
	if h.oneSided() {
		h.landing = []string{"merged-sync", "upstream-by-hand"}[seed/10%2]
	}
	switch h.landing {
	case "":
		fork = h.fork(up)
	case "upstream-by-hand":
		up, fork = h.byHand(up, h.fork(up))
	case "merge-replaces-nothing":
		up, fork = h.agree(up)
	default:
		up, fork = h.previousSync(up, h.fork(up))
	}
	if seed%7 == 3 || h.policy == pullRequestPolicy && seed/10%2 == 1 {
		fork = h.parallel(fork)
	}
	clash := h.rng.IntN(4) == 0
	if clash {
		fork, clash = h.repeats(fork)
	}
	if h.policy == pullRequestPolicy {
		h.saw("classify-upstream-pr")
		fork = h.commit("UPSTREAM: 7: fix\n", h.change("f", fork).tree, fork)
		h.fixes = append(h.fixes, fork)
	}
	if seed%10 == 7 {
		fork = h.patch(up, fork)
	}
	if h.policy == dropPolicy {
		fork = h.settledDrop(fork)
	}
	h.onto = h.upstream(up, first, fork)
	if clash && h.onto.tree["clash.txt"].mode != "" {
		h.onto = h.clash("u", h.onto, h.onto.tree)
	}
	if shape, ok := h.united(); ok {
		h.onto, fork = h.collide(shape, h.onto, fork)
	}
	h.dest = fork
	if h.crossed != nil && h.base != nil && h.shapes["crossed-merge"] > 0 {
		// The fork is on upstream with that change.
		h.base = h.merge("the upstream that the fork has\n", h.oldUp, h.base, h.crossed)
	}
	return h
}

// united says how collide has both sides edit, and whether they do.
func (h *history) united() (string, bool) {
	return []string{"union-both-add", "union-replaced-line", "union-line-between", "driver-on-binary"}[h.seed/11%4], h.seed%11 == 5
}

// collide has the edits of both sides meet in a file that Git merges with its
// union driver, or in one whose driver only another repository configures:
// both add the same file with a line of their own, the fork writes a line
// twice, both write around a line that they keep, or both write a binary file.
func (h *history) collide(shape string, up, fork *node) (*node, *node) {
	h.saw(shape)
	put := func(side string, n *node, p, data string) *node {
		t := maps.Clone(n.tree)
		t.put(p, file{modeFile, data})
		return h.commit(fmt.Sprintf("%s: write %s\n", side, p), t, n)
	}
	was := strings.Split(h.nodes[0].tree["change.log"].data, "\n")[2+h.rng.IntN(2):][:3]
	text := func(ls []string) string { return strings.Join(ls, "\n") + "\n" }
	edit := func(side string, n *node, was, is []string) *node {
		return put(side, n, "change.log", strings.Replace(n.tree["change.log"].data, text(was), text(is), 1))
	}
	switch shape {
	case "union-both-add":
		same := h.lines("b", 4)
		added := func(side string) string { return text(slices.Insert(slices.Clone(same), h.rng.IntN(5), h.line(side))) }
		return put("u", up, "added.log", added("u")), put("f", fork, "added.log", added("f"))
	case "union-replaced-line":
		first := []string{h.line("f"), was[1], was[2]}
		fork = edit("f", edit("f", fork, was, first), first, []string{h.line("f"), was[1], was[2]})
		return edit("u", up, was, []string{h.line("u"), was[1], was[2]}), fork
	case "union-line-between":
		return edit("u", up, was, []string{h.line("u"), was[1], h.line("u")}), edit("f", fork, was, []string{h.line("f"), was[1], h.line("f")})
	default:
		return put("u", up, "asset.own", "\x00up"+h.token("u")), put("f", fork, "asset.own", "\x00fork"+h.token("f"))
	}
}

// repeats adds a carry that will conflict in one file and that adds or
// deletes lines in another whose text repeats. The person who settles the
// conflict may then miscount the lines in the second file.
func (h *history) repeats(tip *node) (*node, bool) {
	t := maps.Clone(tip.tree)
	f := t["repeat.txt"]
	ls := strings.SplitAfter(f.data, "\n")
	if !f.text() || len(ls) < 12 || t["clash.txt"].mode == "" {
		return tip, false
	}
	i := h.rng.IntN(len(ls) - 4)
	if h.rng.IntN(2) == 0 {
		ls = slices.Insert(ls, i, h.line("f")+"\n", "common line\n", "}\n")
		h.saw("added-copies")
	} else {
		// A line of its own and a copy, where there are such neighbours.
		for j := 1; j < len(ls)-1; j++ {
			if occurs(ls, ls[j]) > 1 && strings.TrimSpace(ls[j]) != "" && occurs(ls, ls[j-1]) == 1 {
				i = j - 1
			}
		}
		ls = slices.Delete(ls, i, i+2)
		h.saw("deleted-copies")
	}
	f.data = strings.Join(ls, "")
	t["repeat.txt"] = f
	return h.clash("f", tip, t), true
}

// clash commits t on parent with clash.txt as side writes it. By turns the
// fork, or both sides, keep a merge tool's test data there.
func (h *history) clash(side string, parent *node, t tree) *node {
	t = maps.Clone(t)
	data := h.body(side, 1)
	if n := h.seed / 4 % 4; n == 1 || n == 2 && side == "f" {
		data += "<<<<<<< HEAD\n" + h.line(side) + "\n=======\n" + h.line(side) + "\n>>>>>>> topic\n"
		h.saw("marker-text")
		h.saw("marker-text-in-a-conflict")
	}
	t.put("clash.txt", file{modeFile, data})
	return h.commit(fmt.Sprintf("%s: clash\n", side), t, parent)
}

// baseTree has every kind of entry, one of them hot.
func (h *history) baseTree() tree {
	t := tree{}
	for _, p := range []string{"a.txt", "dir/b.txt", "dir/deep/c.txt", "lib/d.txt"} {
		t.put(p, file{modeFile, h.body("b", 8+h.rng.IntN(12))})
	}
	t.put("run.sh", file{modeExec, h.body("b", 6)})
	t.put("repeat.txt", file{modeFile, strings.Repeat("common line\n}\n\n", 4) + h.body("b", 3) + strings.Repeat("common line\n}\n\n", 3)})
	t.put("clash.txt", file{modeFile, h.body("b", 1)})
	t.put("empty", file{modeFile, ""})
	t.put("crlf.txt", file{modeFile, strings.ReplaceAll(h.body("b", 8), "\n", "\r\n")})
	t.put("noeol.txt", file{modeFile, strings.TrimSuffix(h.body("b", 8), "\n")})
	t.put("data.bin", file{modeFile, "\x00base\xff" + h.token("b")})
	t.put("link", file{modeLink, "a.txt"})
	t.put("mods/0", h.submodule())
	if h.rng.IntN(3) == 0 {
		t.put(h.pick(oddPaths), file{modeFile, h.body("b", 8)})
	}
	shape, united := h.united()
	if united {
		t.put(".gitattributes", file{modeFile, "*.log merge=union\n*.own merge=ours\n"})
		t.put("change.log", file{modeFile, h.body("b", 8)})
		t.put("asset.own", file{modeFile, "\x00base" + h.token("b")})
	}
	h.hot = h.pick([]string{"a.txt", "dir/b.txt", "run.sh", "repeat.txt", "crlf.txt", "noeol.txt", "link", "mods/0", "data.bin"})
	policy := h.rng.IntN(11)
	if united && shape == "union-replaced-line" {
		policy = 3 // One merge replays no carry that could bring the line back.
	}
	switch h.seed % 10 {
	case 1:
		policy = -1
	case 7:
		policy = 6
	}
	if h.seed%20 == 15 {
		policy = -2
	}
	switch policy {
	case -2:
		h.policy = dropPolicy
	case -1:
		h.policy = pullRequestPolicy
	case 0, 1, 2:
		h.policy = "strategy: merge\n"
		h.saw("strategy-merge")
	case 4:
		h.policy = "rules:\n  - {paths: ['*.txt'], as: union}\n"
		h.saw("rule-union")
	case 5:
		h.policy = "rules:\n  - {paths: ['*.txt', 'dir/**'], as: prefer-fork}\n"
		h.saw("rule-prefer-fork")
	case 6, 7:
		h.policy = generatedPolicy
		h.saw("rule-generated")
	}
	if h.policy != "" {
		t.put(".rebasebot.yaml", file{modeFile, h.policy})
	}
	return t
}

// pullRequestPolicy drops a carry once upstream has merged its pull request.
const pullRequestPolicy = `classify:
  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}
`

// dropPolicy leaves out a commit of the fork by its subject.
const dropPolicy = `classify:
  - {subject: '^UPSTREAM: <drop>:', as: drop}
`

// generatedPolicy writes gen/ from the releases in released/, whose lines
// start with "# " so that Git does not pair the two directories' files.
const generatedPolicy = `rules:
  - {paths: ['gen/**'], as: generated}
regenerate:
  run: |
    for f in released/*; do
      test -f "$f" || continue
      mkdir -p gen
      rm -rf "gen/${f#released/}"
      sed 's/^# //' "$f" > "gen/${f#released/}"
    done
  outputs: ['gen/**']
`

// patch adds a carry that changes a line of a file upstream has too.
func (h *history) patch(up, fork *node) *node {
	t := maps.Clone(fork.tree)
	h.patched = h.target(t, func(f file) bool {
		return f.mode == modeFile && f.text() && strings.Count(f.data, "\n") > 4
	})
	if h.patched == "" || t[h.patched] != up.tree[h.patched] {
		h.patched = ""
		return fork
	}
	f := t[h.patched]
	ls := strings.Split(f.data, "\n")
	h.patchedLine = h.rng.IntN(len(ls) - 1)
	ls[h.patchedLine] = h.line("f")
	f.data = strings.Join(ls, "\n")
	t.put(h.patched, f)
	return h.commit("carry: patch\n", t, fork)
}

// release moves a file, one the fork patched if it can, into gen/, sometimes
// with an edit. Regenerate writes it as upstream released it, or leaves it alone.
func (h *history) release(up, fork *node) *node {
	t := maps.Clone(up.tree)
	keep := func(f file) bool { return f.mode == modeFile && f.text() && f.data != "" }
	p := h.target(t, keep)
	if ps := slices.DeleteFunc(t.paths(keep), func(p string) bool { return fork.tree[p] == t[p] || !fork.tree[p].text() }); len(ps) > 0 {
		p = h.pick(ps)
	}
	if f := t[h.patched]; h.patched != "" && f.mode == modeFile {
		p = h.patched
	}
	if p == "" {
		return up
	}
	h.saw("moved-to-generated")
	f := t[p]
	delete(t, p)
	if ls := strings.Split(f.data, "\n"); p == h.patched && h.patchedLine < len(ls) {
		ls[h.patchedLine] = h.line("u")
		f.data = strings.Join(ls, "\n")
	} else if h.rng.IntN(2) == 0 {
		f.data += h.line("u") + "\n"
	}
	t.put("gen/moved.txt", f)
	if p != h.patched && h.rng.IntN(2) == 0 {
		return h.commit("move a file\n", t, up)
	}
	body, final := strings.CutSuffix(f.data, "\n")
	f.data = "# " + strings.ReplaceAll(body, "\n", "\n# ")
	if final {
		f.data += "\n"
	}
	t.put("released/moved.txt", f)
	return h.commit("release a file\n", t, up)
}

// fork adds the fork's commits on tip in one of several shapes.
func (h *history) fork(tip *node) *node {
	for range 1 + h.rng.IntN(3) {
		before := tip
		switch h.rng.IntN(16) {
		case 0, 1:
			side := h.change("f", tip)
			for range h.rng.IntN(2) {
				side = h.change("f", side)
			}
			if h.rng.IntN(2) == 0 {
				tip = h.change("f", tip)
			}
			tip = h.merge("Merge pull request #7 from dev/topic\n", before, tip, side)
			h.saw("fork-merge")
		case 2:
			h.saw("split-edit")
			for range 3 {
				t := maps.Clone(tip.tree)
				opNamed("replace-line").run(h, t, "f")
				tip = h.commit(fmt.Sprintf("carry %d: part\n", len(h.nodes)+1), t, tip)
			}
		case 3:
			change := h.change("f", tip)
			mid := h.change("f", change)
			tip = h.commit("Revert \"a carry\"\n", h.combine(change.tree, mid.tree, tip.tree), mid)
			h.undone = change
			h.saw("reverted-carry")
		case 4:
			tip = h.commit("empty carry\n", tip.tree, tip)
			h.saw("empty-carry")
		case 5:
			if h.rng.IntN(2) == 0 {
				a, b := h.change("f", tip), h.change("f", tip)
				t := h.combine(tip.tree, h.combine(tip.tree, tip.tree, a.tree), b.tree)
				tip = h.commit("Merge branches a and b\n", t, tip, a, b)
				h.saw("octopus")
			}
		case 6:
			if h.rng.IntN(2) == 0 {
				root := h.commit("import another project\n", tree{"imported/x.txt": {modeFile, h.body("f", 5)}}, []*node{}...)
				t := maps.Clone(tip.tree)
				t.put("imported/x.txt", root.tree["imported/x.txt"])
				tip = h.commit("Merge the imported project\n", t, tip, root)
				h.saw("root-commit")
			}
		default:
			tip = h.change("f", tip)
		}
	}
	return tip
}

// parallel adds two branches that change the same line, so that their commits
// cannot be picked one after the other, and the merge that settles it with
// the version of one branch or its own. Half of these merges are made on the
// second branch, and another merge brings that one in. One of the commits
// can wait for upstream's pull request, so that the policy omits only a part.
func (h *history) parallel(tip *node) *node {
	h.saw("parallel-edits")
	branch := func(waits bool) *node {
		n := tip
		for i := range 1 + h.rng.IntN(2) {
			if h.rng.IntN(2) == 0 {
				n = h.change("f", n)
			}
			t := maps.Clone(n.tree)
			t.put("clash.txt", file{modeFile, h.body("f", 1)})
			if waits && i == 0 {
				n = h.commit("UPSTREAM: 7: clash\n", t, n)
				h.fixes = append(h.fixes, n)
				continue
			}
			n = h.commit(fmt.Sprintf("carry %d: clash\n", len(h.nodes)+1), t, n)
		}
		return n
	}
	wait := -1
	if h.policy == pullRequestPolicy {
		wait = h.rng.IntN(2)
	}
	a, b := branch(wait == 0), branch(wait == 1)
	t := h.combine(tip.tree, a.tree, b.tree)
	if h.rng.IntN(3) == 0 {
		t.put("clash.txt", file{modeFile, h.body("f", 1)})
	}
	if h.rng.IntN(2) == 0 {
		return h.commit("Merge branch b\n", t, a, b)
	}
	m := h.commit("Merge branch a into b\n", t, b, a)
	return h.commit("Merge pull request #8 from dev/b\n", t, a, m)
}

// oneSided says that the last merge of upstream takes one side of a file
// that both had changed. A sync's pull request lands so when main got another
// carry in between, or a person merges upstream by hand.
func (h *history) oneSided() bool { return h.seed%10 == 3 }

// contested picks a file that is the same in all of ns, and a line of it.
func (h *history) contested(ns ...*node) (string, int) {
	ps := slices.DeleteFunc(ns[0].tree.paths(file.text), func(p string) bool {
		f := ns[0].tree[p]
		return strings.HasPrefix(p, ".") || strings.Contains(f.data, "\r") || strings.Count(f.data, "\n") < 6 ||
			slices.ContainsFunc(ns, func(n *node) bool { return n.tree[p] != f })
	})
	if len(ps) == 0 {
		return "", 0
	}
	p := h.pick(ps)
	return p, h.rng.IntN(strings.Count(ns[0].tree[p].data, "\n"))
}

// contest commits side's version of line i of p on parent, by turns with a
// line that it adds or takes out where the other side changes nothing.
func (h *history) contest(side string, parent *node, p string, i int) *node {
	if p == "" {
		return parent
	}
	t := maps.Clone(parent.tree)
	f := t[p]
	ls := strings.Split(f.data, "\n")
	ls[i] = h.line(side)
	var far []int
	for j := range len(ls) - 1 {
		if j < i-2 || j > i+2 {
			far = append(far, j)
		}
	}
	if n := h.rng.IntN(3); n > 0 && len(far) > 0 {
		j := far[h.rng.IntN(len(far))]
		if n == 1 {
			ls = slices.Insert(ls, j, h.line(side))
		} else {
			ls = slices.Delete(ls, j, j+1)
		}
	}
	f.data = strings.Join(ls, "\n")
	t.put(p, f)
	return h.commit(fmt.Sprintf("%s %d: contest\n", map[string]string{"u": "upstream", "f": "carry"}[side], len(h.nodes)+1), t, parent)
}

// take merges side into onto with one side's version of p.
func (h *history) take(message string, base, onto, side *node, p string) *node {
	t := h.combine(base.tree, onto.tree, side.tree)
	if p != "" {
		h.saw("merge-took-one-side")
		t.put(p, []*node{onto, side}[h.rng.IntN(2)].tree[p])
	}
	return h.commit(message, t, onto, side)
}

// byHand has a person merge a newer upstream into fork, with one side of a
// file that both changed, or with upstream's side of everything. The merge can
// then have the title of a sync, but no carry follows it.
func (h *history) byHand(up, fork *node) (*node, *node) {
	h.saw("upstream-by-hand")
	next := h.change("u", up)
	p, i := h.contested(up, fork, next)
	next, fork = h.contest("u", next, p, i), h.contest("f", fork, p, i)
	h.base, h.oldUp = next, next
	var tip *node
	if h.seed/20%4 == 0 {
		h.saw("merge-took-upstream-whole")
		tip = h.commit([]string{"Merge branch 'upstream'\n", "merge upstream/main into main\n"}[h.seed/80%2], next.tree, fork, next)
	} else {
		tip = h.take("Merge branch 'upstream'\n", up, fork, next, p)
	}
	for range h.rng.IntN(3) {
		tip = h.change("f", tip)
	}
	return next, tip
}

// settledDrop adds a carry, and from before it a branch with a commit that
// the policy drops and that changes the same line. The merge takes the line
// out, or writes its own. Without the merge, the line of the carry is back.
func (h *history) settledDrop(tip *node) *node {
	p, i := h.contested(tip)
	if p == "" {
		return tip
	}
	h.saw("settled-drop")
	edit := func(with ...string) tree {
		t := maps.Clone(tip.tree)
		f := t[p]
		f.data = strings.Join(slices.Replace(strings.Split(f.data, "\n"), i, i+1, with...), "\n")
		t.put(p, f)
		return t
	}
	fork := h.commit(fmt.Sprintf("carry %d: contest\n", len(h.nodes)+1), edit(h.line("f")), tip)
	side := h.commit("UPSTREAM: <drop>: contest\n", edit(h.line("f")), tip)
	var own []string
	if h.rng.IntN(4) == 0 {
		own = append(own, h.line("f"))
	}
	return h.commit("Merge pull request #8 from dev/drop\n", edit(own...), fork, side)
}

// agree gives both sides the same change. The fork merges upstream, which
// replaces nothing, and upstream then takes the change back.
func (h *history) agree(up *node) (*node, *node) {
	h.saw("merge-replaces-nothing")
	fork := h.change("f", up)
	same := h.commit("take the fork's change\n", fork.tree, up)
	h.oldUp, h.base = same, up
	return h.commit("take it back\n", up.tree, same), h.commit("Merge branch 'upstream'\n", same.tree, fork, same)
}

// copy commits what n changed on tip, as a cherry-pick does.
func (h *history) copy(n, tip *node) *node {
	c := h.commit(n.message, h.combine(n.parents[0].tree, tip.tree, n.tree), tip)
	c.latin1, c.from = n.latin1, n
	return c
}

// landings are the ways the fork took upstream before. Every second seed
// takes the next, so the ordinary run covers each of them several times.
var landings = []string{
	"merged-sync",            // This tool's branch, by a landing merge.
	"replay-branch-landed",   // The carries' copies alone, under a sync's title.
	"squashed-sync",          // One commit, sometimes with upstream then merged by hand.
	"release-line",           // Upstream then moves to a line without that upstream.
	"reverted-sync",          // The landing merge, reverted.
	"merge-replaces-nothing", // Both sides had made the same change (see agree).
	"rebased-sync",           // Upstream's commits, copied.
	"replay-branch-landed",
	"fast-forwarded-sync", // This tool's branch as it is.
	"release-line",
}

// previousSync lands a sync of fork onto a newer upstream: a synthetic
// merge and the carries' copies, as this tool writes it, brought in by
// h.landing. It then adds more fork commits.
func (h *history) previousSync(up, fork *node) (*node, *node) {
	h.saw(h.landing)
	next := h.change("u", up)
	contested, line := "", 0
	if h.oneSided() {
		contested, line = h.contested(up, fork, next)
		next = h.contest("u", next, contested, line)
	}
	var chain []*node
	for n := fork; n != up && len(n.parents) > 0; n = n.parents[0] {
		chain = append([]*node{n}, chain...)
	}
	if ff := h.landing == "fast-forwarded-sync"; (ff || h.landing == "merged-sync") && h.seed%7 == 1 && !h.oneSided() && len(chain) > 0 && len(chain[0].parents) == 1 {
		h.saw("crossed-merge-landed")
		next = h.merge("Merge the fork's change\n", up, next, chain[0])
		h.crossed, h.crossing, chain = chain[0], next, chain[1:]
	}
	h.base, h.oldUp, h.replaced = next, next, fork
	tip := next
	if h.landing != "replay-branch-landed" {
		tip = h.commit("merge upstream/main into main\n", next.tree, fork, next)
		h.copied = tip
	}
	for _, c := range chain {
		tip = h.copy(c, tip)
	}
	switch h.landing {
	case "merged-sync", "release-line":
		if h.oneSided() {
			main := h.contest("f", fork, contested, line)
			tip = h.take("Merge pull request #1 from bot/sync\n", fork, main, tip, contested)
			break
		}
		tip = h.commit("Merge pull request #1 from bot/sync\n", tip.tree, fork, tip)
	case "replay-branch-landed":
		tip = h.commit("Merge upstream/main into main (#1)\n", tip.tree, fork, tip)
		h.copied = tip
	case "squashed-sync":
		// The squash holds upstream's changes as the fork's, and only a
		// merge that a person makes next says which upstream the fork is on.
		tip = h.commit("Merge upstream/main into main (#1)\n", tip.tree, fork)
		h.replaced = nil
		if h.seed/20%2 == 0 {
			h.saw("squashed-sync-alone")
			h.oldUp, h.mixed = up, tip
			if maps.Equal(tip.tree, fork.tree) { // It took nothing of upstream.
				h.base, h.mixed = up, nil
			}
			break
		}
		tip = h.commit("Merge branch 'upstream'\n", tip.tree, tip, next)
	case "rebased-sync":
		tip = h.copy(next, fork)
		h.oldUp, h.replaced, h.mixed = up, nil, tip
	case "reverted-sync":
		tip = h.commit("Merge pull request #1 from bot/sync\n", tip.tree, fork, tip)
		tip = h.commit("Revert \"Merge pull request #1 from bot/sync\"\n", fork.tree, tip)
		if !maps.Equal(tip.parents[0].tree, tip.tree) {
			h.base, h.mixed = up, tip
		}
	}
	for range h.rng.IntN(3) {
		tip = h.change("f", tip)
	}
	if h.landing == "release-line" {
		h.left = next
		return up, tip
	}
	return next, tip
}

// upstream adds the new upstream commits, sometimes with merges, a change
// it shares with the fork, or a history that was force-moved.
func (h *history) upstream(up, first, fork *node) *node {
	shared := h.oldUp
	if n := h.undone; n != nil && h.rng.IntN(2) == 0 {
		// The revert now takes out what upstream has.
		up = h.commit(n.message, h.combine(n.parents[0].tree, up.tree, n.tree), up)
		h.saw("absorbed-reverted-carry")
	}
	if h.shapes["crossed-merge-landed"] > 0 && h.seed/7%4 > 0 {
		up = h.commit("Revert \"Merge the fork's change\"\n", h.combine(h.crossing.tree, up.tree, h.crossing.parents[0].tree), up)
		h.saw("crossed-merge-reverted")
	}
	switch h.rng.IntN(14) {
	case 0:
		if up != first {
			up = first
			h.saw("force-moved-upstream")
			if h.landing == "reverted-sync" {
				h.mixed = nil // Upstream does not have what the revert takes out.
			}
		}
	case 1:
		// Upstream took the fork's first change as its own commit.
		n := fork
		for len(n.parents) > 0 && n.parents[0] != shared {
			n = n.parents[0]
		}
		if len(n.parents) > 0 {
			up = h.commit(n.message, h.combine(n.parents[0].tree, up.tree, n.tree), up)
			h.saw("absorbed-carry")
		}
	case 2:
		// Both sides merged each other: more than one merge base.
		n := fork
		for len(n.parents) > 0 && n.parents[0] != shared {
			n = n.parents[0]
		}
		if n != fork && len(n.parents) == 1 && h.crossed == nil {
			up = h.merge("Merge the fork's change\n", shared, h.change("u", up), n)
			h.saw("crossed-merge")
			h.crossed, h.crossing = n, up
			if h.seed%5 == 2 {
				up = h.commit("Revert \"Merge the fork's change\"\n", up.parents[0].tree, up)
				h.saw("crossed-merge-reverted")
			}
		}
	}
	if h.landing == "rebased-sync" {
		copied := h.mixed
		if was := h.base.parents[0].tree; up == h.base && !maps.Equal(was, up.tree) && h.seed/20%3 > 0 {
			up = h.commit("Revert the change that the fork copied\n", was, up)
			h.saw("copied-commit-reverted")
		} else {
			h.mixed = nil
		}
		// In a conflict the fork kept its own text instead.
		took := h.combine(copied.parents[0].tree, h.oldUp.tree, copied.tree)
		switch {
		case h.shapes["force-moved-upstream"] > 0:
			// Nothing shows that the fork's copies were upstream's.
			h.base = nil
		case maps.Equal(copied.parents[0].tree, copied.tree):
			h.base, h.mixed = h.oldUp, nil
		case !maps.Equal(took, h.base.tree):
			h.base = h.commit("what the fork has of upstream\n", took, h.oldUp)
			h.saw("copied-in-part")
		}
	}
	for range 1 + h.rng.IntN(3) {
		if h.rng.IntN(5) == 0 {
			up = h.merge("Merge pull request #99 from dev/up\n", up, h.change("u", up), h.change("u", up))
			h.saw("upstream-merge")
			continue
		}
		up = h.change("u", up)
	}
	if h.policy == generatedPolicy && (h.patched != "" || h.rng.IntN(4) > 0) {
		up = h.release(up, fork)
	}
	if len(h.fixes) > 0 {
		up = h.pullRequest(up)
	}
	if h.landing == "rebased-sync" && h.mixed != nil && up.hasAll(h.mixed.from) {
		h.mixed = nil // With the fork's fix, upstream took its text back too.
	}
	return up
}

// pullRequest has upstream merge the fix the fork carries, by turns for
// good, reverted, and landed again under its own name or another.
func (h *history) pullRequest(up *node) *node {
	without := up.tree
	with := up.tree
	for _, n := range h.fixes {
		with = h.combine(n.parents[0].tree, with, n.tree)
	}
	up = h.commit("Fix (#7)\n", with, up)
	h.merged = up
	switch h.seed / 10 % 3 {
	case 0:
		h.saw("reverted-pull-request")
		return h.commit("Revert \"Fix (#7)\" (#8)\n", without, up)
	case 1:
		h.saw("pull-request-landed-again")
		h.fixed = true
		up = h.commit("Revert \"Fix (#7)\" (#8)\n", without, up)
		if h.seed/30%2 == 0 {
			return h.commit("Reapply \"Fix (#7)\" (#9)\n", with, up)
		}
		return h.commit("Bring the fix back (#9)\n\nReverts dev/up#8\n", with, up)
	}
	h.fixed = true
	h.saw("merged-pull-request")
	return up
}

// carries are the fork's commits that a sync has to replay, by ID, and those
// that a plan can have besides: the ones that change nothing, and where a
// replay branch landed what it replaced, since the plan is right from the
// branch's start and from the old destination's. It is also right from the
// branch's end for what the new upstream has. kept says that the last sync's
// merge is what Git makes of its parents. It replaced nothing then, and the
// plan is right from before it too. Merges are in neither.
func (h *history) carries(kept bool) (want, spare []string) {
	theirs := map[*node]bool{}
	var walk func(n *node, do func(*node))
	walk = func(n *node, do func(*node)) {
		if n != nil && !theirs[n] {
			theirs[n] = true
			do(n)
			for _, p := range n.parents {
				walk(p, do)
			}
		}
	}
	var before, old, same []string
	list := func(ids *[]string) func(*node) {
		return func(n *node) {
			switch {
			case len(n.parents) == 1 && (maps.Equal(n.parents[0].tree, n.tree) || h.landing == "replay-branch-landed" && n.from != nil && h.onto.has(n)):
				same = append(same, n.sha)
			case len(n.parents) < 2:
				*ids = append(*ids, n.sha)
			}
		}
	}
	walk(h.onto, func(*node) {})
	if h.shapes["crossed-merge-landed"] > 0 && !theirs[h.crossed] {
		// Upstream moved away from its merge, so the commit is the fork's again.
		// A plan that starts after the last sync has no carry for it, and then
		// the sync has to ask.
		theirs[h.crossed] = true
		same = append(same, h.crossed.sha)
		if h.crossed == h.replaced {
			// It was the only one, so the sync replaced nothing and does not
			// show as one. What upstream moved away from stays as well.
			walk(h.oldUp, list(&same))
		}
	}
	if h.replaced != nil {
		// Without a sync, the commits of an upstream that moved away stay.
		walk(h.oldUp, list(&old))
		walk(h.replaced, list(&before))
	}
	switch {
	case h.landing == "replay-branch-landed":
		before = append(before, old...)
	case !kept:
		before = nil
	}
	walk(h.dest, list(&want))
	return want, append(before, same...)
}

// hasAll reports whether n has every token that o changed as often as o
// left it.
func (n *node) hasAll(o *node) bool {
	was, is, now := tokens(o.parents[0].tree), tokens(o.tree), tokens(n.tree)
	for _, m := range []map[string]int{was, is} {
		for k := range m {
			if was[k] != is[k] && now[k] != is[k] {
				return false
			}
		}
	}
	return true
}

// has reports whether n has every file that o changed as o left it.
func (n *node) has(o *node) bool {
	was := o.parents[0].tree
	for p := range union(was, o.tree) {
		if was[p] != o.tree[p] && n.tree[p] != o.tree[p] {
			return false
		}
	}
	return true
}

// theirs reports whether upstream ever had the commit that prefix names.
func (h *history) theirs(prefix string) (string, bool) {
	seen := map[*node]bool{}
	next := []*node{h.onto, h.oldUp, h.left, h.base}
	for len(next) > 0 {
		n := next[0]
		next = next[1:]
		if n == nil || seen[n] {
			continue
		}
		if strings.HasPrefix(n.sha, prefix) {
			return n.sha, true
		}
		seen[n] = true
		next = append(next, n.parents...)
	}
	return "", false
}

// write creates the history in dir, checked out at the fork's tip on main
// with upstream's tip on the branch upstream, and fills in commit IDs.
func (h *history) write(t *testing.T, dir string) {
	t.Helper()
	var s bytes.Buffer
	blobs := map[string]int{}
	next := len(h.nodes) + 1
	for _, n := range h.nodes {
		for _, p := range slices.Sorted(maps.Keys(n.tree)) {
			f := n.tree[p]
			if _, ok := blobs[f.data]; ok || f.mode == modeSub {
				continue
			}
			blobs[f.data] = next
			fmt.Fprintf(&s, "blob\nmark :%d\ndata %d\n%s\n", next, len(f.data), f.data)
			next++
		}
	}
	for _, n := range h.nodes {
		date := 1700000000 + 60*n.mark
		written := date
		if n.from != nil {
			written = 1700000000 + 60*n.from.mark
		}
		fmt.Fprintf(&s, "reset refs/gen/%d\ncommit refs/gen/%d\nmark :%d\nauthor Dev <dev@example.com> %d +0100\ncommitter Dev <dev@example.com> %d +0000\n",
			n.mark, n.mark, n.mark, written, date)
		if n.latin1 {
			s.WriteString("encoding ISO-8859-1\n")
		}
		fmt.Fprintf(&s, "data %d\n%s\n", len(n.message), n.message)
		for i, p := range n.parents {
			fmt.Fprintf(&s, "%s :%d\n", map[bool]string{true: "from", false: "merge"}[i == 0], p.mark)
		}
		s.WriteString("deleteall\n")
		for _, p := range slices.Sorted(maps.Keys(n.tree)) {
			f := n.tree[p]
			ref := fmt.Sprintf(":%d", blobs[f.data])
			if f.mode == modeSub {
				ref = f.data
			}
			fmt.Fprintf(&s, "M %s %s %s\n", f.mode, ref, fastImportPath(p))
		}
		s.WriteString("\n")
	}
	fmt.Fprintf(&s, "reset refs/heads/main\nfrom :%d\n\nreset refs/heads/upstream\nfrom :%d\n\n", h.dest.mark, h.onto.mark)
	for _, n := range h.nodes {
		fmt.Fprintf(&s, "get-mark :%d\n", n.mark)
	}
	s.WriteString("done\n")
	run(t, dir, nil, "init", "-q", "-b", "main")
	out := strings.Fields(run(t, dir, s.Bytes(), "fast-import", "--quiet", "--done", "--force"))
	if len(out) != len(h.nodes) {
		t.Fatalf("seed %d: fast-import returned %d marks for %d commits", h.seed, len(out), len(h.nodes))
	}
	var del strings.Builder
	for i, n := range h.nodes {
		n.sha = out[i]
		fmt.Fprintf(&del, "delete refs/gen/%d\n", n.mark)
	}
	run(t, dir, []byte(del.String()), "update-ref", "--stdin")
	run(t, dir, nil, "reset", "-q", "--hard", "main")
}

// fastImportPath quotes a path for git fast-import.
func fastImportPath(p string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := range len(p) {
		if c := p[i]; c < ' ' || c == '"' || c == '\\' || c > '~' {
			fmt.Fprintf(&b, "\\%03o", c)
		} else {
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// run runs git in dir and returns its raw stdout.
func run(t *testing.T, dir string, stdin []byte, args ...string) string {
	t.Helper()
	out, err := try(dir, stdin, args...)
	if err != nil {
		t.Fatalf("git %.200q: %v", args, err)
	}
	return out
}

func try(dir string, stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%w: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// readTree loads a tree from dir.
func readTree(t *testing.T, dir, rev string) tree {
	t.Helper()
	got := tree{}
	var oids strings.Builder
	var paths []string
	for _, rec := range strings.Split(run(t, dir, nil, "ls-tree", "-r", "-z", "--full-tree", rev), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		got[p] = file{f[0], f[2]}
		if f[0] != modeSub {
			paths = append(paths, p)
			oids.WriteString(f[2] + "\n")
		}
	}
	if len(paths) == 0 {
		return got
	}
	out := run(t, dir, []byte(oids.String()), "cat-file", "--batch")
	for _, p := range paths {
		head, rest, _ := strings.Cut(out, "\n")
		var oid, typ string
		var n int
		if _, err := fmt.Sscan(head, &oid, &typ, &n); err != nil {
			t.Fatalf("cat-file header %q: %v", head, err)
		}
		got[p] = file{got[p].mode, rest[:n]}
		out = rest[n+1:]
	}
	return got
}

// writeTree stores t as a tree object in dir.
func writeTree(t *testing.T, dir, index string, tr tree) string {
	t.Helper()
	var s bytes.Buffer
	fmt.Fprintf(&s, "commit refs/gen/tree\ncommitter Dev <dev@example.com> 1700000000 +0000\ndata 0\ndeleteall\n")
	for _, p := range slices.Sorted(maps.Keys(tr)) {
		f := tr[p]
		if f.mode == modeSub {
			fmt.Fprintf(&s, "M %s %s %s\n", f.mode, f.data, fastImportPath(p))
			continue
		}
		fmt.Fprintf(&s, "M %s inline %s\ndata %d\n%s\n", f.mode, fastImportPath(p), len(f.data), f.data)
	}
	s.WriteString("done\n")
	run(t, dir, s.Bytes(), "fast-import", "--quiet", "--done", "--force")
	id := strings.TrimSpace(run(t, dir, nil, "rev-parse", "refs/gen/tree^{tree}"))
	run(t, dir, nil, "update-ref", "-d", "refs/gen/tree")
	return id
}

// TestMain gives every test in this package one Git identity and no
// configuration from the machine.
func TestMain(m *testing.M) {
	for k, v := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "LC_ALL": "C",
		"GIT_AUTHOR_NAME": "Dev", "GIT_AUTHOR_EMAIL": "dev@example.com",
		"GIT_COMMITTER_NAME": "Dev", "GIT_COMMITTER_EMAIL": "dev@example.com",
	} {
		os.Setenv(k, v)
	}
	git.Timeout = time.Minute
	if os.Getenv(childCommand) != "" {
		os.Exit(child())
	}
	os.Exit(m.Run())
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// flags lists a report's findings as "level name kind path ID".
func flags(r *report.Report) []string {
	var out []string
	add := func(where string, cs []report.Check) {
		for _, k := range cs {
			if k.Result != report.Pass {
				out = append(out, fmt.Sprintf("%s %s %s %s %q %s", where, k.Result, k.Name, k.Kind, k.Path, k.ID))
			}
		}
	}
	add("plan", []report.Check{r.Plan.Reproduction})
	for _, res := range r.Results {
		add(res.Carry.SHA[:7], res.Checks)
	}
	add("final", r.FinalChecks)
	return out
}

func evidence(r *report.Report) string {
	var b strings.Builder
	add := func(where string, cs []report.Check) {
		for _, k := range cs {
			if k.Result != report.Pass {
				fmt.Fprintf(&b, "%s: %s %s %s %q %.300s %.300q\n", where, k.Result, k.Name, k.Kind, k.Path, k.Evidence, k.Lines)
			}
		}
	}
	for _, res := range r.Results {
		fmt.Fprintf(&b, "%s %s %q\n", res.Carry.SHA[:7], res.Outcome, res.Carry.Subject)
		add("  ", res.Checks)
	}
	add("final", r.FinalChecks)
	return b.String()
}
