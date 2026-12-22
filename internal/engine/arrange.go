package engine

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// activeArrangement is the arrangement the session replays with, or nil
// for plan order. The newest active arrange decision wins.
func activeArrangement(r *report.Report) *report.Decision {
	for k := len(r.Decisions) - 1; k >= 0; k-- {
		d := &r.Decisions[k]
		if d.Kind == report.DecisionArrange && d.Status == report.DecisionActive && d.Arrangement != nil {
			return d
		}
	}
	return nil
}

// orderedCarries is the replay order: the plan's, or the active
// arrangement's carries followed by the planned carries it leaves out,
// such as dropped ones, in plan order. Every planned carry appears once,
// so each still gets a result. The plan itself never changes.
func orderedCarries(r *report.Report) []report.Carry {
	d := activeArrangement(r)
	if d == nil {
		return r.Plan.Carries
	}
	out := make([]report.Carry, 0, len(r.Plan.Carries))
	seen := map[string]bool{}
	for _, e := range d.Arrangement.Entries {
		if c, ok := planned(r, e.Carry); ok && !seen[c.SHA] {
			seen[c.SHA] = true
			out = append(out, c)
		}
	}
	for _, c := range r.Plan.Carries {
		if !seen[c.SHA] {
			out = append(out, c)
		}
	}
	return out
}

// planned finds a planned carry by its full SHA.
func planned(r *report.Report, sha string) (report.Carry, bool) {
	k := slices.IndexFunc(r.Plan.Carries, func(c report.Carry) bool { return c.SHA == sha })
	if k < 0 {
		return report.Carry{}, false
	}
	return r.Plan.Carries[k], true
}

// carryOf is the planned carry behind result i.
func carryOf(r *report.Report, i int) report.Carry {
	c, _ := planned(r, r.Results[i].Carry.SHA)
	return c
}

// shapesFor gives replay.Write the active arrangement's shape for each
// of carries, or nil when no arrangement is active. A carry the
// arrangement leaves out is a pick.
func shapesFor(r *report.Report, carries []report.Carry) []replay.Shape {
	d := activeArrangement(r)
	if d == nil {
		return nil
	}
	by := map[string]report.ArrangeEntry{}
	for _, e := range d.Arrangement.Entries {
		by[e.Carry] = e
	}
	shapes := make([]replay.Shape, len(carries))
	for i, c := range carries {
		e, ok := by[c.SHA]
		if !ok {
			e.Op = report.ArrangePick
		}
		shapes[i] = replay.Shape{Op: e.Op, Message: e.Message}
	}
	return shapes
}

// groupsOf splits r's results into the commits they are written as.
func groupsOf(r *report.Report) [][]int {
	carries := make([]report.Carry, len(r.Results))
	for i, res := range r.Results {
		carries[i] = report.Carry{SHA: res.Carry.SHA}
	}
	return replay.Groups(shapesFor(r, carries), len(r.Results))
}

// groupAt is the group that holds result i.
func groupAt(r *report.Report, i int) []int {
	for _, g := range groupsOf(r) {
		if slices.Contains(g, i) {
			return g
		}
	}
	return []int{i}
}

// kept lists the members of a group that are not dropped.
func kept(r *report.Report, grp []int) []int {
	var out []int
	for _, i := range grp {
		if r.Results[i].Outcome != report.Dropped {
			out = append(out, i)
		}
	}
	return out
}

// writeSteps writes the steps commit: one tree whose entries, named by
// object ID, are the parent and result trees of every carry folded with
// others into one commit. The commit is the same for the same trees, and
// there is none when nothing is folded.
func writeSteps(g git.Repo, r *report.Report) (string, error) {
	var trees []string
	for _, grp := range groupsOf(r) {
		if ks := kept(r, grp); len(ks) > 1 {
			for _, k := range ks {
				trees = append(trees, r.Results[k].ParentTree, r.Results[k].FinalTree)
			}
		}
	}
	trees = slices.DeleteFunc(trees, func(t string) bool { return t == "" })
	if len(trees) == 0 {
		return "", nil
	}
	slices.Sort(trees)
	var b strings.Builder
	for _, t := range slices.Compact(trees) {
		fmt.Fprintf(&b, "040000 tree %s\t%s\n", t, t)
	}
	tree, err := g.Run([]byte(b.String()), []string{"mktree"})
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("rebasebot steps of session %s\n\nThe trees between the carries an arrangement folds into one commit.\n", r.Session.ID)
	out, err := g.RunEnv(committerEnv(r), []byte(msg), []string{"commit-tree", strings.TrimSpace(string(tree))})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// committerEnv pins a written commit's author and committer to the
// session's committer, so the same content is the same commit.
func committerEnv(r *report.Report) []string {
	c := r.Inputs.Committer
	return []string{"GIT_AUTHOR_NAME=" + c.Name, "GIT_AUTHOR_EMAIL=" + c.Email, "GIT_AUTHOR_DATE=" + c.Date,
		"GIT_COMMITTER_NAME=" + c.Name, "GIT_COMMITTER_EMAIL=" + c.Email, "GIT_COMMITTER_DATE=" + c.Date}
}

// ArrangeOptions are the choices of arrange.
type ArrangeOptions struct {
	// Todo is the todo to apply. Nil with Reset undoes the arrangement.
	Todo *string
	// Reset restores plan order.
	Reset bool
	// DryRun replays and verifies in memory and saves nothing.
	DryRun bool
}

// todoHelp is the guide an interactive todo ends with.
const todoHelp = `
# Arrange the commits this session writes, oldest first. One carry per line:
#   pick <sha>              keep the carry as its own commit
#   reword <sha> <subject>  keep it as its own commit with a new subject; lines
#                           right after it that start with | are the body
#   squash <sha>            fold it into the commit above; append its message
#   fixup <sha>             fold it into the commit above; drop its message
# Move lines to reorder commits. Every carry must stay, exactly once: every
# carry still replays and is verified on its own. To leave a carry out, run
# rebasebot drop <sha> --reason "..." instead.
# Save the file unchanged, or delete every line, to change nothing.
`

// ArrangeTodo renders the session's current arrangement, or plan order,
// as an editable todo, with the guide when help is set. It changes
// nothing.
func ArrangeTodo(dir, stateDir string, help bool) (string, *report.Report, error) {
	s, err := open(dir, stateDir, "arrange", false)
	if err != nil {
		return "", nil, err
	}
	if err := s.replayed(); err != nil {
		return "", nil, err
	}
	t := todoText(s.r)
	if help {
		t += todoHelp
	}
	return t, s.r, nil
}

// todoEntries is the arrangement in effect as entries over the carries
// that are not dropped: the active arrangement's, or plan order. A fold
// with nothing above it to fold into reads as a pick.
func todoEntries(r *report.Report) []report.ArrangeEntry {
	by := map[string]report.ArrangeEntry{}
	if d := activeArrangement(r); d != nil {
		for _, e := range d.Arrangement.Entries {
			by[e.Carry] = e
		}
	}
	var out []report.ArrangeEntry
	for _, c := range orderedCarries(r) {
		if dropped(r, c) {
			continue
		}
		e, ok := by[c.SHA]
		if !ok || len(out) == 0 && (e.Op == report.ArrangeSquash || e.Op == report.ArrangeFixup) {
			e = report.ArrangeEntry{Op: report.ArrangePick, Carry: c.SHA}
		}
		out = append(out, e)
	}
	return out
}

func dropped(r *report.Report, c report.Carry) bool {
	return activeDrop(r, c.SHA) != nil || classifiedDrop(r, c)
}

// todoText renders the todo: one line per carry that is not dropped,
// reword bodies as | lines, then the dropped carries as comments.
func todoText(r *report.Report) string {
	var b strings.Builder
	for _, e := range todoEntries(r) {
		c, _ := planned(r, e.Carry)
		if e.Op != report.ArrangeReword {
			fmt.Fprintf(&b, "%s %s %s\n", e.Op, short(c.SHA), report.OneLine(c.Subject))
			continue
		}
		subject, body, _ := strings.Cut(strings.TrimRight(e.Message, "\n"), "\n")
		fmt.Fprintf(&b, "reword %s %s\n", short(c.SHA), subject)
		if body = strings.TrimPrefix(body, "\n"); body != "" {
			for _, l := range strings.Split(body, "\n") {
				b.WriteString(strings.TrimRight("| "+l, " ") + "\n")
			}
		}
	}
	for _, c := range r.Plan.Carries {
		if d := activeDrop(r, c.SHA); d != nil {
			fmt.Fprintf(&b, "# dropped %s %s (decision %s: %s)\n", short(c.SHA), report.OneLine(c.Subject), d.ID, report.OneLine(d.Reason))
		} else if classifiedDrop(r, c) {
			fmt.Fprintf(&b, "# classified drop %s %s (%s)\n", short(c.SHA), report.OneLine(c.Subject), c.Classified)
		}
	}
	return b.String()
}

// parseTodo reads a todo into an arrangement of every carry that is not
// dropped. It fails closed, naming the line, on anything it cannot read
// exactly: an unknown or dropping action, a carry that is missing,
// repeated, unknown, ambiguous or dropped, a fold with nothing above it,
// or a body line outside a reword.
func parseTodo(r *report.Report, todo string) ([]report.ArrangeEntry, error) {
	var out []report.ArrangeEntry
	line := map[string]int{}
	start := report.Action{Command: "rebasebot arrange --print", Description: "print the current todo to start from"}
	fail := func(n int, format string, a ...any) error {
		return &AmbiguousError{Msg: fmt.Sprintf("todo line %d: ", n) + fmt.Sprintf(format, a...) + "; nothing changed", Choices: []report.Action{start}}
	}
	reword := false
	for k, l := range strings.Split(todo, "\n") {
		n := k + 1
		t := strings.TrimSpace(l)
		if body, ok := strings.CutPrefix(strings.TrimLeft(l, " \t"), "|"); ok {
			if !reword {
				return nil, fail(n, "a | body line must follow a reword line or another body line")
			}
			e := &out[len(out)-1]
			e.Message += strings.TrimPrefix(strings.TrimRight(body, "\r"), " ") + "\n"
			continue
		}
		reword = false
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		f := strings.Fields(t)
		op := map[string]string{"pick": report.ArrangePick, "p": report.ArrangePick, "reword": report.ArrangeReword, "r": report.ArrangeReword,
			"squash": report.ArrangeSquash, "s": report.ArrangeSquash, "fixup": report.ArrangeFixup, "f": report.ArrangeFixup}[f[0]]
		switch {
		case f[0] == "drop" || f[0] == "d":
			sha := "<sha>"
			if len(f) > 1 {
				sha = quote(f[1])
			}
			return nil, &AmbiguousError{Msg: fmt.Sprintf("todo line %d: arrange never drops a carry; record why with rebasebot drop instead; nothing changed", n),
				Choices: []report.Action{{Command: "rebasebot drop " + sha + ` --reason "explain why"`, Description: "omit the carry from this sync with a reason the session keeps, then arrange the rest"}}}
		case op == "":
			return nil, fail(n, "unknown action %q; use pick, reword, squash or fixup", f[0])
		case len(f) < 2:
			return nil, fail(n, "%s needs a carry SHA", op)
		}
		c, err := findCarry(r.Plan.Carries, f[1])
		if err != nil {
			var amb *AmbiguousError
			if errors.As(err, &amb) {
				amb.Msg = fmt.Sprintf("todo line %d: %s; nothing changed", n, amb.Msg)
				return nil, amb
			}
			return nil, fail(n, "%v", err)
		}
		if d := activeDrop(r, c.SHA); d != nil {
			return nil, &AmbiguousError{Msg: fmt.Sprintf("todo line %d: %s is dropped in this session (decision %s); remove the line, or restore the carry first; nothing changed", n, short(c.SHA), d.ID),
				Choices: []report.Action{{Command: "rebasebot drop --undo " + short(c.SHA), Description: "restore it, then arrange it"}}}
		}
		if classifiedDrop(r, c) {
			msg, a := classifyOmitted(r, c)
			return nil, &AmbiguousError{Msg: fmt.Sprintf("todo line %d: %s; remove the line; nothing changed", n, msg), Choices: []report.Action{a}}
		}
		if m, ok := line[c.SHA]; ok {
			return nil, fail(n, "%s · %s is already on line %d; list each carry exactly once", short(c.SHA), c.Subject, m)
		}
		if len(out) == 0 && (op == report.ArrangeSquash || op == report.ArrangeFixup) {
			return nil, fail(n, "%s folds %s into the commit above it, and there is none; the first carry must be pick or reword", op, short(c.SHA))
		}
		e := report.ArrangeEntry{Op: op, Carry: c.SHA}
		if op == report.ArrangeReword {
			subject := strings.TrimSpace(strings.Join(f[2:], " "))
			if subject == "" {
				return nil, fail(n, "reword %s needs the new subject after the SHA", short(c.SHA))
			}
			e.Message = subject + "\n"
			reword = true
		}
		line[c.SHA] = n
		out = append(out, e)
	}
	var missing []string
	for _, c := range r.Plan.Carries {
		if _, ok := line[c.SHA]; !ok && !dropped(r, c) {
			missing = append(missing, short(c.SHA)+" · "+c.Subject)
		}
	}
	if len(missing) > 0 {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("the todo leaves out %s (%s); arrange never drops code, so list every carry exactly once; nothing changed",
			plural(len(missing), "carry", "carries"), strings.Join(limit(missing, 5), "; ")),
			Choices: []report.Action{start, {Command: "rebasebot drop <sha> --reason \"explain why\"", Description: "omit a carry on purpose, with a reason the session keeps"}}}
	}
	for k := range out {
		out[k].Message = rewordMessage(out[k].Message)
	}
	return out, nil
}

// rewordMessage is a subject line, then, when the body has text, a blank
// line and the body without trailing blank lines.
func rewordMessage(m string) string {
	if m == "" {
		return ""
	}
	subject, body, _ := strings.Cut(m, "\n")
	body = strings.TrimRight(body, "\n ")
	if strings.TrimSpace(body) == "" {
		return subject + "\n"
	}
	return subject + "\n\n" + strings.TrimLeft(body, "\n") + "\n"
}

// planOrder reports whether entries pick every carry that is not dropped
// in plan order, which is the same as no arrangement.
func planOrder(r *report.Report, entries []report.ArrangeEntry) bool {
	k := 0
	for _, c := range r.Plan.Carries {
		if dropped(r, c) {
			continue
		}
		if k >= len(entries) || entries[k].Carry != c.SHA || entries[k].Op != report.ArrangePick {
			return false
		}
		k++
	}
	return k == len(entries)
}

// Arrange records, previews or undoes how the session's carries are
// written as commits: their order, which fold into one commit, and new
// messages. Every carry still replays and is verified on its own, and
// each written commit is checked against the replays it holds.
func Arrange(dir, stateDir string, o ArrangeOptions) (out *report.Report, err error) {
	s, err := open(dir, stateDir, "arrange", true)
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	defer func() { err = s.scopeErr(err) }()
	r := s.r
	if err := s.replayed(); err != nil {
		return nil, err
	}
	active := activeArrangement(r)
	var entries []report.ArrangeEntry
	if !o.Reset {
		if o.Todo == nil {
			return nil, errors.New("arrange needs a todo; pass --file <path> or run it interactively")
		}
		if entries, err = parseTodo(r, *o.Todo); err != nil {
			return nil, err
		}
		if active != nil && slices.Equal(entries, todoEntries(r)) {
			r.Summary = append(r.Summary, fmt.Sprintf("The todo matches the active arrangement (decision %s). Nothing changed.", active.ID))
			r.NextActions = arrangeActions(r)
			return r, nil
		}
		if planOrder(r, entries) {
			entries = nil
		}
	}
	if entries == nil && active == nil {
		r.Summary = append(r.Summary, "No arrangement is active; the carries are written in plan order. Nothing changed.")
		r.NextActions = arrangeActions(r)
		return r, nil
	}
	if rep := r.Repair; rep != nil && exists(rep.Worktree) {
		if err := s.owned(rep); err != nil {
			return nil, err
		}
		st, err := state(rep)
		if err != nil {
			return nil, err
		}
		if s.unsaved(rep, st) {
			return nil, &AmbiguousError{Msg: fmt.Sprintf("%s has unsaved edits for %s, and arranging replays every carry; nothing changed", rep.Worktree, short(rep.Carry)),
				Choices: []report.Action{
					{Command: "rebasebot continue", Description: "save and verify those edits first, then arrange"},
					{Command: "rebasebot next --reset", Description: "set them aside in a backup ref, then arrange"},
				}}
		}
	}
	if o.DryRun {
		restore, err := keepRefs(s.g, "refs/rebasebot/")
		if err != nil {
			return nil, err
		}
		defer restore()
	} else if rep := r.Repair; rep != nil {
		if err := s.setAside(rep); err != nil {
			return nil, err
		}
		r.Repair = nil
	}
	who, err := actor(s.g)
	if err != nil {
		return nil, err
	}
	id := ""
	if active != nil {
		active.Status, active.Note = report.DecisionSuperseded, "a newer arrangement replaced it"
		if entries == nil {
			active.Status, active.Note = report.DecisionUndone, "undone with arrange --reset"
			if !o.Reset {
				active.Note = "undone by a todo in plan order"
			}
		}
	}
	if entries != nil {
		id = nextDecisionID(r)
		commits := 0
		for _, e := range entries {
			if e.Op != report.ArrangeSquash && e.Op != report.ArrangeFixup {
				commits++
			}
		}
		r.Decisions = append(r.Decisions, report.Decision{ID: id, Kind: report.DecisionArrange, Carry: "stack",
			Subject: fmt.Sprintf("%s as %s", plural(len(entries), "carry", "carries"), plural(commits, "commit", "commits")),
			Actor:   who, Status: report.DecisionActive, Arrangement: &report.Arrangement{Entries: entries}})
	}
	if err := replayAll(s.g, r, slices.Clone(r.Results)); err != nil {
		return nil, err
	}
	what := arrangedLine(r)
	switch {
	case o.DryRun && entries == nil:
		r.Summary = append(r.Summary, fmt.Sprintf("Would undo arrangement %s and write the carries in plan order: %s. Nothing changed.", active.ID, what))
	case o.DryRun:
		r.Summary = append(r.Summary, fmt.Sprintf("Would arrange the carries as %s. Nothing changed.", what))
	case entries == nil:
		r.Summary = append(r.Summary, fmt.Sprintf("Undid arrangement %s. The carries are written in plan order: %s.", active.ID, what))
	default:
		r.Summary = append(r.Summary, fmt.Sprintf("Arranged the carries as %s (decision %s).", what, id))
	}
	r.Summary = append(r.Summary, "Every carry replayed and was verified on its own; each commit was checked against the carries it holds.")
	if o.DryRun {
		r.NextActions = []report.Action{{Command: "rebasebot arrange --print", Description: "print the todo in effect now"}}
		return r, nil
	}
	if err := save(s.g, r); err != nil {
		return nil, err
	}
	s.progress()
	r.NextActions = append(r.NextActions, arrangeActions(r)...)
	s.extra(r)
	return r, nil
}

// arrangedLine counts the commits and how carries were shaped into them.
func arrangedLine(r *report.Report) string {
	commits, folded, reworded := 0, 0, 0
	for _, res := range r.Results {
		if res.ReplayedSHA != "" {
			commits++
		}
		if res.SquashedInto != "" {
			folded++
		}
		if res.ArrangeOp == report.ArrangeReword {
			reworded++
		}
	}
	line := plural(commits, "commit", "commits") + " from " + plural(len(r.Results), "carry", "carries")
	if folded > 0 {
		line += ", " + strconv.Itoa(folded) + " folded in"
	}
	if reworded > 0 {
		line += ", " + strconv.Itoa(reworded) + " reworded"
	}
	return line
}

// arrangeActions are the arrange commands that apply now.
func arrangeActions(r *report.Report) []report.Action {
	as := []report.Action{{Command: "rebasebot arrange", Description: "edit the order, squashes and messages in your editor"}}
	if activeArrangement(r) != nil {
		as = append(as, report.Action{Command: "rebasebot arrange --reset", Description: "undo the arrangement and write the carries in plan order"})
	}
	return as
}
