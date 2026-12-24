package plan

import (
	"cmp"
	"slices"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// rest finds what goes of a change that upstream had only a part of, or has
// worked on since. left judges a change as a whole, so once a part of it is
// gone or reworked nothing there speaks for the others. This looks at each
// line instead. One goes when upstream and the destination had it as the
// change left it, the new upstream and final do not, and applying the change
// to the new upstream brings it back. In a conflict with text of upstream's
// own, upstream went on from the change.
//
// Lines cannot tell a change that upstream took back from one that it worked
// on, so what goes of a change that was whole until now is a note. It is a
// question when a person was asked about another part, which upstream did not
// merge or took out before, or when a file that the change added goes.
//
// cs, of and at are the changes with their files, pr says which pull request
// each came with, or 0, and ls has what left found.
func rest(g git.Repo, p report.Plan, pol policy.Policy, out []former, cs []report.Carry, of [][]change, at [][]names, in sides, pr func(report.Carry) int, ls []Left) ([]Left, error) {
	var more []Left
	merged := map[string]map[string]string{}
	for i, c := range cs {
		// By lines alone much of what upstream reworks passes for a change that
		// it took back. With carries, only a change that it is known to have
		// merged is judged like that.
		if c.Tag == policy.TagDrop || out[i].replayed || !p.Merge() && !out[i].held && !out[i].itself && out[i].now == "" && pr(c) == 0 {
			continue
		}
		x := Left{Carry: c, PR: pr(c), Now: out[i].now, Itself: out[i].itself, Rest: true, Partly: true}
		old := in.old
		if x.Now != "" {
			if merged[x.Now] == nil {
				var err error
				if merged[x.Now], err = files(g, x.Now); err != nil {
					return nil, err
				}
			}
			old = merged[x.Now]
		}
		called := func(as names) string {
			if x.Now != "" {
				return first(old, as.carry, as.up, as.old)
			}
			return as.old
		}
		var asked []string
		if n := slices.IndexFunc(ls, func(l Left) bool { return l.Carry.SHA == c.SHA && l.Asks() }); n >= 0 {
			asked = ls[n].Paths
		}
		var paths []string
		for n, f := range of[i] {
			as := at[i][n]
			name := called(as)
			v, had := versions{f, in.dest[as.dest], in.up[as.up], in.final[as.final], as}, old[name]
			if had == v.up || v.dest == v.is || slices.Contains(asked, f.path) || pol.CoversGenerated(f.path) {
				continue
			}
			l, err := v.gone(g, had)
			if err != nil {
				return nil, err
			}
			if !l.empty() {
				x.Files, x.Paths = append(x.Files, l), append(x.Paths, f.path)
				paths = append(paths, name, as.up)
				x.Partly = x.Partly && (f.from != "" || v.up != "")
			}
		}
		if len(x.Files) == 0 {
			continue
		}
		for n, f := range of[i] {
			had := old[called(at[i][n])]
			if !x.Partly || had == f.to || pol.CoversGenerated(f.path) {
				continue
			}
			v := versions{f, f.to, had, had, at[i][n]}
			if x.Now != "" && !x.Itself {
				// This sync asks about all that upstream's merge lacks of the
				// pull request, also what a review reworded.
				lines, err := fileLines(g, []string{f.from, f.to, had})
				if err != nil {
					return nil, err
				}
				x.Partly = v.lacking(lines).empty()
				continue
			}
			l, err := v.gone(g, f.to)
			if err != nil {
				return nil, err
			}
			x.Partly = l.empty()
		}
		var err error
		if x.By, err = tookOut(g, cmp.Or(x.Now, p.SourceOld), p.SourceNew, x.Files, paths); err != nil {
			return nil, err
		}
		more = append(more, x)
	}
	return more, nil
}

// gone is lacking without what upstream, which had the file as had, never
// took of the change or has worked on since.
func (f versions) gone(g git.Repo, had string) (LackingFile, error) {
	lines, err := fileLines(g, []string{f.from, f.to, had, f.dest, f.up, f.is})
	if err != nil {
		return LackingFile{}, err
	}
	x := f.lacking(lines)
	x.Whole = x.Whole && had == f.to && f.up == f.from
	if x.Mode != mode(had) {
		x.Mode = ""
	}
	if f.up == "" && f.from != "" {
		// Upstream has removed the file that the change was made to.
		x.Added, x.Removed = nil, nil
	}
	if len(x.Added)+len(x.Removed) == 0 {
		return x, nil
	}
	w, err := track{base: f.from, side: [2]string{f.up, f.to}}.expected(g, lines)
	if err != nil {
		return x, err
	}
	was, now, back := words(lines[had]), words(lines[f.up]), words(w.clean)
	for _, c := range w.at {
		// Without text of its own there, upstream only took some of it out.
		base, theirs, side := words(c.base), words(c.side[0]), words(c.side[1])
		for l, n := range theirs {
			if n > max(base[l], side[l]) {
				side = theirs
				break
			}
		}
		for l, n := range side {
			back[l] += n
		}
	}
	// Git can line up a reworked block with other text, and then puts a second
	// copy of it beside the first. Most of that is still there.
	again, from := 0, words(lines[f.from])
	for l, n := range back {
		if was[l] > from[l] && now[l] >= was[l] && n > now[l] {
			again++
		}
	}
	// The same line stands next to itself.
	atMost := func(ls []string, n func(l string) int) []string {
		var out []string
		for i, l := range ls {
			if i-slices.Index(ls, l) < n(l) {
				out = append(out, l)
			}
		}
		return out
	}
	x.Added = atMost(x.Added, func(l string) int { return min(was[l], back[l]) - now[l] })
	x.Removed = atMost(x.Removed, func(l string) int { return now[l] - max(was[l], back[l]) })
	// One copy less of a line that the file has more of, such as return err,
	// shows nothing by itself.
	shown := slices.ContainsFunc(x.Added, func(l string) bool { return now[l] == 0 }) || slices.ContainsFunc(x.Removed, func(l string) bool { return was[l] == 0 })
	if !shown || again > len(slices.Compact(slices.Clone(x.Added)))+len(slices.Compact(slices.Clone(x.Removed))) {
		x.Added, x.Removed = nil, nil
	}
	return x, nil
}

// tookOut finds, for each of files, the newest commit after old that took out
// some of what goes. paths has two names of each. Nothing after old says that
// of a line of upstream's that is not built on it.
func tookOut(g git.Repo, old, onto string, files []LackingFile, paths []string) ([]report.CarryRef, error) {
	if on, err := g.IsAncestor(old, onto); err != nil || !on {
		return nil, err
	}
	made, err := rewrites(g, old+".."+onto, paths)
	if err != nil {
		return nil, err
	}
	var by []report.CarryRef
	for n, f := range files {
		for _, s := range made {
			if s.path != paths[2*n] && s.path != paths[2*n+1] {
				continue
			}
			lines, err := fileLines(g, []string{s.from, s.to})
			if err != nil {
				return nil, err
			}
			was, now := words(lines[s.from]), words(lines[s.to])
			if !f.Whole && f.Mode == "" &&
				!slices.ContainsFunc(f.Added, func(l string) bool { return was[l] > now[l] }) &&
				!slices.ContainsFunc(f.Removed, func(l string) bool { return now[l] > was[l] }) {
				continue
			}
			if !slices.Contains(by, s.commit) {
				by = append(by, s.commit)
			}
			break
		}
	}
	return by, nil
}
