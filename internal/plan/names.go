package plan

import (
	"maps"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// sides are the files of the four trees that a sync is about: the old
// upstream, the destination, the new upstream and the result.
type sides struct{ old, dest, up, final map[string]string }

func sidesOf(g git.Repo, p report.Plan, final string) (t sides, err error) {
	for _, x := range []struct {
		at  *map[string]string
		rev string
	}{{&t.old, p.SourceOld}, {&t.dest, p.DestTip}, {&t.up, p.SourceNew}, {&t.final, final}} {
		if *x.at, err = files(g, x.rev); err != nil {
			return sides{}, err
		}
	}
	return t, nil
}

// names are what the carry that changes a file and those trees call it. The
// fork can have renamed it before that or since, and upstream at any time.
type names struct{ carry, old, dest, up, final string }

// named finds the names of the files that each carry changes. A name that
// nothing shows is the carry's own, and so are those of a file it deletes.
//
// upstreams says that upstream had carry i. Only then can a file that the
// carry adds be there under another name. One that the fork has removed since
// can look like others, as licenses do.
func named(g git.Repo, p report.Plan, carries []report.Carry, of [][]change, t sides, upstreams func(i int) bool) ([][]names, error) {
	destTree, err := g.Tree(p.DestTip)
	if err != nil {
		return nil, err
	}
	// Only the carry's tree has the file for sure, and the destination is
	// where the fork's renames and upstream's have both arrived.
	since := map[[2]string]map[string]string{}
	apart := false
	for i, cs := range of {
		for _, c := range cs {
			if c.to == "" {
				continue
			}
			if t.dest[c.path] == "" && (c.from != "" || upstreams(i)) && carries[i].Tree != destTree {
				since[[2]string{carries[i].Tree, destTree}] = nil
			}
			apart = apart || t.old[c.path] == "" || t.up[c.path] == ""
		}
	}
	if err := renames(g, since); err != nil {
		return nil, err
	}
	forks, ups := map[string]string{}, map[string]string{}
	if apart {
		if forks, err = renamed(g, p.SourceOld, p.DestTip); err != nil {
			return nil, err
		}
		if ups, err = renamed(g, p.SourceOld, p.SourceNew); err != nil {
			return nil, err
		}
	}
	before := map[string]string{}
	for from, to := range forks {
		before[to] = from
	}
	out := make([][]names, len(of))
	for i, cs := range of {
		moved := since[[2]string{carries[i].Tree, destTree}]
		for _, c := range cs {
			n := names{c.path, c.path, c.path, c.path, c.path}
			if c.to != "" {
				if c.from != "" || upstreams(i) {
					n.dest = first(t.dest, c.path, moved[c.path])
				}
				n.old = first(t.old, c.path, n.dest)
				if t.old[n.old] == "" && c.from != "" {
					n.old = first(t.old, c.path, before[n.dest])
				}
				n.up = first(t.up, c.path, n.old, ups[n.old])
				n.final = first(t.final, n.up, n.dest, c.path)
			}
			out[i] = append(out[i], n)
		}
	}
	return out, nil
}

// first is the first of the names that at has, or else the first of all.
func first(at map[string]string, names ...string) string {
	if i := slices.IndexFunc(names, func(n string) bool { return at[n] != "" }); i >= 0 {
		return names[i]
	}
	return names[0]
}

// renamed maps the files of from that to has under another name to it.
func renamed(g git.Repo, from, to string) (map[string]string, error) {
	ts, err := trees(g, []string{from, to})
	if err != nil {
		return nil, err
	}
	pair := [2]string(ts)
	of := map[[2]string]map[string]string{pair: nil}
	err = renames(g, of)
	return of[pair], err
}

// renames fills in renamed for each pair of trees that of has.
func renames(g git.Repo, of map[[2]string]map[string]string) error {
	var in strings.Builder
	for _, pair := range slices.SortedFunc(maps.Keys(of), func(a, b [2]string) int { return strings.Compare(a[0]+a[1], b[0]+b[1]) }) {
		of[pair] = map[string]string{}
		in.WriteString(pair[0] + " " + pair[1] + "\n")
	}
	if in.Len() == 0 {
		return nil
	}
	out, err := g.Run([]byte(in.String()), []string{"diff-tree", "--stdin", "-r", "-z", "-M", "--no-rename-empty", "--diff-filter=R", "--name-status"})
	if err != nil {
		return err
	}
	var to map[string]string
	f := strings.Split(string(out), "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		// A line names each pair, also one with nothing after it.
		if head := strings.Split(f[i], "\n"); len(head) > 1 {
			a, b, _ := strings.Cut(head[len(head)-2], " ")
			to = of[[2]string{a, b}]
		}
		to[f[i+1]] = f[i+2]
	}
	return nil
}
