package convert

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ReadArgs reads a command line the shell has already split.
func ReadArgs(args []string) []Command {
	if len(args) > 0 && path.Base(args[0]) == "rebasebot" {
		args = args[1:]
	}
	var words []Word
	for _, a := range args {
		words = append(words, literal(a))
	}
	return []Command{{Source: Source{File: "command line"}, Args: words}}
}

// Read finds the Python rebasebot commands in one file: a ci-operator
// config, a GitHub Actions workflow, an OADP rebase config or shell code.
// name decides between them where the content does not. sibling reads a
// file by its path relative to this one, and may be nil. A readable
// command is returned even when another part of the file is not readable.
func Read(name string, data []byte, sibling func(string) ([]byte, error)) ([]Command, error) {
	src := string(data)
	if doc := workflow(name, data); doc != nil {
		return readYAML(name, src, doc)
	}
	switch ext := path.Ext(name); {
	case ext == ".yaml" || ext == ".yml":
		var doc yaml.Node
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("cannot parse the YAML: %w", err)
		}
		return readYAML(name, src, &doc)
	case strings.HasSuffix(name, ".env.sh") || oadpConfig.MatchString(src) && !strings.Contains(src, "rebasebot --"):
		return readOADP(name, src, sibling)
	}
	s, err := scanShell(src, nil, nil)
	if err != nil {
		return nil, err
	}
	var out []Command
	for _, inv := range s.found {
		out = append(out, Command{Source: Source{File: name, Line: inv.line}, Args: inv.args, files: inv.files, env: inv.env})
	}
	if len(out) == 0 {
		return nil, noCall(namedOn(src, 1))
	}
	return out, nil
}

// noCall says that an input holds no call the converter can read. line is
// where the input names rebasebot, or 0.
func noCall(line int) error {
	if line == 0 {
		return errors.New("it calls no rebasebot, so there is nothing to convert")
	}
	return fmt.Errorf("it names rebasebot on line %d, but not in a call the converter can read; give it the command line itself: rebasebot-convert rebasebot --source ...", line)
}

// namedOn returns the first line of code that names rebasebot outside a
// comment, counting from first, or 0.
func namedOn(code string, first int) int {
	for i, l := range strings.Split(code, "\n") {
		if strings.Contains(l, "rebasebot") && !strings.HasPrefix(strings.TrimSpace(l), "#") {
			return first + i
		}
	}
	return 0
}

// workflow parses data as YAML when it has the shape of a CI
// configuration, so a config piped in needs no name.
func workflow(name string, data []byte) *yaml.Node {
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(doc.Content[0].Content); i += 2 {
		if slices.Contains([]string{"jobs", "tests", "steps"}, doc.Content[0].Content[i].Value) {
			return &doc
		}
	}
	return nil
}

// yamlReader walks a CI configuration for steps that call rebasebot. Both
// formats keep a step's shell code in one string and its variables in env
// entries of the step or of what encloses it.
type yamlReader struct {
	file  string
	lines []string
	out   []Command
	errs  []error
	// named is the first line that names rebasebot without a call.
	named int
	// actions marks a GitHub Actions workflow.
	actions bool
}

type stepEnv struct {
	values map[string]string
	hints  map[string]Part
}

func readYAML(name, src string, doc *yaml.Node) ([]Command, error) {
	r := &yamlReader{file: name, lines: strings.Split(src, "\n")}
	r.walk(doc, "", stepEnv{}, 0)
	if len(r.out) == 0 && len(r.errs) == 0 {
		return nil, noCall(r.named)
	}
	return r.out, errors.Join(r.errs...)
}

func (r *yamlReader) walk(n *yaml.Node, job string, env stepEnv, depth int) {
	switch {
	case depth > 100:
		return
	case n.Kind == yaml.AliasNode:
		r.walk(n.Alias, job, env, depth+1)
	case n.Kind != yaml.MappingNode:
		for _, c := range n.Content {
			r.walk(c, job, env, depth+1)
		}
	default:
		if as := field(n, "as"); as != nil && as.Kind == yaml.ScalarNode {
			job = strings.TrimPrefix(job+"/"+as.Value, "/")
		} else if name := field(n, "name"); name != nil && name.Kind == yaml.ScalarNode && field(n, "run") != nil {
			job = strings.TrimPrefix(job+"/"+name.Value, "/")
		}
		env = env.with(field(n, "env"))
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i].Value, n.Content[i+1]
			switch {
			case (k == "commands" || k == "run") && v.Kind == yaml.ScalarNode:
				r.code(v, job, env)
			case k == "jobs" && v.Kind == yaml.MappingNode:
				r.actions = true
				for j := 0; j+1 < len(v.Content); j += 2 {
					r.walk(v.Content[j+1], v.Content[j].Value, env, depth+1)
				}
			case k != "env":
				r.walk(v, job, env, depth+1)
			}
		}
	}
}

func field(n *yaml.Node, name string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == name {
			return n.Content[i+1]
		}
	}
	return nil
}

// with adds an env entry: a mapping of values, or ci-operator's list of
// variables with defaults.
func (e stepEnv) with(n *yaml.Node) stepEnv {
	if n == nil {
		return e
	}
	out := stepEnv{values: map[string]string{}, hints: map[string]Part{}}
	for k, v := range e.values {
		out.values[k] = v
	}
	for k, v := range e.hints {
		out.hints[k] = v
	}
	set := func(name string, v *yaml.Node) {
		delete(out.values, name)
		delete(out.hints, name)
		switch {
		case v == nil || v.Kind != yaml.ScalarNode:
			out.hints[name] = Part{Text: "$" + name, Var: name, Why: "the input declares " + name + " without a value"}
		case expression.MatchString(v.Value):
			out.hints[name] = Part{Text: "$" + name, Var: name, Why: "GitHub Actions sets " + name + " from " + strings.TrimSpace(v.Value)}
		default:
			out.values[name] = v.Value
		}
	}
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			set(n.Content[i].Value, n.Content[i+1])
		}
	case yaml.SequenceNode:
		for _, item := range n.Content {
			if name := field(item, "name"); name != nil {
				v := field(item, "default")
				if v == nil {
					v = field(item, "value")
				}
				set(name.Value, v)
			}
		}
	}
	return out
}

// expression is a GitHub Actions expression, which the runner replaces
// before the shell sees the code.
var expression = regexp.MustCompile(`\$\{\{.*?\}\}`)

func (r *yamlReader) code(v *yaml.Node, job string, env stepEnv) {
	if !strings.Contains(v.Value, "rebasebot") {
		return
	}
	hints := map[string]Part{}
	for k, h := range env.hints {
		hints[k] = h
	}
	src := expression.ReplaceAllStringFunc(v.Value, func(expr string) string {
		name := fmt.Sprintf("__expression_%d", len(hints))
		hints[name] = Part{Text: expr, Why: "GitHub Actions fills in " + expr}
		return "${" + name + "}"
	})
	s, err := scanShell(src, env.values, hints)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("line %d: %w", v.Line, err))
		return
	}
	// A block scalar's text starts on the line after its header.
	first := v.Line - 1
	if v.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		first = v.Line
	}
	for _, inv := range s.found {
		r.out = append(r.out, Command{Source: Source{File: r.file, Job: job, Line: first + inv.line}, Args: inv.args, files: inv.files, env: inv.env, noProw: r.actions, actions: r.actions})
	}
	if len(s.found) == 0 && r.named == 0 {
		r.named = namedOn(v.Value, first+1)
	}
}

var (
	oadpConfig  = regexp.MustCompile(`(?m)^\s*(SOURCE_UPSTREAM_REPO|SKIP_REPO)=`)
	oadpVersion = regexp.MustCompile(`oadp-(1\.[0-9]+|dev)`)
	requiredVar = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*):\?`)
)

// oadpRunner is the command run-oadp-rebase.sh builds from a config, with
// the defaults the script has for everything a config does not set.
const oadpRunner = `
rebasebot --conflict-policy strict \
  --source "$SOURCE_UPSTREAM_REPO" --dest "$DESTINATION_DOWNSTREAM_REPO" --rebase "$REBASE_REPO" \
  --git-username 'oadp-rebasebot-cloner[bot]' \
  --git-email '227483447+oadp-rebasebot-cloner[bot]@users.noreply.github.com' \
  --github-app-id 1810299 --github-app-key /secrets/oadp-rebasebot-app-key \
  --github-cloner-id 1810272 --github-cloner-key /secrets/oadp-rebasebot-cloner-key \
  $HOOK_SCRIPTS $EXTRA_REBASEBOT_ARGS
`

// readOADP reads an OADP rebase config the way run-oadp-rebase.sh does:
// the version file its name selects, then the config, then the command.
func readOADP(name, src string, sibling func(string) ([]byte, error)) ([]Command, error) {
	env := map[string]string{"HOOK_SCRIPTS": "", "EXTRA_REBASEBOT_ARGS": "", "SKIP_REPO": "", "GO_VET_TAGS": "", "GO_VET_SKIP": ""}
	versions := map[string]bool{}
	versionFile, code := "", ""
	if vs := oadpVersion.FindAllString(path.Base(name), -1); len(vs) > 0 && sibling != nil {
		versionFile = "versions/" + vs[len(vs)-1] + ".env"
		if b, err := sibling("../" + versionFile); err == nil {
			code = string(b) + "\n"
			for _, m := range regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*)=`).FindAllStringSubmatch(code, -1) {
				versions[m[1]] = true
			}
		}
	}
	s, err := scanShell(code+src+"\n"+oadpRunner, env, nil)
	if err != nil {
		return nil, err
	}
	value := func(name string) string {
		w, _ := s.marks.word(s.env.vars[name].Str)
		return w.String()
	}
	if value("SKIP_REPO") == "true" {
		return []Command{{Source: Source{File: name}, SkipReason: "SKIP_REPO is true, so run-oadp-rebase.sh never runs rebasebot for it"}}, nil
	}
	if len(s.found) != 1 {
		return nil, noCall(0)
	}
	cmd := Command{Source: Source{File: name}, Args: s.found[0].args, files: s.found[0].files, noProw: true}
	for _, v := range []string{"GO_VET_TAGS", "GO_VET_SKIP"} {
		if val := value(v); val != "" {
			cmd.HookEnv = append(cmd.HookEnv, v+"="+val)
		}
	}
	for _, m := range requiredVar.FindAllStringSubmatch(src, -1) {
		if versions[m[1]] {
			cmd.notes = append(cmd.notes, fmt.Sprintf("onto: repeats %s from %s. To keep that file the one place to change it, leave onto: out of the policy and let the job pass --onto from $%s: refs/tags/<tag> or refs/remotes/upstream/<branch>.", m[1], versionFile, m[1]))
		}
	}
	return []Command{cmd}, nil
}
