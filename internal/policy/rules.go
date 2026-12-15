package policy

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v3"

	"github.com/openshift-eng/rebasebot/internal/pathmatch"
)

// Carry tags classify gives a planned commit.
const (
	TagCarry      = "carry"
	TagDrop       = "drop"
	TagUpstreamPR = "upstream-pr"
	TagUntagged   = "untagged"
)

// Path rule kinds.
const (
	RuleOwned      = "owned"
	RulePreferFork = "prefer-fork"
	RuleUnion      = "union"
	RuleGenerated  = "generated"
	RuleDriver     = "driver"
)

// Classify is one classify entry. The first entry whose Subject matches
// a commit's subject, or whose Trailer key a commit's message carries,
// tags it. Exactly one of Subject and Trailer is set.
type Classify struct {
	Subject string `json:"subject,omitempty"`
	// Trailer is a Git trailer key, matched without regard to case. An
	// upstream-pr entry reads its PR numbers from the trailer's values.
	Trailer string `json:"trailer,omitempty"`
	As      string `json:"as"`
	// PR expands to the PR numbers of an upstream-pr subject entry, as in
	// $1.
	PR   string `json:"pr,omitempty"`
	Line int    `json:"line"`
	// Default marks an entry the policy did not write: the drop entry
	// for a default regenerate or refresh subject, after the repo's own.
	Default bool `json:"default,omitempty"`
}

// Rule is one rules entry. The first entry with a pattern that matches a
// conflicted path settles it.
type Rule struct {
	Paths []string `json:"paths"`
	As    string   `json:"as"`
	// Driver is the shell command a driver rule runs, with Git's
	// merge-driver placeholders.
	Driver string `json:"driver,omitempty"`
	Line   int    `json:"line"`
}

// Subjects are the templates for subjects of commits the tool writes.
type Subjects struct {
	Regenerate string `json:"regenerate,omitempty"`
	Refresh    string `json:"refresh,omitempty"`
	Recovered  string `json:"recovered,omitempty"`
}

// Tagged is how classify tags one subject. Entry is the 1-based classify
// entry that matched, or 0 when none did.
type Tagged struct {
	Tag   string
	PRs   []int
	Entry int
	Line  int
}

// Trailer is one Git trailer of a commit message.
type Trailer struct {
	Key, Value string
}

// ParseTrailers reads trailer lines as git log's %(trailers:only,unfold)
// prints them, one Key: value per line. Lines without a colon are
// skipped.
func ParseTrailers(raw string) []Trailer {
	var out []Trailer
	for _, l := range strings.Split(raw, "\n") {
		l = strings.TrimRight(l, "\r")
		if strings.TrimSpace(l) == "" {
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		out = append(out, Trailer{Key: strings.TrimSpace(k), Value: strings.TrimSpace(v)})
	}
	return out
}

// Tag classifies a commit subject alone; trailer entries never match.
func (p Policy) Tag(subject string) Tagged {
	return p.TagCommit(subject, nil)
}

var number = regexp.MustCompile(`\d+`)

// TagCommit classifies a commit by its subject and trailers: the first
// matching entry wins, and an unmatched commit is untagged. An
// upstream-pr trailer entry matches only when the trailer names at least
// one PR number.
func (p Policy) TagCommit(subject string, trailers []Trailer) Tagged {
	for i, c := range p.Classify {
		t := Tagged{Tag: c.As, Entry: i + 1, Line: c.Line}
		if c.Trailer != "" {
			matched := false
			for _, tr := range trailers {
				if !strings.EqualFold(tr.Key, c.Trailer) {
					continue
				}
				matched = true
				t.PRs = appendPRs(t.PRs, tr.Value)
			}
			if !matched || c.As == TagUpstreamPR && len(t.PRs) == 0 {
				continue
			}
			if c.As != TagUpstreamPR {
				t.PRs = nil
			}
			return t
		}
		re, err := regexp.Compile(c.Subject)
		if err != nil {
			continue
		}
		m := re.FindStringSubmatchIndex(subject)
		if m == nil {
			continue
		}
		if c.As == TagUpstreamPR {
			t.PRs = appendPRs(t.PRs, string(re.ExpandString(nil, c.PR, subject, m)))
		}
		return t
	}
	return Tagged{Tag: TagUntagged}
}

// appendPRs appends the positive numbers in s that prs lacks, in order.
func appendPRs(prs []int, s string) []int {
	for _, n := range number.FindAllString(s, -1) {
		if v, err := strconv.Atoi(n); err == nil && v > 0 && !slices.Contains(prs, v) {
			prs = append(prs, v)
		}
	}
	return prs
}

// RuleFor returns the first rule with a pattern that matches path.
func (p Policy) RuleFor(path string) (Rule, bool) {
	for _, r := range p.Rules {
		if pathmatch.Any(r.Paths, path) {
			return r, true
		}
	}
	return Rule{}, false
}

// Owned reports whether path's first matching rule is owned.
func (p Policy) Owned(path string) (Rule, bool) {
	r, ok := p.RuleFor(path)
	return r, ok && r.As == RuleOwned
}

// Driver reports whether path's first matching rule is driver.
func (p Policy) Driver(path string) (Rule, bool) {
	r, ok := p.RuleFor(path)
	return r, ok && r.As == RuleDriver
}

// Ref names a commit in a subject template.
type Ref struct {
	SHA   string
	Short string
}

// SubjectData is what a subjects template can use.
type SubjectData struct {
	Merge, Onto, Dest Ref
}

// RecoveredSubject renders subjects.recovered for the changes made in
// merge, on a plan onto onto from dest, or returns "" when the policy
// sets none.
func (p Policy) RecoveredSubject(merge, onto, dest string) (string, error) {
	if p.Subjects == nil || p.Subjects.Recovered == "" {
		return "", nil
	}
	return render(p.Subjects.Recovered, SubjectData{Merge: ref(merge), Onto: ref(onto), Dest: ref(dest)})
}

func ref(sha string) Ref {
	s := sha
	if len(s) > 12 {
		s = s[:12]
	}
	return Ref{SHA: sha, Short: s}
}

func render(text string, data SubjectData) (string, error) {
	t, err := template.New("subject").Option("missingkey=error").Parse(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

// entries reads a mapping's keys strictly: each key once, a plain string
// and one of allowed. unsupported keys get their own message.
func entries(v *yaml.Node, what string, allowed []string, unsupported map[string]string) (map[string]*yaml.Node, error) {
	if v.Kind != yaml.MappingNode {
		return nil, &Error{Line: v.Line, Msg: fmt.Sprintf("each %s must be a mapping with %s", what, strings.Join(allowed, ", "))}
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(v.Content); i += 2 {
		k, val := v.Content[i], v.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
			return nil, &Error{Line: k.Line, Msg: fmt.Sprintf("%s keys must be plain strings", what)}
		}
		if _, dup := out[k.Value]; dup {
			return nil, &Error{Line: k.Line, Msg: fmt.Sprintf("%s sets %s twice", what, k.Value)}
		}
		if msg, ok := unsupported[k.Value]; ok {
			return nil, &Error{Line: k.Line, Msg: msg}
		}
		if !slices.Contains(allowed, k.Value) {
			return nil, &Error{Line: k.Line, Msg: fmt.Sprintf("unknown key %s in %s; this build reads %s", k.Value, what, strings.Join(allowed, ", "))}
		}
		out[k.Value] = val
	}
	return out, nil
}

func list(v *yaml.Node, name string) ([]*yaml.Node, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, &Error{Line: v.Line, Msg: name + " must list at least one entry"}
	}
	return v.Content, nil
}

func classifyEntries(v *yaml.Node) ([]Classify, error) {
	items, err := list(v, "classify")
	if err != nil {
		return nil, err
	}
	var out []Classify
	for _, it := range items {
		f, err := entries(it, "classify entry", []string{"subject", "trailer", "as", "pr"}, nil)
		if err != nil {
			return nil, err
		}
		c := Classify{Line: it.Line}
		sv, hasSubject := f["subject"]
		tv, hasTrailer := f["trailer"]
		switch {
		case !hasSubject && !hasTrailer:
			return nil, &Error{Line: it.Line, Msg: "a classify entry needs subject: <regular expression> or trailer: <key>"}
		case hasSubject && hasTrailer:
			return nil, &Error{Line: tv.Line, Msg: "a classify entry may set subject or trailer, not both"}
		}
		var re *regexp.Regexp
		if hasSubject {
			if c.Subject, err = text("subject", sv); err != nil {
				return nil, err
			}
			var rerr error
			if re, rerr = regexp.Compile(c.Subject); rerr != nil {
				return nil, &Error{Line: sv.Line, Msg: fmt.Sprintf("subject %q is not a valid regular expression: %v", c.Subject, rerr)}
			}
		} else {
			if c.Trailer, err = text("trailer", tv); err != nil {
				return nil, err
			}
			if !trailerKey.MatchString(c.Trailer) {
				return nil, &Error{Line: tv.Line, Msg: fmt.Sprintf("trailer %q is not a Git trailer key; use letters, digits and hyphens, such as trailer: Upstream-PR", c.Trailer)}
			}
		}
		av, ok := f["as"]
		if !ok {
			return nil, &Error{Line: it.Line, Msg: "a classify entry needs as: carry, drop or upstream-pr"}
		}
		if c.As, err = text("as", av); err != nil {
			return nil, err
		}
		if c.As != TagCarry && c.As != TagDrop && c.As != TagUpstreamPR {
			return nil, &Error{Line: av.Line, Msg: fmt.Sprintf("classify as %q is not one of carry, drop, upstream-pr", c.As)}
		}
		pv, hasPR := f["pr"]
		switch {
		case hasTrailer && hasPR:
			return nil, &Error{Line: pv.Line, Msg: "pr applies only to subject: entries with as: upstream-pr; trailer: reads PR numbers from the trailer value"}
		case hasTrailer:
		case c.As == TagUpstreamPR && !hasPR:
			return nil, &Error{Line: it.Line, Msg: "an upstream-pr entry needs pr: naming the group that holds the PR numbers, such as pr: $1"}
		case c.As != TagUpstreamPR && hasPR:
			return nil, &Error{Line: pv.Line, Msg: "pr applies only to as: upstream-pr"}
		case hasPR:
			if c.PR, err = text("pr", pv); err != nil {
				return nil, err
			}
			if err := groups(re, c.PR); err != nil {
				return nil, &Error{Line: pv.Line, Msg: err.Error()}
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// trailerKey is what Git accepts as a trailer key.
var trailerKey = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

var groupRef = regexp.MustCompile(`\$(\$|\{([^}]*)\}|([A-Za-z0-9_]+))`)

// groups checks that template refers only to groups re has, and to at
// least one, so an upstream-pr tag always names where its numbers are.
func groups(re *regexp.Regexp, template string) error {
	n := 0
	for _, m := range groupRef.FindAllStringSubmatch(template, -1) {
		if m[1] == "$" {
			continue
		}
		name := m[2] + m[3]
		if i, err := strconv.Atoi(name); err == nil {
			if i < 1 || i > re.NumSubexp() {
				return fmt.Errorf("pr %q refers to group %d, but the subject has %d groups", template, i, re.NumSubexp())
			}
		} else if re.SubexpIndex(name) < 0 {
			return fmt.Errorf("pr %q refers to group %q, which the subject does not name", template, name)
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("pr %q names no group of the subject; use $1 or ${name}", template)
	}
	return nil
}

func ruleEntries(v *yaml.Node) ([]Rule, error) {
	items, err := list(v, "rules")
	if err != nil {
		return nil, err
	}
	var out []Rule
	for _, it := range items {
		f, err := entries(it, "rule", []string{"paths", "as", "driver"}, nil)
		if err != nil {
			return nil, err
		}
		r := Rule{Line: it.Line}
		pv, ok := f["paths"]
		if !ok {
			return nil, &Error{Line: it.Line, Msg: "a rule needs paths: [<pattern>, ...]"}
		}
		if pv.Kind != yaml.SequenceNode || len(pv.Content) == 0 {
			return nil, &Error{Line: pv.Line, Msg: "paths must list at least one path pattern"}
		}
		for _, p := range pv.Content {
			if p.Kind != yaml.ScalarNode || p.Tag != "!!str" {
				return nil, &Error{Line: p.Line, Msg: "each path pattern must be a string; quote it if YAML reads it as another type"}
			}
			if err := pathmatch.Validate(p.Value); err != nil {
				return nil, &Error{Line: p.Line, Msg: err.Error()}
			}
			r.Paths = append(r.Paths, p.Value)
		}
		av, ok := f["as"]
		if !ok {
			return nil, &Error{Line: it.Line, Msg: "a rule needs as: owned, prefer-fork, union, generated or driver"}
		}
		if r.As, err = text("as", av); err != nil {
			return nil, err
		}
		dv, hasDriver := f["driver"]
		switch r.As {
		case RuleOwned, RulePreferFork, RuleUnion, RuleGenerated:
			if hasDriver {
				return nil, &Error{Line: dv.Line, Msg: "driver applies only to as: driver"}
			}
		case RuleDriver:
			if !hasDriver {
				return nil, &Error{Line: it.Line, Msg: "a driver rule needs driver: <shell command>, such as driver: ./hack/merge-json %O %A %B"}
			}
			if r.Driver, err = text("driver", dv); err != nil {
				return nil, err
			}
			if err := checkDriver(r.Driver); err != nil {
				return nil, &Error{Line: dv.Line, Msg: err.Error()}
			}
		default:
			return nil, &Error{Line: av.Line, Msg: fmt.Sprintf("rule as %q is not one of owned, prefer-fork, union, generated, driver", r.As)}
		}
		out = append(out, r)
	}
	return out, nil
}

func subjectEntries(v *yaml.Node) (*Subjects, map[string]int, error) {
	f, err := entries(v, "subjects", []string{"regenerate", "refresh", "recovered"}, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(f) == 0 {
		return nil, nil, &Error{Line: v.Line, Msg: "subjects must set at least one of regenerate, refresh, recovered"}
	}
	s := &Subjects{}
	lines := map[string]int{}
	for name, val := range f {
		t, err := text("subjects."+name, val)
		if err != nil {
			return nil, nil, err
		}
		if strings.ContainsAny(t, "\n\x00") {
			return nil, nil, &Error{Line: val.Line, Msg: "subjects." + name + " must be one line"}
		}
		if _, err := render(t, sample); err != nil {
			return nil, nil, &Error{Line: val.Line, Msg: fmt.Sprintf("subjects.%s is not a valid template: %v; it can use .Merge, .Onto and .Dest with .SHA and .Short", name, err)}
		}
		lines[name] = val.Line
		switch name {
		case "regenerate":
			s.Regenerate = t
		case "refresh":
			s.Refresh = t
		case "recovered":
			s.Recovered = t
		}
	}
	return s, lines, nil
}

var sample = SubjectData{Merge: ref(strings.Repeat("a", 40)), Onto: ref(strings.Repeat("b", 40)), Dest: ref(strings.Repeat("c", 40))}

// checkSubjects refuses subject templates the plan would misclassify:
// regenerate and refresh commits must be drops and recovered merge
// changes must stay carries.
func (p Policy) checkSubjects(lines map[string]int) error {
	if p.Subjects == nil {
		return nil
	}
	for _, s := range []struct {
		name, text string
		drop       bool
	}{
		{"regenerate", p.Subjects.Regenerate, true},
		{"refresh", p.Subjects.Refresh, true},
		{"recovered", p.Subjects.Recovered, false},
	} {
		if s.text == "" {
			continue
		}
		subject, _ := render(s.text, sample)
		t := p.Tag(subject)
		where := "no classify entry matches it"
		switch {
		case t.Entry > 0 && p.Classify[t.Entry-1].Default:
			where = fmt.Sprintf("rebasebot's default classify entry /%s/, for the commits it writes, tags it %s", p.Classify[t.Entry-1].Subject, t.Tag)
		case t.Entry > 0:
			where = fmt.Sprintf("the classify entry on line %d tags it %s", t.Line, t.Tag)
		}
		switch {
		case s.drop && t.Tag != TagDrop:
			return &Error{Line: lines[s.name], Msg: fmt.Sprintf("subjects.%s renders as %q, and %s; add a classify entry that tags it drop so the plan never replays these commits", s.name, subject, where)}
		case !s.drop && (t.Tag == TagDrop || t.Tag == TagUpstreamPR):
			return &Error{Line: lines[s.name], Msg: fmt.Sprintf("subjects.recovered renders as %q, and %s; recovered merge changes must stay carries", subject, where)}
		}
	}
	return nil
}
