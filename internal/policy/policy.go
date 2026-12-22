// Package policy reads the repository policy, .rebasebot.yaml, from a
// pinned destination commit and runs its verify, regenerate, refresh,
// analyze and triage commands on a candidate, and its merge drivers during
// replay.
//
// Trust boundary. The policy and every local script a command names
// directly come from the destination before the sync, never from the
// candidate, a carry or the caller's working tree. Running a command is
// local code execution with the caller's privileges, not a sandbox: the
// command can read any file the caller can. What this package guarantees
// is narrower. Commands run in a fresh checkout outside the caller's
// repository, get an allowlisted environment with no credentials, cannot
// outlive their timeout with their process group, and never run when the
// candidate changes a script they name.
package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	pathpkg "path"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// File is the policy's path in the destination tree.
const File = ".rebasebot.yaml"

// maxSize bounds the policy file this build reads.
const maxSize = 1 << 20

// Strategies a policy can pick. Replay, the default, replays each carry
// onto upstream. Merge merges upstream into the destination as one change.
const (
	StrategyReplay = "replay"
	StrategyMerge  = "merge"
)

// Policy is the parsed policy of one destination commit. It is part of a
// sync's pinned inputs, so it records the exact blob and every script
// revision the verify commands name.
type Policy struct {
	File string `json:"file"`
	// Entry is the policy's tree entry, "<mode> <type> <oid>", or empty
	// when the destination has no policy.
	Entry    string   `json:"entry,omitempty"`
	Strategy string   `json:"strategy,omitempty"`
	Upstream string   `json:"upstream,omitempty"`
	Onto     string   `json:"onto,omitempty"`
	Verify   []string `json:"verify,omitempty"`
	Scripts  []Script `json:"scripts,omitempty"`
	// Classify tags carries, Rules settle conflicted paths, and Subjects
	// name the commits the tool writes. Each entry records its line.
	Classify []Classify `json:"classify,omitempty"`
	Rules    []Rule     `json:"rules,omitempty"`
	Subjects *Subjects  `json:"subjects,omitempty"`
	// Regenerate and Refresh prepare a complete candidate, in that
	// order, each in its own trailing commit.
	Regenerate *Command `json:"regenerate,omitempty"`
	Refresh    *Command `json:"refresh,omitempty"`
	// PR titles and marks the PR the tool publishes.
	PR *PR `json:"pr,omitempty"`
	// Analyze writes advisory notes on a complete candidate, and Triage
	// explains a group of findings. Neither changes the outcome.
	Analyze string `json:"analyze,omitempty"`
	Triage  string `json:"triage,omitempty"`
}

// Script is a local file one of the policy's commands runs directly, with
// every tree entry Git or the kernel passes through to reach it: each
// directory, each symlink and its target, and the file. A script that is
// changed directly, through a symlink or through a symlinked directory has
// a different chain.
type Script struct {
	Path  string `json:"path"`
	Chain []Link `json:"chain"`
}

// Link is one entry on a script's path. A directory has no OID, so a
// change elsewhere in it does not count. Mode absent means the path ends
// here, and outside means a symlink leaves the repository.
type Link struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	OID  string `json:"oid,omitempty"`
}

// Error is an invalid or unsupported policy.
type Error struct {
	Line int
	Msg  string
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s line %d: %s", File, e.Line, e.Msg)
	}
	return File + ": " + e.Msg
}

// supported is every setting. The list is closed: anything else is
// unknown.
var supported = []string{"verify", "strategy", "upstream", "onto", "classify", "rules", "subjects", "regenerate", "refresh", "pr", "analyze", "triage"}

// Parse reads a policy strictly. Unknown keys, duplicate keys, aliases
// and values of the wrong type are errors, so no requirement is silently
// dropped.
func Parse(data []byte) (Policy, error) {
	p := Policy{File: File}
	if len(data) > maxSize {
		return p, &Error{Msg: fmt.Sprintf("is %d bytes; this build reads at most %d", len(data), maxSize)}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return p, nil
	} else if err != nil {
		return p, &Error{Msg: strings.TrimPrefix(err.Error(), "yaml: ")}
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return p, &Error{Line: more.Line, Msg: "holds more than one YAML document"}
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return p, nil
	}
	if root.Kind != yaml.MappingNode {
		return p, &Error{Line: root.Line, Msg: "must be a mapping of settings such as verify:"}
	}
	seen := map[string]int{}
	var subjectLines map[string]int
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
			return p, &Error{Line: k.Line, Msg: "setting names must be plain strings"}
		}
		if first, dup := seen[k.Value]; dup {
			return p, &Error{Line: k.Line, Msg: fmt.Sprintf("%s is set twice; it is first set on line %d", k.Value, first)}
		}
		seen[k.Value] = k.Line
		var err error
		switch k.Value {
		case "verify":
			p.Verify, err = commands(v)
		case "strategy":
			if p.Strategy, err = text(k.Value, v); err == nil && p.Strategy != StrategyReplay && p.Strategy != StrategyMerge {
				err = &Error{Line: v.Line, Msg: fmt.Sprintf("strategy %q is not replay or merge", p.Strategy)}
			}
		case "upstream":
			p.Upstream, err = text(k.Value, v)
		case "onto":
			if p.Onto, err = text(k.Value, v); err == nil {
				if _, perr := ParseOnto(p.Onto); perr != nil {
					err = &Error{Line: v.Line, Msg: perr.Error()}
				}
			}
		case "classify":
			p.Classify, err = classifyEntries(v)
		case "rules":
			p.Rules, err = ruleEntries(v)
		case "subjects":
			p.Subjects, subjectLines, err = subjectEntries(v)
		case Regenerate:
			p.Regenerate, err = commandEntry(k.Value, k, v)
		case Refresh:
			p.Refresh, err = commandEntry(k.Value, k, v)
		case "pr":
			p.PR, err = prEntries(v)
		case "analyze":
			p.Analyze, err = command(k.Value, v)
		case "triage":
			p.Triage, err = command(k.Value, v)
		default:
			err = &Error{Line: k.Line, Msg: fmt.Sprintf("unknown setting %s; this build reads %s", k.Value, strings.Join(supported, ", "))}
		}
		if err != nil {
			return p, err
		}
	}
	if p.Merge() {
		// Merge never plans commit by commit, so classify has nothing to
		// tag and no written commit has to read back as a drop.
		switch {
		case seen["classify"] > 0:
			return p, &Error{Line: seen["classify"], Msg: "classify does not apply under strategy: merge, which merges downstream as one change and never drops a commit; remove it, and revert a downstream commit in an ordinary PR to drop it"}
		case p.Subjects != nil && p.Subjects.Recovered != "":
			return p, &Error{Line: subjectLines["recovered"], Msg: "subjects.recovered does not apply under strategy: merge, which never recovers changes made in a merge as carries; remove it"}
		}
		return p, nil
	}
	p.addDefaultClassify()
	if err := p.checkSubjects(subjectLines); err != nil {
		return p, err
	}
	return p, p.checkDefaultSubjects()
}

// Merge reports whether the policy picks strategy: merge.
func (p Policy) Merge() bool { return p.Strategy == StrategyMerge }

func text(name string, v *yaml.Node) (string, error) {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || strings.TrimSpace(v.Value) == "" {
		return "", &Error{Line: v.Line, Msg: name + " must be a nonempty string"}
	}
	return v.Value, nil
}

// command reads one shell command.
func command(name string, v *yaml.Node) (string, error) {
	s, err := text(name, v)
	if err == nil && strings.ContainsRune(s, 0) {
		err = &Error{Line: v.Line, Msg: name + " contains a NUL byte"}
	}
	return s, err
}

func commands(v *yaml.Node) ([]string, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, &Error{Line: v.Line, Msg: "verify must list at least one shell command"}
	}
	var cmds []string
	for _, c := range v.Content {
		if c.Kind != yaml.ScalarNode || c.Tag != "!!str" || strings.TrimSpace(c.Value) == "" {
			return nil, &Error{Line: c.Line, Msg: "each verify entry must be a nonempty string; quote it if YAML reads it as another type"}
		}
		if strings.ContainsRune(c.Value, 0) {
			return nil, &Error{Line: c.Line, Msg: "a verify entry contains a NUL byte"}
		}
		cmds = append(cmds, c.Value)
	}
	return cmds, nil
}

// Load reads and parses the policy at commit, and records the entry of
// every script its commands name. A commit without the file has an empty
// policy.
func Load(g git.Repo, commit string) (Policy, error) {
	entry, err := Entry(g, commit, File)
	if err != nil || entry == "" {
		return Policy{File: File}, err
	}
	mode, rest, _ := strings.Cut(entry, " ")
	typ, oid, _ := strings.Cut(rest, " ")
	if typ != "blob" || (mode != "100644" && mode != "100755") {
		return Policy{File: File}, &Error{Msg: fmt.Sprintf("is not a regular file (mode %s %s)", mode, typ)}
	}
	size, err := g.Out("cat-file", "-s", oid)
	if err != nil {
		return Policy{File: File}, err
	}
	if n, _ := strconv.Atoi(size); n > maxSize {
		return Policy{File: File}, &Error{Msg: fmt.Sprintf("is %d bytes; this build reads at most %d", n, maxSize)}
	}
	data, err := g.Run(nil, []string{"cat-file", "blob", oid})
	if err != nil {
		return Policy{File: File}, err
	}
	p, err := Parse(data)
	if err != nil {
		return p, err
	}
	p.Entry = entry
	var named [][]string
	for _, c := range p.Commands() {
		paths, _ := References(c)
		named = append(named, paths)
	}
	for _, r := range p.Rules {
		if r.As == RuleDriver {
			paths, _ := DriverScripts(r.Driver)
			named = append(named, paths)
		}
	}
	seen := map[string]bool{}
	for _, paths := range named {
		for _, path := range paths {
			if seen[path] {
				continue
			}
			seen[path] = true
			chain, err := Resolve(g, commit, path)
			if err != nil {
				// Left unpinned, so any command that runs it is refused.
				continue
			}
			p.Scripts = append(p.Scripts, Script{Path: path, Chain: chain})
		}
	}
	slices.SortFunc(p.Scripts, func(a, b Script) int { return strings.Compare(a.Path, b.Path) })
	return p, nil
}

// Commands lists every command the policy runs on a candidate: verify,
// regenerate, refresh, analyze and triage. Each script they name is pinned
// the same way.
func (p Policy) Commands() []string {
	cmds := slices.Clone(p.Verify)
	for _, c := range p.Preparation() {
		cmds = append(cmds, c.Run)
	}
	for _, c := range []string{p.Analyze, p.Triage} {
		if c != "" {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

// Resolve follows path through rev's tree the way the kernel follows it
// through a checkout, one component at a time, and returns every entry it
// passes. A symlink is read from its blob and resolved from its own
// directory. A symlink loop, or a path through a submodule, is an error.
func Resolve(g git.Repo, rev, p string) ([]Link, error) {
	var chain []Link
	parts := strings.Split(p, "/")
	dir, hops := "", 0
	for len(parts) > 0 {
		name := parts[0]
		parts = parts[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if dir == "" {
				return append(chain, Link{Path: p, Mode: "outside"}), nil
			}
			dir = pathpkg.Dir(dir)
			if dir == "." {
				dir = ""
			}
			continue
		}
		next := pathpkg.Join(dir, name)
		e, err := Entry(g, rev, next)
		if err != nil {
			return nil, err
		}
		if e == "" {
			return append(chain, Link{Path: next, Mode: "absent"}), nil
		}
		f := strings.Fields(e)
		mode, oid := f[0], f[2]
		switch mode {
		case "040000":
			chain = append(chain, Link{Path: next, Mode: mode})
			dir = next
		case "120000":
			if hops++; hops > 40 {
				return nil, fmt.Errorf("%s: too many levels of symlinks", p)
			}
			chain = append(chain, Link{Path: next, Mode: mode, OID: oid})
			b, err := g.Run(nil, []string{"cat-file", "blob", oid})
			if err != nil {
				return nil, err
			}
			target := string(b)
			if strings.HasPrefix(target, "/") {
				return append(chain, Link{Path: target, Mode: "outside"}), nil
			}
			parts = append(strings.Split(target, "/"), parts...)
		case "160000":
			return nil, fmt.Errorf("%s passes through submodule %s, which a checkout leaves empty", p, next)
		default:
			chain = append(chain, Link{Path: next, Mode: mode, OID: oid})
			if len(parts) > 0 {
				return append(chain, Link{Path: p, Mode: "absent"}), nil
			}
			return chain, nil
		}
	}
	return chain, nil
}

// Entry returns path's tree entry in rev as "<mode> <type> <oid>", or empty
// when rev has no such path. A path below a symlink has no entry.
func Entry(g git.Repo, rev, path string) (string, error) {
	out, err := g.Run(nil, []string{"ls-tree", "-z", "--full-tree", rev, "--", path})
	if err != nil {
		return "", err
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, name, ok := strings.Cut(rec, "\t")
		if ok && name == path {
			return meta, nil
		}
	}
	return "", nil
}
