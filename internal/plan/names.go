package plan

import (
	"maps"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
)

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
