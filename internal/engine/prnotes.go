package engine

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// maxPRNotes bounds the optional review notes in the PR body, so they
// leave room for the carries and what needs a decision. maxPRTriage
// bounds what triage said about one group there.
const (
	maxPRNotes  = 15000
	maxPRTriage = 1500
)

// codeSpan shows text an advisory command wrote as inline code, where
// GitHub renders no Markdown, HTML, reference or mention. The fence is
// longer than any run of backticks inside. A zero-width joiner keeps the
// marks of an HTML comment from reading as one, as rebasebot finds its
// own section and record in the body by them.
func codeSpan(s string) string {
	s = plain(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "<!--", "<!-\u200d-")
	s = strings.ReplaceAll(s, "-->", "-\u200d->")
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

// prAdvice is the line near the top of the PR body that counts the notes
// and says why there is no analysis.
func prAdvice(r *report.Report) string {
	var out string
	if n := r.ReviewNotes(); n > 0 {
		out = plural(n, "optional review note", "optional review notes") + ". Notes do not affect readiness.\n\n"
	}
	return out + unavailable(r)
}

// unavailable says why the analysis has no result, or nothing.
func unavailable(r *report.Report) string {
	if r.Analysis == nil || r.Analysis.Status != report.AdvisoryUnavailable {
		return ""
	}
	return "Analysis unavailable: " + codeSpan(r.Analysis.Reason) + ". Required checks ran without it.\n\n"
}

// prNotes lists the advisory notes under their original carry, with
// where each cited line came from and what triage said. A note that does
// not fit in maxPRNotes is counted.
func prNotes(r *report.Report, rv prReviews) string {
	var b strings.Builder
	left := 0
	group := func(name string, cs []report.Check, groups ...string) {
		wrote := false
		// add writes a line of the group while there is room for it.
		add := func(s string) bool {
			if !wrote {
				s = "- " + name + "\n" + s
			}
			if b.Len()+len(s) > maxPRNotes {
				return false
			}
			b.WriteString(s)
			wrote = true
			return true
		}
		for _, c := range cs {
			if c.Advisory() && !add(prNote(c, rv)) {
				left++
			}
		}
		if !wrote {
			return
		}
		for _, g := range groups {
			t := r.TriageOf(g)
			if t == nil {
				continue
			}
			about := "Triage"
			if len(groups) > 1 && g != report.GroupFinal {
				about += " of " + g
			}
			switch {
			case t.Status == report.AdvisoryUnavailable:
				add(fmt.Sprintf("  - %s unavailable: %s\n", about, codeSpan(t.Reason)))
			case t.Text != "":
				if !add(fmt.Sprintf("  - %s: %s\n", about, prTriage(t.Text))) {
					add(fmt.Sprintf("  - %s is not shown here.\n", about))
				}
			}
		}
	}
	for _, res := range r.Results {
		group(short(res.Carry.SHA)+" · "+codeSpan(res.Carry.Subject), res.Checks, r.GroupOf(res))
	}
	group("Final tree", r.FinalChecks, report.GroupRegenerate, report.GroupRefresh, report.GroupFinal)
	if left > 0 {
		fmt.Fprintf(&b, "\n%s not shown here; rebasebot report --json --full shows every note.\n", plural(left, "more optional review note is", "more optional review notes are"))
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nOptional review notes:\n\n" + b.String()
}

// prNote is one note and the lines it cites.
func prNote(c report.Check, rv prReviews) string {
	lead := c.Name
	if c.Name == report.CheckAnalysis {
		lead = c.Kind
	}
	if c.Path != "" && len(c.Cites) == 0 {
		lead += " " + codeSpan(c.Path)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  - %s: %s\n", lead, codeSpan(c.Evidence))
	for _, ct := range c.Cites {
		where := codeSpan(ct.Where())
		if rv.linesURL != nil {
			where = "[" + where + "](" + rv.linesURL(ct) + ")"
		}
		fmt.Fprintf(&b, "    - %s at %s, %s\n", where, short(ct.Commit), ct.Origin(short))
	}
	return b.String()
}

// prTriage shows each line triage wrote as code, up to maxPRTriage
// characters.
func prTriage(text string) string {
	var out []string
	room := maxPRTriage
	for _, l := range strings.Split(text, "\n") {
		rs := []rune(l)
		if len(rs) > room {
			if room > 0 {
				out = append(out, codeSpan(string(rs[:room])+"..."))
			}
			out = append(out, "The rest is not shown here; rebasebot report shows it.")
			break
		}
		room -= len(rs)
		out = append(out, codeSpan(l))
	}
	return strings.Join(out, "<br>")
}

// linesURL links cited lines in the file as their commit has it.
func linesURL(repoURL string, ct report.Cite) string {
	segs := strings.Split(ct.Path, "/")
	for i, s := range segs {
		// GitHub's own links escape parentheses, which would end this one.
		segs[i] = strings.NewReplacer("(", "%28", ")", "%29").Replace(url.PathEscape(s))
	}
	u := fmt.Sprintf("%s/blob/%s/%s?plain=1#L%d", repoURL, ct.Commit, strings.Join(segs, "/"), ct.Line)
	if ct.EndLine > ct.Line {
		u += fmt.Sprintf("-L%d", ct.EndLine)
	}
	return u
}

// noteAnnotations puts each analyzer note on the lines of the published
// head it cites. A location that is not on the head has no annotation, as
// its line number would point at other code there.
func noteAnnotations(r *report.Report) []forge.Annotation {
	var out []forge.Annotation
	for _, res := range r.Results {
		for _, c := range res.Checks {
			if c.Name != report.CheckAnalysis || !c.Advisory() {
				continue
			}
			seen := map[report.Place]bool{}
			for _, ct := range c.Cites {
				if ct.Head != nil && !seen[*ct.Head] {
					seen[*ct.Head] = true
					out = append(out, forge.Annotation{Path: ct.Head.Path, Line: ct.Head.Line, Level: "notice",
						Message: fmt.Sprintf("Optional review note on %s · %s, %s: %s", short(res.Carry.SHA), plain(res.Carry.Subject), c.Kind, plain(c.Evidence))})
				}
			}
		}
	}
	return out
}
