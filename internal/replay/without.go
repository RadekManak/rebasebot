package replay

import (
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

// Overlap is a kept carry that changes the same lines as a left-out one,
// and the paths where it does.
type Overlap struct {
	Carry string
	Paths []string
	// Lines holds the contested lines of a path, as they are with the
	// left-out carries and without them. A path it lacks is contested as
	// a whole.
	Lines map[string][]string
}

// Without is the tree carries build on start when those out selects are
// left out. Where a kept carry conflicts, its change is separated from the
// left-out ones line by line. Lines both changed cannot be separated, so
// they take the kept carry's version, left-out changes included, and are
// reported as an overlap. So does a whole path whose conflict is not about
// lines. Everything else is free of the left-out changes.
func Without(g git.Repo, start string, carries []report.Carry, out func(report.Carry) bool) (string, []Overlap, error) {
	m, err := startMerger(g)
	if err != nil {
		return "", nil, err
	}
	var overlaps []Overlap
	cur := start
	for _, c := range carries {
		if out(c) {
			continue
		}
		res, err := m.merge(c.BaseTree, cur, c.Tree)
		if err == nil && !res.Clean {
			var o Overlap
			if res.Tree, o, err = separate(g, c, res); len(o.Paths) > 0 {
				overlaps = append(overlaps, o)
			}
		}
		if err != nil {
			m.close()
			return "", nil, fmt.Errorf("replaying %s without the dropped carries: %w", c.SHA, err)
		}
		cur = res.Tree
	}
	return cur, overlaps, m.close()
}

// separate settles the conflicts of c's replay in pick, and returns the
// tree and what took c's own version.
func separate(g git.Repo, c report.Carry, pick Pick) (string, Overlap, error) {
	var info strings.Builder
	o := Overlap{Carry: c.SHA, Lines: map[string][]string{}}
	var whole []string
	for _, cf := range pick.Conflicts {
		entry, contested, err := mergeLines(g, cf)
		if err != nil {
			return "", o, err
		}
		if entry == "" {
			whole = append(whole, cf.Path)
		} else if len(contested) > 0 {
			o.Lines[cf.Path] = contested
		}
		info.WriteString(entry)
	}
	if len(whole) > 0 {
		was, err := entries(g, c.BaseTree, whole)
		if err != nil {
			return "", o, err
		}
		own, err := entries(g, c.Tree, whole)
		if err != nil {
			return "", o, err
		}
		// A conflict about where files belong, such as a rename, does not
		// stay on its own path, so c's version of all it touched stands.
		if slices.ContainsFunc(pick.Conflicts, func(cf report.Conflict) bool {
			return slices.Contains(whole, cf.Path) && !inPlace(cf, was[cf.Path], own[cf.Path])
		}) {
			touched, err := touchedPaths(g, c.BaseTree, c.Tree)
			if err != nil {
				return "", o, err
			}
			for _, cf := range pick.Conflicts {
				whole = appendNew(whole, cf.Path)
			}
			whole = appendNew(whole, touched...)
			if own, err = entries(g, c.Tree, whole); err != nil {
				return "", o, err
			}
			info.Reset()
			clear(o.Lines)
		}
		for _, p := range whole {
			if own[p] == "" {
				info.WriteString(remove(p, c.Tree))
			}
		}
		for _, p := range whole {
			if own[p] != "" {
				fmt.Fprintf(&info, "%s\t%s\x00", own[p], p)
			}
		}
	}
	o.Paths = slices.Sorted(maps.Keys(o.Lines))
	o.Paths = append(o.Paths, whole...)
	slices.Sort(o.Paths)
	tree, err := writeEntries(g, pick.Tree, []byte(info.String()))
	return tree, o, err
}

// inPlace reports whether cf is about one path's content, which the carry
// changed from was to own at that same path.
func inPlace(cf report.Conflict, was, own string) bool {
	st := stages(cf)
	at := func(i int) string {
		if st[i].OID == "" {
			return ""
		}
		return st[i].Mode + " " + st[i].OID
	}
	return at(1) == was && at(3) == own &&
		!slices.ContainsFunc(cf.Types, func(t string) bool { return !slices.Contains(ownedTypes, t) })
}

// entries maps each of paths that tree has to its "<mode> <oid>".
func entries(g git.Repo, tree string, paths []string) (map[string]string, error) {
	got := map[string]string{}
	for batch := range slices.Chunk(paths, 500) {
		out, err := g.Run(nil, append([]string{"ls-tree", "-z", "--full-tree", tree, "--"}, batch...))
		if err != nil {
			return nil, err
		}
		for _, rec := range strings.Split(string(out), "\x00") {
			meta, path, _ := strings.Cut(rec, "\t")
			if f := strings.Fields(meta); len(f) == 3 && f[1] != "tree" {
				got[path] = f[0] + " " + f[2]
			}
		}
	}
	return got, nil
}

// mergeLines merges a text conflict line by line. Git also refuses sides
// that change neighbouring lines; those merge here. Lines both sides
// changed take the carry's version and are returned as contested. The
// index entry is "" when the conflict is not between three versions of one
// regular file.
func mergeLines(g git.Repo, cf report.Conflict) (entry string, contested []string, err error) {
	st := stages(cf)
	if len(st) != 3 || !regular(st[1].Mode) || st[1].Mode != st[2].Mode || st[1].Mode != st[3].Mode ||
		slices.ContainsFunc(cf.Types, func(t string) bool { return !slices.Contains(textTypes, t) }) {
		return "", nil, nil
	}
	base, err := blobLines(g, st[1].OID)
	if err != nil {
		return "", nil, err
	}
	ours, err := edited(g, st[1].OID, st[2].OID)
	if err != nil {
		return "", nil, err
	}
	theirs, err := edited(g, st[1].OID, st[3].OID)
	if err != nil {
		return "", nil, err
	}
	merged, contested := combine(base, ours, theirs)
	oid, err := g.Run([]byte(strings.Join(merged, "")), []string{"hash-object", "-w", "-t", "blob", "--stdin"})
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%s %s\t%s\x00", st[1].Mode, strings.TrimSpace(string(oid)), cf.Path), contested, nil
}

// edit replaces lines start through end-1 of a file with lines.
type edit struct {
	start, end int
	lines      []string
}

func (e edit) equal(o edit) bool {
	return e.start == o.start && e.end == o.end && slices.Equal(e.lines, o.lines)
}

// combine applies both sides' edits to base. Edits of the same lines
// clash, and so do two insertions at one place, whose order no one chose.
// Clashing edits take theirs, and contested holds what both sides made of
// those lines. An edit both sides made counts once.
func combine(base []string, ours, theirs []edit) (merged, contested []string) {
	all := slices.Clone(theirs)
	for _, e := range ours {
		if !slices.ContainsFunc(theirs, e.equal) {
			all = append(all, e)
		}
	}
	slices.SortStableFunc(all, func(a, b edit) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	at := 0
	for len(all) > 0 {
		start, end, n := all[0].start, all[0].end, 1
		for n < len(all) && (all[n].start < end || start == end && all[n].start == start && all[n].end == end) {
			end = max(end, all[n].end)
			n++
		}
		block := all[0].lines
		if n > 1 {
			// side is the block as one side's own edits leave it.
			side := func(edits []edit) []string {
				var out []string
				from := start
				for _, e := range all[:n] {
					if slices.ContainsFunc(edits, e.equal) {
						out = append(append(out, base[from:e.start]...), e.lines...)
						from = e.end
					}
				}
				return append(out, base[from:end]...)
			}
			block = side(theirs)
			for _, l := range append(side(ours), block...) {
				contested = appendNew(contested, strings.TrimSuffix(l, "\n"))
			}
		}
		merged = append(append(merged, base[at:start]...), block...)
		at, all = end, all[n:]
	}
	return append(merged, base[at:]...), contested
}

var hunkHeader = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// edited lists the edits that turn blob a into blob b.
func edited(g git.Repo, a, b string) ([]edit, error) {
	out, err := g.Run(nil, []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--text", "--unified=0", "--inter-hunk-context=0", a, b})
	if err != nil {
		return nil, err
	}
	to, err := blobLines(g, b)
	if err != nil {
		return nil, err
	}
	// span is a header's start and count as a half-open range. A count of
	// zero names the line before the gap.
	span := func(start, count string) (int, int) {
		s, _ := strconv.Atoi(start)
		n := 1
		if count != "" {
			n, _ = strconv.Atoi(count)
		}
		if n > 0 {
			s--
		}
		return s, s + n
	}
	var es []edit
	for _, m := range hunkHeader.FindAllStringSubmatch(string(out), -1) {
		start, end := span(m[1], m[2])
		from, till := span(m[3], m[4])
		es = append(es, edit{start, end, to[from:till]})
	}
	return es, nil
}

// blobLines is a blob's lines, each with its line ending.
func blobLines(g git.Repo, oid string) ([]string, error) {
	b, err := g.Run(nil, []string{"cat-file", "blob", oid})
	if err != nil || len(b) == 0 {
		return nil, err
	}
	ls := strings.SplitAfter(string(b), "\n")
	if ls[len(ls)-1] == "" {
		ls = ls[:len(ls)-1]
	}
	return ls, nil
}
