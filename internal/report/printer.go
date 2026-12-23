package report

import (
	"crypto/rand"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// TextOptions shape the terminal rendering. None of them changes the
// report itself or its JSON.
type TextOptions struct {
	// Explain adds plan --explain's reasons.
	Explain bool
	// Cwd is the caller's working directory. Paths under it print
	// relative to it.
	Cwd string
	// Color turns on ANSI styles.
	Color bool
	// DestRef names the branch checked out at the destination tip, as in
	// fork or main, when there is one.
	DestRef string
	// Remote is the remote a finished local sync would publish to, as in
	// origin, when the checkout has an obvious one.
	Remote string
}

// printer writes one report for a terminal. Prose lines get relative
// paths and short commit names; commands keep full commit names so they
// stay unambiguous in large repositories.
type printer struct {
	w     io.Writer
	o     TextOptions
	r     *Report
	known map[string]bool
	// triaged holds the groups whose triage is written.
	triaged map[string]bool
	// blank is true after a blank line or before any output, so gap
	// never writes two blank lines in a row or a leading one.
	blank bool
	// esc stands for the start of the printer's own styles until write,
	// so no text from a report can pass for one.
	esc string
}

func newPrinter(w io.Writer, r *Report, o TextOptions) *printer {
	p := &printer{w: w, o: o, r: r, known: map[string]bool{}, triaged: map[string]bool{}, blank: true, esc: rand.Text()}
	if r != nil {
		for _, s := range commitsOf(r) {
			if len(s) >= 12 {
				p.known[s[:12]] = true
			}
		}
	}
	return p
}

// commitsOf lists the commit and tree names a report mentions, so prose
// can shorten them without touching other hex, such as session IDs.
func commitsOf(r *Report) []string {
	xs := []string{r.Head, r.FinalTree, r.SyncMerge, r.StepsCommit, r.RegenCommit, r.RefreshCommit,
		r.Inputs.DestTip, r.Inputs.Onto, r.Plan.SourceOld, r.Plan.SourceNew, r.Plan.DestTip, r.Plan.PreviousSync, r.Plan.LandingMerge}
	for _, c := range r.Plan.Carries {
		xs = append(xs, c.SHA)
		for _, x := range c.Folds {
			xs = append(xs, x.SHA)
		}
	}
	if l := r.Landing; l != nil {
		xs = append(xs, l.Merge, l.Via, l.Tip, l.Base, l.NextSync)
		for _, c := range l.Commits {
			xs = append(xs, c.SHA)
		}
	}
	for _, m := range r.LandedBy {
		xs = append(xs, m.SHA, m.Before, m.Tip)
	}
	for _, res := range r.Results {
		xs = append(xs, res.Carry.SHA, res.ReplayedSHA, res.ParentTree, res.FinalTree, res.SquashedInto)
		xs = append(xs, res.BlockedBy...)
		if res.Landed != nil {
			xs = append(xs, res.Landed.SHA)
		}
	}
	for _, d := range r.Decisions {
		xs = append(xs, d.Carry, d.Tree, d.ParentTree)
		xs = append(xs, d.FoldedIn...)
		if d.Arrangement != nil {
			for _, e := range d.Arrangement.Entries {
				xs = append(xs, e.Carry)
			}
		}
	}
	for _, pr := range r.Preparation {
		xs = append(xs, pr.Commit, pr.Parent)
	}
	if rep := r.Repair; rep != nil {
		xs = append(xs, rep.Carry, rep.Start, rep.ParentTree, rep.InitialTree, rep.FoldTree)
		xs = append(xs, rep.FoldedIn...)
	}
	if f := r.Focus; f != nil {
		xs = append(xs, f.Carry)
	}
	if pub := r.Publication; pub != nil {
		xs = append(xs, pub.PublishedHead, pub.ExpectedHead, pub.Manifest)
		for _, u := range pub.Unmapped {
			xs = append(xs, u.SHA)
			xs = append(xs, u.Candidates...)
		}
	}
	if pr := r.Publish; pr != nil {
		xs = append(xs, pr.Head, pr.Manifest)
		if pr.Check != nil {
			xs = append(xs, pr.Check.HeadSHA)
		}
	}
	return xs
}

// line writes one prose line.
func (p *printer) line(format string, a ...any) {
	p.write(p.prose(fmt.Sprintf(format, a...)))
}

// raw writes one line as is, for diffs, command output and bodies.
func (p *printer) raw(s string) { p.write(s) }

// write is the only way out to the terminal, so everything on it is
// printable but the printer's own styles. It writes one line: a line break
// in a file name or a message shows as \n, and cannot pass for a line of
// the report.
func (p *printer) write(s string) {
	parts := strings.Split(s, p.esc)
	for i := range parts {
		parts[i] = strings.ReplaceAll(Printable(parts[i]), "\n", `\n`)
	}
	fmt.Fprintln(p.w, strings.Join(parts, "\x1b["))
	p.blank = s == ""
}

// gap separates sections with one blank line.
func (p *printer) gap() {
	if !p.blank {
		p.write("")
	}
}

// heading starts a section.
func (p *printer) heading(s string) {
	p.gap()
	p.write(p.paint(s, bold))
}

// actions writes a section of commands, each description on its own
// line and its command alone on the next, so a triple-click copies only
// the command.
func (p *printer) actions(title string, as []Action) {
	if len(as) == 0 {
		return
	}
	p.heading(title)
	for _, a := range as {
		desc := capitalize(a.Description)
		if (a.Command == "rebasebot next" || strings.HasPrefix(a.Command, "rebasebot next ")) && !strings.Contains(a.Command, "--edit") && !strings.Contains(a.Command, "--mergetool") && !strings.Contains(a.Command, "--reset") {
			desc += " (or add --edit / --mergetool)"
		}
		p.write("  " + p.prose(desc))
		p.command("    ", a.Command)
	}
}

// stateDirSuffix returns the --state-dir flag ScopeActions appended to
// follow-up commands when another session exists, or "".
func stateDirSuffix(as []Action) string {
	for _, a := range as {
		if _, rest, ok := strings.Cut(a.Command, " --state-dir "); ok {
			return " --state-dir " + rest
		}
	}
	return ""
}

// command writes one runnable command on its own line.
func (p *printer) command(indent, c string) {
	p.write(indent + p.paint(CommandLine(p.commandText(c)), cyan))
}

// commandText shortens paths in a command unless it changes directory,
// after which a relative path would point somewhere else.
func (p *printer) commandText(c string) string {
	if changesDir.MatchString(c) {
		return c
	}
	return p.rel(c)
}

var changesDir = regexp.MustCompile(`(^|[\s;&|(])(cd|pushd)\s`)

// prose shortens paths and known commit names in a sentence.
func (p *printer) prose(s string) string {
	return p.abbrevKnown(p.rel(s))
}

// rel rewrites absolute paths under the working directory as relative
// ones. It only rewrites a path that starts a word or a quoted string, and
// leaves one alone when the relative form would read as a flag.
func (p *printer) rel(s string) string {
	cwd := strings.TrimRight(p.o.Cwd, "/")
	if cwd == "" || !strings.Contains(s, cwd+"/") {
		return s
	}
	prefix := cwd + "/"
	var b strings.Builder
	for {
		i := strings.Index(s, prefix)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		rest := s[i+len(prefix):]
		starts := i == 0 || strings.ContainsRune(" \t'\"(=", rune(s[i-1]))
		if !starts || rest == "" || strings.ContainsRune("-/ '\"", rune(rest[0])) {
			b.WriteString(s[:i+len(prefix)])
		} else {
			b.WriteString(s[:i])
		}
		s = rest
	}
}

// Path renders one absolute path for a prose line: relative when it is
// under the working directory, the current directory as ".".
func (p *printer) path(abs string) string {
	if cwd := strings.TrimRight(p.o.Cwd, "/"); cwd != "" && abs == cwd {
		return "."
	}
	return p.rel(abs)
}

var hexRun = regexp.MustCompile(`[0-9a-f]{12,40}`)

// abbrevKnown shortens the commit and tree names the report knows to
// seven characters. Hex that is part of a path or a longer word, and hex
// the report does not name, such as a session ID, stays as is.
func (p *printer) abbrevKnown(s string) string {
	if len(p.known) == 0 {
		return s
	}
	word := func(c byte) bool {
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '/' || c == '_' || c == '-'
	}
	var b strings.Builder
	last := 0
	for _, m := range hexRun.FindAllStringIndex(s, -1) {
		i, j := m[0], m[1]
		if i > 0 && word(s[i-1]) || j < len(s) && word(s[j]) || !p.known[s[i:i+12]] {
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(s[i : i+7])
		last = j
	}
	b.WriteString(s[last:])
	return b.String()
}

// abbrev is the seven-character commit name prose shows.
func abbrev(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
