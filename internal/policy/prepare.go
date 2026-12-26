package policy

import (
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/openshift-eng/rebasebot/internal/pathmatch"
)

// Preparation command names, in the order they run.
const (
	Regenerate = "regenerate"
	Refresh    = "refresh"
)

// Default subjects for the commits regenerate and refresh write when the
// policy sets no subjects template for them.
const (
	DefaultRegenerateSubject = "rebasebot: regenerate"
	DefaultRefreshSubject    = "rebasebot: refresh"
)

// Command is a preparation command: regenerate derives files from the
// tree, refresh pulls external inputs. Each runs once per candidate in a
// fresh checkout and may change only the paths its Outputs match.
type Command struct {
	Run     string   `json:"run"`
	Outputs []string `json:"outputs"`
	// Line is the setting's line in the policy file.
	Line int `json:"line"`
}

// Preparation returns the configured preparation commands by name, in
// the order they run.
func (p Policy) Preparation() []NamedCommand {
	var out []NamedCommand
	if p.Regenerate != nil {
		out = append(out, NamedCommand{Name: Regenerate, Command: *p.Regenerate})
	}
	if p.Refresh != nil {
		out = append(out, NamedCommand{Name: Refresh, Command: *p.Refresh})
	}
	return out
}

// NamedCommand is a preparation command and its setting name.
type NamedCommand struct {
	Name string
	Command
}

// CoversGenerated reports whether path's first matching rule is generated
// and regenerate's outputs cover it, so regeneration rebuilds it after
// replay.
func (p Policy) CoversGenerated(path string) bool {
	_, ok := p.Generated(path)
	return ok
}

// Generated returns path's first matching rule when that rule is
// generated and regenerate's outputs cover path.
func (p Policy) Generated(path string) (Rule, bool) {
	r, ok := p.RuleFor(path)
	if !ok || r.As != RuleGenerated || p.Regenerate == nil || !pathmatch.Any(p.Regenerate.Outputs, path) {
		return Rule{}, false
	}
	return r, true
}

// RegenerateSubject renders the subject of the regenerate commit on a
// sync onto onto from dest.
func (p Policy) RegenerateSubject(onto, dest string) (string, error) {
	t := DefaultRegenerateSubject
	if p.Subjects != nil && p.Subjects.Regenerate != "" {
		t = p.Subjects.Regenerate
	}
	return render("subject", t, SubjectData{Onto: ref(onto), Dest: ref(dest)})
}

// RefreshSubject renders the subject of the refresh commit on a sync
// onto onto from dest.
func (p Policy) RefreshSubject(onto, dest string) (string, error) {
	t := DefaultRefreshSubject
	if p.Subjects != nil && p.Subjects.Refresh != "" {
		t = p.Subjects.Refresh
	}
	return render("subject", t, SubjectData{Onto: ref(onto), Dest: ref(dest)})
}

// commandEntry reads a regenerate or refresh mapping strictly.
func commandEntry(name string, k, v *yaml.Node) (*Command, error) {
	if v.Kind != yaml.MappingNode {
		return nil, &Error{Line: v.Line, Msg: name + " must be a mapping with run: <shell command> and outputs: [<path pattern>, ...]"}
	}
	f, err := entries(v, name, []string{"run", "outputs"})
	if err != nil {
		return nil, err
	}
	c := &Command{Line: k.Line}
	rv, ok := f["run"]
	if !ok {
		return nil, &Error{Line: k.Line, Msg: name + " needs run: <shell command>"}
	}
	if rv.Kind != yaml.ScalarNode || rv.Tag != "!!str" || strings.TrimSpace(rv.Value) == "" {
		return nil, &Error{Line: rv.Line, Msg: name + ".run must be a nonempty shell command; quote it if YAML reads it as another type"}
	}
	if strings.ContainsRune(rv.Value, 0) {
		return nil, &Error{Line: rv.Line, Msg: name + ".run contains a NUL byte"}
	}
	c.Run = rv.Value
	ov, ok := f["outputs"]
	if !ok {
		return nil, &Error{Line: k.Line, Msg: name + " needs outputs: [<path pattern>, ...] naming every path it may change"}
	}
	if ov.Kind != yaml.SequenceNode || len(ov.Content) == 0 {
		return nil, &Error{Line: ov.Line, Msg: name + ".outputs must list at least one path pattern"}
	}
	for _, o := range ov.Content {
		if o.Kind != yaml.ScalarNode || o.Tag != "!!str" {
			return nil, &Error{Line: o.Line, Msg: "each " + name + ".outputs pattern must be a string; quote it if YAML reads it as another type"}
		}
		if err := pathmatch.Validate(o.Value); err != nil {
			return nil, &Error{Line: o.Line, Msg: err.Error()}
		}
		c.Outputs = append(c.Outputs, o.Value)
	}
	return c, nil
}

// addDefaultClassify appends drop entries for the default regenerate and
// refresh subjects after the repository's own entries, so the next plan
// never replays the commits this tool wrote. They apply once the policy
// classifies commits or configures a preparation command, and only where
// no earlier entry already matches the subject.
func (p *Policy) addDefaultClassify() {
	if len(p.Classify) == 0 && p.Regenerate == nil && p.Refresh == nil {
		return
	}
	for _, s := range []string{DefaultRegenerateSubject, DefaultRefreshSubject} {
		if p.Tag(s).Entry > 0 {
			continue
		}
		p.Classify = append(p.Classify, Classify{Subject: "^" + regexp.QuoteMeta(s) + "$", As: TagDrop, Default: true})
	}
}

// checkDefaultSubjects refuses a preparation command whose commits would
// get a default subject that an earlier classify entry tags as something
// other than drop.
func (p Policy) checkDefaultSubjects() error {
	for _, c := range []struct {
		name, custom, subject string
		cmd                   *Command
	}{
		{Regenerate, subject(p.Subjects, Regenerate), DefaultRegenerateSubject, p.Regenerate},
		{Refresh, subject(p.Subjects, Refresh), DefaultRefreshSubject, p.Refresh},
	} {
		if c.cmd == nil || c.custom != "" {
			continue
		}
		if t := p.Tag(c.subject); t.Tag != TagDrop {
			return &Error{Line: c.cmd.Line, Msg: fmt.Sprintf("%s commits get the default subject %q, and the classify entry on line %d tags it %s; set subjects.%s to a subject classify tags drop, or change that entry, so the plan never replays these commits", c.name, c.subject, t.Line, t.Tag, c.name)}
		}
	}
	return nil
}

func subject(s *Subjects, name string) string {
	if s == nil {
		return ""
	}
	if name == Regenerate {
		return s.Regenerate
	}
	return s.Refresh
}
