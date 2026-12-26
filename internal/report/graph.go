package report

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// rowState is where one carry stands, in the order the graph's header
// counts them. Each state has one glyph and one color.
type rowState int

const (
	rowClean rowState = iota
	rowOpen
	rowPending
	rowFlagged
	rowBlocked
	rowDropped
)

var rowStates = []struct {
	glyph string
	style style
	count string
}{
	rowClean:   {"✓", green, "clean"},
	rowOpen:    {"▶", cyan, "open"},
	rowPending: {"!", red, "pending"},
	rowFlagged: {"!", yellow, "flagged"},
	rowBlocked: {"·", dim, "blocked"},
	rowDropped: {"−", dim, "dropped"},
}

type graphRow struct {
	state rowState
	sha   string
	text  string
	tag   string
	// plain rows are clean carries with nothing to say, which a long
	// stack folds into one line.
	plain bool
}

// collapseOver is the stack size above which runs of plain clean
// carries fold into one line.
const collapseOver = 12

// graph draws the stack: where it goes, then one row per carry with
// its state, then the trailing preparation commits.
func (p *printer) graph() {
	r := p.r
	if len(r.Results) == 0 {
		return
	}
	rows := make([]graphRow, len(r.Results))
	tally := make([]int, len(rowStates))
	for i, res := range r.Results {
		rows[i] = p.row(res)
		tally[rows[i].state]++
	}
	var parts []string
	for s, n := range tally {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, rowStates[s].count))
		}
	}
	p.gap()
	stack := Plural(len(rows), "carry", "carries")
	if arranged(r) {
		commits := 0
		for _, res := range r.Results {
			if res.ReplayedSHA != "" {
				commits++
			}
		}
		stack += " as " + Plural(commits, "commit", "commits")
	}
	head := fmt.Sprintf("  [%s, oldest → newest: %s]", stack, strings.Join(parts, ", "))
	if r.Plan.Merge() {
		head = fmt.Sprintf("  [one merge: %s]", strings.Join(parts, ", "))
	}
	p.write(p.paint(p.route(), bold) + p.paint(head, dim))
	width := len(fmt.Sprintf("%d/%d", len(rows), len(rows)))
	for i := 0; i < len(rows); i++ {
		j := i
		for len(rows) > collapseOver && j < len(rows)-1 && i > 0 && rows[j].plain {
			j++
		}
		if j-i >= 2 {
			p.write(p.paint(fmt.Sprintf("    … %d clean carries (%d/%d–%d/%d) …", j-i, i+1, len(rows), j, len(rows)), dim))
			i = j - 1
			continue
		}
		row := rows[i]
		st := rowStates[row.state]
		num := fmt.Sprintf("%*s", width, fmt.Sprintf("%d/%d", i+1, len(rows)))
		line := "  " + p.paint(num, dim) + " " + p.paint(st.glyph, st.style) + " " + p.paint(row.sha, dim) + " " + row.text
		if row.tag != "" {
			line += "  " + p.paint("["+row.tag+"]", st.style)
		}
		p.write(line)
	}
	for _, pr := range r.Preparation {
		if pr.Status == PrepCommitted {
			p.write("  + " + p.paint(abbrev(pr.Commit), dim) + " " + clip(pr.Subject) + "  " + p.paint("["+pr.Name+"]", dim))
		} else {
			p.write("  + " + pr.Name + "  " + p.paint("["+pr.Status+"]", dim))
		}
	}
}

// route is the graph's header: the destination and the upstream it
// replays onto, by name when one is known.
func (p *printer) route() string {
	r := p.r
	dest := abbrev(r.Inputs.DestTip)
	if p.o.DestRef != "" {
		dest = p.o.DestRef + " (" + dest + ")"
	}
	onto := abbrev(r.Inputs.Onto)
	if a := r.Inputs.OntoArg; a != "" && !strings.HasPrefix(r.Inputs.Onto, a) {
		onto = strings.TrimPrefix(strings.TrimPrefix(a, "refs/remotes/"), "refs/heads/") + " (" + onto + ")"
	}
	return dest + " → onto " + onto
}

func (p *printer) row(res Result) graphRow {
	r := p.r
	g := graphRow{sha: abbrev(res.Carry.SHA), text: clip(res.Carry.Subject)}
	open := count(res.Checks, Check.Open)
	switch {
	case r.Repair != nil && r.Repair.Carry == res.Carry.SHA:
		g.state, g.tag = rowOpen, "open in a repair worktree"
		if res.Outcome == Pending {
			g.tag += "; " + conflictTag(res.Conflicts)
		}
	case res.Outcome == Pending:
		g.state, g.tag = rowPending, conflictTag(res.Conflicts)
	case len(res.BlockedBy) > 0:
		g.state, g.tag = rowBlocked, "waits on "+shorts(res.BlockedBy, 3)
	case res.Outcome == Dropped:
		g.state, g.tag = rowDropped, "dropped"
		for _, d := range r.Decisions {
			if d.Kind == DecisionDrop && d.Status == DecisionActive && d.Carry == res.Carry.SHA {
				g.tag = "dropped by " + d.ID
			}
		}
	case open > 0:
		g.state, g.tag = rowFlagged, Plural(open, "finding", "findings")
	default:
		g.state = rowClean
		switch res.Outcome {
		case Rule:
			g.tag = "settled by a rule"
		case Empty:
			g.tag = "empty"
		case Proposed:
			g.tag = "resolved"
		default:
			g.plain = true
		}
	}
	shape := ""
	switch {
	case res.SquashedInto != "":
		g.text = "↳ " + g.text
		shape = res.ArrangeOp + " into " + abbrev(res.SquashedInto)
	case res.RewordedSubject != "":
		g.text = clip(res.RewordedSubject)
		shape = "reworded from: " + clip(res.Carry.Subject)
	}
	if shape != "" {
		g.plain = false
		g.tag = strings.TrimPrefix(g.tag+"; "+shape, "; ")
	}
	return g
}

// arranged reports whether an active arrangement shapes the commits.
func arranged(r *Report) bool {
	for _, d := range r.Decisions {
		if d.Kind == DecisionArrange && d.Status == DecisionActive {
			return true
		}
	}
	return false
}

func conflictTag(cs []Conflict) string {
	if len(cs) == 0 {
		return "conflict"
	}
	ps := make([]string, 0, 2)
	for _, c := range cs[:min(2, len(cs))] {
		ps = append(ps, c.Path)
	}
	s := "conflict: " + strings.Join(ps, ", ")
	if len(cs) > 2 {
		s += fmt.Sprintf(" +%d more", len(cs)-2)
	}
	return s
}

// clip keeps a subject to one short line.
func clip(s string) string { return Clip(s, 60) }

// Clip cuts s to n characters, the last of which is then an ellipsis.
func Clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
