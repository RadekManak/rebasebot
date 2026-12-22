package convert

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// policyDoc is the policy being built. It is written as text, so each
// part keeps a comment naming the flag it came from.
type policyDoc struct {
	from, dest   string
	upstreamFlag string
	upstreamURL  string
	ontoRef      string
	merge        bool
	tags         string // soft or strict
	steps        []step
	env          []string // export lines for the commands
	refresh      bool
	title        string
	pause        bool
}

// step is a part of the regenerate command that one flag asked for.
type step struct {
	flag    string
	run     string
	outputs []string
	subject string
	// generated marks every output as rebuilt from the tree, so a
	// conflict in one needs no resolver.
	generated bool
	// drops are subjects of commits the step replaces.
	drops []string
}

func (p *policyDoc) upstream(flag string, w Word) {
	p.upstreamFlag, p.upstreamURL = flag, w.String()
}

func (p *policyDoc) onto(ref string) { p.ontoRef = ref }

func (p *policyDoc) source(s Source, dest string) {
	p.from, p.dest = path.Base(s.File), dest
	if s.File == "" {
		p.from = ""
	}
	if s.Job != "" {
		p.from = strings.TrimPrefix(p.from+", job "+s.Job, ", ")
	}
}

// sq writes s as a single-quoted YAML scalar.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (p *policyDoc) render(commitSubject string) string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("# Converted from the Python rebasebot flags of")
	line("# %s.", p.from)
	if p.tags == "strict" {
		line("# Commit this file as %q, since", commitSubject)
		line("# --tag-policy strict drops commits without an UPSTREAM: tag.")
	}
	if p.upstreamURL != "" {
		line("\n# %s", p.upstreamFlag)
		line("upstream: %s", scalar(p.upstreamURL))
		if p.ontoRef != "" {
			line("onto: %s", scalar(p.ontoRef))
		}
	}
	if p.merge {
		line("\n# --sync-mode merge")
		line("strategy: merge")
	}
	p.classify(line)
	p.commands(line)
	line("\npr:")
	line("  # The title the Python rebasebot gave its PRs.")
	line("  title: %s", sq(p.title))
	if p.pause {
		line("  # Python skips the sync on this label unless --ignore-manual-label is set.")
		line("  pause-labels: [rebase/manual]")
	}
	return b.String()
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

// scalar writes a URL or ref, quoted where YAML could read it otherwise.
func scalar(s string) string {
	if strings.HasPrefix(s, "https://") && !strings.ContainsAny(s, " #'") {
		return s
	}
	if s != "" && strings.ContainsAny(s[:1], "abcdefghijklmnopqrstuvwxyz") && !strings.ContainsAny(s, " #:'") && !slices.Contains([]string{"true", "false", "null", "yes", "no", "on", "off", "y", "n"}, s) {
		return s
	}
	return sq(s)
}

const (
	tagDrop    = "^UPSTREAM: <drop>:"
	carryDrops = "UPSTREAM: <drop>:"
)

func (p *policyDoc) classify(line func(string, ...any)) {
	var drops []string
	for _, s := range p.steps {
		for _, d := range append(slices.Clone(s.drops), s.subject) {
			if p.tags != "" && strings.HasPrefix(d, carryDrops) {
				continue
			}
			drops = append(drops, d)
		}
	}
	if len(drops) == 0 && p.tags == "" {
		return
	}
	line("\nclassify:")
	if len(drops) > 0 {
		line("  # %s: earlier syncs' own commits, which this one makes again.", p.steps[0].flag)
		for _, d := range dedupe(drops) {
			line("  - {subject: %s, as: drop}", sq("^"+quoteMeta(d)+"$"))
		}
	}
	if p.tags == "" {
		return
	}
	line("  # --tag-policy %s", p.tags)
	line("  - {subject: %s, as: drop}", sq(tagDrop))
	line("  - {subject: %s, as: upstream-pr, pr: $1}", sq(`^UPSTREAM: ([0-9]+):`))
	if p.tags == "strict" {
		line("  - {subject: %s, as: carry}", sq("^UPSTREAM: "))
		line("  - {subject: %s, as: drop}", sq(".*"))
	}
}

// quoteMeta quotes the regular expression characters commit subjects
// hold, and leaves < > : as they are.
func quoteMeta(s string) string {
	var b strings.Builder
	for _, c := range s {
		if strings.ContainsRune(`\.+*?()|[]{}^$`, c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (p *policyDoc) commands(line func(string, ...any)) {
	var outputs, generated, flags []string
	runs := slices.Clone(p.env)
	subject := ""
	for _, s := range p.steps {
		runs = append(runs, strings.TrimRight(s.run, "\n"))
		outputs = append(outputs, s.outputs...)
		flags = append(flags, s.flag)
		subject = s.subject
		if s.generated {
			generated = append(generated, s.outputs...)
		}
	}
	outputs = dedupe(outputs)
	list := func(paths []string) string {
		var q []string
		for _, o := range paths {
			if strings.ContainsAny(o, "*?[]{},#: '\"") {
				o = sq(o)
			}
			q = append(q, o)
		}
		return "[" + strings.Join(q, ", ") + "]"
	}
	block := func(name string) {
		line("%s:", name)
		line("  run: |")
		for _, l := range strings.Split(strings.Join(runs, "\n"), "\n") {
			line("%s", strings.TrimRight("    "+l, " "))
		}
		line("  outputs: %s", list(outputs))
	}
	if len(p.steps) > 0 {
		if len(generated) > 0 {
			line("\n# %s: regenerate rebuilds these files, so a conflict in one", flags[len(flags)-1])
			line("# takes upstream's version.")
			line("rules:")
			line("  - paths: %s", list(dedupe(generated)))
			line("    as: generated")
		}
		line("\n# %s", strings.Join(dedupe(flags), ", "))
		block("regenerate")
		if p.refresh {
			line("\n# --always-run-hooks: the same command, also when upstream has not moved.")
			block("refresh")
		}
	}
	if subject == "" && p.tags != "strict" {
		return
	}
	line("\nsubjects:")
	if subject != "" {
		line("  # The subject Python's commit had.")
		line("  regenerate: %s", sq(escapeTemplate(subject)))
		if p.refresh {
			line("  refresh: %s", sq(escapeTemplate(subject)))
		}
	}
	if p.tags == "strict" {
		line("  # --tag-policy strict drops commits without this tag.")
		line("  recovered: 'UPSTREAM: <carry>: changes made in merge {{.Merge.Short}}'")
	}
}
