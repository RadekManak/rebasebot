package convert

import (
	"fmt"
	"io"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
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
	// params are the values of $1 and on. They are nil outside a function
	// whose call the code shows, where the input does not give them.
	params []string
}

func (e *shellEnv) Get(name string) expand.Variable {
	if v, ok := e.vars[name]; ok {
		return v
	}
	if name == "IFS" {
		return expand.Variable{}
	}
	if v, ok := e.param(name); ok {
		return v
	}
	p, ok := e.hints[name]
	if !ok {
		p = Part{Text: "$" + name, Var: name, Why: "$" + name + " is not set in the input"}
	}
	return expand.Variable{Set: true, Kind: expand.String, Str: e.marks.part(p)}
}

// param returns the value of $@, $*, $# or $1 and on. ok is false for a
// value the input does not give.
func (e *shellEnv) param(name string) (v expand.Variable, ok bool) {
	// A "$@" among the values stands for any number of them.
	open := slices.IndexFunc(e.params, e.marks.many)
	known := e.params != nil && open < 0
	if name == "@" || name == "*" {
		list := e.params
		if list == nil {
			list = []string{e.marks.part(Part{Text: "$" + name, Var: name, Why: "$" + name + " is not set in the input"})}
		}
		return expand.Variable{Set: true, Kind: expand.Indexed, List: list}, true
	}
	if name == "#" {
		return expand.Variable{Set: true, Kind: expand.String, Str: strconv.Itoa(len(e.params))}, known
	}
	n, err := strconv.Atoi(name)
	switch {
	case err != nil || n < 1:
		return v, false
	case n <= len(e.params) && (open < 0 || n <= open):
		return expand.Variable{Set: true, Kind: expand.String, Str: e.params[n-1]}, true
	}
	return v, known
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
	// funcs holds the functions a name can stand for, more than one when
	// they are declared under conditions. declared has all of them in order.
	funcs    map[string][]*function
	declared []*function
	// saved holds the variables to restore when the current call returns.
	saved map[string]savedVar
	// effects is set while a body is followed only for what it assigns.
	effects bool
	// depth counts the shell strings this code is nested in, and line is
	// the line of the outermost one.
	depth, line int
}

// function is a declared function. Its body reads the variables as they are
// when it is called.
type function struct {
	name string
	body *syntax.Stmt
	src  string // the code that body is part of
	line int    // the line of that code when a string holds it
	cond string // the condition it is declared under
	// read is set once the body was followed, and replaced when the name
	// stands for another function in the shell that declared this one.
	read, replaced, running bool
}

type savedVar struct {
	value         expand.Variable
	set, exported bool
	cond          string // the condition under which the variable is local
}

// scanShell parses src as bash and follows it to its rebasebot calls. env
// holds variables the job sets outside the code. hints explains names that
// stay unknown.
func scanShell(src string, env map[string]string, hints map[string]Part) (*scanner, error) {
	for _, text := range append(slices.Collect(maps.Values(env)), src) {
		if r := anyMark.FindString(text); r != "" {
			return nil, fmt.Errorf("it holds the character %U, which the converter uses for its own marks", []rune(r)[0])
		}
	}
	m := &marks{}
	s := &scanner{src: src, marks: m, files: map[string]script{}, funcs: map[string][]*function{},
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
	// Something the scanner does not follow, such as a trap, can call the
	// functions that are left, in any order. Following one can declare more.
	vars := s.env.vars
	for i := 0; i < len(s.declared); i++ {
		if fn := s.declared[i]; !fn.read && !fn.replaced {
			s.env.vars = maps.Clone(vars)
			s.run(fn, nil, nil, "")
			s.env.vars = vars
		}
	}
	return s, nil
}

// declare records a function. One declared under a condition leaves an
// earlier one of its name possible.
func (s *scanner) declare(c *syntax.FuncDecl, cond string) {
	name := c.Name.Value
	fn := &function{name: name, body: c.Body, src: s.src, line: s.line, cond: cond}
	if cond == "" {
		for _, old := range s.funcs[name] {
			old.replaced = true
		}
		s.funcs[name] = nil
	}
	s.funcs[name] = append(slices.Clip(s.funcs[name]), fn)
	s.declared = append(s.declared, fn)
}

// run follows a call of fn with params as $1 and on, or nil when the input
// does not give them. assigns are variables set for this call alone. Inside
// the body, what it assigns is certain even when the call has a condition. It
// reports whether the body calls rebasebot.
func (s *scanner) run(fn *function, params []string, assigns []*syntax.Assign, cond string) bool {
	if fn.running {
		return false
	}
	if returnsEarly(fn.body) {
		cond = and(cond, fn.name+" does not return early")
	}
	found := len(s.found)
	if cond == "" {
		s.body(fn, params, assigns, "")
	} else {
		if !s.effects {
			s.apart(func() { s.body(fn, params, assigns, "") })
		}
		before, effects := s.found, s.effects
		s.effects = true
		s.body(fn, params, assigns, cond)
		s.found, s.effects = before, effects
	}
	calls := len(s.found) > found
	// Two calls that pass the same, as in run || run, are one to convert.
	for i := len(s.found) - 1; i >= found; i-- {
		inv := s.found[i]
		if slices.ContainsFunc(s.found[:i], func(o invocation) bool {
			return o.line == inv.line && reflect.DeepEqual(o.args, inv.args) && reflect.DeepEqual(o.env, inv.env)
		}) {
			s.found = slices.Delete(s.found, i, i+1)
		}
	}
	return calls
}

// returnsEarly reports whether a function can return before the last command
// of its body.
func returnsEarly(body *syntax.Stmt) bool {
	var last *syntax.Stmt
	if b, ok := body.Cmd.(*syntax.Block); ok {
		last = b.Stmts[len(b.Stmts)-1]
	}
	early := false
	syntax.Walk(body, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.FuncDecl, *syntax.Subshell:
			return false
		case *syntax.Stmt:
			c, ok := n.Cmd.(*syntax.CallExpr)
			early = early || ok && n != last && len(c.Args) > 0 && c.Args[0].Lit() == "return"
		}
		return true
	})
	return early
}

// apart follows code that a shell of its own runs, whose variables and
// functions end with it.
func (s *scanner) apart(follow func()) {
	env, funcs, saved := *s.env, s.funcs, s.saved
	s.env.vars, s.env.exported = maps.Clone(env.vars), maps.Clone(env.exported)
	s.funcs, s.saved = maps.Clone(funcs), maps.Clone(saved)
	follow()
	*s.env, s.funcs, s.saved = env, funcs, saved
	for _, fns := range funcs {
		for _, fn := range fns {
			fn.replaced = false
		}
	}
}

func (s *scanner) body(fn *function, params []string, assigns []*syntax.Assign, cond string) {
	src, line, saved, before := s.src, s.line, s.saved, s.env.params
	s.saved = map[string]savedVar{}
	for _, a := range assigns {
		s.save(a.Name.Value, "")
		s.assign(a, "")
		s.env.exported[a.Name.Value] = true
	}
	s.src, s.line, s.env.params = fn.src, fn.line, params
	fn.read, fn.running = true, true
	s.stmt(fn.body, cond)
	fn.running = false
	for name, v := range s.saved {
		s.env.exported[name] = v.exported || v.cond != "" && s.env.exported[name]
		now, set := s.env.vars[name]
		if v.set {
			s.env.vars[name] = v.value
		} else {
			delete(s.env.vars, name)
		}
		if v.cond != "" && (set != v.set || !reflect.DeepEqual(now, v.value)) {
			s.doubt(name, name+" is local to a function under a condition ("+oneLine(v.cond)+")")
		}
	}
	s.src, s.line, s.saved, s.env.params = src, line, saved, before
}

// save keeps a variable that is local to the current function call under
// cond. It reports whether it was not local yet.
func (s *scanner) save(name, cond string) bool {
	if _, ok := s.saved[name]; ok || s.saved == nil {
		return false
	}
	v, ok := s.env.vars[name]
	s.saved[name] = savedVar{value: v, set: ok, exported: s.env.exported[name], cond: cond}
	return true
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

func singleQuoted(p *syntax.SglQuoted) (string, error) {
	if !p.Dollar {
		return p.Value, nil
	}
	// Format writes to its config. Passing nil shares a buffer across scans.
	text, _, err := expand.Format(&expand.Config{}, p.Value, nil)
	return text, err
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
		case *syntax.SglQuoted:
			// $'\ue000' would read as one of the converter's marks.
			if v, err := singleQuoted(p); p.Dollar && err == nil && marked(v) {
				out[i] = mark(p)
			}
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
	if a == "" || b == "" {
		return a + b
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
	if st.Background {
		s.apart(func() { s.command(st.Cmd, cond) })
		return
	}
	s.command(st.Cmd, cond)
}

func (s *scanner) command(cmd syntax.Command, cond string) {
	switch c := cmd.(type) {
	case *syntax.CallExpr:
		if len(c.Args) == 0 {
			for _, a := range c.Assigns {
				s.assign(a, cond)
			}
			return
		}
		s.call(c, cond)
	case *syntax.DeclClause:
		options := ""
		for _, a := range c.Args {
			if a.Name == nil {
				options += s.value(a.Value)
				continue
			}
			// These options print, name a function or set the global variable.
			if c.Variant.Value != "export" && c.Variant.Value != "readonly" && !strings.ContainsAny(options, "pfFg") {
				if s.save(a.Name.Value, cond) && a.Naked {
					s.empty(a.Name.Value, cond)
				}
			}
			if !a.Naked {
				s.assign(a, cond)
			}
			if c.Variant.Value == "export" {
				s.env.exported[a.Name.Value] = true
			}
		}
	case *syntax.BinaryCmd:
		switch c.Op {
		case syntax.AndStmt:
			s.stmt(c.X, cond)
			s.stmt(c.Y, and(cond, s.text(c.X)))
		case syntax.OrStmt:
			s.stmt(c.X, cond)
			s.stmt(c.Y, and(cond, "! "+s.text(c.X)))
		default: // a pipe
			s.apart(func() { s.stmt(c.X, cond) })
			s.apart(func() { s.stmt(c.Y, cond) })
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
		s.apart(func() { s.stmts(c.Stmts, cond) })
	case *syntax.FuncDecl:
		s.declare(c, cond)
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

// index evaluates an array index. ok is false when the input does not give
// it, or when it is the key of an associative array.
func (s *scanner) index(x syntax.ArithmExpr) (n int, ok bool) {
	if s.unknownNumber(x) {
		return 0, false
	}
	w, ok := x.(*syntax.Word)
	if !ok {
		n, err := expand.Arithm(s.config(), x)
		return n, err == nil
	}
	v := s.value(w)
	if syntax.ValidName(v) {
		v = s.env.Get(v).Str
	}
	n, err := strconv.Atoi(v)
	return n, err == nil
}

// element assigns val to one element of list, the array name, or adds it to
// the element's text. One that holds another value unless cond becomes a
// reference to the element. ok is false when the scanner cannot tell which
// element it is.
func (s *scanner) element(name string, list []string, x syntax.ArithmExpr, val string, add bool, cond string) (out []string, ok bool) {
	i, ok := s.index(x)
	if i < 0 {
		i += len(list)
	}
	if !ok || i < 0 || i > len(list) {
		return nil, false
	}
	elsewhere := func(e string) bool {
		w, _ := s.marks.word(e)
		return w.Cond != "" && w.Cond != cond
	}
	for k, e := range list[:min(i+1, len(list))] {
		// Many elements, or none, move the ones that follow.
		if s.marks.many(e) || elsewhere(e) && max(i, k+1) < len(list) {
			return nil, false
		}
	}
	if i == len(list) {
		return append(slices.Clone(list), s.under(cond)+val), true
	}
	out = slices.Clone(list)
	if add {
		val = out[i] + val
	}
	if w, _ := s.marks.word(out[i]); cond != "" && w.Cond != cond && out[i] != val {
		ref := fmt.Sprintf("%s[%d]", name, i)
		out[i] = s.marks.part(Part{Text: "${" + ref + "}", Why: ref + " is set under a condition (" + oneLine(cond) + ")"})
	} else {
		out[i] = s.under(cond) + val
	}
	return out, true
}

// under marks an array element that the job adds only when cond holds.
func (s *scanner) under(cond string) string {
	if cond == "" {
		return ""
	}
	return s.marks.cond(cond)
}

// setList sets an array. One with an element that the scanner could not
// place is unknown as a whole.
func (s *scanner) setList(name string, list []string, ok bool) {
	if list == nil {
		list = []string{} // expand gives one empty word for a nil list
	}
	s.env.vars[name] = expand.Variable{Set: true, Kind: expand.Indexed, List: list}
	if !ok {
		s.doubt(name, "the converter cannot follow an index that "+name+" is assigned or unset at")
	}
}

// doubt makes the value of a variable unknown.
func (s *scanner) doubt(name, why string) {
	if v := s.env.vars[name]; v.Kind == expand.Indexed {
		v.List = []string{s.marks.part(Part{Text: "${" + name + "[@]}", Why: why})}
		s.env.vars[name] = v
		return
	}
	s.set(name, s.marks.part(Part{Text: "$" + name, Var: name, Why: why}))
}

// otherwise returns what is left of an array that the job sets again or
// unsets under cond: an unknown that stands for the elements it holds when
// cond is false.
func (s *scanner) otherwise(name string, list []string, cond string) []string {
	held := func(e string) bool {
		w, _ := s.marks.word(e)
		return w.Cond != cond
	}
	if cond == "" || !slices.ContainsFunc(list, held) {
		return nil
	}
	return []string{s.marks.part(Part{Text: "${" + name + "[@]}", Why: name + " holds other values unless " + oneLine(cond)})}
}

// unset follows unset of variables and of whole arrays.
func (s *scanner) unset(args []string, cond string) {
	for _, arg := range args {
		if arg == "-f" {
			return
		}
		name, _, element := strings.Cut(arg, "[")
		_, had := s.env.vars[name]
		switch {
		case element && had:
			s.setList(name, nil, false)
		case !syntax.ValidName(name) || element: // -v is no name
		default:
			s.empty(name, cond)
			if cond == "" {
				delete(s.env.exported, name)
			}
		}
	}
}

// empty takes the value of a variable away under cond.
func (s *scanner) empty(name, cond string) {
	old, had := s.env.vars[name]
	switch {
	case !had && cond != "":
	case cond != "" && old.Kind != expand.Indexed:
		s.doubt(name, name+" is unset under a condition ("+oneLine(cond)+")")
	default:
		s.setList(name, s.otherwise(name, old.List, cond), true)
	}
}

// assign follows NAME=value, NAME[index]=value and NAME=(array). A scalar set under a
// condition, or one whose whole value is unknown, becomes a reference to
// the variable. An array element added under a condition keeps it.
func (s *scanner) assign(a *syntax.Assign, cond string) {
	name := a.Name.Value
	old, had := s.env.vars[name]
	var list []string
	if had && old.Kind == expand.Indexed {
		list = slices.Clone(old.List)
	} else if had {
		list = []string{old.Str}
	}
	if a.Index != nil {
		list, ok := s.element(name, list, a.Index, s.value(a.Value), a.Append, cond)
		s.setList(name, list, ok)
		return
	}
	if a.Array != nil {
		if !a.Append {
			list = s.otherwise(name, list, cond)
		}
		ok := true
		for _, e := range a.Array.Elems {
			if e.Index != nil {
				if list, ok = s.element(name, list, e.Index, s.value(e.Value), false, cond); !ok {
					break
				}
				continue
			}
			for _, f := range s.fields([]*syntax.Word{e.Value}) {
				list = append(list, s.under(cond)+f)
			}
		}
		s.setList(name, list, ok)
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
		body := r.Hdoc
		if r.Op == syntax.DashHdoc {
			body = untab(body)
		}
		text := body.Lit()
		// The parser finds expansions behind a delimiter such as E'O'F,
		// where bash has none.
		sc := script{text: text, exact: text != "" || len(body.Parts) == 0}
		// An unquoted delimiter leaves expansions in the body to the shell.
		if d := r.Word.Lit(); d != "" && !strings.Contains(d, `\`) {
			out, err := expand.Document(s.config(), s.hold(body))
			sc = script{text: s.marks.text(out), exact: err == nil && !marked(out)}
		}
		s.files[s.marks.text(target)] = sc
	}
}

// untab drops the tabs at the start of each line, as <<- does.
func untab(body *syntax.Word) *syntax.Word {
	out, start := &syntax.Word{}, true
	for _, p := range body.Parts {
		l, ok := p.(*syntax.Lit)
		if !ok {
			out.Parts, start = append(out.Parts, p), false
			continue
		}
		lit := *l
		if start {
			lit.Value = strings.TrimLeft(lit.Value, "\t")
		}
		lit.Value = lineTabs.ReplaceAllString(lit.Value, "\n")
		start = strings.HasSuffix(lit.Value, "\n") || start && lit.Value == ""
		out.Parts = append(out.Parts, &lit)
	}
	return out
}

var lineTabs = regexp.MustCompile(`\n\t+`)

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
// bash -c with a string that calls it. It follows calls of the code's own
// functions, shift and set --.
func (s *scanner) call(c *syntax.CallExpr, cond string) {
	args := s.fields(c.Args)
	if len(args) == 0 { // such as $PRE when PRE is empty
		return
	}
	calls := false
	fns := s.funcs[args[0]]
	for i, fn := range fns {
		when := and(cond, fn.cond)
		if i+1 < len(fns) {
			when = and(when, args[0]+" is not declared again")
		}
		calls = s.run(fn, args[1:], c.Assigns, when) || calls
	}
	switch {
	case calls:
		return
	case args[0] == "shift":
		s.shift(args[1:], cond)
	case args[0] == "unset":
		s.unset(args[1:], cond)
	case args[0] == "set" && len(args) > 1 && args[1] == "--":
		s.env.params = args[2:]
		if cond != "" {
			s.env.params = nil
		}
	}
	if code, params, ok := s.nested(args); ok {
		scan := func() { s.scan(code, params, int(c.Pos().Line())) }
		if path.Base(args[0]) == "eval" {
			scan()
		} else {
			s.apart(scan)
		}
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
	line := int(c.Pos().Line())
	if s.line > 0 {
		line = s.line
	}
	s.found = append(s.found, invocation{line: line, files: s.files, args: words[at+1:], env: s.exports(c.Assigns, args[:at])})
}

// shift drops the first parameters, or all that is known about them when
// the input does not say how many go.
func (s *scanner) shift(args []string, cond string) {
	n := 1
	if len(args) > 0 {
		var err error
		if n, err = strconv.Atoi(args[0]); err != nil || n < 0 {
			cond = "unknown"
		}
	}
	if _, ok := s.env.param(strconv.Itoa(max(n, 1))); !ok || cond != "" {
		s.env.params = nil
	} else if n <= len(s.env.params) {
		s.env.params = s.env.params[n:]
	}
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
// and eval do, and the parameters it runs with.
func (s *scanner) nested(args []string) (string, []string, bool) {
	name := path.Base(args[0])
	if name == "eval" {
		return strings.Join(args[1:], " "), s.env.params, true
	}
	for i, a := range args {
		if shellName.MatchString(path.Base(a)) && i+2 < len(args) {
			if j := slices.IndexFunc(args[i+1:], shellCode.MatchString); j >= 0 && i+j+2 < len(args) {
				// The word after the code is its $0.
				return args[i+j+2], append([]string{}, args[min(i+j+4, len(args)):]...), true
			}
		}
	}
	return "", nil, false
}

// scan follows shell code held in a string. Its calls get line, the line
// of the string.
func (s *scanner) scan(code string, params []string, line int) {
	if s.depth > 4 || !strings.Contains(code, "rebasebot") {
		return
	}
	f, err := parseBash(code)
	if err != nil {
		return
	}
	in, outer := *s, s.env.params
	s.env.params = params
	in.src, in.depth = code, s.depth+1
	if in.depth == 1 {
		in.line = line
	}
	in.notes(f)
	in.stmts(f.Stmts, "")
	s.env.params, s.declared, s.found = outer, in.declared, in.found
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
		if s.env.exported[name] {
			add(name, s.env.Get(name).Str, s.env.read[name])
		}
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
