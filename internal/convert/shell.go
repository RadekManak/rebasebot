package convert

import (
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// invocation is one call of the Python rebasebot, evaluated without
// running anything.
type invocation struct {
	args []Word
	line int
	// files holds the scripts the shell code writes from heredocs, by the
	// path they are written to.
	files map[string]script
	// env holds the variables the job exports to the call.
	env []setting
}

// setting is a variable of the job's environment.
type setting struct {
	name  string
	value Word
	// read is set when the job's own code reads the variable.
	read bool
}

// script is a file the shell code writes. exact is false when its text
// depends on values the input does not give.
type script struct {
	text  string
	exact bool
}

// shellEnv holds the variables a shell program has set so far. A variable
// it never set reads as unknown, since the job's environment may hold it.
type shellEnv struct {
	marks *marks
	vars  map[string]expand.Variable
	// hints explains an unset variable better than the default text.
	hints map[string]Part
	// exported and read name the variables the code exports and reads. The
	// code can read one in a place the scanner does not evaluate.
	exported, read map[string]bool
}

func (e *shellEnv) Get(name string) expand.Variable {
	if v, ok := e.vars[name]; ok {
		return v
	}
	if name == "IFS" {
		return expand.Variable{}
	}
	p, ok := e.hints[name]
	if !ok {
		p = Part{Text: "$" + name, Var: name, Why: "$" + name + " is not set in the input"}
	}
	return expand.Variable{Set: true, Kind: expand.String, Str: e.marks.part(p)}
}

func (e *shellEnv) Each(func(string, expand.Variable) bool) {}

func (e *shellEnv) Set(name string, v expand.Variable) error {
	e.vars[name] = v
	return nil
}

// scanner walks a shell program in order, follows its assignments and
// collects the rebasebot calls.
type scanner struct {
	src   string
	marks *marks
	env   *shellEnv
	files map[string]script
	found []invocation
	// depth counts the shell strings this code is nested in.
	depth int
}

// scanShell parses src as bash and follows it to its rebasebot calls. env
// holds variables the job sets outside the code. hints explains names that
// stay unknown.
func scanShell(src string, env map[string]string, hints map[string]Part) (*scanner, error) {
	m := &marks{}
	s := &scanner{src: src, marks: m, files: map[string]script{},
		env: &shellEnv{marks: m, vars: map[string]expand.Variable{}, hints: hints, exported: map[string]bool{}, read: map[string]bool{}}}
	for k, v := range env {
		s.env.vars[k], s.env.exported[k] = expand.Variable{Set: true, Kind: expand.String, Str: v}, true
	}
	for k, h := range hints {
		s.env.exported[k] = s.env.exported[k] || h.Var == k
	}
	f, err := parseBash(src)
	if err != nil {
		return nil, err
	}
	s.notes(f)
	s.stmts(f.Stmts, "")
	return s, nil
}

// notes records the variables f reads.
func (s *scanner) notes(f *syntax.File) {
	syntax.Walk(f, func(n syntax.Node) bool {
		if p, ok := n.(*syntax.ParamExp); ok && p.Param != nil {
			s.env.read[p.Param.Value] = true
		}
		return true
	})
}

func parseBash(src string) (*syntax.File, error) {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil {
		return nil, fmt.Errorf("cannot parse the shell code: %w", err)
	}
	return f, nil
}

// part marks a piece of source whose value the input does not give. why
// has one %s, for the source.
func (s *scanner) part(n syntax.Node, src, why string) string {
	return s.marks.part(Part{Text: src, Why: fmt.Sprintf(why, src), Hidden: s.text(n) != s.raw(n)})
}

func (s *scanner) config() *expand.Config {
	return &expand.Config{Env: s.env, CmdSubst: func(w io.Writer, cs *syntax.CmdSubst) error {
		_, err := io.WriteString(w, s.part(cs, s.text(cs), "the job computes %s"))
		return err
	}, ProcSubst: func(ps *syntax.ProcSubst) (string, error) { return s.opaque(ps), nil }}
}

// opaque marks a word this evaluation cannot follow.
func (s *scanner) opaque(n syntax.Node) string {
	return s.part(n, strings.Trim(s.text(n), `"`), "the value of %s depends on the running shell")
}

// unknown reports whether n reads a variable whose value the input does
// not give, or runs a command.
func (s *scanner) unknown(n syntax.Node) bool {
	found := false
	name := func(v string) {
		val := s.env.Get(v)
		found = found || marked(val.Str) || slices.ContainsFunc(val.List, marked)
	}
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.ParamExp:
			if n.Param != nil {
				name(n.Param.Value)
			}
			if n.Index != nil && s.unknownIndex(n.Index) {
				found = true
			}
			return false
		case *syntax.CmdSubst, *syntax.ProcSubst:
			found = true
		}
		return !found
	})
	return found
}

func (s *scanner) unknownIndex(x syntax.ArithmExpr) bool {
	if w, ok := x.(*syntax.Word); ok && (w.Lit() == "@" || w.Lit() == "*") {
		return false
	}
	return s.unknownNumber(x)
}

// unknownNumber is unknown for arithmetic, where a bare name is a variable.
func (s *scanner) unknownNumber(n syntax.Node) bool {
	found := s.unknown(n)
	syntax.Walk(n, func(n syntax.Node) bool {
		if w, ok := n.(*syntax.Word); ok && syntax.ValidName(w.Lit()) {
			val := s.env.Get(w.Lit())
			found = found || marked(val.Str)
		}
		return !found
	})
	return found
}

// hold replaces every expansion that computes on an unknown value, such as
// ${X#v}, ${X:+y} or $((X+1)), with a mark for its source. The shell rules
// would otherwise compute on the mark that stands for the value.
func (s *scanner) hold(w *syntax.Word) *syntax.Word {
	if w == nil {
		return nil
	}
	return &syntax.Word{Parts: s.holdParts(w.Parts)}
}

func (s *scanner) holdParts(parts []syntax.WordPart) []syntax.WordPart {
	out := make([]syntax.WordPart, len(parts))
	mark := func(n syntax.Node) *syntax.Lit {
		return &syntax.Lit{ValuePos: n.Pos(), ValueEnd: n.End(), Value: s.part(n, s.text(n), "the value of %s depends on the running job")}
	}
	for i, p := range parts {
		out[i] = p
		switch p := p.(type) {
		case *syntax.DblQuoted:
			q := *p
			q.Parts = s.holdParts(p.Parts)
			out[i] = &q
		case *syntax.ArithmExp:
			if s.unknownNumber(p.X) {
				out[i] = mark(p)
			}
		case *syntax.ParamExp:
			if s.computes(p) {
				out[i] = mark(p)
			} else if p.Exp != nil && p.Exp.Word != nil {
				q, e := *p, *p.Exp
				e.Word = s.hold(e.Word)
				q.Exp = &e
				out[i] = &q
			}
		}
	}
	return out
}

// computes reports whether p does more than read a variable, and does it
// with an unknown value.
func (s *scanner) computes(p *syntax.ParamExp) bool {
	if p.Param == nil || p.Index != nil && s.unknownIndex(p.Index) {
		return true
	}
	plain := &syntax.ParamExp{Param: p.Param}
	switch {
	case p.Excl, p.Length, p.Names != 0:
		return s.unknown(plain)
	case p.Slice != nil:
		return s.unknown(plain) || p.Slice.Offset != nil && s.unknownNumber(p.Slice.Offset) || p.Slice.Length != nil && s.unknownNumber(p.Slice.Length)
	case p.Repl != nil:
		return s.unknown(plain) || p.Repl.Orig != nil && s.unknown(p.Repl.Orig) || p.Repl.With != nil && s.unknown(p.Repl.With)
	case p.Exp != nil:
		switch p.Exp.Op {
		case syntax.ErrorUnset, syntax.ErrorUnsetOrNull:
			return false
		case syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull, syntax.AlternateUnset, syntax.AlternateUnsetOrNull:
			return s.unknown(plain)
		}
		return s.unknown(plain) || p.Exp.Word != nil && s.unknown(p.Exp.Word)
	}
	return false
}

// value expands one word without splitting it, as an assignment does.
func (s *scanner) value(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	out, err := expand.Literal(s.config(), s.hold(w))
	if err != nil {
		return s.opaque(w)
	}
	if _, ok := s.marks.word(out); !ok {
		return s.opaque(w)
	}
	return out
}

// fields expands words into arguments, with the shell's quoting and
// splitting.
func (s *scanner) fields(words []*syntax.Word) []string {
	var out []string
	for _, w := range words {
		fs, err := expand.Fields(s.config(), s.hold(w))
		if err == nil {
			for _, f := range fs {
				if _, ok := s.marks.word(f); !ok {
					err = fmt.Errorf("broken mark")
				}
			}
		}
		if err != nil {
			fs = []string{s.opaque(w)}
		}
		out = append(out, fs...)
	}
	return out
}

func and(a, b string) string {
	if a == "" {
		return b
	}
	return a + " && " + b
}

func (s *scanner) stmts(list []*syntax.Stmt, cond string) {
	for _, st := range list {
		s.stmt(st, cond)
	}
}

func (s *scanner) stmt(st *syntax.Stmt, cond string) {
	if st == nil {
		return
	}
	s.heredoc(st)
	switch c := st.Cmd.(type) {
	case *syntax.CallExpr:
		if len(c.Args) == 0 {
			for _, a := range c.Assigns {
				s.assign(a, cond)
			}
			return
		}
		s.call(c)
	case *syntax.DeclClause:
		for _, a := range c.Args {
			if a.Name == nil {
				continue
			}
			if !a.Naked {
				s.assign(a, cond)
			}
			if c.Variant.Value == "export" {
				s.env.exported[a.Name.Value] = true
			}
		}
	case *syntax.BinaryCmd:
		s.stmt(c.X, cond)
		switch c.Op {
		case syntax.AndStmt:
			s.stmt(c.Y, and(cond, s.text(c.X)))
		case syntax.OrStmt:
			s.stmt(c.Y, and(cond, "! "+s.text(c.X)))
		default:
			s.stmt(c.Y, cond)
		}
	case *syntax.IfClause:
		s.ifClause(c, cond)
	case *syntax.ForClause:
		if it, ok := c.Loop.(*syntax.WordIter); ok {
			s.set(it.Name.Value, s.marks.part(Part{Text: "$" + it.Name.Value, Var: it.Name.Value, Why: "$" + it.Name.Value + " is a loop variable"}))
		}
		s.stmts(c.Do, and(cond, "in a loop"))
	case *syntax.WhileClause:
		s.stmts(c.Do, and(cond, "in a loop"))
	case *syntax.CaseClause:
		for _, it := range c.Items {
			s.stmts(it.Stmts, and(cond, "in one case of "+s.text(c.Word)))
		}
	case *syntax.Block:
		s.stmts(c.Stmts, cond)
	case *syntax.Subshell:
		s.stmts(c.Stmts, cond)
	case *syntax.FuncDecl:
		s.stmt(c.Body, cond)
	case *syntax.TimeClause:
		s.stmt(c.Stmt, cond)
	}
}

func (s *scanner) ifClause(c *syntax.IfClause, cond string) {
	var tests []string
	for ; c != nil; c = c.Else {
		if len(c.Cond) == 0 { // else
			s.stmts(c.Then, and(cond, "not ("+strings.Join(tests, " or ")+")"))
			return
		}
		var parts []string
		for _, st := range c.Cond {
			parts = append(parts, strings.TrimRight(s.text(st), "; \n"))
		}
		test := strings.Join(parts, "; ")
		tests = append(tests, test)
		s.stmts(c.Cond, cond)
		s.stmts(c.Then, and(cond, test))
	}
}

func (s *scanner) set(name, val string) {
	s.env.vars[name] = expand.Variable{Set: true, Kind: expand.String, Str: val}
}

// assign follows NAME=value and NAME=(array). A scalar set under a
// condition, or one whose whole value is unknown, becomes a reference to
// the variable. An array element added under a condition keeps it.
func (s *scanner) assign(a *syntax.Assign, cond string) {
	name := a.Name.Value
	old, had := s.env.vars[name]
	if a.Array != nil {
		var list []string
		for _, e := range a.Array.Elems {
			for _, f := range s.fields([]*syntax.Word{e.Value}) {
				if cond != "" {
					f = s.marks.cond(cond) + f
				}
				list = append(list, f)
			}
		}
		if a.Append && had {
			if old.Kind == expand.Indexed {
				list = append(slices.Clone(old.List), list...)
			} else {
				list = append([]string{old.Str}, list...)
			}
		}
		s.env.vars[name] = expand.Variable{Set: true, Kind: expand.Indexed, List: list}
		return
	}
	val := s.value(a.Value)
	if a.Append && had {
		val = old.Str + val
	}
	ref := func(why string) string { return s.marks.part(Part{Text: "$" + name, Var: name, Why: why}) }
	// A redirect target or value that only the job knows is clearer by its
	// variable than by the command that computes it.
	switch w, _ := s.marks.word(val); {
	case cond != "" && (!had || old.Str != val):
		val = ref(fmt.Sprintf("%s is set under a condition (%s)", name, oneLine(cond)))
	case len(w.Parts) == 1 && w.Parts[0].Why != "":
		val = ref("the job computes " + name + "=" + oneLine(s.text(a.Value)))
	}
	s.set(name, val)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\\\n", " ")), " ")
}

// heredoc records a file that cat or tee writes from a heredoc.
func (s *scanner) heredoc(st *syntax.Stmt) {
	c, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(c.Args) == 0 {
		return
	}
	target := ""
	switch c.Args[0].Lit() {
	case "cat":
		for _, r := range st.Redirs {
			if r.Op == syntax.RdrOut || r.Op == syntax.RdrClob {
				target = s.value(r.Word)
			}
		}
	case "tee":
		if f := s.fields(c.Args[1:]); len(f) == 1 {
			target = f[0]
		}
	}
	if target == "" {
		return
	}
	for _, r := range st.Redirs {
		if r.Hdoc == nil {
			continue
		}
		sc := script{text: heredocBody(s.raw(r.Hdoc), r.Word), exact: true}
		// An unquoted delimiter leaves expansions in the body to the shell.
		if d := r.Word.Lit(); d != "" && !strings.Contains(d, `\`) {
			out, err := expand.Document(s.config(), s.hold(r.Hdoc))
			sc = script{text: s.marks.text(out), exact: err == nil && !marked(out)}
		}
		s.files[s.marks.text(target)] = sc
	}
}

// heredocBody cuts the closing delimiter, which the parser counts as part
// of a body with a quoted delimiter.
func heredocBody(text string, delim *syntax.Word) string {
	words, _ := literals([]*syntax.Word{delim})
	end := strings.TrimRight(text, " \t\n")
	if i := strings.LastIndex(end, "\n"); strings.TrimSpace(end[i+1:]) == strings.TrimPrefix(words[0], `\`) {
		return text[:i+1]
	}
	return text
}

var (
	// wrappers run the command their arguments name.
	wrappers = []string{"podman", "docker", "env", "exec", "command", "time", "timeout", "nohup", "nice", "sudo", "pipx", "uvx"}
	// printers only name what they are given.
	printers = []string{"echo", "printf", "cat", "log", "logger", ":", "grep"}
)

var (
	imageTag    = regexp.MustCompile(`[:@].*$`)
	shellName   = regexp.MustCompile(`^(ba|da|a|z|k)?sh$`)
	shellCode   = regexp.MustCompile(`^-[a-z]*c$`)
	environment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// call records a rebasebot call: rebasebot itself, or a command that runs
// it, such as podman run with a rebasebot image, python3 -m rebasebot or
// bash -c with a string that calls it.
func (s *scanner) call(c *syntax.CallExpr) {
	args := s.fields(c.Args)
	if len(args) == 0 { // such as $PRE when PRE is empty
		return
	}
	if code, ok := s.nested(args); ok {
		s.scan(code, int(c.Pos().Line()))
		return
	}
	words := make([]Word, len(args))
	for i, a := range args {
		words[i], _ = s.marks.word(a)
	}
	// Any command counts when a Python flag follows rebasebot. Without one,
	// only rebasebot itself and the wrappers do.
	at := slices.IndexFunc(words, isRebasebot)
	for i := range words[:max(len(words)-1, 0)] {
		if isRebasebot(words[i]) && isPythonFlag(words[i+1]) {
			at = i
			break
		}
	}
	first := path.Base(words[0].String())
	if at < 0 || at == len(args)-1 || at > 0 && (slices.Contains(printers, first) || !isPythonFlag(words[at+1]) && !slices.Contains(wrappers, first)) {
		return
	}
	s.found = append(s.found, invocation{line: int(c.Pos().Line()), files: s.files, args: words[at+1:], env: s.exports(c.Assigns, args[:at])})
}

func isRebasebot(w Word) bool {
	name := w.String()
	return imageTag.ReplaceAllString(path.Base(name), "") == "rebasebot" && !strings.Contains(name, "://")
}

func isPythonFlag(w Word) bool {
	head, _, _ := w.Cut("=")
	s, _ := head.Static()
	_, ok := flagName(s)
	return ok
}

// PythonFlag returns the name of the Python rebasebot's flag that arg
// gives, without a value that follows in the same argument.
func PythonFlag(arg string) (string, bool) {
	name, _, _ := strings.Cut(arg, "=")
	return flagName(name)
}

// nested returns the shell code a call runs from its arguments, as sh -c
// and eval do.
func (s *scanner) nested(args []string) (string, bool) {
	name := path.Base(args[0])
	if name == "eval" {
		return strings.Join(args[1:], " "), true
	}
	for i, a := range args {
		if shellName.MatchString(path.Base(a)) && i+2 < len(args) {
			if j := slices.IndexFunc(args[i+1:], shellCode.MatchString); j >= 0 && i+j+2 < len(args) {
				return args[i+j+2], true
			}
		}
	}
	return "", false
}

// scan follows shell code held in a string. Its calls get line, the line
// of the string.
func (s *scanner) scan(code string, line int) {
	if s.depth > 4 || !strings.Contains(code, "rebasebot") {
		return
	}
	f, err := parseBash(code)
	if err != nil {
		return
	}
	in := *s
	in.src, in.found, in.depth = code, nil, s.depth+1
	in.notes(f)
	in.stmts(f.Stmts, "")
	for _, inv := range in.found {
		inv.line = line
		s.found = append(s.found, inv)
	}
}

// exports returns the environment of a call: what the code exported before
// it, and what the call itself sets, by assignment or as podman's -e does.
func (s *scanner) exports(assigns []*syntax.Assign, before []string) []setting {
	var out []setting
	add := func(name, value string, read bool) {
		w, _ := s.marks.word(value)
		out = slices.DeleteFunc(out, func(o setting) bool { return o.name == name })
		out = append(out, setting{name: name, value: w, read: read})
	}
	for _, name := range slices.Sorted(maps.Keys(s.env.exported)) {
		add(name, s.env.Get(name).Str, s.env.read[name])
	}
	for _, a := range assigns {
		add(a.Name.Value, s.value(a.Value), false)
	}
	for _, a := range before {
		if name := environment.FindString(a); name != "" {
			add(strings.TrimSuffix(name, "="), a[len(name):], false)
		}
	}
	return out
}
