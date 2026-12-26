package verify

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// markerText is what explains lines of a result that look like conflict
// markers and are none: the replay parent has them, or the original change
// itself adds them, as a fork does that keeps a merge tool's test data.
type markerText struct {
	size int
	// parent and own count those lines by their text, and before is how
	// many the parent has.
	parent, own bag
	before      int
	// has is the parent's version.
	has []string
	// removes is set when the original removes such lines. The parent then
	// has more of them than the result should.
	removes bool
	// files are the versions of the file that hold them.
	files [][]string
	// made are the marker lines that a merge in the original wrote itself,
	// each with that merge: a conflict that nobody resolved.
	made map[string]string
	// by are the commits known to have written such lines, with the file as
	// each left it.
	by []version
	// landed is set when the original commits a conflict that an earlier
	// sync left (see leftBySync).
	landed bool
	// e is the file in the original's base, the original and the parent.
	e [3]entry
}

// version is a file as commit name left it, and as it was before.
type version struct {
	name     string
	old, now []string
}

// leftBySync matches the marker lines whose label only a replay writes: it
// names upstream's side and the base with a commit's short SHA. A fork that
// commits such a line landed a sync with its conflict unresolved, so the
// line is never the fork's own text.
var leftBySync = regexp.MustCompile(`^(<+ upstream (.* \()?[0-9a-f]{12}\)?( with the carries before [0-9a-f]{12})?|\|+ (parent of|merge base|Git's merge of the parents of) [0-9a-f]{12})(:.*)?$`)

// adds takes in a change from old to now, and returns the counts of the
// marker lines it adds. One that it takes out in one place and writes in
// another is added too.
func (t *markerText) adds(old, now []string) bag {
	added := bag{}
	was, is := markerLines(old, t.size), markerLines(now, t.size)
	in := func(ls []string, at []int, from, to int) bag {
		m := bag{}
		for _, i := range at {
			if from <= i && i < to {
				m[ls[i]]++
			}
		}
		return m
	}
	touches := false
	for _, h := range diff(old, now) {
		less, more := in(old, was, h.OldStart, h.OldEnd), in(now, is, h.NewStart, h.NewEnd)
		gone, new := less.beyond(more), more.beyond(less)
		t.removes = t.removes || len(gone) > 0
		touches = touches || len(gone)+len(new) > 0
		for s, n := range new {
			switch {
			case leftBySync.MatchString(s):
				t.landed = true
			case s[0] != '=':
				added[s] += n
			}
		}
	}
	if touches {
		t.files = append(t.files, now)
	}
	return added
}

// left returns the places of r's marker lines that t does not explain. The
// result may hold no more copies of a line than the parent has and the
// original adds. As a conflict's markers can read like the original's, each
// line must also stand where one of those versions has it, or belong to a
// block that one of them holds word for word. A separator has no label to
// tell it by, so only its place counts. Where the original adds and removes
// none, as in nearly every file, a result with no more of them than the
// parent passes wherever they stand.
func (t *markerText) left(r []string) []int {
	at := markerLines(r, t.size)
	over := tagged(r, t.size).beyond(t.parent)
	if len(t.own) == 0 && !t.removes && len(over) == 0 && len(at) <= t.before {
		return nil
	}
	for s, n := range t.own {
		over[s] -= n
	}
	placed := t.placed(r)
	var left []int
	for _, i := range at {
		if !placed[i] {
			left = append(left, i)
			over[r[i]]--
		}
	}
	for _, i := range slices.Backward(at) {
		if placed[i] && over[r[i]] > 0 {
			left = append(left, i)
			over[r[i]]--
		}
	}
	slices.Sort(left)
	return left
}

// placed marks the lines of r that stand where a version in t.files has
// them, and whole marker blocks that one of those versions holds. Two things
// do not pass for a line of that version, though its label may be the same:
// a marker beside a block that r holds word for word, since that is where
// the version's lines went, and one that opens or closes a block inside
// another where the version has it alone, as in a conflict around a block.
func (t *markerText) placed(r []string) []bool {
	in := make([]bool, len(r))
	text := func(ls []string, b [2]int) string { return strings.Join(ls[b[0]:b[1]], "\n") }
	whole := map[string][][2]int{}
	for _, b := range blocks(r, t.size) {
		whole[text(r, b)] = append(whole[text(r, b)], b)
	}
	is := nested(r, t.size)
	for _, f := range t.files {
		to, was := kept(len(f), diff(f, r)), nested(f, t.size)
		for _, b := range blocks(f, t.size) {
			at := whole[text(f, b)]
			for _, w := range at {
				for i := w[0]; i < w[1] && is[w[0]] == was[b[0]]; i++ {
					in[i] = true
				}
			}
			for i := b[0]; i < b[1] && len(at) > 0; i++ {
				to[i] = -1
			}
		}
		for j, i := range to {
			if i >= 0 && is[i] == was[j] {
				in[i] = true
			}
		}
	}
	return in
}

// markerText reads what explains the marker lines at path, followed through
// renames. The original's whole change does not show what one of its steps
// added and another took out again, so the steps count too, if there are
// any. A scope without a tree of its own has only steps.
func (s *scope) markerText(path string, size int) (*markerText, error) {
	t := &markerText{size: size, own: bag{}, made: map[string]string{}}
	read := func(e entry) ([]string, error) {
		ls, err := s.v.text(e)
		return unended(ls), err
	}
	// adds counts what a change from one pair of versions to another adds.
	adds := func(name string, pairs [][2]entry) (bag, error) {
		added := bag{}
		for _, pair := range pairs {
			old, err := read(pair[0])
			if err != nil {
				return nil, err
			}
			now, err := read(pair[1])
			if err != nil {
				return nil, err
			}
			added.join(t.adds(old, now))
			t.by = append(t.by, version{name, old, now})
		}
		return added, nil
	}
	// made are the lines that merges wrote themselves.
	made := bag{}
	// owned is adds for the change c, less what a merge in it wrote itself. A
	// later commit can have resolved that, so what the other commits in c
	// add counts in any case.
	owned := func(c Change, names []string, pairs [][2]entry) (bag, error) {
		if len(c.Merges)+len(c.Range) == 0 {
			return adds(c.Name, pairs)
		}
		files := len(t.files)
		whole, err := adds(c.Name, pairs)
		if err != nil || len(whole) == 0 {
			return whole, err
		}
		in, err := s.v.within(c, names)
		if err != nil {
			return nil, err
		}
		wrote := bag{}
		for _, m := range in.merges {
			ls, err := s.v.mergeMade(m, names, size)
			if err != nil {
				return nil, err
			}
			wrote.join(ls)
			for l := range ls {
				t.made[l] = m
			}
		}
		if len(wrote) > 0 {
			t.files = t.files[:files]
			made.join(wrote)
		}
		t.by = t.by[:len(t.by)-len(pairs)]
		each := bag{}
		for _, x := range in.commits {
			ls, err := adds(x.name, x.pairs)
			if err != nil {
				return nil, err
			}
			each.join(ls)
		}
		own := bag{}
		for l, n := range whole {
			own[l] = min(n, max(n-wrote[l], each[l]))
		}
		return own, nil
	}
	// file is trace, or the path itself where that finds no other name.
	file := func(byOriginal *renamed) (*move, error) {
		m, err := s.trace(path, byOriginal)
		if err == nil && (m == nil || m.to != path) {
			m = &move{names: []string{path}, e: s.entries(path)}
		}
		return m, err
	}
	if s.steps != nil {
		if err := s.readSteps(); err != nil {
			return nil, err
		}
		m, err := file(s.byStep)
		if err != nil {
			return nil, err
		}
		for i, cs := range s.stepped {
			own, err := owned(s.each[i], m.names, stepPairs(cs, m.names))
			if err != nil {
				return nil, err
			}
			t.own.join(own)
		}
	}
	m, err := file(nil)
	if err != nil {
		return nil, err
	}
	copy(t.e[:], m.e[:])
	var vs [3][]string
	for i := range vs {
		if vs[i], err = read(t.e[i]); err != nil {
			return nil, err
		}
	}
	if !s.onlySteps {
		wrote := maps.Clone(made)
		own, err := owned(s.orig, m.names, [][2]entry{{t.e[0], t.e[1]}})
		if err != nil {
			return nil, err
		}
		for l, n := range own {
			t.own[l] = max(t.own[l], n-wrote[l])
		}
	}
	t.has, t.parent, t.before = vs[2], tagged(vs[2], size), len(markerLines(vs[2], size))
	t.files = append(t.files, vs[2])
	return t, nil
}

// history is what git says of a change that is no single commit.
type history struct {
	merges  []string
	commits []step
}

// step is what one commit did to a file.
type step struct {
	name  string
	pairs [][2]entry
}

// within reads which merges c holds, and what the commits in it did to the
// file with these names.
func (v *Verifier) within(c Change, names []string) (history, error) {
	h := history{merges: c.Merges}
	each := c.Commits
	if len(c.Range) > 0 {
		list := func(args ...string) ([]string, error) {
			args = append(append([]string{"log", "--full-history", "--reverse", "--topo-order"}, args...), c.Range...)
			return v.g.Lines(append(append(args, "--"), names...)...)
		}
		var err error
		if h.merges, err = list("--merges", "--format=%H"); err != nil {
			return h, err
		}
		shas, err := list("--no-merges", "--format=%H %s")
		if err != nil {
			return h, err
		}
		for _, l := range shas {
			sha, subject, _ := strings.Cut(l, " ")
			x, err := v.Original(sha)
			if err != nil {
				return h, err
			}
			x.Name = sha[:12] + " " + subject
			each = append(each, x)
		}
	}
	for _, x := range each {
		was, err := entries(v.g, x.Base, names)
		if err != nil {
			return h, err
		}
		is, err := entries(v.g, x.Tree, names)
		if err != nil {
			return h, err
		}
		cs := map[string]change{}
		for i, name := range names {
			if was[i] != is[i] {
				cs[name] = change{Path: name, OldOID: was[i].oid, NewOID: is[i].oid, OldMode: was[i].mode, NewMode: is[i].mode}
			}
		}
		h.commits = append(h.commits, step{x.Name, stepPairs(cs, names)})
	}
	return h, nil
}

// mergeMade counts the marker lines that merge sha has in the file with these
// names, and that it cannot have from its parents: more of them than all
// parents have, less what those have from their merge base. A parent can have
// the file under another name.
func (v *Verifier) mergeMade(sha string, names []string, size int) (bag, error) {
	l, err := v.g.Out("rev-list", "--no-walk", "--parents", "-n1", sha)
	if err != nil {
		return nil, err
	}
	parents := strings.Fields(l)[1:]
	made := bag{}
	var at []string
	es, err := entries(v.g, sha, names)
	if err != nil {
		return nil, err
	}
	count := func(e entry) (bag, error) {
		ls, err := v.text(e)
		return tagged(unended(ls), size), err
	}
	for i, e := range es {
		ls, err := count(e)
		if err != nil {
			return nil, err
		}
		if made.join(ls); len(ls) > 0 {
			at = append(at, names[i])
		}
	}
	if len(made) == 0 {
		return made, nil
	}
	in := func(rev string) (bag, error) {
		was := slices.Clone(names)
		es, err := entries(v.g, rev, at)
		if err != nil {
			return nil, err
		}
		var by *renamed
		for i, e := range es {
			if e.oid != "" {
				continue
			}
			if by == nil {
				if by, err = v.renames(rev, sha); err != nil {
					return nil, err
				}
			}
			if from := by.from[at[i]]; from != "" && !slices.Contains(was, from) {
				was = append(was, from)
			}
		}
		if es, err = entries(v.g, rev, was); err != nil {
			return nil, err
		}
		all := bag{}
		for _, e := range es {
			ls, err := count(e)
			if err != nil {
				return nil, err
			}
			all.join(ls)
		}
		return all, nil
	}
	most, sum := bag{}, bag{}
	for _, p := range parents {
		ls, err := in(p)
		if err != nil {
			return nil, err
		}
		sum.join(ls)
		for s, n := range ls {
			most[s] = max(most[s], n)
		}
	}
	base, err := v.g.Out(append([]string{"merge-base", "--octopus"}, parents...)...)
	if err != nil && git.ExitCode(err) != 1 {
		return nil, err
	}
	if err == nil {
		shared, err := in(base)
		if err != nil {
			return nil, err
		}
		for s, n := range shared {
			sum[s] = max(most[s], sum[s]-(len(parents)-1)*n)
		}
	}
	return made.beyond(sum), nil
}

// markers checks the changed paths for conflict markers that neither side
// explains (see markerText), in files that are not Git's own clean merge of
// the sides, and returns the paths that have them. than and whose name the
// sides in its evidence. It reads every path, including those the replay
// left as the original wrote them. Line checks skip marked paths: their
// content is a conflict, and the marker failure already blocks readiness.
func (s *scope) markers(cs []change, than, whose, passEvidence string) ([]report.Check, map[string]bool, error) {
	if err := s.list(pathsOf(cs)); err != nil {
		return nil, nil, err
	}
	// Hardly any file has a line that a marker size could make a marker.
	var suspects []change
	plain, errs := make([]bool, len(cs)), make([]error, len(cs))
	s.v.each(len(cs), pathGrain, func(i int) { plain[i], errs[i] = s.v.markerless(s.entries(cs[i].Path)[3]) })
	for i, c := range cs {
		if errs[i] != nil {
			return nil, nil, errs[i]
		}
		if !plain[i] {
			suspects = append(suspects, c)
		}
	}
	if err := s.v.attributes(pathsOf(suspects)); err != nil {
		return nil, nil, err
	}
	var found, notes []report.Check
	marked := map[string]bool{}
	var own []string
	suspects = slices.DeleteFunc(suspects, func(c change) bool {
		// markerless has read the file, so an error shows again below.
		r, err := s.v.text(s.listed[c.Path].e[3])
		return err == nil && len(markerLines(r, s.v.sizes[c.Path])) == 0
	})
	if len(suspects) > 0 && s.steps != nil {
		// Read the steps with every helper, and not while the helpers wait.
		if err := s.readSteps(); err != nil {
			return nil, nil, err
		}
	}
	looks := make([]*markerLook, len(suspects))
	errs = make([]error, len(suspects))
	s.v.each(len(suspects), 1, func(i int) { looks[i], errs[i] = s.markerLook(suspects[i].Path) })
	for i, c := range suspects {
		if errs[i] != nil {
			return nil, nil, errs[i]
		}
		r, t, left := looks[i].r, looks[i].t, looks[i].left
		size := t.size
		if len(left) == 0 {
			if len(tagged(r, size).beyond(t.parent)) > 0 {
				own = append(own, c.Path)
				if s.ofCarry {
					notes = append(notes, s.conflicts(c.Path, r, t)...)
				}
			}
			continue
		}
		n := len(markerLines(r, size))
		ev := fmt.Sprintf("%d conflict marker lines, %d more than %s", n, len(left), than)
		of := ""
		for _, i := range left {
			of = cmp.Or(of, t.made[r[i]])
		}
		switch {
		case t.landed && slices.ContainsFunc(left, func(i int) bool { return leftBySync.MatchString(r[i]) }):
			ev = fmt.Sprintf("%d conflict marker lines; an earlier sync left the conflict unresolved, and the fork has carried it since", n)
		case of != "":
			ev = fmt.Sprintf("%d conflict marker lines; merge %s was committed with its conflict unresolved", n, of[:12])
		case len(t.own) > 0 || n-len(left) != t.before:
			ev = fmt.Sprintf("%d conflict marker lines, and %d of them are neither %s own", n, len(left), whose)
		}
		found = append(found, report.Check{Name: CheckMarkers, Result: report.Fail, Path: c.Path, Line: left[0] + 1, Evidence: ev})
		marked[c.Path] = true
	}
	if len(own) > 0 {
		passEvidence += fmt.Sprintf("; in %s, lines that look like markers are text that the fork itself adds", report.Some(own, 3))
	}
	return append(orPass(found, CheckMarkers, passEvidence), notes...), marked, nil
}

// markerLook is a result's file with marker lines, what explains them, and
// the places of those that nothing does.
type markerLook struct {
	r    []string
	t    *markerText
	left []int
}

// markerLook looks at the file at path, which has marker lines.
func (s *scope) markerLook(path string) (*markerLook, error) {
	e := s.entries(path)[3]
	r, err := s.v.text(e)
	if err != nil {
		return nil, err
	}
	size := s.v.sizes[path]
	r = unended(r)
	t, err := s.markerText(path, size)
	if err != nil {
		return nil, err
	}
	left := t.left(r)
	if len(left) > 0 && !t.landed && len(t.made) == 0 {
		if merged, err := s.v.mergedMarkers(t.e, e); err != nil {
			return nil, err
		} else if merged {
			left = nil
		}
	}
	return &markerLook{r, t, left}, nil
}

// conflicts notes what the parent lacks and what reads as a conflict: whole
// blocks, with text around the separator, and markers without the rest of
// theirs. The original writes them, so they pass as its own text. A person who
// committed a conflict by mistake, or settled a part of one, leaves the same.
func (s *scope) conflicts(path string, r []string, t *markerText) []report.Check {
	whole := func(ls []string) (at [][2]int) {
		for _, b := range blocks(ls, t.size) {
			middle, text := false, false
			for _, l := range ls[b[0]+1 : b[1]-1] {
				middle = middle || marker(l, t.size) == '='
				text = text || marker(l, t.size) == 0 && !blank(l)
			}
			if middle && text {
				at = append(at, b)
			}
		}
		return at
	}
	// Markers one after the other, with nothing between them, are a list of
	// markers. A separator alone reads like the line under a heading.
	part := func(ls []string) (at [][2]int) {
		in := map[int]bool{}
		for _, b := range blocks(ls, t.size) {
			middle := slices.ContainsFunc(ls[b[0]:b[1]], func(l string) bool { return marker(l, t.size) == '=' })
			for i := b[0]; i < b[1] && middle; i++ {
				in[i] = true
			}
		}
		for _, i := range markerLines(ls, t.size) {
			if !in[i] && ls[i][0] != '=' {
				at = append(at, [2]int{i, i + 1})
			}
		}
		return at
	}
	var out []report.Check
	note := func(kind string, read func([]string) [][2]int, what func(at [][2]int) string) {
		texts := func(ls []string) bag {
			m := bag{}
			for _, b := range read(ls) {
				m[strings.Join(ls[b[0]:b[1]], "\n")]++
			}
			return m
		}
		var by []string
		from := map[string][][2]int{}
		had := texts(t.has)
		for _, b := range read(r) {
			text := strings.Join(r[b[0]:b[1]], "\n")
			if had.take(text) {
				continue
			}
			who := s.orig.Name
			for _, x := range t.by {
				if x.name != "" && texts(x.now)[text] > texts(x.old)[text] {
					who = x.name
				}
			}
			if from[who] == nil {
				by = append(by, who)
			}
			from[who] = append(from[who], b)
		}
		for _, who := range by {
			at := from[who]
			c := report.Check{Name: CheckMarkers, Result: report.Note, Kind: kind, Path: path, Line: at[0][0] + 1}
			if who == "" {
				who = "the fork"
			}
			c.Evidence = fmt.Sprintf("%s, which %s adds. It stays, as text that the fork keeps on purpose. If that commit left a conflict by mistake, resolve it in the carry", what(at), who)
			out = append(out, c)
		}
	}
	note("whole-conflict", whole, func(at [][2]int) string {
		what := "read as a whole conflict"
		if n := len(at) - 1; n > 0 {
			what = fmt.Sprintf("and %s below read as whole conflicts", report.Plural(n, "block", "blocks"))
		}
		return fmt.Sprintf("lines %d to %d %s", at[0][0]+1, at[0][1], what)
	})
	note("part-conflict", part, func(at [][2]int) string {
		if n := len(at) - 1; n > 0 {
			return fmt.Sprintf("line %d and %s below read as markers of a conflict that is not there in full", at[0][0]+1, report.Plural(n, "line", "lines"))
		}
		return fmt.Sprintf("line %d reads as a marker of a conflict that is not there in full", at[0][0]+1)
	})
	return out
}

// mergedMarkers reports whether r is Git's own clean merge of the three
// versions of e, so that it holds no conflict however its lines read. Two
// texts cut in half can meet in one and look like a block in a block.
func (v *Verifier) mergedMarkers(e [3]entry, r entry) (bool, error) {
	if slices.ContainsFunc(e[:], func(e entry) bool { return e.oid != "" && !e.file() }) {
		return false, nil
	}
	return v.mergesTo(e[0], e[2], e[1], r)
}

// markerless reports whether e has no conflict marker of any size. A
// separator is one only after an opening marker, so it needs no look.
func (v *Verifier) markerless(e entry) (bool, error) {
	v.mu.Lock()
	plain := v.plain[e.text()]
	v.mu.Unlock()
	if plain {
		return true, nil
	}
	ls, err := v.text(e)
	if err != nil || slices.ContainsFunc(ls, func(l string) bool {
		c, _ := run(l)
		return c != 0 && c != '='
	}) {
		return false, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.plain[e.text()] = true
	return true, nil
}

// attributes reads the conflict-marker-size of every path not yet known, in
// one git check-attr run.
// Attributes come from the pinned source commit, never the working tree.
func (v *Verifier) attributes(paths []string) error {
	var in bytes.Buffer
	for _, p := range paths {
		if _, ok := v.sizes[p]; !ok {
			in.WriteString(p + "\x00")
			v.sizes[p] = 7
		}
	}
	if in.Len() == 0 {
		return nil
	}
	out, err := v.g.Run(in.Bytes(), []string{"check-attr", "--stdin", "-z", "conflict-marker-size"})
	if err != nil {
		return err
	}
	f := strings.Split(string(out), "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		if n, err := strconv.Atoi(f[i+2]); err == nil && n > 0 {
			v.sizes[f[i]] = n
		}
	}
	return nil
}

// marker returns which of <, >, | and = the line s is a conflict marker of,
// or 0. A marker is a run of that character exactly Git's default 7 or the
// path's configured size long, then a space or the end of the line, and =
// takes the end only. Run lengths are read from the line, so a large
// configured size allocates nothing.
func marker(s string, size int) byte {
	c, k := run(s)
	if k != 7 && k != size {
		return 0
	}
	return c
}

// run returns the character and the length of the run that makes s a
// conflict marker of that size, or 0 when s is none of any size.
func run(s string) (byte, int) {
	if s == "" {
		return 0, 0
	}
	c := s[0]
	if c != '<' && c != '>' && c != '|' && c != '=' {
		return 0, 0
	}
	k := 1
	for k < len(s) && s[k] == c {
		k++
	}
	if k < len(s) && (c == '=' || s[k] != ' ') {
		return 0, 0
	}
	return c, k
}

// markerLines returns the indexes of the conflict marker lines in ls. A
// separator line counts only between an opening and a closing marker, so a
// Markdown heading underline is not a marker.
func markerLines(ls []string, size int) []int {
	var at []int
	open := false
	for i, s := range ls {
		switch marker(s, size) {
		case 0:
			continue
		case '<':
			open = true
		case '>':
			open = false
		case '=':
			if !open {
				continue
			}
		}
		at = append(at, i)
	}
	return at
}

// tagged counts the marker lines of ls by their text, less the separators,
// which all read the same.
func tagged(ls []string, size int) bag {
	m := bag{}
	for _, i := range markerLines(ls, size) {
		if ls[i][0] != '=' {
			m[ls[i]]++
		}
	}
	return m
}

// blocks returns where each marker block of ls starts and ends: from an
// opening marker to the next closing one.
func blocks(ls []string, size int) [][2]int {
	var out [][2]int
	from := -1
	for i, s := range ls {
		switch marker(s, size) {
		case '<':
			from = i
		case '>':
			if from >= 0 {
				out = append(out, [2]int{from, i + 1})
			}
			from = -1
		}
	}
	return out
}

// nested marks the opening markers of ls that follow another one with no
// closing marker between them, and the closing ones that close nothing.
func nested(ls []string, size int) []bool {
	in := make([]bool, len(ls))
	open := false
	for i, s := range ls {
		switch marker(s, size) {
		case '<':
			in[i], open = open, true
		case '>':
			in[i], open = !open, false
		}
	}
	return in
}

// unended returns ls without the carriage returns that end lines.
func unended(ls []string) []string {
	if !slices.ContainsFunc(ls, func(s string) bool { return strings.HasSuffix(s, "\r") }) {
		return ls
	}
	out := slices.Clone(ls)
	for i := range out {
		out[i] = strings.TrimSuffix(out[i], "\r")
	}
	return out
}
