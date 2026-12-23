package plan

import (
	"regexp"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// ForeignKind says how a carry holds upstream's changes.
type ForeignKind string

const (
	// UndoesMerge: the carry reverts a merge that brought upstream into the
	// fork, so it takes upstream's changes out.
	UndoesMerge ForeignKind = "undoes-merge"
	// SquashedSync: the carry is a sync that landed as one commit, so it
	// brings in the upstream of that day.
	SquashedSync ForeignKind = "squashed-sync"
	// UpstreamCommit: upstream has the carry's commit too, and no longer
	// has all of its change, so the carry brings the rest back.
	UpstreamCommit ForeignKind = "upstream-commit"
)

// Foreign is why a carry is not only the fork's own change. Commit is the
// merge it undoes or upstream's commit. Partly says that upstream has worked
// on that commit's lines since, and Paths are then the files where its
// change is gone all the same.
type Foreign struct {
	Carry  report.Carry
	Kind   ForeignKind
	Commit string
	Partly bool
	Paths  []string
}

// squashSubject matches the subject of a sync that landed as one commit:
// this tool's, "merge upstream/<ref>", and the title of the Python
// rebasebot's PRs. A squash merge adds the PR's number.
var squashSubject = regexp.MustCompile(`^(?i:merge upstream/\S)|^Merge upstream [0-9a-f]{7,64} into [0-9a-f]{7,64}(?: \(#\d+\))?$|^Merge https?://\S+ \([0-9a-f]{7,64}\) into \S+(?: \(#\d+\))?$`)

// FindForeign finds, in their order, the carries of p that hold upstream's
// changes. Replaying one takes upstream's work out of the new upstream, or
// brings back what upstream has removed. It names each once: a revert or a
// squashed sync in the first sync that replays it, and a commit of
// upstream's in the sync that brings that commit. A sync that merges takes
// the fork's commits along the same way, so there it looks at each of those.
func FindForeign(g git.Repo, p report.Plan) ([]Foreign, error) {
	if len(p.Carries) == 0 {
		return nil, nil
	}
	s, err := lastSync(g, p)
	if err != nil {
		return nil, err
	}
	since := []string{p.DestTip, "^" + p.SourceNew, "^" + p.SourceOld}
	old := map[string]bool{}
	if s != (Sync{}) {
		// The replay of a merge has the merge's author and date.
		if err := eachIdentity(g, "", []string{s.Dest, "^" + p.SourceNew, "^" + p.SourceOld}, func(_ string, id identity) {
			old[id.dated()] = true
		}); err != nil {
			return nil, err
		}
		since = append(since, "^"+s.Dest)
	}
	if p.Merge() {
		own, err := authoredCarries(g, p.DestTip, "^"+p.SourceNew)
		if err != nil {
			return nil, err
		}
		p.Carries = nil
		for _, x := range slices.Backward(own) {
			p.Carries = append(p.Carries, x.carry)
		}
	}
	carries := each(p.Carries)
	ids, err := identities(g, carries)
	if err != nil {
		return nil, err
	}
	var all, fresh []report.Carry
	for _, c := range carries {
		if id, ok := ids[c.SHA]; ok {
			all = append(all, c)
			if !old[id.dated()] {
				fresh = append(fresh, c)
			}
		}
	}
	twins, err := upstreamTwins(g, p, all, ids)
	if err != nil {
		return nil, err
	}
	undone, err := undoneMerges(g, p, fresh, since)
	if err != nil {
		return nil, err
	}
	isFresh := map[string]bool{}
	for _, c := range fresh {
		isFresh[c.SHA] = true
	}
	var found []Foreign
	for _, c := range all {
		switch {
		case undone[c.SHA] != "":
			found = append(found, Foreign{Carry: c, Kind: UndoesMerge, Commit: undone[c.SHA]})
		case isFresh[c.SHA] && squashSubject.MatchString(c.Subject):
			found = append(found, Foreign{Carry: c, Kind: SquashedSync})
		case twins[c.SHA].Commit != "":
			t := twins[c.SHA]
			t.Carry, t.Kind = c, UpstreamCommit
			found = append(found, t)
		}
	}
	return found, nil
}

// upstreamTwins finds, by carry, the commit of the new upstream with the
// carry's author and date, unless the new upstream still has all of its
// change. A commit that conflicts with the new upstream is judged file by
// file, as in FindLeaving.
func upstreamTwins(g git.Repo, p report.Plan, carries []report.Carry, ids map[string]identity) (map[string]Foreign, error) {
	of := map[string]string{}
	for _, c := range carries {
		of[ids[c.SHA].dated()] = c.SHA
	}
	theirs, err := authoredCarries(g, p.SourceNew, "^"+p.DestTip)
	if err != nil {
		return nil, err
	}
	var same []report.Carry
	var twin []string
	for _, x := range theirs {
		if sha := of[x.id.dated()]; sha != "" {
			same, twin = append(same, x.carry), append(twin, sha)
		}
	}
	all, err := changed(g, same)
	if err != nil {
		return nil, err
	}
	in, err := try(g, all, p.SourceNew)
	if err != nil {
		return nil, err
	}
	m := map[string]Foreign{}
	for i, c := range same {
		if in[i] == holds {
			continue
		}
		f := Foreign{Commit: c.SHA, Partly: in[i] == conflicts}
		if f.Partly {
			var files [][]change
			for _, x := range all[i] {
				files = append(files, []change{x})
			}
			each, err := try(g, files, p.SourceNew)
			if err != nil {
				return nil, err
			}
			for n, e := range each {
				if e == changes {
					f.Paths = append(f.Paths, all[i][n].path)
				}
			}
		}
		m[twin[i]] = f
	}
	return m, nil
}

// undoneMerges finds, by carry, the merge that it reverts, of those since
// the previous sync that brought upstream's commits into the fork. A revert
// that a later carry reverts again is left out.
func undoneMerges(g git.Repo, p report.Plan, carries []report.Carry, since []string) (map[string]string, error) {
	out, err := g.Run(nil, append([]string{"log", "--merges", "-z", "--format=%H %T %P"}, since...))
	if err != nil {
		return nil, err
	}
	var brought []report.Carry // From what the merge made to what the fork had.
	for _, rec := range strings.Split(string(out), "\x00") {
		f := strings.Fields(rec)
		if len(f) != 4 {
			continue
		}
		for _, up := range []string{p.SourceNew, p.SourceOld} {
			had, err := holdsMore(g, f[3], f[2], up)
			if err != nil {
				return nil, err
			}
			if had {
				before, err := g.Tree(f[2])
				if err != nil {
					return nil, err
				}
				brought = append(brought, report.Carry{SHA: f[0], BaseTree: f[1], Tree: before})
				break
			}
		}
	}
	found := map[string]string{}
	if len(brought) == 0 {
		return found, nil
	}
	cited, err := reverted(g, carries)
	if err != nil {
		return nil, err
	}
	var back []report.Carry
	for _, c := range carries {
		back = append(back, report.Carry{SHA: c.SHA, BaseTree: c.Tree, Tree: c.BaseTree})
	}
	undoes, closeAll, err := undoer(g, carries, cited)
	if err != nil {
		return nil, err
	}
	defer closeAll()
	again := map[string]bool{}
	for i := len(carries) - 1; i >= 0; i-- {
		if again[carries[i].SHA] {
			continue
		}
		if m, err := undoes(i, back[:i]); err != nil {
			return nil, err
		} else if m != "" {
			again[m] = true
			continue
		}
		// A commit that the merge has already did not come to revert it. Its
		// change can still be the way back, where the merge gave it up.
		for rest := brought; len(rest) > 0; {
			m, err := undoes(i, rest)
			if err != nil {
				return nil, err
			}
			if m == "" {
				break
			}
			before, err := g.IsAncestor(carries[i].SHA, m)
			if err != nil {
				return nil, err
			}
			if !before {
				found[carries[i].SHA] = m
				break
			}
			rest = slices.DeleteFunc(slices.Clone(rest), func(b report.Carry) bool { return b.SHA == m })
		}
	}
	return found, nil
}

// undoer returns a function that finds which of some changes, each given
// the way back, carry i makes. Its message names the commit, or it changes
// the same files the same way.
func undoer(g git.Repo, carries []report.Carry, cited map[string][]string) (func(i int, backs []report.Carry) (string, error), func(), error) {
	of, err := changed(g, carries)
	if err != nil {
		return nil, nil, err
	}
	pk, err := replay.NewPicker(g)
	if err != nil {
		return nil, nil, err
	}
	files := map[string][]change{}
	return func(i int, backs []report.Carry) (string, error) {
		c := carries[i]
		var unread []report.Carry
		for _, b := range backs {
			if slices.ContainsFunc(cited[c.SHA], func(s string) bool { return strings.HasPrefix(b.SHA, s) }) {
				return b.SHA, nil
			}
			if _, ok := files[b.SHA]; !ok {
				unread = append(unread, b)
			}
		}
		cs, err := changed(g, unread)
		if err != nil {
			return "", err
		}
		for n, b := range unread {
			files[b.SHA] = cs[n]
		}
		for _, b := range backs {
			if len(of[i]) == 0 || !slices.EqualFunc(of[i], files[b.SHA], func(x, y change) bool { return x.path == y.path }) {
				continue
			}
			got, err := pk.Try(b.BaseTree, c.BaseTree, b.Tree)
			if err != nil {
				return "", err
			}
			if got.Clean && got.Tree == c.Tree {
				return b.SHA, nil
			}
		}
		return "", nil
	}, func() { pk.Close() }, nil
}

// holdsMore reports whether a has commits of up that b has not.
func holdsMore(g git.Repo, a, b, up string) (bool, error) {
	out, err := g.Out("merge-base", a, up)
	if git.ExitCode(err) == 1 {
		return false, nil
	} else if err != nil {
		return false, err
	}
	had, err := g.IsAncestor(out, b)
	return !had, err
}

var (
	revertWord = regexp.MustCompile(`(?i)\brevert`)
	commitID   = regexp.MustCompile(`\b[0-9a-f]{7,64}\b`)
	// Git names the parent that the revert of a merge goes back to.
	backTo = regexp.MustCompile(`(?i)reversing\s+changes\s+made\s+to\s+[0-9a-f]+`)
)

// reverted reads the commits that each carry's message names, if it speaks
// of a revert.
func reverted(g git.Repo, carries []report.Carry) (map[string][]string, error) {
	var in strings.Builder
	for _, c := range carries {
		in.WriteString(c.SHA + "\n")
	}
	m := map[string][]string{}
	if len(carries) == 0 {
		return m, nil
	}
	out, err := g.Run([]byte(in.String()), []string{"log", "-z", "--no-walk=unsorted", "--stdin", "--format=%H%x1f%B"})
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		if sha, msg, ok := strings.Cut(rec, "\x1f"); ok && revertWord.MatchString(msg) {
			m[sha] = commitID.FindAllString(backTo.ReplaceAllString(msg, ""), -1)
		}
	}
	return m, nil
}
