package plan

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Settled is one thing that a merge does not have as its sides left it.
type Settled struct {
	Merge, Path string
	// Parents are those of the merge whose side changed it: one, or both
	// when nothing tells which copy of a line is gone. There is none when
	// only the merge has the change.
	Parents []string
	// Line is a line that the side added and the merge lacks, or, with
	// Back, one that it removed and the merge has. Without a parent the
	// merge itself added the line, or with Back took it out.
	Line string
	Back bool
	// What names a thing that is no line, such as the file's mode.
	What string
	// Clean says that no conflict asked for the choice: Git's own merge
	// has what the side changed.
	Clean bool
}

// id is what s says about its file, whatever tree the merge is judged by.
func (s Settled) id() [4]string { return [4]string{s.Path, s.What, s.Line, fmt.Sprint(s.Back)} }

func among(all []Settled) map[[4]string]bool {
	m := map[[4]string]bool{}
	for _, s := range all {
		m[s.id()] = true
	}
	return m
}

// FindSettled compares each merge whose choices are in carry c, which is a
// folded one or a merge's own changes, with Git's own merge of its two
// parents. In a conflict a person takes a side, or neither, and with a whole
// file goes what the other side had changed elsewhere in it. The carry holds
// that under the name of the commits that it folds, so nothing else shows it. A line counts by how many copies there
// are, since a side can add one that the file has already. What an earlier
// merge gave up and c has again is left out. So are the files that regenerate
// writes, which rebuilt counts.
//
// What no conflict asked for comes first.
func FindSettled(g git.Repo, c report.Carry, pol policy.Policy) (found []Settled, rebuilt int, err error) {
	merges := slices.DeleteFunc(slices.Clone(c.Folds), func(x report.Carry) bool { return x.Kind == report.KindCommit || x.SHA == c.SHA })
	silent, err := silentMerges(g, c)
	if err != nil {
		return nil, 0, err
	}
	for _, x := range append(append(merges, silent...), c) {
		t, err := readThreeWay(g, x.SHA)
		if err != nil {
			return nil, 0, err
		}
		in, n, err := t.settled(g, t.merge, pol)
		if err != nil {
			return nil, 0, err
		}
		if x.SHA != c.SHA && len(in) > 0 {
			now, err := files(g, c.Tree)
			if err != nil {
				return nil, 0, err
			}
			still, _, err := t.settled(g, now, pol)
			if err != nil {
				return nil, 0, err
			}
			left := among(still)
			in = slices.DeleteFunc(in, func(s Settled) bool { return !left[s.id()] })
		}
		found, rebuilt = append(found, in...), rebuilt+n
	}
	slices.SortStableFunc(found, func(a, b Settled) int {
		rank := func(s Settled) int {
			switch {
			case len(s.Parents) == 0:
				return 2
			case s.Clean:
				return 0
			}
			return 1
		}
		return cmp.Compare(rank(a), rank(b))
	})
	return found, rebuilt, nil
}

// silentMerges finds the merges between the commits that c folds and c's own
// that settled a conflict but have no change of their own to fold. Git leaves
// the first side's version of a file without lines, such as a binary one, so a
// merge that takes it is no different from Git's.
func silentMerges(g git.Repo, c report.Carry) ([]report.Carry, error) {
	seen := map[string]bool{c.SHA: true}
	for _, x := range c.Folds {
		seen[x.SHA] = true
	}
	var out []report.Carry
	for _, x := range c.FoldedCommits() {
		merges, err := g.Lines("rev-list", "--reverse", "--topo-order", "--merges", "--parents", "--ancestry-path", x.SHA+".."+c.SHA)
		if err != nil {
			return nil, err
		}
		for _, l := range merges {
			f := strings.Fields(l)
			if seen[f[0]] || len(f) != 3 {
				continue
			}
			seen[f[0]] = true
			auto, conflicts, err := autoMerge(g, f[1], f[2])
			if err != nil {
				return nil, err
			}
			if len(conflicts) == 0 {
				continue
			}
			tree, err := g.Tree(f[0])
			if err != nil {
				return nil, err
			}
			// With a change of its own, it has a carry that says so.
			if tree == auto {
				out = append(out, report.Carry{SHA: f[0], Kind: report.KindRecovered})
			}
		}
	}
	return out, nil
}

// threeWay is a merge as Git sees it: the files of its base, its parents,
// itself, and Git's own merge of the parents.
type threeWay struct {
	sha     string
	parents [2]string
	base    map[string]string
	side    [2]map[string]string
	merge   map[string]string
	auto    map[string]string
	// conflicts are the paths that Git's merge leaves to a person.
	conflicts map[string]bool
	// moved has the files that a side renamed, by their name in base.
	moved [2]map[string]string
}

func readThreeWay(g git.Repo, sha string) (*threeWay, error) {
	l, err := g.Out("rev-list", "--no-walk", "--parents", "-n1", sha)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(l)
	if len(f) != 3 {
		return nil, fmt.Errorf("merge %s has %d parents", short(sha), len(f)-1)
	}
	t := &threeWay{sha: sha, parents: [2]string{f[1], f[2]}, conflicts: map[string]bool{}}
	auto, conflicts, err := autoMerge(g, f[1], f[2])
	if err != nil {
		return nil, err
	}
	// A file that cannot keep its name beside a directory gets that of its
	// side as well.
	plain := func(p string) string {
		for _, x := range t.parents {
			p, _, _ = strings.Cut(p, "~"+x)
		}
		return p
	}
	for _, p := range conflicts {
		t.conflicts[plain(p)] = true
	}
	// Histories that share nothing merge from an empty tree.
	base := ""
	bs, err := g.Lines("merge-base", "--all", f[1], f[2])
	switch {
	case err != nil && git.ExitCode(err) != 1:
		return nil, err
	case len(bs) > 1:
		if base, _, err = autoMerge(g, bs[0], bs[1]); err != nil {
			return nil, err
		}
	case len(bs) > 0:
		base = bs[0]
	default:
		if base, err = g.EmptyTree(); err != nil {
			return nil, err
		}
	}
	for _, x := range []struct {
		at  *map[string]string
		rev string
	}{{&t.base, base}, {&t.side[0], f[1]}, {&t.side[1], f[2]}, {&t.merge, sha}, {&t.auto, auto}} {
		if *x.at, err = files(g, x.rev); err != nil {
			return nil, err
		}
	}
	for p, e := range t.auto {
		if q := plain(p); q != p {
			delete(t.auto, p)
			t.auto[q] = e
		}
	}
	apart := false
	for _, p := range t.open() {
		apart = apart || t.base[p] == "" || t.side[0][p] == "" || t.side[1][p] == ""
	}
	if apart {
		for i := range t.moved {
			if t.moved[i], err = renamed(g, base, t.parents[i]); err != nil {
				return nil, err
			}
		}
	}
	return t, nil
}

// open are the paths where somebody decided: those in conflict, and those
// where the merge is not what Git makes of it.
func (t *threeWay) open() []string {
	at := maps.Clone(t.conflicts)
	for p, e := range t.merge {
		if t.auto[p] != e {
			at[p] = true
		}
	}
	for p, e := range t.auto {
		if t.merge[p] != e {
			at[p] = true
		}
	}
	return slices.Sorted(maps.Keys(at))
}

// settles reports whether the merge is Git's own but for what it has in the
// files where that has a conflict.
func (t *threeWay) settles() bool {
	return !slices.ContainsFunc(t.tracks(t.merge), func(k track) bool { return !k.inConflict })
}

// buries reports whether what the merge took out of side i's changes is gone
// for good. After a sync the carries are back in tip. Without a sync's subject
// that takes a quarter of what is gone, and two things or all of it: any later
// commit can have one of its lines by chance. With one, a single line, file or commit is enough, since
// people drop carries in a sync too. Where the merge only settled conflicts,
// neither that nor a subject shows a sync, so all of it has to be back.
func (t *threeWay) buries(g git.Repo, i int, tip string, titled bool) (bool, error) {
	later, err := t.later(g, tip)
	if err != nil {
		return false, err
	}
	if titled && slices.ContainsFunc(later, func(k track) bool {
		return k.now == k.side[i] && k.now != k.side[1-i] && k.now != k.base
	}) {
		return false, nil
	}
	gone, back, err := t.returned(g, i, later)
	switch {
	case err != nil:
		return false, err
	case !titled && t.settles():
		kept := !slices.ContainsFunc(later, func(k track) bool { return mode(k.side[i]) != mode(k.base) && mode(k.now) != mode(k.side[i]) })
		return gone == 0 || back < gone || !kept, nil
	case !titled:
		return back < gone && (back < 2 || 4*back < gone), nil
	}
	if gone == 0 || back > 0 {
		return false, nil
	}
	// A replay can also end with empty copies of the carries, or with copies
	// that later commits changed again. What a merge changed itself, or folds,
	// is copied as one commit with the merge's author and date.
	was, copied := map[string]bool{}, false
	if err := eachIdentity(g, "", []string{t.parents[i], "^" + t.parents[1-i]}, func(_ string, id identity) { was[id.dated()] = true }); err != nil {
		return false, err
	}
	err = eachIdentity(g, "", []string{tip, "^" + t.sha}, func(_ string, id identity) { copied = copied || was[id.dated()] })
	return !copied, err
}

// later has the files of tracks as they are in tip, also where the fork has
// renamed them since the merge.
func (t *threeWay) later(g git.Repo, tip string) ([]track, error) {
	now, err := files(g, tip)
	if err != nil {
		return nil, err
	}
	later := t.tracks(now)
	var to map[string]string
	for i, k := range t.tracks(t.merge) {
		if k.now == "" || later[i].now != "" {
			continue
		}
		if to == nil {
			if to, err = renamed(g, t.sha, tip); err != nil {
				return nil, err
			}
		}
		if n := to[k.path]; n != "" {
			later[i].path, later[i].now = n, now[n]
		}
	}
	return later, nil
}

// returned counts the lines that side i had changed and the merge has not so,
// and how many of them are again as that side had them, or nearer to it, in
// the later state of the files. What is no text counts as one line, and a
// line without a letter or a digit does not count. A file that the fork has
// deleted since shows neither. A line that goes again does not count as back
// when none of what the side had added there is, nor when the side had no such
// file and tip has: a later commit can change the same line.
func (t *threeWay) returned(g git.Repo, i int, later []track) (gone, back int, err error) {
	count := func(took, again bool) (g, b int) {
		if took {
			g = 1
			if again {
				b = 1
			}
		}
		gone, back = gone+g, back+b
		return g, b
	}
	merged := t.tracks(t.merge)
	// A sync can take out a whole vendor directory.
	for len(merged) > 0 {
		n := min(len(merged), 500)
		var need []string
		for j, k := range merged[:n] {
			need = append(need, k.base, k.side[i], k.now, later[j].now)
		}
		lines, err := fileLines(g, need)
		if err != nil {
			return 0, 0, err
		}
		for j, k := range merged[:n] {
			if k.now != "" && k.side[i] != "" && later[j].now == "" {
				continue
			}
			base, side, merge, now := lines[k.base], lines[k.side[i]], lines[k.now], lines[later[j].now]
			if base == nil || side == nil || merge == nil || now == nil {
				count(k.side[i] != k.base && k.now != k.side[i], later[j].now == k.side[i])
				continue
			}
			added, again := 0, 0
			for l, n := range side {
				g, b := count(n > base[l] && merge[l] < n && hasWord(l), now[l] > merge[l])
				added, again = added+g, again+b
			}
			shows := (added == 0 || again > 0) && (k.side[i] != "" || later[j].now == "")
			for l, n := range base {
				count(n > side[l] && merge[l] > side[l] && hasWord(l), now[l] < merge[l] && shows)
			}
		}
		merged, later = merged[n:], later[n:]
	}
	return gone, back, nil
}

func hasWord(l string) bool {
	return strings.ContainsFunc(l, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// track is one file through a merge: its name in the merge, or where the
// merge should have it, and what each tree has there.
type track struct {
	path       string
	base, now  string
	side       [2]string
	renamed    [2]string // Its new name on a side that gave it one.
	inConflict bool
	// old is its name in the base when the merge has a file there too.
	old string
}

// tracks follows each open file through the renames of both sides.
func (t *threeWay) tracks(now map[string]string) []track {
	was := [2]map[string]string{{}, {}}
	for i, m := range t.moved {
		for from, to := range m {
			was[i][to] = from
		}
	}
	var out []track
	seen := map[string]bool{}
	for _, p := range t.open() {
		name := p
		if t.base[p] == "" {
			name = cmp.Or(was[0][p], was[1][p], p)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		k := track{path: p, base: t.base[name]}
		for i := range k.side {
			k.renamed[i] = t.moved[i][name]
			k.side[i] = t.side[i][cmp.Or(k.renamed[i], name)]
		}
		// The merge can have the file under its old name as well.
		names := []string{k.renamed[0], k.renamed[1], p, name}
		for _, n := range names {
			k.inConflict = k.inConflict || t.conflicts[n]
			if k.now == "" && n != "" && now[n] != "" {
				k.path, k.now = n, now[n]
			}
		}
		if k.now != "" && k.path != name && k.base != "" && now[name] != "" {
			k.old = name
		}
		out = append(out, k)
	}
	return out
}

// settled compares the merge as now has its files.
func (t *threeWay) settled(g git.Repo, now map[string]string, pol policy.Policy) (out []Settled, rebuilt int, err error) {
	ks := slices.DeleteFunc(t.tracks(now), func(k track) bool {
		skip := pol.CoversGenerated(k.path)
		if skip {
			rebuilt++
		}
		return skip
	})
	var need []string
	for _, k := range ks {
		need = append(need, k.base, k.side[0], k.side[1], k.now)
	}
	lines, err := fileLines(g, need)
	if err != nil {
		return nil, 0, err
	}
	for _, k := range ks {
		found, err := t.compare(g, k, lines)
		if err != nil {
			return nil, 0, err
		}
		for _, s := range found {
			s.Merge, s.Path = t.sha, cmp.Or(s.Path, k.path)
			s.Clean = s.Clean && len(s.Parents) > 0
			out = append(out, s)
		}
	}
	return out, rebuilt, nil
}

// compare lists what of file k the merge has not as its sides left it.
func (t *threeWay) compare(g git.Repo, k track, lines map[string]map[string]int) ([]Settled, error) {
	var out []Settled
	thing := func(what string, clean bool, sides ...int) {
		s := Settled{What: what, Clean: clean}
		for _, i := range sides {
			s.Parents = append(s.Parents, t.parents[i])
		}
		out = append(out, s)
	}
	changed := [2]bool{k.side[0] != k.base, k.side[1] != k.base}
	gone := [2]bool{k.base != "" && k.side[0] == "", k.base != "" && k.side[1] == ""}
	for i, to := range k.renamed {
		if to != "" && k.now != "" && k.path != to {
			thing("the name "+to, !k.inConflict && k.renamed[1-i] == "", i)
		}
		if to != "" && k.old != "" && k.path == to && t.side[i][k.old] == "" {
			out = append(out, Settled{Path: k.old, What: "its move to " + to + ", since the merge has both files", Clean: !k.inConflict, Parents: []string{t.parents[i]}})
		}
	}
	switch {
	case k.now == k.side[0] && k.now == k.side[1]:
		return out, nil
	case k.side[0] == "" && k.side[1] == "":
		thing("the file, which no side has", true)
		return out, nil
	case k.now == "" && !gone[0] && !gone[1] && (k.base != "" || k.side[0] != "" && k.side[1] != ""):
		thing("no such file, though both sides have it", true)
	}
	text := true
	for _, e := range []string{k.base, k.side[0], k.side[1], k.now} {
		text = text && lines[e] != nil
	}
	for i, e := range k.side {
		switch {
		case gone[i] && k.now != "":
			thing("the removal of the file", !k.inConflict, i)
		case !changed[i] || k.now == e:
		case !text:
			thing("its version of the file", !k.inConflict, i)
		case k.now != "" && mode(e) != mode(k.base) && mode(e) != mode(k.now):
			thing("the mode "+mode(e), !k.inConflict, i)
		}
	}
	if !text {
		if !changed[0] && !changed[1] && k.now != "" {
			thing("a version of the file that no side has", true)
		}
		return out, nil
	}
	if m := mode(k.now); m != "" && m != mode(k.side[0]) && m != mode(k.side[1]) {
		thing("the mode "+m+", which no side gives it", true)
	}
	w, err := k.expected(g, lines)
	if err != nil {
		return nil, err
	}
	found := t.lines(k, w, lines, words)
	named := map[string]bool{}
	for _, s := range found {
		named[s.Line] = true
	}
	// Beside a lost line, its own spacing and the braces around it say
	// nothing more. Another line can still have lost its spacing or ending.
	other := slices.DeleteFunc(t.lines(k, w, lines, maps.Clone[map[string]int]), func(s Settled) bool {
		return len(found) > 0 && (named[squeeze(s.Line)] || len(words(map[string]int{s.Line: 1})) == 0)
	})
	if len(other) > 0 {
		s := Settled{What: "a change of only spacing or punctuation", Clean: true}
		for _, x := range other {
			s.Clean = s.Clean && x.Clean
			for _, p := range x.Parents {
				if !slices.Contains(s.Parents, p) {
					s.Parents = append(s.Parents, p)
				}
			}
		}
		found = append(found, s)
	}
	return append(out, found...), nil
}

func mode(entry string) string {
	m, _, _ := strings.Cut(entry, " ")
	return m
}

// wanted counts the lines that a merge has when no side loses anything.
type wanted struct {
	// clean are those outside the conflicts, as Git merged them.
	clean map[string]int
	// at are the conflicts, each with the lines of the base and the sides.
	at []conflict
}

type conflict struct {
	base map[string]int
	side [2]map[string]int
}

// expected merges file k as Git does, whatever its attributes say.
func (k track) expected(g git.Repo, lines map[string]map[string]int) (wanted, error) {
	switch {
	// That a side has no such file says nothing about the lines.
	case k.side[0] == "", k.side[0] == k.base && k.side[1] != "":
		return wanted{clean: lines[k.side[1]]}, nil
	case k.side[1] == "", k.side[1] == k.base, k.side[0] == k.side[1]:
		return wanted{clean: lines[k.side[0]]}, nil
	}
	// No line of the three starts with as many of a marker's characters.
	size := 7
	for _, e := range []string{k.base, k.side[0], k.side[1]} {
		for l := range lines[e] {
			if l != "" && strings.ContainsRune("<|=>", rune(l[0])) {
				size = max(size, len(l)-len(strings.TrimLeft(l, l[:1]))+1)
			}
		}
	}
	ids := make([]string, 3)
	for i, e := range []string{k.side[0], k.base, k.side[1]} {
		if _, ids[i], _ = strings.Cut(e, " "); ids[i] == "" {
			id, err := g.Run([]byte{}, []string{"hash-object", "-w", "--stdin"})
			if err != nil {
				return wanted{}, err
			}
			ids[i] = strings.TrimSpace(string(id))
		}
	}
	// The exit code is the number of conflicts, up to 127.
	ok := make([]int, 127)
	for i := range ok {
		ok[i] = i + 1
	}
	merged, err := g.Run(nil, append([]string{"merge-file", "-p", "--object-id", "--diff3", "--diff-algorithm=histogram", fmt.Sprintf("--marker-size=%d", size)}, ids...), ok...)
	if n := git.ExitCode(err); err != nil && (n < 1 || n > len(ok)) {
		return wanted{}, err
	}
	w := wanted{clean: map[string]int{}}
	into := w.clean
	for _, l := range strings.Split(string(merged), "\n") {
		c := byte(0)
		if len(l) >= size && strings.Trim(l[:size], l[:1]) == "" {
			c = l[0]
		}
		switch c {
		case '<':
			w.at = append(w.at, conflict{map[string]int{}, [2]map[string]int{{}, {}}})
			into = w.at[len(w.at)-1].side[0]
		case '|':
			into = w.at[len(w.at)-1].base
		case '=':
			into = w.at[len(w.at)-1].side[1]
		case '>':
			into = w.clean
		default:
			into[l]++
		}
	}
	return w, nil
}

// lines compares by line. In a conflict the merge needs what each side
// added there, one copy of what both added, and nothing that a side removed,
// also where the other side only moved it.
func (t *threeWay) lines(k track, w wanted, lines map[string]map[string]int, of func(map[string]int) map[string]int) []Settled {
	least, most := of(w.clean), of(w.clean)
	contested := map[string]bool{}
	// The conflict can be about the whole file.
	whole := k.inConflict && len(w.at) == 0
	for _, c := range w.at {
		base, a, b := of(c.base), of(c.side[0]), of(c.side[1])
		all := maps.Clone(base)
		maps.Copy(all, a)
		maps.Copy(all, b)
		for l := range all {
			n, x, y := base[l], a[l]-base[l], b[l]-base[l]
			contested[l] = true
			switch {
			case x > 0 && y > 0:
				least[l] += n + max(x, y)
				most[l] += n + x + y
			case x < 0 && y < 0:
				least[l] += max(0, n+x+y)
				most[l] += n + min(x, y)
			default:
				least[l] += max(0, n+x+y)
				most[l] += max(0, n+x+y)
			}
		}
	}
	base, now := of(lines[k.base]), of(lines[k.now])
	side := [2]map[string]int{of(lines[k.side[0]]), of(lines[k.side[1]])}
	// whose are the sides that changed how often the line is there, in the
	// direction of sign. A side whose whole file the merge has lost nothing.
	whose := func(l string, sign int) (ps []string) {
		for i := range side {
			if k.side[i] != "" && k.side[i] != k.now && sign*(side[i][l]-base[l]) > 0 {
				ps = append(ps, t.parents[i])
			}
		}
		return ps
	}
	var out []Settled
	all := maps.Clone(least)
	maps.Copy(all, now)
	clean := of(w.clean)
	for _, l := range slices.Sorted(maps.Keys(all)) {
		switch n := now[l]; {
		case n < least[l]:
			s := Settled{Parents: whose(l, 1), Line: l, Clean: !whole && (!contested[l] || n < clean[l])}
			s.Back = len(s.Parents) == 0
			// Without the file its other lines are gone too.
			if k.now != "" || !s.Back {
				out = append(out, s)
			}
		case n > most[l]:
			s := Settled{Parents: whose(l, -1), Line: l, Clean: !whole && !contested[l]}
			s.Back = len(s.Parents) > 0
			out = append(out, s)
		// One side took the line out and the other moved it. That reads as a
		// line that the other side added, and Git's own merge has it.
		case n == 1 && base[l] == 1 && side[0][l]+side[1][l] == 1:
			if ps := whose(l, -1); len(ps) > 0 {
				out = append(out, Settled{Parents: ps, Line: l, Back: true})
			}
		}
	}
	return out
}
