package convert

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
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
// script vendors every module, or the workspace when there is one. Python
// never committed a vendor directory that .gitignore matches. outputs:
// would, so the script leaves such a directory alone. It uses test, since
// the policy accepts no command named [.
func goModules(flag string, vendor bool) step {
	const tracked = "git check-ignore -q vendor/modules.txt || "
	work, mod := "  go work sync\n", "go mod tidy"
	s := step{flag: flag, outputs: []string{"**/go.mod", "**/go.sum", "go.work", "go.work.sum"}, subject: noVendorSubject, generated: true}
	if vendor {
		work, mod = work+"  # A vendor directory that .gitignore matches stays out, as before.\n  "+tracked+"go work vendor\n", mod+" &&\n      { "+tracked+"go mod vendor; }"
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
	path    string // in repo, or in the job when repo is empty
	repo    string // owner/name, or a URL off GitHub
	branch  string
	inDest  bool
	builtin bool
	// written marks a script that the job writes before it runs rebasebot.
	written bool
}

// locate reads a hook location: _BUILTIN_/<path>, git:dest/<branch>:<path>,
// git:https://<host>/<owner>/<repo>/<branch>:<path>, or a path in the job.
func (c *converter) locate(w Word) hook {
	s := w.String()
	if p, ok := strings.CutPrefix(s, "_BUILTIN_/"); ok {
		return hook{path: p, builtin: true}
	}
	if rest, ok := strings.CutPrefix(s, "git:dest/"); ok {
		branch, p, _ := strings.Cut(rest, ":")
		return hook{path: p, repo: c.dest.String(), branch: branch, inDest: true}
	}
	if rest, ok := strings.CutPrefix(s, "git:https://"); ok {
		loc, p, _ := strings.Cut(rest, ":")
		parts := strings.SplitN(loc, "/", 4)
		h := hook{path: p, repo: "https://" + loc}
		if len(parts) == 4 {
			h.repo, h.branch = parts[1]+"/"+parts[2], parts[3]
			h.inDest = parts[0] == "github.com" && sameRepo(literal(h.repo), c.dest)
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
	_, written := c.cmd.files[s]
	return hook{path: p, written: written}
}

// kept is where the destination repository would hold a script from
// elsewhere.
func (h hook) kept() string { return "hack/" + path.Base(strings.Trim(h.path, "$\"{}")) }

func (h hook) from() string {
	switch {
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
	var order, out []string
	byFrom := map[string][]string{}
	for _, h := range hooks {
		if h.inDest {
			continue
		}
		if h.written {
			out = append(out, "The job writes "+h.path+" itself. Commit that script to "+c.dest.String()+", for example as "+h.kept()+". ")
			continue
		}
		f := h.from()
		if byFrom[f] == nil {
			order = append(order, f)
		}
		byFrom[f] = append(byFrom[f], h.path)
	}
	for _, f := range order {
		if f == "the job" {
			out = append(out, "If "+c.dest.String()+" does not already hold "+list(byFrom[f])+", commit "+oneMany(byFrom[f], "it", "them")+" there. ")
			continue
		}
		out = append(out, "Commit "+list(byFrom[f])+" from "+f+" to "+c.dest.String()+", for example under hack/. ")
	}
	return strings.Join(out, "")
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
			p = h.kept()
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
			before = " Put " + oneMany(hooks, "it", "them") + " in the regenerate: command before the go commands, since Python ran these hooks first."
		}
		without := " Until then a sync can be ready without what " + itThey(hooks) + "."
		if mode, _ := c.f.first("--tag-policy").Static(); mode == "soft" || mode == "strict" {
			without += " Commits an earlier run tagged UPSTREAM: <drop> are dropped and not made again, so those files can go back to an older version."
		}
		section, other := "regenerate:", "Use refresh: instead for a script that pulls in content from outside the repository."
		if c.sameBranch() {
			section, other = "refresh:", "regenerate: never runs here, since source and destination are the same branch."
		}
		why := "The Go CLI needs to know which files a command may change, and the command line does not say."
		if slices.ContainsFunc(hooks, func(h hook) bool { return h.written }) {
			why = "The Go CLI needs to know which files a command may change. The converter reads that from a script the job writes only when it knows every line, and here it does not."
		}
		c.not(name, why+where,
			c.put(hooks)+"Declare run: "+runs(hooks)+" under "+section+" with outputs: listing the files "+itThey(hooks)+". "+other+before+
				" In the "+oneMany(hooks, "script", "scripts")+", use $REBASEBOT_ONTO, the upstream commit, in place of source/$REBASEBOT_SOURCE, and remove any check that stops when REBASEBOT_SOURCE is not set. "+oneMany(hooks, "Its", "Their")+" commits get the job's Git identity; $REBASEBOT_GIT_USERNAME and $REBASEBOT_GIT_EMAIL, which Python also set, are empty."+without)
	case "--pre-rebase-hook":
		c.leftHooks = true
		c.not(name, "The Go CLI runs nothing before it plans the sync.",
			"Run "+obtain(hooks)+" in the job before sync. "+env+" If it checks the upstream ref, pass the commit it approves as --onto.")
	case "--pre-carry-commit-hook":
		c.leftHooks = true
		c.not(name, "The Go CLI runs nothing between upstream's tree and the fork's commits.",
			c.put(hooks)+"If the result can come after the fork's commits, declare run: "+runs(hooks)+" under regenerate: with outputs: listing the files it changes. If the fork's commits need it first, commit the result to the fork as a commit of its own.")
	case "--pre-push-rebase-branch-hook":
		c.leftHooks = true
		c.not(name, "The Go CLI runs nothing between the finished candidate and its push, except the commands the policy declares.",
			c.put(hooks)+"If it changes files, declare run: "+runs(hooks)+" under regenerate: with outputs: listing them. If it only checks the result, list it under verify:.")
	case "--pre-create-pr-hook":
		c.leftHooks = true
		c.not(name, "The Go CLI runs nothing between the push and the PR.", "Run "+obtain(hooks)+" in the job after sync, if it is still needed. "+env)
	}
}

func itThey(hooks []hook) string { return oneMany(hooks, "it changes", "they change") }

func oneMany[T any](of []T, one, many string) string {
	if len(of) == 1 {
		return one
	}
	return many
}

// obtain names the scripts for a job step, which has to fetch the ones
// that are not in its checkout.
func obtain(hooks []hook) string {
	var out []string
	for _, h := range hooks {
		n := h.path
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

var commitSubject = regexp.MustCompile(`^UPSTREAM: <drop>: [^\n]*$`)

// derive reads a hook script as a regenerate command. It accepts only a
// script that stops at the first failure, runs its commands from the top of
// the checkout, stages named files and ends in one commit with a fixed
// subject the next sync drops. Its git steps become outputs and the
// subject, and the other commands stay as they are. For any other script
// the outputs would be a guess.
func derive(flag, text string) (step, bool) {
	st := step{flag: flag}
	first, _, _ := strings.Cut(text, "\n")
	bang := shebang.FindStringSubmatch(first)
	if strings.HasPrefix(first, "#!") && bang == nil || Redact(text) != text {
		return step{}, false
	}
	f, err := parseBash(text)
	if err != nil {
		return step{}, false
	}
	stops := bang != nil && strings.Contains(bang[1], "e")
	var keep []string
	if stops {
		keep = append(keep, "set -e")
	}
	piped, pipefail := false, false
	for _, s := range f.Stmts {
		src := text[s.Pos().Offset():s.End().Offset()]
		call, _ := s.Cmd.(*syntax.CallExpr)
		switch {
		case st.subject != "": // after the commit
			return step{}, false
		case call != nil && len(call.Args) > 0 && call.Args[0].Lit() == "set":
			m := setOptions.FindStringSubmatch(src)
			if m == nil {
				return step{}, false
			}
			opts := ""
			for _, o := range "eu" {
				if strings.ContainsRune(m[1], o) {
					opts += string(o)
				}
			}
			stops, pipefail = stops || strings.Contains(opts, "e"), pipefail || m[2] != ""
			if opts != "" {
				keep = append(keep, "set -"+opts)
			}
		case callsGit(s):
			if !st.git(s) {
				return step{}, false
			}
		case !stays(s):
			return step{}, false
		default:
			syntax.Walk(s, func(n syntax.Node) bool {
				b, ok := n.(*syntax.BinaryCmd)
				piped = piped || ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll)
				return true
			})
			keep = append(keep, src)
		}
	}
	st.run = strings.Join(keep, "\n")
	if !stops || st.subject == "" || len(st.outputs) == 0 || piped && pipefail || !readsOnlyItsOwn(f) {
		return step{}, false
	}
	if _, err := policy.References(st.run); err != nil {
		return step{}, false
	}
	return st, true
}

var (
	shebang    = regexp.MustCompile(`^#!\s*(?:/usr)?/bin/(?:env )?(?:ba|da)?sh(?: -([a-z]+))?\s*$`)
	setOptions = regexp.MustCompile(`^set -([a-z]+)( pipefail)?$`)
)

func callsGit(n syntax.Node) bool {
	found := false
	syntax.Walk(n, func(n syntax.Node) bool {
		c, ok := n.(*syntax.CallExpr)
		found = found || ok && len(c.Args) > 0 && c.Args[0].Lit() == "git"
		return !found
	})
	return found
}

// git reads one of a hook's git steps: git add with plain paths, and one
// git commit, which may depend on whether anything is staged. It reports
// whether it understood all of the statement.
func (st *step) git(s *syntax.Stmt) bool {
	if s.Background || s.Coprocess || len(s.Redirs) > 0 {
		return false
	}
	switch c := s.Cmd.(type) {
	case *syntax.IfClause: // if ! git diff --cached --quiet; then git commit; fi
		return !s.Negated && c.Else == nil && len(c.Cond) == 1 && len(c.Then) == 1 && c.Cond[0].Negated && asksStaged(c.Cond[0]) && st.git(c.Then[0]) && st.subject != ""
	case *syntax.BinaryCmd:
		switch c.Op {
		case syntax.OrStmt: // git diff --cached --quiet || git commit
			return !s.Negated && !c.X.Negated && asksStaged(c.X) && st.git(c.Y) && st.subject != ""
		case syntax.AndStmt:
			return !s.Negated && st.git(c.X) && st.git(c.Y)
		}
		return false
	case *syntax.CallExpr:
		words, fixed := literals(c.Args)
		if s.Negated || !fixed || len(c.Assigns) > 0 || len(words) < 3 {
			return false
		}
		switch words[1] {
		case "add":
			return st.add(words[2:])
		case "commit":
			return st.commit(words[2:])
		}
	}
	return false
}

func asksStaged(s *syntax.Stmt) bool {
	c, ok := s.Cmd.(*syntax.CallExpr)
	if !ok {
		return false
	}
	words, _ := literals(c.Args)
	return slices.Contains([]string{"git diff --cached --quiet", "git diff --staged --quiet", "git diff --quiet --cached", "git diff --quiet --staged"}, strings.Join(words, " "))
}

// add takes the paths of a git add as outputs. Git's own patterns are not
// the policy's, so a path with one is refused.
func (st *step) add(paths []string) bool {
	for i, p := range paths {
		if (p == "--" || p == "-f" || p == "--force") && i == 0 {
			continue
		}
		if p == "--" && i == 1 {
			continue
		}
		if p == "" || strings.HasPrefix(p, "-") || strings.HasPrefix(p, ".") || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "*?[]{}:~\\ ") || strings.Contains(p, "..") {
			return false
		}
		st.outputs = append(st.outputs, outputs(p)...)
	}
	return st.subject == ""
}

func (st *step) commit(args []string) bool {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-q", "--quiet", "--no-verify":
		case "-m", "-qm", "--message":
			if i++; i == len(args) || st.subject != "" || !commitSubject.MatchString(args[i]) {
				return false
			}
			st.subject = args[i]
		default:
			return false
		}
	}
	return st.subject != ""
}

// stays reports whether a statement means the same as part of run:. One
// that moves to another directory, ends the script early or changes how it
// runs changes what the statements around it do.
func stays(s *syntax.Stmt) bool {
	ok := !s.Background && !s.Coprocess
	var walk func(n syntax.Node, inside bool)
	walk = func(n syntax.Node, inside bool) {
		syntax.Walk(n, func(m syntax.Node) bool {
			switch m := m.(type) {
			case *syntax.Subshell:
				if m != n {
					walk(m, true)
					return false
				}
			case *syntax.Redirect:
				ok = ok && m.Hdoc == nil
			case *syntax.Stmt:
				ok = ok && !m.Background && !m.Coprocess
			case *syntax.CallExpr:
				if len(m.Args) == 0 {
					break
				}
				switch name := m.Args[0].Lit(); name {
				case "":
					ok = false // a command only the running script can name
				case "cd", "pushd", "popd":
					ok = ok && inside
				case "exit":
					// A failure ends both, in a subshell or not.
					words, fixed := literals(m.Args)
					ok = ok && fixed && len(words) == 2 && words[1] != "0"
				case "return", "exec", "trap", "source", ".", "eval", "set", "shopt", "alias", "unset", "break", "continue":
					ok = false
				}
			}
			return ok
		})
	}
	walk(s, false)
	return ok
}

// readsOnlyItsOwn reports whether every variable a script reads is one it
// sets or one the Go CLI passes on.
func readsOnlyItsOwn(f *syntax.File) bool {
	set := map[string]bool{}
	syntax.Walk(f, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Assign:
			if n.Name != nil {
				set[n.Name.Value] = true
			}
		case *syntax.WordIter:
			set[n.Name.Value] = true
		case *syntax.CallExpr:
			if len(n.Args) > 0 && n.Args[0].Lit() == "read" {
				words, _ := literals(n.Args)
				for _, w := range words {
					set[w] = true
				}
			}
		}
		return true
	})
	ok := true
	syntax.Walk(f, func(n syntax.Node) bool {
		if p, is := n.(*syntax.ParamExp); is && p.Param != nil && syntax.ValidName(p.Param.Value) {
			ok = ok && (set[p.Param.Value] || policy.Passes(p.Param.Value) || p.Param.Value == "PWD")
		}
		return ok
	})
	return ok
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

// escaped and quotedEscape match a backslash that the shell removes with
// what follows it, outside and inside double quotes.
var (
	escaped      = regexp.MustCompile(`(?s)\\(.)`)
	quotedEscape = regexp.MustCompile("(?s)\\\\([$`\"\\\\\n])")
)

func unescape(s string, escape *regexp.Regexp) string {
	return escape.ReplaceAllStringFunc(s, func(m string) string { return strings.TrimPrefix(m[1:], "\n") })
}

func singleQuoted(p *syntax.SglQuoted) (string, error) {
	if !p.Dollar {
		return p.Value, nil
	}
	// Format writes to its config. Passing nil shares a buffer across scans.
	text, _, err := expand.Format(&expand.Config{}, p.Value, nil)
	return text, err
}

// literals returns the words' text as the shell reads it, and whether all
// of it is fixed.
func literals(words []*syntax.Word) ([]string, bool) {
	var out []string
	fixed := true
	for _, w := range words {
		var b strings.Builder
		for _, p := range w.Parts {
			switch p := p.(type) {
			case *syntax.Lit:
				b.WriteString(unescape(p.Value, escaped))
			case *syntax.SglQuoted:
				text, err := singleQuoted(p)
				fixed = fixed && err == nil
				b.WriteString(text)
			case *syntax.DblQuoted:
				for _, q := range p.Parts {
					l, ok := q.(*syntax.Lit)
					if !ok {
						fixed = false
						continue
					}
					b.WriteString(unescape(l.Value, quotedEscape))
				}
			default:
				fixed = false
			}
		}
		out = append(out, b.String())
	}
	return out, fixed
}
