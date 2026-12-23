package verify

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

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
	// removes is set when the original removes such lines. The parent then
	// has more of them than the result should.
	removes bool
	// files are the versions of the file that hold them.
	files [][]string
	// landed is set when the original commits a conflict that an earlier
	// sync left (see leftBySync).
	landed bool
	// e is the file in the original's base, the original and the parent.
	e [3]entry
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
	t := &markerText{size: size, own: bag{}}
	read := func(e entry) ([]string, error) {
		ls, err := s.v.text(e)
		return unended(ls), err
	}
	// file is trace, or the path itself where that finds no other name.
	file := func(byOriginal *renamed) (*move, error) {
		m, err := s.trace(path, byOriginal)
		if err == nil && (m == nil || m.to != path) {
			m = &move{names: []string{path}, e: s.listed[path].e}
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
		for _, cs := range s.stepped {
			for _, pair := range stepPairs(cs, m.names) {
				old, err := read(pair[0])
				if err != nil {
					return nil, err
				}
				now, err := read(pair[1])
				if err != nil {
					return nil, err
				}
				t.own.join(t.adds(old, now))
			}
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
		for l, n := range t.adds(vs[0], vs[1]) {
			t.own[l] = max(t.own[l], n)
		}
	}
	t.parent, t.before = tagged(vs[2], size), len(markerLines(vs[2], size))
	t.files = append(t.files, vs[2])
	return t, nil
}

// markers checks the changed paths for conflict markers that neither side
// explains (see markerText), in files that are not Git's own clean merge of
// the sides, and returns the paths that have them. than and whose name the
// sides in its evidence. It reads every path, including those the replay
// left as the original wrote them. Line checks skip marked paths: their
// content is a conflict, and the marker failure already blocks readiness.
func (s *scope) markers(cs []change, than, whose, passEvidence string) ([]report.Check, map[string]bool, error) {
	if err := s.prepare(cs); err != nil {
		return nil, nil, err
	}
	paths := make([]string, len(cs))
	for i, c := range cs {
		paths[i] = c.Path
	}
	if err := s.v.attributes(paths); err != nil {
		return nil, nil, err
	}
	var found []report.Check
	marked := map[string]bool{}
	var own []string
	for _, c := range cs {
		r, err := s.v.text(s.listed[c.Path].e[3])
		if err != nil {
			return nil, nil, err
		}
		size := s.v.attrs[c.Path].size
		if len(markerLines(r, size)) == 0 {
			continue
		}
		r = unended(r)
		t, err := s.markerText(c.Path, size)
		if err != nil {
			return nil, nil, err
		}
		left := t.left(r)
		if len(left) > 0 && !t.landed {
			if merged, err := s.v.mergedMarkers(t.e, s.listed[c.Path].e[3]); err != nil {
				return nil, nil, err
			} else if merged {
				left = nil
			}
		}
		if len(left) == 0 {
			if len(tagged(r, size).beyond(t.parent)) > 0 {
				own = append(own, c.Path)
			}
			continue
		}
		n := len(markerLines(r, size))
		ev := fmt.Sprintf("%d conflict marker lines, %d more than %s", n, len(left), than)
		switch {
		case t.landed && slices.ContainsFunc(left, func(i int) bool { return leftBySync.MatchString(r[i]) }):
			ev = fmt.Sprintf("%d conflict marker lines; an earlier sync left the conflict unresolved, and the fork has carried it since", n)
		case len(t.own) > 0 || n-len(left) != t.before:
			ev = fmt.Sprintf("%d conflict marker lines, and %d of them are neither %s own", n, len(left), whose)
		}
		found = append(found, report.Check{Name: CheckMarkers, Result: report.Fail, Path: c.Path, Line: left[0] + 1, Evidence: ev})
		marked[c.Path] = true
	}
	if n := len(own); n > 0 {
		more := ""
		if n > 3 {
			own, more = own[:3], fmt.Sprintf(" and %d more", n-3)
		}
		passEvidence += fmt.Sprintf("; in %s%s, lines that look like markers are text that the fork itself adds", strings.Join(own, ", "), more)
	}
	return orPass(found, CheckMarkers, passEvidence), marked, nil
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

// attributes are the Git attributes of a path that the checks use.
type attributes struct {
	// size is conflict-marker-size. Git takes 7 for an unset or invalid one.
	size int
	// union is set where Git merges with its union driver.
	union bool
}

// attributes looks up every path not yet known, in one git check-attr run.
// Attributes come from the pinned source commit, never the working tree.
func (v *Verifier) attributes(paths []string) error {
	var in bytes.Buffer
	for _, p := range paths {
		if _, ok := v.attrs[p]; !ok {
			in.WriteString(p + "\x00")
			v.attrs[p] = attributes{size: 7}
		}
	}
	if in.Len() == 0 {
		return nil
	}
	out, err := v.g.Run(in.Bytes(), []string{"check-attr", "--stdin", "-z", "conflict-marker-size", "merge"})
	if err != nil {
		return err
	}
	f := strings.Split(string(out), "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		a := v.attrs[f[i]]
		if n, err := strconv.Atoi(f[i+2]); err == nil && n > 0 && f[i+1] == "conflict-marker-size" {
			a.size = n
		}
		a.union = a.union || f[i+1] == "merge" && f[i+2] == "union"
		v.attrs[f[i]] = a
	}
	return nil
}

// marker returns which of <, >, | and = the line s is a conflict marker of,
// or 0. A marker is a run of that character exactly Git's default 7 or the
// path's configured size long, then a space or the end of the line, and =
// takes the end only. Run lengths are read from the line, so a large
// configured size allocates nothing.
func marker(s string, size int) byte {
	if s == "" {
		return 0
	}
	c := s[0]
	if c != '<' && c != '>' && c != '|' && c != '=' {
		return 0
	}
	k := 1
	for k < len(s) && s[k] == c {
		k++
	}
	if k != 7 && k != size || k < len(s) && (c == '=' || s[k] != ' ') {
		return 0
	}
	return c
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
