package plan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Classify names recovered merge changes with subjects.recovered, tags
// every carry with the policy's classify entries, first match wins, and
// explains the result. An upstream-pr carry is absorbed when onto's
// history merged one of its PRs and has not reverted it. Classify removes
// no carry: the plan's reproduction check replays the whole inventory, and
// a drop or an absorbed carry is omitted only after it. The changes that a
// folded carry stands for are classified each on their own, and settleFold
// then decides about the carry.
func Classify(g git.Repo, p *report.Plan, pol policy.Policy) error {
	var each []*report.Carry
	for i := range p.Carries {
		c := &p.Carries[i]
		each = append(each, c)
		for j := range c.Folds {
			each = append(each, &c.Folds[j])
		}
	}
	byTrailer := slices.ContainsFunc(pol.Classify, func(e policy.Classify) bool { return e.Trailer != "" })
	var trailers map[string][]policy.Trailer
	if byTrailer {
		var err error
		if trailers, err = commitTrailers(g, each); err != nil {
			return err
		}
	}
	own := map[string][]string{}
	for _, c := range each {
		var alone *report.Carry
		if c.Kind == report.KindFolded {
			paths, err := MergeOnly(g, *c)
			if err != nil {
				return err
			}
			own[c.SHA] = paths
			// A carry that is one commit as the merge settled it keeps the
			// name of that commit, so that the policy reads it the same way
			// once it has landed.
			if cs := c.FoldedCommits(); len(cs) == 1 && len(paths) == 0 {
				alone = &cs[0]
			}
		}
		switch {
		case alone != nil:
			c.Subject, c.Author = alone.Subject, alone.Author
		case c.Kind == report.KindRecovered || c.Kind == report.KindFolded:
			s, err := pol.RecoveredSubject(c.SHA, p.SourceNew, p.DestTip)
			if err != nil {
				return fmt.Errorf("subjects.recovered for merge %s: %w", short(c.SHA), err)
			}
			if s != "" {
				c.Subject = s
			}
		}
		var trs []policy.Trailer
		if c.Kind == report.KindCommit {
			trs = trailers[c.SHA]
		} else if alone != nil {
			trs = trailers[alone.SHA]
		}
		t := pol.TagCommit(c.Subject, trs)
		c.Tag, c.PRs = t.Tag, t.PRs
		c.AbsorbedPR, c.AbsorbedBy, c.Reverted = 0, "", ""
		switch {
		case t.Entry > 0 && pol.Classify[t.Entry-1].Default:
			c.Classified = fmt.Sprintf("rebasebot's default classify entry for the commits it writes, after the repository's own, matches subject /%s/", pol.Classify[t.Entry-1].Subject)
		case t.Entry > 0 && pol.Classify[t.Entry-1].Trailer != "":
			e := pol.Classify[t.Entry-1]
			c.Classified = fmt.Sprintf("classify entry %d (line %d) matches trailer %s", t.Entry, e.Line, e.Trailer)
		case t.Entry > 0:
			e := pol.Classify[t.Entry-1]
			c.Classified = fmt.Sprintf("classify entry %d (line %d) matches subject /%s/", t.Entry, e.Line, e.Subject)
		case byTrailer:
			c.Classified = "no classify entry matches"
		default:
			c.Classified = "no classify entry matches the subject"
		}
	}
	var prs []int
	for _, c := range each {
		if c.Tag == policy.TagUpstreamPR {
			for _, n := range c.PRs {
				if !slices.Contains(prs, n) {
					prs = append(prs, n)
				}
			}
		}
	}
	p.Absorbed = nil
	if len(prs) > 0 && p.SourceNew != "" {
		found, reverted, err := absorbedPRs(g, p.SourceNew, prs)
		if err != nil {
			return err
		}
		if len(found) > 0 {
			p.Absorbed = found
		}
		for _, c := range each {
			if c.Tag != policy.TagUpstreamPR {
				continue
			}
			for _, n := range c.PRs {
				if sha, ok := p.Absorbed[n]; ok {
					c.AbsorbedPR, c.AbsorbedBy, c.Reverted = n, sha, ""
					break
				}
				if c.Reverted == "" {
					c.Reverted = reverted[n]
				}
			}
		}
	}
	for i := range p.Carries {
		if c := &p.Carries[i]; c.Kind == report.KindFolded {
			settleFold(c, own[c.SHA])
		}
	}
	if len(pol.Classify) > 0 {
		var es []string
		for i, e := range pol.Classify {
			s := fmt.Sprintf("%d. line %d: /%s/ as %s", i+1, e.Line, e.Subject, e.As)
			switch {
			case e.Default:
				s = fmt.Sprintf("%d. default: /%s/ as %s", i+1, e.Subject, e.As)
			case e.Trailer != "":
				s = fmt.Sprintf("%d. line %d: trailer %s as %s", i+1, e.Line, e.Trailer, e.As)
			}
			if e.PR != "" {
				s += " pr " + e.PR
			}
			es = append(es, s)
		}
		p.Explain = append(p.Explain, "Classify, first match wins; unmatched commits are untagged carries: "+strings.Join(es, "; ")+".")
		drops, absorbed, kept, reverted := 0, 0, 0, 0
		for _, c := range p.Carries {
			switch {
			case c.Tag == policy.TagDrop:
				drops++
			case c.Absorbed():
				absorbed++
			case c.Reverted != "":
				reverted++
			case c.Tag == policy.TagUpstreamPR:
				kept++
			}
		}
		if drops > 0 {
			p.Explain = append(p.Explain, fmt.Sprintf("%d carries tagged drop replay in the reproduction check, then are omitted from the sync with their diff in the report.", drops))
		}
		if absorbed > 0 {
			p.Explain = append(p.Explain, fmt.Sprintf("%d carries tagged upstream-pr have their PR merged in %s; they replay in the reproduction check, then are omitted from the sync with their diff in the report.", absorbed, short(p.SourceNew)))
		}
		if kept > 0 {
			p.Explain = append(p.Explain, fmt.Sprintf("%d carries tagged upstream-pr stay in the replay: none of their PRs is merged in %s.", kept, short(p.SourceNew)))
		}
		if reverted > 0 {
			p.Explain = append(p.Explain, fmt.Sprintf("%d carries tagged upstream-pr stay in the replay: upstream merged their PR and then reverted it.", reverted))
		}
	}
	if len(pol.Rules) > 0 {
		var rs []string
		for i, r := range pol.Rules {
			s := fmt.Sprintf("%d. line %d: %s as %s", i+1, r.Line, strings.Join(r.Paths, ", "), r.As)
			if r.Driver != "" {
				s += " (" + r.Driver + ")"
			}
			rs = append(rs, s)
		}
		p.Explain = append(p.Explain, "Path rules, first match wins, settle only conflicted paths, and Git's own merge is kept for comparison: "+strings.Join(rs, "; ")+".")
	}
	return nil
}

// settleFold decides about a folded carry from what the policy says of its
// commits. own are the paths where the merge has changes of its own, which
// no policy names. The carry goes when each commit goes and there are none
// of those. When only some go, nothing can take them out of the carry: it
// stays whatever its own subject says, and a check names them.
func settleFold(c *report.Carry, own []string) {
	cs := c.FoldedCommits()
	gone := 0
	for _, x := range cs {
		if x.Omitted() {
			gone++
		}
	}
	switch all := gone > 0 && gone == len(cs) && len(own) == 0; {
	case all && c.Omitted():
	case all:
		c.Tag, c.PRs, c.AbsorbedPR, c.AbsorbedBy = policy.TagDrop, nil, 0, ""
		c.Classified = "the tags of all its commits (" + tagsOf(cs) + ")"
	case c.Omitted() && len(cs) > 0:
		c.Tag, c.PRs, c.AbsorbedPR, c.AbsorbedBy = policy.TagUntagged, nil, 0, ""
		c.Classified = "the tags of its commits (" + tagsOf(cs) + "), of which the policy keeps some or the merge has changes of its own"
	case len(cs) > 1 || len(cs) == 1 && len(own) > 0:
		c.Classified += "; the tags of its commits are " + tagsOf(cs)
	}
}

// tagsOf lists the tags of a few commits and counts those of many.
func tagsOf(cs []report.Carry) string {
	label := func(c report.Carry) string {
		if c.Absorbed() {
			return fmt.Sprintf("%s, with #%d merged upstream", c.Label(), c.AbsorbedPR)
		}
		return c.Label()
	}
	var tags []string
	if len(cs) <= 3 {
		for _, c := range cs {
			tags = append(tags, short(c.SHA)+" "+label(c))
		}
		return strings.Join(tags, "; ")
	}
	n := map[string]int{}
	for _, c := range cs {
		if n[label(c)]++; n[label(c)] == 1 {
			tags = append(tags, label(c))
		}
	}
	for i, t := range tags {
		tags[i] = fmt.Sprintf("%d %s", n[t], t)
	}
	return strings.Join(tags, "; ")
}

// commitTrailers reads the trailers of every commit carry in one git
// call, keyed by commit.
func commitTrailers(g git.Repo, carries []*report.Carry) (map[string][]policy.Trailer, error) {
	var in strings.Builder
	for _, c := range carries {
		if c.Kind == report.KindCommit {
			in.WriteString(c.SHA + "\n")
		}
	}
	if in.Len() == 0 {
		return nil, nil
	}
	out, err := g.Run([]byte(in.String()), []string{"log", "--no-walk=unsorted", "--stdin", "-z", "--format=%H%x1f%(trailers:only,unfold)"})
	if err != nil {
		return nil, fmt.Errorf("reading the carries' trailers: %w", err)
	}
	m := map[string][]policy.Trailer{}
	for _, rec := range strings.Split(string(out), "\x00") {
		sha, raw, ok := strings.Cut(strings.TrimLeft(rec, "\n"), "\x1f")
		if !ok {
			continue
		}
		m[sha] = policy.ParseTrailers(raw)
	}
	return m, nil
}
