package plan

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Left is a change of the fork that a sync takes out with no carry to show
// it: an earlier sync left the carry out because the upstream it took had
// the change, and the new upstream does not.
type Left struct {
	Carry report.Carry
	// PR is the pull request that retired the carry, or 0 when upstream
	// had its change. Merged says that by its commits the new upstream still
	// has that one, and only its files show that the change is gone. Now is
	// upstream's merge of it when p itself omits the carry. Itself says that
	// p has none, because upstream merged this very commit, in Now or before
	// an earlier sync.
	PR             int
	Merged, Itself bool
	Now            string
	// By are upstream's commits that took such a commit back, newest first,
	// and Files what goes. By is empty when no single commit shows it.
	By    []report.CarryRef
	Files []LackingFile
	// Paths are the files whose change goes. Partly says that upstream still
	// has something else the carry changed, or has worked on it since, and
	// Reworked that it has worked on what goes.
	Paths            []string
	Partly, Reworked bool
	// Rest says that Files are single lines and files of a change, and with
	// Partly that upstream had all of it until now.
	Rest bool
	// Replayed says that p has the carry. Its replay did not last: something
	// after it, such as regenerate, wrote the files again. No check compares
	// them, since the change is no difference from the old upstream.
	Replayed bool
}

// Asks reports whether a person has to say that the change may go. Where
// upstream mostly went on from it, it does not.
func (x Left) Asks() bool {
	if x.Rest {
		return !x.Partly
	}
	return len(x.By) > 0 || !x.Partly && !x.Reworked
}

// Leaving is what a plan takes out of the fork that its carries do not
// show.
type Leaving struct {
	// OldUpstream is the commit the previous sync took.
	OldUpstream string
	// Commits are those of OldUpstream's commits that the new upstream and
	// the carries lack, newest first. There are some when upstream moved to
	// another release line or was force-moved.
	Commits []report.CarryRef
	// Fork are the fork's own changes that go.
	Fork []Left
	// Back are upstream's commits that the fork took early, but without a
	// part that it left out or undid. A sync that merges brings that part
	// in, since Git compares only the ends.
	Back []Left
	// Unknown says why nothing can tell which of the fork's changes the
	// previous sync left out, when its destination cannot be planned.
	Unknown error
}

// FindLeaving compares p with the syncs before it. final is the tree the
// sync would give the destination.
//
// It looks at the carries that earlier syncs left out. One leaves the fork
// when the old upstream still has its change, and applying it to the new
// upstream and to final changes them. So the sync whose upstream takes a
// change back reports it, and no later one does. A change that conflicts
// with the new upstream is judged file by file, and only partly goes. In a
// file that conflicts upstream has worked on those lines again, and the
// change goes when nothing of it is left there (see gone).
//
// It asks about p's own carries too. The old upstream can have the change of
// one, and then a replay that did not last shows in no comparison with it.
// And p can omit one for a pull request that upstream merged and took back
// under a subject that does not say so.
//
// The same goes for a commit of the fork that upstream merged itself and took
// back. It is in upstream's history, so p has no carry for it, and once a sync
// has landed with it neither has any earlier plan.
//
// A sync that merges replays no carry, and Git's merge takes a change out
// when the old upstream had it and the new one does not. There every commit
// of the fork is asked about.
func FindLeaving(g git.Repo, p report.Plan, pol policy.Policy, final string) (Leaving, error) {
	var l Leaving
	var out []former
	itself, err := mergedItself(g, p)
	if err != nil {
		return l, err
	}
	earlier, err := mergedBefore(g, p)
	if err != nil {
		return l, err
	}
	for _, c := range itself {
		out = append(out, former{Carry: c, as: c, now: c.AbsorbedBy, itself: true})
	}
	for _, c := range earlier {
		out = append(out, former{Carry: c, as: c, held: true, itself: true})
	}
	if p.Merge() {
		own, err := authoredCarries(g, p.DestTip, "^"+p.SourceNew)
		if err != nil {
			return l, err
		}
		for _, x := range own {
			out = append(out, former{Carry: x.carry, as: x.carry})
		}
		if l.Fork, err = left(g, p, pol, out, final); err != nil {
			return l, err
		}
		l.Back, err = back(g, p, own, final)
		return l, err
	}
	for _, c := range p.Carries {
		if !c.Omitted() {
			out = append(out, former{Carry: c, as: c, replayed: true})
		}
	}
	for _, c := range absorbed(p, nil) {
		out = append(out, former{Carry: c, as: c, now: c.AbsorbedBy})
	}
	s, err := lastSync(g, p)
	if err != nil {
		return l, err
	}
	if s != (Sync{}) {
		older, err := l.before(g, p, s)
		if err != nil {
			return l, err
		}
		out = append(out, older...)
	}
	l.Fork, err = left(g, p, pol, out, final)
	return l, err
}

// before returns the changes that the fork had before s and that p has no
// carry for, and fills in what else s says.
func (l *Leaving) before(g git.Repo, p report.Plan, s Sync) ([]former, error) {
	planned, err := identities(g, each(p.Carries))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	see := func(id identity) bool {
		was := seen[id.dated()] || seen[id.titled()]
		seen[id.dated()], seen[id.titled()] = true, true
		return was
	}
	for _, id := range planned {
		see(id)
	}
	l.OldUpstream = s.Upstream
	if l.Commits, err = onlyIn(g, s.Upstream, p.SourceNew, seen); err != nil {
		return nil, err
	}

	e := &earlier{}
	last, err := e.plan(g, s)
	if errors.As(err, new(Unplannable)) {
		l.Unknown = err
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	ids, err := identities(g, last.carries)
	if err != nil {
		return nil, err
	}
	// Upstream's own copy of a carry can differ from it. It says what the
	// old upstream had, and one in the new upstream that nothing left.
	copies := map[string]report.Carry{}
	theirs, err := authoredCarries(g, s.Upstream, "^"+s.Dest)
	if err != nil {
		return nil, err
	}
	for _, x := range theirs {
		copies[x.id.dated()], copies[x.id.titled()] = x.carry, x.carry
	}
	dates, subjects, err := authored(g, p.SourceNew, "^"+s.Upstream, "^"+s.Dest)
	if err != nil {
		return nil, err
	}
	var out []former
	for _, c := range last.carries {
		id, ok := ids[c.SHA]
		if ok && see(id) {
			continue
		}
		x := former{Carry: c, as: c}
		if t, had := copies[id.dated()]; ok && had {
			x.as, x.held = t, true
		} else if t, had := copies[id.titled()]; ok && had {
			x.as, x.held = t, true
		}
		if x.held && (dates[id.dated()] || subjects[id.titled()]) {
			continue
		}
		out = append(out, x)
	}
	older, err := olderCommits(g, s, p.SourceNew)
	if err != nil {
		return nil, err
	}
	for _, x := range older {
		if !see(x.id) {
			out = append(out, former{Carry: x.carry, as: x.carry})
		}
	}
	return out, nil
}

// former is a change that the fork made and the old upstream may have had.
type former struct {
	report.Carry
	// as is the change as the old upstream had it. held says that this is a
	// commit of upstream's own.
	as   report.Carry
	held bool
	// replayed says that the plan replays a carry for it. now is upstream's
	// merge of its pull request when the plan omits the carry for that, or of
	// the commit itself.
	replayed bool
	now      string
	itself   bool
}

// left returns those of out whose change the old upstream and the
// destination had, and the new upstream and final lack. Instead of the old
// upstream, the merge that p omits a carry for can have had it.
func left(g git.Repo, p report.Plan, pol policy.Policy, out []former, final string) ([]Left, error) {
	tagged := report.Plan{}
	var as []report.Carry
	for _, c := range out {
		// Classify writes to them, and p has the same ones.
		c.Carry.Folds = slices.Clone(c.Carry.Folds)
		tagged.Carries, as = append(tagged.Carries, c.Carry), append(as, c.as)
	}
	if err := Classify(g, &tagged, pol); err != nil {
		return nil, err
	}
	var prs []int
	for _, c := range tagged.Carries {
		prs = append(prs, c.PRs...)
	}
	was, _, err := absorbedPRs(g, p.SourceOld, prs)
	if err != nil {
		return nil, err
	}
	is, _, err := absorbedPRs(g, p.SourceNew, prs)
	if err != nil {
		return nil, err
	}
	merged := func(in map[int]string, c report.Carry) int {
		for _, n := range c.PRs {
			if in[n] != "" {
				return n
			}
		}
		return 0
	}
	in, err := sidesOf(g, p, final)
	if err != nil {
		return nil, err
	}
	of, err := changed(g, as)
	if err != nil {
		return nil, err
	}
	at, err := named(g, p, as, of, in, func(i int) bool {
		return out[i].held || merged(was, tagged.Carries[i]) != 0 || merged(is, tagged.Carries[i]) != 0
	})
	if err != nil {
		return nil, err
	}
	var live []part
	for i, c := range tagged.Carries {
		if c.Tag == policy.TagDrop {
			continue
		}
		// Without a difference there it does the same to both upstreams.
		if out[i].now == "" && !slices.ContainsFunc(at[i], func(n names) bool { return in.old[n.old] != in.up[n.up] }) {
			continue
		}
		x := Left{Carry: c, PR: merged(was, c), Replayed: out[i].replayed, Now: out[i].now, Itself: out[i].itself}
		if pr := merged(is, c); pr != 0 {
			x.PR, x.Merged = pr, true
		}
		undone := x.PR != 0 && !x.Merged
		if x.Itself && !undone {
			has, err := g.IsAncestor(c.SHA, p.SourceNew)
			if err != nil {
				return nil, err
			}
			undone = !has
		}
		live = append(live, part{x, of[i], at[i], out[i].held || undone, undone})
	}
	keep := func(rev string, as func(names) string, ok func(x part, e effect) bool) error {
		does, err := effects(g, live, rev, as)
		if err != nil {
			return err
		}
		n := 0
		for i, x := range live {
			if ok(x, does[i]) {
				live[n] = x
				n++
			}
		}
		live = live[:n]
		return nil
	}
	ups := func(n names) string { return n.up }
	var split []part
	if err := keep(p.SourceNew, ups, func(x part, e effect) bool {
		// Upstream goes on working on a pull request that it has merged.
		if e == conflicts && !x.undone && (!x.Merged || x.Itself) {
			for n, f := range x.files {
				split = append(split, part{Left{Carry: x.Carry, Now: x.Now, Itself: x.Itself, Partly: len(x.files) > 1, Replayed: x.Replayed}, []change{f}, x.at[n : n+1], x.Itself && x.known, false})
			}
		}
		return e == changes || e == conflicts && x.undone
	}); err != nil {
		return nil, err
	}
	does, err := effects(g, split, p.SourceNew, ups)
	if err != nil {
		return nil, err
	}
	var open []string
	for i, x := range split {
		if does[i] == conflicts {
			open = append(open, x.files[0].path, x.at[0].old, x.at[0].up)
		}
	}
	between, err := versionsBetween(g, p.SourceOld, p.SourceNew, open)
	if err != nil {
		return nil, err
	}
	for i, x := range split {
		if does[i] == conflicts {
			var then []string
			for _, name := range slices.Compact([]string{x.files[0].path, x.at[0].old, x.at[0].up}) {
				then = append(then, between[name]...)
			}
			if x.Reworked, err = gone(g, x.files[0], in.up[x.at[0].up], then); err != nil {
				return nil, err
			}
		}
		if does[i] == changes || x.Reworked {
			live = append(live, x)
		}
	}
	if err := keep(p.SourceOld, func(n names) string { return n.old }, func(x part, e effect) bool {
		return x.Now != "" || e == holds || x.known && (e == conflicts || x.undone)
	}); err != nil {
		return nil, err
	}
	// What upstream's merge itself lacks is for FindLacking.
	n := 0
	for _, x := range live {
		if x.Now != "" {
			had, err := files(g, x.Now)
			if err != nil {
				return nil, err
			}
			then, err := effects(g, []part{x}, x.Now, func(n names) string { return first(had, n.carry, n.up, n.old) })
			if err != nil {
				return nil, err
			}
			if then[0] == changes {
				continue
			}
		}
		live[n] = x
		n++
	}
	live = live[:n]
	// The fork may have taken it out itself.
	if err := keep(p.DestTip, func(n names) string { return n.dest }, func(_ part, e effect) bool { return e != changes }); err != nil {
		return nil, err
	}
	// A replay that conflicted was settled by someone, and has its checks.
	if err := keep(final, func(n names) string { return n.final }, func(x part, e effect) bool { return e == changes || e == conflicts && !x.Replayed }); err != nil {
		return nil, err
	}
	if live, err = takenBack(g, p, in, live); err != nil {
		return nil, err
	}
	seen := map[string]int{}
	var ls []Left
	for _, x := range live {
		// A commit that went back to upstream's text, such as the revert of
		// a carry, made no change that upstream took. One that upstream merged
		// itself did.
		if base, err := g.Out("merge-base", x.Carry.SHA, p.SourceOld); err == nil && base != x.Carry.SHA {
			had, err := try(g, [][]change{x.files}, base)
			if err != nil {
				return nil, err
			}
			if had[0] == holds {
				continue
			}
		} else if err != nil && git.ExitCode(err) != 1 {
			return nil, err
		}
		i, ok := seen[x.Carry.SHA]
		if !ok {
			i = len(ls)
			seen[x.Carry.SHA], ls = i, append(ls, x.Left)
		}
		ls[i].Reworked = ls[i].Reworked || x.Reworked
		if ok {
			ls[i].Files = append(ls[i].Files, x.Files...)
			for _, c := range x.By {
				if !slices.Contains(ls[i].By, c) {
					ls[i].By = append(ls[i].By, c)
				}
			}
		}
		for _, f := range x.files {
			ls[i].Paths = append(ls[i].Paths, f.path)
		}
	}
	more, err := rest(g, p, pol, out, tagged.Carries, of, at, in, func(c report.Carry) int { return cmp.Or(merged(is, c), merged(was, c)) }, ls)
	if err != nil {
		return nil, err
	}
	for _, x := range more {
		// A commit that upstream merged itself has one question about its lines.
		if i, ok := seen[x.Carry.SHA]; ok && x.Itself && ls[i].Asks() {
			ls[i].Files, ls[i].Paths = append(ls[i].Files, x.Files...), append(ls[i].Paths, x.Paths...)
			for _, c := range x.By {
				if !slices.Contains(ls[i].By, c) {
					ls[i].By = append(ls[i].By, c)
				}
			}
			continue
		} else if ok {
			ls[i].Files = slices.DeleteFunc(ls[i].Files, func(f LackingFile) bool { return slices.Contains(x.Paths, f.Path) })
			ls[i].Paths = slices.DeleteFunc(ls[i].Paths, func(f string) bool { return slices.Contains(x.Paths, f) })
		}
		ls = append(ls, x)
	}
	return slices.DeleteFunc(ls, func(x Left) bool { return len(x.Paths) == 0 }), nil
}

// takenBack fills in what goes of the commits that upstream merged itself, and
// which of its commits took that back. A commit of which the destination has
// nothing that the result lacks does not go: an earlier sync took it out.
//
// A commit of upstream's took a change back when the change applies cleanly
// to what it left and does something there, and did not before. Then what the
// change had replaced is there again, which no rework of the change does.
func takenBack(g git.Repo, p report.Plan, in sides, live []part) ([]part, error) {
	var out []part
	for _, x := range live {
		if !x.Itself {
			out = append(out, x)
			continue
		}
		var need, paths []string
		for n, f := range x.files {
			need = append(need, f.from, f.to, in.dest[x.at[n].dest], in.up[x.at[n].up], in.final[x.at[n].final])
		}
		lines, err := fileLines(g, need)
		if err != nil {
			return nil, err
		}
		var files []change
		var at []names
		for n, f := range x.files {
			as := x.at[n]
			if l := (versions{f, in.dest[as.dest], in.up[as.up], in.final[as.final], as}).lacking(lines); !l.empty() {
				x.Files, files, at = append(x.Files, l), append(files, f), append(at, as)
				paths = append(paths, f.path, as.old, as.up)
			}
		}
		if len(files) == 0 {
			continue
		}
		x.files, x.at = files, at
		// Another line of upstream's that never had the commit took nothing back.
		if has, err := g.IsAncestor(x.Carry.SHA, p.SourceNew); err != nil {
			return nil, err
		} else if !has {
			out = append(out, x)
			continue
		}
		if x.By, err = takers(g, cmp.Or(x.Now, p.SourceOld)+".."+p.SourceNew, files, at, paths); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

// takers finds, for each of files, the newest commit of the range that took
// its change back. at has their names there, and paths all of those.
func takers(g git.Repo, revs string, files []change, at []names, paths []string) ([]report.CarryRef, error) {
	all, err := rewrites(g, revs, paths)
	if err != nil {
		return nil, err
	}
	// Each version is a file of its own to try the change on.
	type try struct {
		commit report.CarryRef
		file   int
	}
	var tries []try
	var of [][]change
	versions := map[string]string{}
	for _, s := range all {
		for n, c := range files {
			if as := at[n]; s.path != c.path && s.path != as.old && s.path != as.up {
				continue
			}
			for _, e := range []string{s.from, s.to} {
				name := "v" + strconv.Itoa(len(of))
				versions[name] = e
				of = append(of, []change{{name, c.from, c.to}})
			}
			tries = append(tries, try{s.commit, n})
		}
	}
	does, err := tryIn(g, of, versions)
	if err != nil {
		return nil, err
	}
	var by []report.CarryRef
	done := map[int]bool{}
	for i, t := range tries {
		if done[t.file] || does[2*i] == changes || does[2*i+1] != changes {
			continue
		}
		done[t.file] = true
		if !slices.Contains(by, t.commit) {
			by = append(by, t.commit)
		}
	}
	return by, nil
}

// rewrite is what a commit made of a file.
type rewrite struct {
	commit report.CarryRef
	change
}

// rewrites lists what a range made of the files at paths, newest first.
func rewrites(g git.Repo, revs string, paths []string) ([]rewrite, error) {
	out, err := g.Run([]byte(revs+"\n--\n"+strings.Join(paths, "\n")+"\n"), []string{"log", "--stdin", "--full-history", "--topo-order", "--no-merges", "--raw", "-z", "--no-abbrev", "--no-renames", "--format=%x01%H %s"})
	if err != nil {
		return nil, err
	}
	var made []rewrite
	var commit report.CarryRef
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		if _, c, ok := strings.Cut(fields[i], "\x01"); ok {
			commit.SHA, commit.Subject, _ = strings.Cut(git.Text([]byte(c)), " ")
			continue
		}
		f := strings.Fields(fields[i])
		if len(f) != 5 || !strings.HasPrefix(f[0], ":") || i+1 == len(fields) {
			continue
		}
		i++
		made = append(made, rewrite{commit, change{fields[i], entry(strings.TrimPrefix(f[0], ":"), f[2]), entry(f[1], f[3])}})
	}
	return made, nil
}

// part is a carry's change to some files: to all of them, or to one when
// the whole conflicts with the new upstream. known says that the old
// upstream took the change, though it may have worked on it since, and
// undone that by its commits the new one has taken back the pull request, or
// is on a line that never had the commit that upstream merged itself.
type part struct {
	Left
	files         []change
	at            []names
	known, undone bool
}

// effects is what each part does to rev, which calls the files what as says.
func effects(g git.Repo, parts []part, rev string, as func(names) string) ([]effect, error) {
	of := make([][]change, len(parts))
	for i, x := range parts {
		of[i] = slices.Clone(x.files)
		for n := range of[i] {
			of[i][n].path = as(x.at[n])
		}
	}
	return try(g, of, rev)
}

// gone reports whether upstream took c back, which conflicts with is, what
// the new upstream has in its place. It has the file that c deletes, another
// kind of file, or none of the lines that c adds and all that c deletes.
// Without the last, upstream went on from the change, as from one version to
// the next. It may also have worked on the file after it took c back. Then
// one of between, the versions it had on its way, shows that.
func gone(g git.Repo, c change, is string, between []string) (bool, error) {
	if is == "" || kind(is) != kind(c.to) || slices.Contains(between, c.from) {
		return true, nil
	}
	all := []string{is}
	for _, v := range between {
		if v != "" && kind(v) == kind(c.to) {
			all = append(all, v)
		}
	}
	lines, err := fileLines(g, append([]string{c.from, c.to}, all...))
	if err != nil {
		return false, err
	}
	was, made := words(lines[c.from]), words(lines[c.to])
	if maps.Equal(was, made) {
		return false, nil
	}
	return slices.ContainsFunc(all, func(v string) bool {
		has := words(lines[v])
		for l, n := range made {
			if n > was[l] && has[l] > was[l] {
				return false
			}
		}
		for l, n := range was {
			if n > made[l] && has[l] < n {
				return false
			}
		}
		return true
	}), nil
}

// versionsBetween lists, by path, what the commits after old that lead to
// onto made of each file. A commit that is not built on old says nothing
// about what old had.
func versionsBetween(g git.Repo, old, onto string, paths []string) (map[string][]string, error) {
	m := map[string][]string{}
	if len(paths) == 0 {
		return m, nil
	}
	in := old + ".." + onto + "\n--\n" + strings.Join(paths, "\n") + "\n"
	out, err := g.Run([]byte(in), []string{"log", "--stdin", "--ancestry-path", "--full-history", "--no-merges", "--raw", "-z", "--no-abbrev", "--no-renames", "--format="})
	if err != nil {
		return nil, err
	}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(fields); i++ {
		if f := strings.Fields(fields[i]); len(f) == 5 && strings.HasPrefix(f[0], ":") {
			i++
			m[fields[i]] = append(m[fields[i]], entry(f[1], f[3]))
		}
	}
	return m, nil
}

// back finds the new upstream's commits, newest first, that own has copies
// of, with the files where the destination lacks the change and final has it.
func back(g git.Repo, p report.Plan, own []authoredCarry, final string) ([]Left, error) {
	copied := map[string]bool{}
	for _, x := range own {
		copied[x.id.dated()] = true
	}
	theirs, err := authoredCarries(g, p.SourceNew, "^"+p.DestTip)
	if err != nil {
		return nil, err
	}
	var cs []report.Carry
	for _, x := range theirs {
		if copied[x.id.dated()] {
			cs = append(cs, x.carry)
		}
	}
	if len(cs) == 0 {
		return nil, nil
	}
	of, err := changed(g, cs)
	if err != nil {
		return nil, err
	}
	in, err := sidesOf(g, p, final)
	if err != nil {
		return nil, err
	}
	at, err := named(g, p, cs, of, in, always)
	if err != nil {
		return nil, err
	}
	var parts []part
	for i, c := range cs {
		for n := range of[i] {
			parts = append(parts, part{Left: Left{Carry: c}, files: of[i][n : n+1], at: at[i][n : n+1]})
		}
	}
	had, err := effects(g, parts, p.DestTip, func(n names) string { return n.dest })
	if err != nil {
		return nil, err
	}
	has, err := effects(g, parts, final, func(n names) string { return n.final })
	if err != nil {
		return nil, err
	}
	var ls []Left
	for i, x := range parts {
		if had[i] != changes || has[i] != holds {
			continue
		}
		if len(ls) == 0 || ls[len(ls)-1].Carry.SHA != x.Carry.SHA {
			ls = append(ls, x.Left)
		}
		ls[len(ls)-1].Paths = append(ls[len(ls)-1].Paths, x.files[0].path)
	}
	return ls, nil
}

// lastSync is the sync p starts from, or none. A plan from a bridge starts
// from a branch that replaced the destination as a sync does, and a sync
// that merges starts from the last merge of upstream.
func lastSync(g git.Repo, p report.Plan) (Sync, error) {
	switch {
	case p.Merge():
		chain, err := g.Lines("rev-list", "--first-parent", p.DestTip, "^"+p.SourceOld)
		if err != nil || len(chain) == 0 {
			return Sync{}, err
		}
		after, err := g.Lines("rev-list", "--ancestry-path", p.SourceOld+".."+p.DestTip)
		if err != nil {
			return Sync{}, err
		}
		for i := len(chain) - 1; i >= 0; i-- {
			if !slices.Contains(after, chain[i]) {
				continue
			}
			before, err := g.Commit(chain[i] + "^1")
			if err != nil || before == p.SourceOld {
				return Sync{}, err
			}
			return Sync{Upstream: p.SourceOld, Dest: before}, nil
		}
		return Sync{}, nil
	case p.PreviousSync != "":
		ps, err := g.Lines("rev-parse", p.PreviousSync+"^1", p.PreviousSync+"^2")
		if err != nil {
			return Sync{}, err
		}
		switch p.SourceOld {
		case ps[1]:
			return Sync{Upstream: ps[1], Dest: ps[0]}, nil
		case ps[0]:
			return Sync{Upstream: ps[0], Dest: ps[1]}, nil
		}
		// The plan starts from a newer upstream than that sync took.
		_, s, _, err := PreviousSync(g, p.DestTip, p.SourceNew)
		return Sync{Upstream: s.Upstream, Dest: s.Dest}, err
	case p.Bridge != "":
		old, err := g.Commit(p.Bridge + "^2")
		return Sync{Upstream: p.SourceOld, Dest: old}, err
	case p.LandingMerge != "":
		old, err := g.Commit(p.LandingMerge + "^1")
		return Sync{Upstream: p.SourceOld, Dest: old}, err
	}
	return Sync{}, nil
}

// olderCommits lists the commits, newest first, that the destination before
// s held and that neither onto nor the upstream of any sync up to s has. It
// takes a sync subject at its word. That leaves out a branch of the fork
// that landed under one, but not the commits which that branch replayed. In
// a shallow clone upstream's commits can pass for the fork's this far back,
// so it lists none.
func olderCommits(g git.Repo, s Sync, onto string) ([]authoredCarry, error) {
	if cut, err := g.Shallow(); err != nil || len(cut) > 0 {
		return nil, err
	}
	revs, err := withoutSyncs(g, s.Dest, "^"+s.Upstream, "^"+onto)
	if err != nil {
		return nil, err
	}
	return authoredCarries(g, revs...)
}

// withoutSyncs adds to revs what leaves out the upstream of each sync in it.
func withoutSyncs(g git.Repo, revs ...string) ([]string, error) {
	cands, err := candidates(g, revs...)
	if err != nil {
		return nil, err
	}
	in, err := g.Lines(append([]string{"rev-list"}, revs...)...)
	if err != nil {
		return nil, err
	}
	inside := map[string]bool{}
	for _, c := range in {
		inside[c] = true
	}
	for _, c := range cands {
		// The range is already without an upstream that is not inside it.
		if !c.titled || !inside[c.sync.Upstream] {
			continue
		}
		if landed, err := g.IsAncestor(c.sync.Dest, c.sync.Upstream); err != nil {
			return nil, err
		} else if !landed {
			revs = append(revs, "^"+c.sync.Upstream)
		}
	}
	return revs, nil
}

// onlyIn lists the commits of old, newest first, whose change onto lacks
// and that has does not name. Neither an equal patch nor a tree that the
// change leaves as it is lacks it.
func onlyIn(g git.Repo, old, onto string, has map[string]bool) ([]report.CarryRef, error) {
	if up, err := g.IsAncestor(old, onto); err != nil || up {
		return nil, err
	}
	all, err := authoredCarries(g, "--cherry-mark", "--right-only", onto+"..."+old)
	if err != nil {
		return nil, err
	}
	other, err := otherMoves(g, old, onto, all)
	if err != nil {
		return nil, err
	}
	var cs []report.Carry
	for _, x := range all {
		if x.equal && !other[x.carry.SHA] {
			continue
		}
		if !has[x.id.dated()] && !has[x.id.titled()] {
			cs = append(cs, x.carry)
		}
	}
	in, err := applied(g, cs, onto)
	if err != nil {
		return nil, err
	}
	var refs []report.CarryRef
	for i, c := range cs {
		if in[i] != holds && c.BaseTree != c.Tree {
			refs = append(refs, report.CarryRef{SHA: c.SHA, Subject: c.Subject})
		}
	}
	return refs, nil
}

// otherMoves finds those of all, commits of old, that Git calls equal to one
// of onto's although they move a submodule as none of those does. Git
// compares patches by the ignore setting in .gitmodules, whatever its options
// say, and a move of an ignored submodule is not in them.
func otherMoves(g git.Repo, old, onto string, all []authoredCarry) (map[string]bool, error) {
	moves := func(all []authoredCarry) (map[string][]change, error) {
		var cs []report.Carry
		for _, x := range all {
			if x.equal {
				cs = append(cs, x.carry)
			}
		}
		of, err := changed(g, cs)
		if err != nil {
			return nil, err
		}
		m := map[string][]change{}
		for i, c := range cs {
			for _, f := range of[i] {
				if kind(f.from) == "16" || kind(f.to) == "16" {
					m[c.SHA] = append(m[c.SHA], f)
				}
			}
		}
		return m, nil
	}
	ours, err := moves(all)
	if err != nil || len(ours) == 0 {
		return nil, err
	}
	theirs, err := authoredCarries(g, "--cherry-mark", "--left-only", onto+"..."+old)
	if err != nil {
		return nil, err
	}
	made, err := moves(theirs)
	if err != nil {
		return nil, err
	}
	has := map[change]bool{}
	for _, fs := range made {
		for _, f := range fs {
			has[f] = true
		}
	}
	other := map[string]bool{}
	for sha, fs := range ours {
		other[sha] = slices.ContainsFunc(fs, func(f change) bool { return !has[f] })
	}
	return other, nil
}

// authoredCarry is a commit with its identity. equal says that git log
// --cherry-mark found its patch on the other side.
type authoredCarry struct {
	carry report.Carry
	id    identity
	equal bool
}

// authoredCarries reads commits, merges left out, as changes with their
// authors. args are a revision range for git log.
func authoredCarries(g git.Repo, args ...string) ([]authoredCarry, error) {
	out, err := g.Run(nil, append([]string{"log", "-z", "--no-merges", "--format=%H%x1f%T%x1f%P%x1f%m%x1f%an <%ae>%x1f%at%x1f%s"}, args...))
	if err != nil {
		return nil, err
	}
	empty, err := g.EmptyTree()
	if err != nil {
		return nil, err
	}
	var cs []authoredCarry
	var bases []string
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		f := strings.SplitN(rec, "\x1f", 7)
		if len(f) != 7 {
			continue
		}
		id := identity{f[4], f[5], f[6]}
		cs = append(cs, authoredCarry{report.Carry{SHA: f[0], Subject: id.subject, Author: id.author, Kind: report.KindCommit, Tree: f[1]}, id, f[3] == "="})
		if f[2] == "" {
			f[2] = empty
		}
		bases = append(bases, f[2])
	}
	if bases, err = trees(g, bases); err != nil {
		return nil, err
	}
	for i := range cs {
		cs[i].carry.BaseTree = bases[i]
	}
	return cs, nil
}
