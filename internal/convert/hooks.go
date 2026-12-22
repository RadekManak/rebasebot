package convert

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

const (
	builtinModules  = "_BUILTIN_/update_go_modules.sh"
	builtinNoVendor = "_BUILTIN_/update_go_modules_no_vendor.sh"

	modulesSubject  = "UPSTREAM: <drop>: Updating and vendoring go modules after an upstream rebase"
	noVendorSubject = "UPSTREAM: <drop>: Updating go modules after an upstream rebase"
	// Python drops this one under every tag policy with --update-go-modules.
	modulesCarry = "UPSTREAM: <carry>: Updating and vendoring go modules after an upstream rebase"
)

// goModules is what update_go_modules.sh did, in POSIX sh. The vendor
// script vendors every module, or the workspace when there is one. It
// uses test, since the policy accepts no command named [.
func goModules(flag string, vendor bool) step {
	work, mod := "  go work sync\n", "go mod tidy"
	s := step{flag: flag, outputs: []string{"**/go.mod", "**/go.sum", "go.work", "go.work.sum"}, subject: noVendorSubject, generated: true}
	if vendor {
		work, mod = work+"  go work vendor\n", mod+" && go mod vendor"
		s.outputs, s.subject = append(s.outputs, "**/vendor/**"), modulesSubject
	}
	s.run = `set -e
# Start from upstream's module files. A module only the fork has keeps its own.
find . -name go.mod | while IFS= read -r mod; do
  for f in "$mod" "${mod%go.mod}go.sum"; do
    test -f "$f" || continue
    git checkout -q "$REBASEBOT_ONTO" -- "$f" 2>/dev/null || break
  done
done
if test -f go.work; then
  for f in go.work go.work.sum; do
    test -f "$f" || continue
    git checkout -q "$REBASEBOT_ONTO" -- "$f"
  done
` + work + `else
  find . -name go.mod | while IFS= read -r mod; do
    (cd "${mod%go.mod}" && ` + mod + `)
  done
fi`
	return s
}

// hook is where one hook script lives.
type hook struct {
	// name is the script as a person would name it, and path its path in
	// repo, or in the job when repo is empty.
	name, path string
	repo       string // owner/name, or a URL off GitHub
	branch     string
	inDest     bool
	builtin    bool
}

// locate reads a hook location: _BUILTIN_/<path>, git:dest/<branch>:<path>,
// git:https://<host>/<owner>/<repo>/<branch>:<path>, or a path in the job.
func (c *converter) locate(w Word) hook {
	s := w.String()
	if p, ok := strings.CutPrefix(s, "_BUILTIN_/"); ok {
		return hook{name: p, path: p, builtin: true}
	}
	if rest, ok := strings.CutPrefix(s, "git:dest/"); ok {
		branch, p, _ := strings.Cut(rest, ":")
		return hook{name: p, path: p, repo: c.dest.String(), branch: branch, inDest: true}
	}
	if rest, ok := strings.CutPrefix(s, "git:https://"); ok {
		loc, p, _ := strings.Cut(rest, ":")
		parts := strings.SplitN(loc, "/", 4)
		h := hook{name: p, path: p, repo: "https://" + loc}
		if len(parts) == 4 {
			h.repo, h.branch = parts[1]+"/"+parts[2], parts[3]
			h.inDest = parts[0] == "github.com" && h.repo == c.dest.String()
			if parts[0] != "github.com" {
				h.repo = "https://" + parts[0] + "/" + h.repo
			}
		}
		return h
	}
	p := s
	for _, pre := range []string{"$PWD/", "${PWD}/", "./"} {
		p = strings.TrimPrefix(p, pre)
	}
	return hook{name: p, path: p}
}

func (h hook) from() string {
	switch {
	case h.inDest:
		return "the destination repository"
	case h.repo != "":
		if h.branch == "" {
			return h.repo
		}
		return h.repo + " (branch " + h.branch + ")"
	case h.builtin:
		return "the Python rebasebot"
	}
	return "the job"
}

// put says how a person makes the scripts available to the policy, which
// runs only commands and scripts the destination repository holds.
func (c *converter) put(hooks []hook) string {
	var order []string
	byFrom := map[string][]string{}
	for _, h := range hooks {
		if h.inDest {
			continue
		}
		f := h.from()
		if byFrom[f] == nil {
			order = append(order, f)
		}
		byFrom[f] = append(byFrom[f], h.name)
	}
	var out []string
	for _, f := range order {
		if f == "the job" {
			out = append(out, "If "+c.dest.String()+" does not already hold "+list(byFrom[f])+", commit "+them(byFrom[f])+" there. ")
			continue
		}
		out = append(out, "Commit "+list(byFrom[f])+" from "+f+" to "+c.dest.String()+", for example under hack/. ")
	}
	return strings.Join(out, "")
}

func them(names []string) string {
	if len(names) == 1 {
		return "it"
	}
	return "them"
}

// list joins names in prose.
func list(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// runs is the policy command that runs the scripts from the checkout. A
// script from elsewhere has no path there yet.
func runs(hooks []hook) string {
	var out []string
	for _, h := range hooks {
		p := h.path
		if !h.inDest && (h.repo != "" || h.builtin || strings.HasPrefix(p, "/") || strings.Contains(p, "$")) {
			p = "hack/" + path.Base(strings.Trim(p, "$\"{}"))
		}
		out = append(out, "./"+p)
	}
	return strings.Join(out, " && ")
}

func (c *converter) hook(name string) {
	var hooks []hook
	for _, w := range c.f.values[name] {
		hooks = append(hooks, c.locate(w))
	}
	const env = "Python ran it in the checkout with REBASEBOT_SOURCE, REBASEBOT_DEST, REBASEBOT_REBASE and REBASEBOT_WORKING_DIR set, so set the ones it reads."
	switch name {
	case "--post-rebase-hook":
		if steps, how := c.steps(name); steps != nil {
			c.pol.steps = append(c.pol.steps, steps...)
			c.regenerates = true
			c.exact(name, "regenerate: in "+policy.File+", "+how)
			return
		}
		c.leftHooks = true
		where := ""
		if slices.ContainsFunc(hooks, func(h hook) bool { return h.repo != "" && !h.inDest }) {
			where = " It also runs only scripts the destination repository holds."
		}
		before := ""
		if c.f.has("--update-go-modules") {
			before = " Put it in the regenerate: command before the go commands, since Python ran these hooks first."
		}
		without := " Until then a sync can be ready without what " + itThey(hooks) + "."
		if mode, _ := c.f.first("--tag-policy").Static(); mode == "soft" || mode == "strict" {
			without += " Commits an earlier run tagged UPSTREAM: <drop> are dropped and not made again, so those files can go back to an older version."
		}
		section, other := "regenerate:", "Use refresh: instead for a script that pulls in content from outside the repository."
		if c.sameBranch() {
			section, other = "refresh:", "regenerate: never runs here, since source and destination are the same branch."
		}
		c.not(name, "The Go CLI needs to know which files a command may change, and the command line does not say."+where,
			c.put(hooks)+"Declare run: "+runs(hooks)+" under "+section+" with outputs: listing the files "+itThey(hooks)+". "+other+before+
				" In the scripts, use $REBASEBOT_ONTO where they read refs/remotes/source/$REBASEBOT_SOURCE. They get no credentials."+without)
	case "--pre-rebase-hook":
		c.leftHooks = true
		c.not(name, "The Go CLI runs nothing before it plans the sync.",
			"Run "+obtain(hooks)+" in the job before sync. "+env+" If it checks the upstream ref, pass the commit it approves as --onto.")
	case "--pre-carry-commit-hook":
		c.leftHooks = true
		c.not(name, "The Go CLI runs nothing between upstream's tree and the fork's commits.",
			c.put(hooks)+"If the result can come after the fork's commits, declare run: "+runs(hooks)+" under regenerate: with outputs: listing the files it changes. If the fork's commits need it first, commit the result to the fork as a commit of its own.")
	case "--pre-push-rebase-branch-hook":
		c.not(name, "The Go CLI runs nothing between the finished candidate and its push, except the commands the policy declares.",
			c.put(hooks)+"If it changes files, declare run: "+runs(hooks)+" under regenerate: with outputs: listing them. If it only checks the result, list it under verify:.")
	case "--pre-create-pr-hook":
		c.not(name, "The Go CLI runs nothing between the push and the PR.", "Run "+obtain(hooks)+" in the job after sync, if it is still needed. "+env)
	}
}

func itThey(hooks []hook) string {
	if len(hooks) == 1 {
		return "it changes"
	}
	return "they change"
}

// obtain names the scripts for a job step, which has to fetch the ones
// that are not in its checkout.
func obtain(hooks []hook) string {
	var out []string
	for _, h := range hooks {
		n := h.name
		if h.repo != "" && !h.inDest {
			n += " from " + h.from()
		}
		out = append(out, n)
	}
	return list(out)
}

// steps converts a post-rebase flag whose every hook is a built-in, or a
// script the job writes itself and whose effect can be read from it.
func (c *converter) steps(name string) ([]step, string) {
	var out []step
	var how []string
	for _, w := range c.f.values[name] {
		s := w.String()
		switch s {
		case builtinModules, builtinNoVendor:
			out = append(out, goModules(name, s == builtinModules))
			how = append(how, "which does what "+path.Base(s)+" did and keeps its commit subject")
			continue
		}
		sc, ok := c.cmd.files[s]
		if !ok || !sc.exact {
			return nil, ""
		}
		st, ok := derive(name, sc.text)
		if !ok {
			return nil, ""
		}
		out = append(out, st)
		how = append(how, "with the commands of the script the job writes. The files it stages are the outputs, and its commit keeps its subject")
		var gen []string
		for _, o := range st.outputs {
			if path.Base(o) != "go.mod" {
				gen = append(gen, sq(o))
			}
		}
		if len(gen) > 0 {
			c.suggest("If nobody edits them by hand, rules: - {paths: [%s], as: generated} in %s settles conflicts in those files by rebuilding them.", strings.Join(gen, ", "), policy.File)
		}
	}
	return out, strings.Join(dedupe(how), ", and ")
}

var commitSubject = regexp.MustCompile(`^UPSTREAM: <drop>: `)

// derive reads a hook script as a regenerate command. It accepts only a
// script that runs commands, stages named files and commits them with a
// fixed subject the next sync drops. Its git steps become outputs and the
// subject, and the other commands stay as they are.
func derive(flag, text string) (step, bool) {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(text), "")
	if err != nil {
		return step{}, false
	}
	st := step{flag: flag}
	var keep []string
	piped, pipefail := false, false
	for _, s := range f.Stmts {
		var gits [][]string
		others := 0
		fixed := true
		syntax.Walk(s, func(n syntax.Node) bool {
			switch n := n.(type) {
			case *syntax.BinaryCmd:
				piped = piped || n.Op == syntax.Pipe || n.Op == syntax.PipeAll
			case *syntax.CallExpr:
				if len(n.Args) == 0 {
					return true
				}
				words, ok := literals(n.Args)
				switch {
				case n.Args[0].Lit() == "git":
					gits = append(gits, words)
					fixed = fixed && ok
				default:
					others++
				}
			}
			return true
		})
		src := text[s.Pos().Offset():s.End().Offset()]
		switch {
		case strings.HasPrefix(src, "set "):
			opts := "e"
			if strings.Contains(src, "pipefail") {
				pipefail = true
			}
			if regexp.MustCompile(`-[a-z]*u`).MatchString(src) {
				opts += "u"
			}
			keep = append(keep, "set -"+opts)
		case len(gits) == 0:
			keep = append(keep, src)
		case !fixed || others > 0:
			return step{}, false
		default:
			for _, g := range gits {
				switch {
				case len(g) > 1 && g[1] == "add":
					for _, p := range g[2:] {
						if p == "--" {
							continue
						}
						if strings.HasPrefix(p, "-") || strings.HasPrefix(p, ".") || strings.HasPrefix(p, "/") {
							return step{}, false
						}
						st.outputs = append(st.outputs, outputs(p)...)
					}
				case len(g) > 1 && g[1] == "commit":
					i := slices.IndexFunc(g, func(a string) bool { return a == "-m" || a == "-qm" })
					if i < 0 || i+1 >= len(g) || !commitSubject.MatchString(g[i+1]) || strings.Contains(g[i+1], "\n") {
						return step{}, false
					}
					st.subject = g[i+1]
				case slices.Contains([]string{"git diff --cached --quiet", "git diff --staged --quiet"}, strings.Join(g, " ")):
				default:
					return step{}, false
				}
			}
		}
	}
	st.run = strings.Join(keep, "\n")
	if st.subject == "" || len(st.outputs) == 0 || piped && pipefail || strings.Contains(st.run, "REBASEBOT_") {
		return step{}, false
	}
	if _, err := policy.References(st.run); err != nil {
		return step{}, false
	}
	return st, true
}

// outputs is the pattern for a path given to git add. A path without an
// extension may be a file or a directory.
func outputs(p string) []string {
	switch {
	case strings.HasSuffix(p, "/"):
		return []string{p + "**"}
	case path.Ext(p) == "":
		return []string{p, p + "/**"}
	}
	return []string{p}
}

// literals returns the words' text, and whether all of it is fixed.
func literals(words []*syntax.Word) ([]string, bool) {
	var out []string
	fixed := true
	for _, w := range words {
		var b strings.Builder
		for _, p := range w.Parts {
			switch p := p.(type) {
			case *syntax.Lit:
				b.WriteString(p.Value)
			case *syntax.SglQuoted:
				b.WriteString(p.Value)
			case *syntax.DblQuoted:
				for _, q := range p.Parts {
					l, ok := q.(*syntax.Lit)
					if !ok {
						fixed = false
						continue
					}
					b.WriteString(l.Value)
				}
			default:
				fixed = false
			}
		}
		out = append(out, b.String())
	}
	return out, fixed
}
