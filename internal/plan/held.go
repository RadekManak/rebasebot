package plan

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// replaced is what a sync found in the destination it replaced.
type replaced struct {
	carries []report.Carry
	// held says, by commit, which of the carries the side the sync kept
	// held already. Only earlier.held fills it.
	held map[string]bool
}

// earlier keeps what each sync found. Finding it plans the replaced
// destination, which can ask the same about older syncs.
type earlier map[Sync]*replaced

// plan plans the destination that s replaced onto the side it kept.
func (e *earlier) plan(g git.Repo, s Sync) (*replaced, error) {
	if r, ok := (*e)[s]; ok {
		return r, nil
	}
	p, err := build(g, s.Dest, s.Upstream, e)
	if err != nil {
		return nil, fmt.Errorf("planning %s, the destination that the sync onto %s replaced: %w", short(s.Dest), short(s.Upstream), err)
	}
	r := &replaced{carries: p.Carries}
	(*e)[s] = r
	return r, nil
}

// held is plan with the carries that the kept side held already marked: its
// tree does not change when the carry is applied to it, or it has a commit
// of its own with the author and date, or author and subject, of the carry
// or of the merge that brought the carry to the destination. A file that the
// carry deleted and that side renamed is not held: nobody deleted it there.
func (e *earlier) held(g git.Repo, s Sync) (*replaced, error) {
	r, err := e.plan(g, s)
	if err != nil || r.held != nil {
		return r, err
	}
	held := map[string]bool{}
	if len(r.carries) > 0 {
		of, err := changed(g, r.carries)
		if err != nil {
			return nil, err
		}
		in, err := try(g, of, s.Upstream)
		if err != nil {
			return nil, err
		}
		if err := notRenamed(g, s, of, in); err != nil {
			return nil, err
		}
		own, err := identities(g, r.carries)
		if err != nil {
			return nil, err
		}
		dates, subjects, err := authored(g, s.Upstream, "^"+s.Dest)
		if err != nil {
			return nil, err
		}
		merged, err := mergedAsOne(g, s, dates, subjects)
		if err != nil {
			return nil, err
		}
		for i, c := range r.carries {
			id, ok := own[c.SHA]
			held[c.SHA] = in[i] == holds || ok && (dates[id.dated()] || subjects[id.titled()]) || merged[c.SHA]
		}
	}
	r.held = held
	return r, nil
}

// notRenamed takes back that the kept side of s holds a carry which deleted a
// file, where that side has the file under a name that the carry did not
// give it.
func notRenamed(g git.Repo, s Sync, of [][]change, in []effect) error {
	var to map[string]string
	for i, cs := range of {
		if in[i] != holds || !slices.ContainsFunc(cs, func(c change) bool { return c.to == "" }) {
			continue
		}
		if to == nil {
			base, err := g.Out("merge-base", s.Dest, s.Upstream)
			if git.ExitCode(err) == 1 {
				return nil
			} else if err != nil {
				return err
			}
			if to, err = renamed(g, base, s.Upstream); err != nil {
				return err
			}
		}
		for _, c := range cs {
			if n := to[c.path]; c.to == "" && n != "" && !slices.ContainsFunc(cs, func(o change) bool { return o.path == n }) {
				in[i] = changes
			}
		}
	}
	return nil
}

// mergedAsOne finds the commits that reached the destination s replaced
// through a merge which the kept side has as one commit. A person who
// replays a branch by hand picks a pull request's merge like that.
func mergedAsOne(g git.Repo, s Sync, dates, subjects map[string]bool) (map[string]bool, error) {
	var copied []string
	err := eachIdentity(g, "", []string{"--first-parent", "--merges", s.Dest, "^" + s.Upstream}, func(sha string, id identity) {
		if dates[id.dated()] || subjects[id.titled()] {
			copied = append(copied, sha)
		}
	})
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, m := range copied {
		out, err := g.Out("rev-list", m, "^"+m+"^1", "^"+s.Upstream)
		if err != nil {
			return nil, err
		}
		for _, sha := range strings.Fields(out) {
			in[sha] = true
		}
	}
	return in, nil
}

// forkBranch reports whether the kept side of s, no ancestor of onto, is a
// branch of the fork: a replay of the carries, landed under a sync subject.
// It takes the replaced destination's carries that onto lacks, and asks
// which of them the kept side gained since it left onto's history. The
// fork's branch holds most of them, or consists mostly of commits with
// their authors and subjects. A copy of a carry that onto has too can be on
// either, so it does not count. Another upstream line can hold a few, where
// that line and the fork took the same change; those are a small part of
// both.
func forkBranch(g git.Repo, s Sync, onto string, e *earlier) (bool, error) {
	r, err := e.held(g, s)
	if errors.As(err, new(Unplannable)) {
		return copies(g, s, onto, err)
	} else if err != nil || len(r.carries) == 0 {
		return false, err
	}
	in, err := applied(g, r.carries, onto)
	if err != nil {
		return false, err
	}
	// Without a common commit the whole kept side is its own.
	before := make([]effect, len(r.carries))
	base, err := g.Out("merge-base", s.Upstream, onto)
	if err == nil {
		before, err = applied(g, r.carries, base)
	} else if git.ExitCode(err) == 1 {
		err = nil
	}
	if err != nil {
		return false, err
	}
	own, err := identities(g, r.carries)
	if err != nil {
		return false, err
	}
	dates, _, err := authored(g, onto, "^"+s.Dest)
	if err != nil {
		return false, err
	}
	lacking, gained := 0, 0
	named, either := map[string]bool{}, map[string]bool{}
	for i, c := range r.carries {
		id, commit := own[c.SHA]
		if in[i] == holds || in[i] == conflicts && commit && dates[id.dated()] {
			if commit {
				either[id.dated()], either[id.titled()] = true, true
			}
			continue
		}
		lacking++
		if commit {
			named[id.dated()], named[id.titled()] = true, true
		}
		if r.held[c.SHA] && before[i] != holds {
			gained++
		}
	}
	if gained == 0 {
		return false, nil
	}
	side, same := 0, 0
	err = eachIdentity(g, "", []string{"--no-merges", s.Upstream, "^" + s.Dest, "^" + onto}, func(_ string, id identity) {
		switch {
		case named[id.dated()] || named[id.titled()]:
			side++
			same++
		case !either[id.dated()] && !either[id.titled()]:
			side++
		}
	})
	return 2*gained > lacking || 2*same > side, err
}

// copies is forkBranch for a replaced destination that no plan reads, as why
// says. Only authors, dates and subjects are left to go by: most of the
// commits on one side have a copy on the other. A merge counts for the
// commit that a person made of it. A shallow clone can end before the
// copies, so there it finds a branch of the fork or refuses.
func copies(g git.Repo, s Sync, onto string, why error) (bool, error) {
	named := func(from, without string) (map[string]bool, error) {
		m := map[string]bool{}
		return m, eachIdentity(g, "", []string{from, "^" + without, "^" + onto}, func(_ string, id identity) {
			m[id.dated()], m[id.titled()] = true, true
		})
	}
	most := func(from, without string, there map[string]bool) (bool, error) {
		all, same := 0, 0
		err := eachIdentity(g, "", []string{"--no-merges", from, "^" + without, "^" + onto}, func(_ string, id identity) {
			all++
			if there[id.dated()] || there[id.titled()] {
				same++
			}
		})
		return 2*same > all, err
	}
	for _, x := range [][2]string{{s.Upstream, s.Dest}, {s.Dest, s.Upstream}} {
		there, err := named(x[1], x[0])
		if err != nil {
			return false, err
		}
		if fork, err := most(x[0], x[1], there); err != nil || fork {
			return fork, err
		}
	}
	if errors.As(why, new(*Shallow)) {
		return false, why
	}
	return false, nil
}

// effect is what applying a carry to a commit does.
type effect int

const (
	// changes: it applies cleanly and changes the tree.
	changes effect = iota
	// holds: it changes nothing, since the tree has the change already.
	holds
	// conflicts: it does not apply cleanly, which says neither.
	conflicts
)

// applied is what applying each carry to the tree of rev, a commit or a
// tree, does on its own.
func applied(g git.Repo, carries []report.Carry, rev string) ([]effect, error) {
	of, err := changed(g, carries)
	if err != nil {
		return nil, err
	}
	return try(g, of, rev)
}

// try is applied for carries whose changed files are known. A sync can ask
// about hundreds of carries, and merging whole trees for each takes minutes
// in a large repository. So it reads what it can from the files, and merges
// trees of only the files a carry changes. Those do not follow a file that
// rev has under another name, and the carry conflicts there.
func try(g git.Repo, of [][]change, rev string) ([]effect, error) {
	if len(of) == 0 {
		return nil, nil
	}
	at, err := files(g, rev)
	if err != nil {
		return nil, err
	}
	return tryIn(g, of, at)
}

// tryIn is try for a tree whose files are known.
func tryIn(g git.Repo, of [][]change, at map[string]string) (_ []effect, err error) {
	out := make([]effect, len(of))
	var small strings.Builder
	var merge []int
	for i, cs := range of {
		same, done, gone := true, true, false
		for _, c := range cs {
			is := at[c.path]
			same = same && is == c.from
			done = done && is == c.to
			gone = gone || is == "" && c.from != "" && c.to != ""
		}
		switch {
		case done:
			out[i] = holds
		case same:
			out[i] = changes
		case gone:
			out[i] = conflicts
		default:
			merge = append(merge, i)
			for _, side := range []func(change) string{
				func(c change) string { return c.from },
				func(c change) string { return at[c.path] },
				func(c change) string { return c.to },
			} {
				for n, c := range cs {
					if mode, id, ok := strings.Cut(side(c), " "); ok {
						kind := "blob"
						if mode == "160000" {
							kind = "commit"
						}
						fmt.Fprintf(&small, "%s %s %s\t%d\n", mode, kind, id, n)
					}
				}
				small.WriteString("\n")
			}
		}
	}
	if len(merge) == 0 {
		return out, nil
	}
	b, err := g.Run([]byte(small.String()), []string{"mktree", "--batch", "--missing"})
	if err != nil {
		return nil, err
	}
	made := strings.Fields(string(b))
	if len(made) != 3*len(merge) {
		return nil, fmt.Errorf("git mktree wrote %d trees, want %d", len(made), 3*len(merge))
	}
	pk, err := replay.NewPicker(g)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := pk.Close(); err == nil {
			err = cerr
		}
	}()
	for n, i := range merge {
		base, ours, theirs := made[3*n], made[3*n+1], made[3*n+2]
		p, err := pk.Try(base, ours, theirs)
		if err != nil {
			return nil, err
		}
		switch {
		case !p.Clean:
			out[i] = conflicts
		case p.Tree == ours:
			out[i] = holds
		}
	}
	return out, nil
}

// change is what a carry does to one file. from and to are a mode and an
// object, or empty for no file.
type change struct{ path, from, to string }

// changed reads the files each carry changes.
func changed(g git.Repo, carries []report.Carry) ([][]change, error) {
	var in strings.Builder
	for _, c := range carries {
		// Git names a pair of equal trees too, with no record after it.
		if c.BaseTree != c.Tree {
			in.WriteString(c.BaseTree + " " + c.Tree + "\n")
		}
	}
	if in.Len() == 0 {
		return make([][]change, len(carries)), nil
	}
	raw, err := g.Run([]byte(in.String()), []string{"diff-tree", "--stdin", "-r", "-z", "--raw", "--no-abbrev", "--no-renames"})
	if err != nil {
		return nil, err
	}
	of := map[string][]change{}
	pair, again := "", false
	fields := strings.Split(string(raw), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		// Each pair of trees starts with a line that names them.
		meta, path := fields[i], fields[i+1]
		if head, rest, ok := strings.Cut(meta, "\n"); ok {
			pair, meta = head, rest
			_, again = of[pair]
		}
		f := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(f) != 5 {
			return nil, fmt.Errorf("git diff-tree: unexpected record %q", meta)
		}
		if !again {
			of[pair] = append(of[pair], change{path, entry(f[0], f[2]), entry(f[1], f[3])})
		}
	}
	out := make([][]change, len(carries))
	for i, c := range carries {
		out[i] = of[c.BaseTree+" "+c.Tree]
	}
	return out, nil
}

// entry is a file as files names it, empty for one that is not there.
func entry(mode, id string) string {
	if mode == "000000" {
		return ""
	}
	return mode + " " + id
}

// files is the mode and object of every file in rev, by path.
func files(g git.Repo, rev string) (map[string]string, error) {
	out, err := g.Run(nil, []string{"ls-tree", "-r", "-z", "--full-tree", rev})
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 {
			m[path] = entry(f[0], f[2])
		}
	}
	return m, nil
}

// identity is what a commit keeps when someone replays it.
type identity struct{ author, date, subject string }

func (i identity) dated() string { return i.author + "\x1f" + i.date }

// titled is the author and the subject. An empty subject names no commit.
func (i identity) titled() string {
	if i.subject == "" {
		return i.dated()
	}
	return i.author + "\x1f" + i.subject
}

const identityFormat = "%H%x1f%an <%ae>%x1f%at%x1f%s"

// identities reads those of the carries that are commits, by commit.
func identities(g git.Repo, carries []report.Carry) (map[string]identity, error) {
	var in strings.Builder
	for _, c := range carries {
		if c.Kind == report.KindCommit {
			in.WriteString(c.SHA + "\n")
		}
	}
	m := map[string]identity{}
	if in.Len() == 0 {
		return m, nil
	}
	return m, eachIdentity(g, in.String(), []string{"--no-walk=unsorted", "--stdin"}, func(sha string, id identity) { m[sha] = id })
}

// authored reads the identities of the commits in a range, merges left out.
func authored(g git.Repo, revs ...string) (dates, subjects map[string]bool, err error) {
	dates, subjects = map[string]bool{}, map[string]bool{}
	return dates, subjects, eachIdentity(g, "", append([]string{"--no-merges"}, revs...), func(_ string, id identity) {
		dates[id.dated()], subjects[id.titled()] = true, true
	})
}

func eachIdentity(g git.Repo, stdin string, args []string, do func(sha string, id identity)) error {
	out, err := g.Run([]byte(stdin), append([]string{"log", "-z", "--format=" + identityFormat}, args...))
	if err != nil {
		return err
	}
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		if f := strings.SplitN(rec, "\x1f", 4); len(f) == 4 {
			do(f[0], identity{f[1], f[2], f[3]})
		}
	}
	return nil
}
