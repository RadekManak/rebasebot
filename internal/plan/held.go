package plan

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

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
