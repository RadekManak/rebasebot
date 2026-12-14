package plan

import (
	"fmt"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Classify names recovered merge changes with subjects.recovered, tags
// every carry with the policy's classify entries, first match wins, and
// explains the result. It removes no carry: the plan's reproduction
// check replays the whole inventory, and a drop is omitted only after it.
func Classify(p *report.Plan, pol policy.Policy) error {
	for i := range p.Carries {
		c := &p.Carries[i]
		if c.Kind == report.KindRecovered {
			s, err := pol.RecoveredSubject(c.SHA, p.SourceNew, p.DestTip)
			if err != nil {
				return fmt.Errorf("subjects.recovered for merge %s: %w", short(c.SHA), err)
			}
			if s != "" {
				c.Subject = s
			}
		}
		t := pol.Tag(c.Subject)
		c.Tag, c.PRs = t.Tag, t.PRs
		switch {
		case t.Entry > 0 && pol.Classify[t.Entry-1].Default:
			c.Classified = fmt.Sprintf("rebasebot's default classify entry for the commits it writes, after the repository's own, matches subject /%s/", pol.Classify[t.Entry-1].Subject)
		case t.Entry > 0:
			e := pol.Classify[t.Entry-1]
			c.Classified = fmt.Sprintf("classify entry %d (line %d) matches subject /%s/", t.Entry, e.Line, e.Subject)
		default:
			c.Classified = "no classify entry matches the subject"
		}
	}
	if len(pol.Classify) > 0 {
		var es []string
		for i, e := range pol.Classify {
			s := fmt.Sprintf("%d. line %d: /%s/ as %s", i+1, e.Line, e.Subject, e.As)
			if e.Default {
				s = fmt.Sprintf("%d. default: /%s/ as %s", i+1, e.Subject, e.As)
			}
			if e.PR != "" {
				s += " pr " + e.PR
			}
			es = append(es, s)
		}
		p.Explain = append(p.Explain, "Classify, first match wins; unmatched commits are untagged carries: "+strings.Join(es, "; ")+".")
		drops, prs := 0, 0
		for _, c := range p.Carries {
			switch c.Tag {
			case policy.TagDrop:
				drops++
			case policy.TagUpstreamPR:
				prs++
			}
		}
		if drops > 0 {
			p.Explain = append(p.Explain, fmt.Sprintf("%d carries tagged drop replay in the reproduction check, then are omitted from the sync with their diff in the report.", drops))
		}
		if prs > 0 {
			p.Explain = append(p.Explain, fmt.Sprintf("%d carries tagged upstream-pr stay in the replay: this build has no absorbed PR map to show upstream merged them.", prs))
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
