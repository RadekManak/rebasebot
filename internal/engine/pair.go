package engine

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// signature is who wrote a commit and when. Replaying, amending and
// rewording a commit all keep it, and a squash keeps the first commit's.
type signature struct{ email, date string }

type landedCommit struct {
	sha, tree, subject string
	signature
	// merge is the destination's merge that rebasebot wrote the commit for.
	merge string
}

// writtenFor finds that merge in a commit's message.
var writtenFor = regexp.MustCompile(`(?m)^(?:Recovered by rebasebot from merge ([0-9a-f]{40,64})\.|` + replay.FoldedFrom + `: ([0-9a-f]{40,64}))$`)

func landedCommits(g git.Repo, m, tip string) ([]landedCommit, error) {
	out, err := g.Run(nil, []string{"log", "-z", "--reverse", "--topo-order", "--no-merges", "--format=%H%x1f%T%x1f%s%x1f%ae%x1f%at%x1f%B", tip, "^" + m})
	if err != nil {
		return nil, err
	}
	var ls []landedCommit
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		f := strings.SplitN(rec, "\x1f", 6)
		if len(f) == 6 {
			l := landedCommit{sha: f[0], tree: f[1], subject: f[2], signature: signature{f[3], f[4]}}
			if m := writtenFor.FindStringSubmatch(f[5]); m != nil {
				l.merge = m[1] + m[2]
			}
			ls = append(ls, l)
		}
	}
	return ls, nil
}

// replaysOf returns whether a landed commit has the author of one of own and
// also its date or subject.
func replaysOf(own []landedCommit) func(landedCommit) bool {
	keys := map[string]bool{}
	for _, c := range own {
		keys[c.subject+"\x00"+c.email] = true
		keys[c.date+"\x00"+c.email] = true
	}
	return func(c landedCommit) bool {
		return keys[c.subject+"\x00"+c.email] || keys[c.date+"\x00"+c.email]
	}
}

// noOriginal is the evidence on a landed commit that replays no single
// original carry.
const noOriginal = "landed with no original carry of the same author and date, or the same author and subject"

// pairCarries matches original carries with the landed commits that
// replay them and returns the landed commits left over.
func pairCarries(g git.Repo, carries []report.Carry, landed []landedCommit) (map[int]landedCommit, []landedCommit, error) {
	var in strings.Builder
	n := 0
	for _, c := range carries {
		if sha := signs(c); sha != "" {
			in.WriteString(sha + "\n")
			n++
		}
	}
	signed := map[string]signature{}
	if n > 0 {
		out, err := g.Run([]byte(in.String()), []string{"log", "--no-walk=unsorted", "--stdin", "--format=%H%x1f%ae%x1f%at"})
		if err != nil {
			return nil, nil, err
		}
		for _, rec := range strings.Split(strings.TrimSpace(git.Text(out)), "\n") {
			f := strings.Split(rec, "\x1f")
			if len(f) != 3 {
				return nil, nil, fmt.Errorf("git log: unexpected record %q", rec)
			}
			signed[f[0]] = signature{f[1], f[2]}
		}
	}
	pairs, rest := pair(carries, signed, landed)
	return pairs, rest, nil
}

// signs is the commit whose author and date carry c lands with, or nothing
// for one that only its merge identifies.
func signs(c report.Carry) string {
	switch cs := c.FoldedCommits(); {
	case c.Kind == report.KindCommit:
		return c.SHA
	case len(cs) == 1 && cs[0].Subject == c.Subject:
		return cs[0].SHA
	}
	return ""
}

// pair matches carries with landed commits: first a carry that holds a merge
// with the commit that names this merge; then in three passes by author,
// author date and subject; by author and date alone, for a reworded
// carry, when one carry and one landed commit are left with them; then by
// author and subject, for a commit written again, such as the one that
// vendors each sync's modules. Matches are taken in order.
func pair(carries []report.Carry, signed map[string]signature, landed []landedCommit) (map[int]landedCommit, []landedCommit) {
	used := make([]bool, len(landed))
	pairs := map[int]landedCommit{}
	open := func(i int) bool {
		_, done := pairs[i]
		return !done && carries[i].Kind != report.KindMerge
	}
	pass := func(match func(c report.Carry, l landedCommit) bool) {
		for i, c := range carries {
			for j := 0; open(i) && j < len(landed); j++ {
				if !used[j] && match(c, landed[j]) {
					used[j], pairs[i] = true, landed[j]
				}
			}
		}
	}
	pass(func(c report.Carry, l landedCommit) bool { return l.merge == c.SHA })
	of := func(c report.Carry) signature { return signed[signs(c)] }
	pass(func(c report.Carry, l landedCommit) bool {
		return of(c) == l.signature && c.Subject == l.subject
	})
	left := map[signature][2]int{}
	for i, c := range carries {
		if open(i) {
			n := left[of(c)]
			left[of(c)] = [2]int{n[0] + 1, n[1]}
		}
	}
	for j, l := range landed {
		if !used[j] {
			n := left[l.signature]
			left[l.signature] = [2]int{n[0], n[1] + 1}
		}
	}
	pass(func(c report.Carry, l landedCommit) bool {
		return of(c) == l.signature && left[l.signature] == [2]int{1, 1}
	})
	pass(func(c report.Carry, l landedCommit) bool {
		return signs(c) != "" && of(c).email == l.email && c.Subject == l.subject
	})
	var rest []landedCommit
	for j, l := range landed {
		if !used[j] {
			rest = append(rest, l)
		}
	}
	return pairs, rest
}
