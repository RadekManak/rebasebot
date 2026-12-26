// Package verify checks a replayed result against the original carries and
// upstream. It reads only Git objects and shares no code with plan or
// replay, so a bug that produces a wrong result cannot also hide it.
package verify

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/pathmatch"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Check names.
const (
	CheckMarkers  = "no-new-markers"
	CheckUpstream = "upstream-preserved"
	CheckIntent   = "intent-preserved"
	CheckEmpty    = "empty-replay"
	CheckOutputs  = "declared-outputs"
)

// Change is what a carry did: the tree before it and the tree after it.
type Change struct {
	Base, Tree string
	// Name is the commit that made it, for a finding to name.
	Name string
	// Merges are the merges whose own changes are in it, and Commits the
	// changes of the commits in it, when a merge made it or it stands for
	// several commits. A conflict that such a merge holds is no text of the
	// fork's, however its labels read.
	Merges  []string
	Commits []Change
	// Range lists the commits of a change that is a whole branch, as
	// arguments for git rev-list. It stands for Merges and Commits.
	Range []string
}

// Verifier runs the checks against one repository. A check may use several
// goroutines, but the caller runs one check at a time.
type Verifier struct {
	g   git.Repo
	obj *objects
	// merges is nil until the first merge.
	merges *merges
	// files caches the lines of files, and diffs the hunks between two of
	// them. listings and moves cache changes and renames by their two trees.
	files    *cache[entry, []string]
	diffs    *cache[[2]entry, []hunk]
	listings *cache[[2]string, []change]
	moves    *cache[[2]string, *renamed]
	// spare is the package's, or nil to work on the caller's goroutine alone.
	spare chan struct{}
	// mu guards plain and origs.
	mu sync.Mutex
	// plain has the files known to hold no line like a conflict marker.
	plain map[entry]bool
	// sizes caches the conflict-marker-size of each path. Git takes 7 for an
	// unset or invalid one.
	sizes map[string]int
	// vendor caches the modules of each tree:vendor-directory, and edited
	// what the commits in ForkRange changed below each vendor directory.
	vendor map[string]*modules
	edited map[string]map[string][]edit
	origs  map[string]Change
	// Rules are the destination policy's path rules. Upstream's changes
	// lost or restored on a path whose first matching rule is owned are
	// notes, not flags, so they stay visible without needing a decision.
	// Intent findings there stay flags: owned keeps the fork's file whole,
	// so losing the fork's own edits breaks the rule.
	// prefer-fork and union output is checked like any resolution.
	Rules []policy.Rule
	// Regenerate is the destination policy's regenerate command, or nil.
	// It rebuilds its outputs after replay, so Carry leaves their upstream
	// and intent checks to Final, which sees the regenerated tree. There a
	// path whose first matching rule is generated and that its outputs
	// cover reports findings as notes; a path only listed in its outputs
	// is checked as usual.
	Regenerate *policy.Command
	// Replayed is the tree that regenerate ran on for the tree that Final is
	// given, or empty when it did not run. A path in its outputs that it did
	// not write still has what the replay left there, which no carry's
	// checks have judged.
	Replayed string
	// DriverSettled names paths that a driver rule settled for the check
	// being run. When a path is in DriverSettled and its first matching
	// rule in Rules is driver, per-path upstream-preserved and
	// intent-preserved findings become advisory notes instead of flags.
	// no-new-markers still fails, and empty-after-conflict stays a flag.
	// The names are as git.Text gives them, since a saved session holds no
	// other form.
	DriverSettled map[string]bool
	// ForkRange names the fork's own commits, as in "upstream..main".
	// Vendored looks there for vendored files that someone edited.
	ForkRange string
}

func (v *Verifier) policy() policy.Policy {
	return policy.Policy{Rules: v.Rules, Regenerate: v.Regenerate}
}

// regenerated turns each flag on a path regeneration rebuilds into a note
// that names the rule and regenerate, so it stays visible without
// needing a decision. A file that had another path stays a flag unless
// that path was generated too: regeneration does not rebuild what someone
// wrote by hand.
func (v *Verifier) regenerated(cs []report.Check, names map[string][]string) []report.Check {
	p := v.policy()
	for i, c := range cs {
		if c.Result != report.Flag || c.Path == "" || slices.ContainsFunc(names[c.Path], func(name string) bool {
			_, ok := p.Generated(name)
			return !ok
		}) {
			continue
		}
		if rule, ok := p.Generated(c.Path); ok {
			cs[i].Result = report.Note
			cs[i].Evidence = fmt.Sprintf("%s declares this path generated (line %d) and regenerate's outputs (line %d) cover it, so regeneration rebuilds it; review: %s",
				policy.File, rule.Line, v.Regenerate.Line, c.Evidence)
		}
	}
	return cs
}

// driverSettled turns each flag on a path settled by a driver rule into
// an advisory note that names the rule, so line-level findings stay
// visible without needing accept. The rule must cover every path the file
// had, as in regenerated. Markers remain failures.
func (v *Verifier) driverSettled(cs []report.Check, names map[string][]string) []report.Check {
	if len(v.DriverSettled) == 0 {
		return cs
	}
	p := v.policy()
	for i, c := range cs {
		if c.Result != report.Flag || c.Path == "" || !v.DriverSettled[git.Text([]byte(c.Path))] || slices.ContainsFunc(names[c.Path], func(name string) bool {
			_, ok := p.Driver(name)
			return !ok
		}) {
			continue
		}
		if rule, ok := p.Driver(c.Path); ok {
			cs[i].Result = report.Note
			cs[i].Evidence = fmt.Sprintf("%s declares a driver rule (line %d) that settled this path; review: %s",
				policy.File, rule.Line, c.Evidence)
		}
	}
	return cs
}

// Open starts a verifier.
func Open(g git.Repo) (*Verifier, error) {
	o, err := openObjects(g)
	if err != nil {
		return nil, err
	}
	return &Verifier{g: g, obj: o, sizes: map[string]int{}, vendor: map[string]*modules{}, edited: map[string]map[string][]edit{},
		files: newCache[entry, []string](keepLines), diffs: newCache[[2]entry, []hunk](keepDiffs),
		listings: newCache[[2]string, []change](keepListings), moves: newCache[[2]string, *renamed](keepListings),
		plain: map[entry]bool{}, spare: spare}, nil
}

// Close stops the verifier's git processes.
func (v *Verifier) Close() error {
	err := v.obj.close()
	if v.merges != nil {
		err = errors.Join(err, v.merges.proc.Close())
	}
	return err
}

// Original returns the change a commit made. For a merge it is the
// difference between Git's own merge of the parents and the merge's tree,
// so a merge's own edits are checked like any other carry.
func (v *Verifier) Original(sha string) (Change, error) {
	if git.IsObjectID(sha) {
		v.mu.Lock()
		ch, ok := v.origs[sha]
		v.mu.Unlock()
		if ok {
			return ch, nil
		}
		tree, ps, ok, err := v.obj.commitHeader(sha)
		if err != nil {
			return Change{}, err
		}
		if ok {
			var ch Change
			switch len(ps) {
			case 0:
				empty, err := v.g.EmptyTree()
				if err != nil {
					return Change{}, err
				}
				ch = Change{Base: empty, Tree: tree}
			case 1:
				base, _, pok, err := v.obj.commitHeader(ps[0])
				if err != nil {
					return Change{}, err
				}
				if !pok {
					if base, err = v.g.Tree(ps[0]); err != nil {
						return Change{}, err
					}
				}
				ch = Change{Base: base, Tree: tree}
			case 2:
				out, err := v.g.Run(nil, []string{"merge-tree", "--write-tree", "--allow-unrelated-histories", "-z", "--name-only", "--no-messages", ps[0], ps[1]}, 1)
				if err != nil && git.ExitCode(err) != 1 {
					return Change{}, err
				}
				base, _, _ := strings.Cut(string(out), "\x00")
				ch = Change{Base: base, Tree: tree, Merges: []string{sha}}
			default:
				return Change{}, fmt.Errorf("%s has %d parents; octopus merges are not supported", sha, len(ps))
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			if v.origs == nil {
				v.origs = map[string]Change{}
			}
			v.origs[sha] = ch
			return ch, nil
		}
	}
	parents, err := v.g.Lines("rev-list", "--no-walk", "--parents", "-n1", sha)
	if err != nil {
		return Change{}, err
	}
	f := strings.Fields(parents[0])
	tree, err := v.g.Tree(sha)
	if err != nil {
		return Change{}, err
	}
	switch len(f) {
	case 1:
		empty, err := v.g.EmptyTree()
		return Change{Base: empty, Tree: tree}, err
	case 2:
		base, err := v.g.Tree(f[1])
		return Change{Base: base, Tree: tree}, err
	case 3:
		out, err := v.g.Run(nil, []string{"merge-tree", "--write-tree", "--allow-unrelated-histories", "-z", "--name-only", "--no-messages", f[1], f[2]}, 1)
		if err != nil && git.ExitCode(err) != 1 {
			return Change{}, err
		}
		base, _, _ := strings.Cut(string(out), "\x00")
		return Change{Base: base, Tree: tree, Merges: []string{sha}}, nil
	}
	return Change{}, fmt.Errorf("%s has %d parents; octopus merges are not supported", sha, len(f)-1)
}

// Downstream returns what dest changed since it last shared history with
// onto: the merge base's tree to dest's. It is the one change a
// strategy: merge sync merges, so it stands where Original stands for a
// carry.
func (v *Verifier) Downstream(dest, onto string) (Change, error) {
	base, err := v.g.MergeBase(dest, onto)
	if err != nil {
		return Change{}, err
	}
	if base, err = v.g.Tree(base); err != nil {
		return Change{}, err
	}
	tree, err := v.g.Tree(dest)
	return Change{Base: base, Tree: tree, Range: []string{dest, "^" + onto}}, err
}

// Empty confirms that the original change is already present on parent:
// plain Git replays it cleanly and leaves parent unchanged.
func (v *Verifier) Empty(orig Change, parent string) ([]report.Check, error) {
	tree, clean, _, err := v.merge(orig.Base, parent, orig.Tree)
	if err != nil {
		return nil, err
	}
	if !clean || tree != parent {
		return []report.Check{{Name: CheckEmpty, Result: report.Fail, Evidence: "the carry is reported empty, but plain Git's replay of the original on the same parent changes the tree"}}, nil
	}
	absent, err := v.absent(orig, parent)
	if err != nil {
		return nil, err
	}
	if len(absent) > 0 {
		return []report.Check{{Name: CheckEmpty, Result: report.Fail, Lines: absent,
			Evidence: fmt.Sprintf("the carry is reported empty, but merging each changed file on its own shows %s of the original missing from the parent", report.Plural(len(absent), "path", "paths"))}}, nil
	}
	return []report.Check{{Name: CheckEmpty, Result: report.Pass, Evidence: "plain Git replays the original cleanly and leaves the parent tree unchanged, and each file the original changed already has that change on the parent"}}, nil
}

// absent lists the paths whose original change is not already on parent.
// It merges each file with git merge-file, which reads no attributes and
// runs no merge driver, so it does not share the tree merge's settings.
func (v *Verifier) absent(orig Change, parent string) ([]string, error) {
	cs, err := v.changes(orig.Base, orig.Tree)
	if err != nil {
		return nil, err
	}
	var out []string
	s := v.scope(orig, parent, parent, cs, nil)
	if err := s.list(pathsOf(cs)); err != nil {
		return nil, err
	}
	for _, c := range cs {
		e := s.listed[c.Path].e
		b, want, have := e[0], e[1], e[2]
		if have == want {
			continue
		}
		if m, err := s.moved(c.Path, nil); err != nil {
			return nil, err
		} else if m != nil {
			b, want, have = m.e[0], m.e[1], m.e[2]
		}
		if have == want {
			continue
		}
		if !want.file() || !have.file() || b.oid != "" && !b.file() || b.mode != want.mode && have.mode != want.mode {
			out = append(out, c.Path)
			continue
		}
		ok, err := v.mergesTo(b, have, want, have)
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, c.Path)
		}
	}
	return out, nil
}

// mergesTo reports whether merging base→theirs into ours with Git's file
// merge is clean and gives result.
func (v *Verifier) mergesTo(base, ours, theirs, result entry) (bool, error) {
	out, clean, err := v.mergeFile(base, ours, theirs)
	if err != nil || !clean {
		return false, err
	}
	want, err := v.obj.content(result)
	return bytes.Equal(out, want), err
}

// mergeFile merges base→theirs into ours with Git's file merge, which reads
// no attributes, and reports whether that is clean.
func (v *Verifier) mergeFile(base, ours, theirs entry) ([]byte, bool, error) {
	dir, err := os.MkdirTemp("", "rebasebot-verify-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	var paths []string
	for i, e := range []entry{ours, base, theirs} {
		var data []byte
		if e.oid != "" {
			if data, err = v.obj.content(e); err != nil {
				return nil, false, err
			}
		}
		p := filepath.Join(dir, strconv.Itoa(i))
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return nil, false, err
		}
		paths = append(paths, p)
	}
	out, err := v.g.Run(nil, append([]string{"merge-file", "-p", "--diff3"}, paths...))
	if git.ExitCode(err) > 0 {
		return nil, false, nil
	}
	return out, err == nil, err
}

// Carry checks one replayed carry: orig is the change as originally
// written, parent and result are the trees before and after its replay.
// Every path is checked for markers. Paths regenerate lists as outputs
// are left out of the upstream and intent checks, since regenerate
// rebuilds them after replay and Final judges the tree it wrote.
func (v *Verifier) Carry(orig Change, parent, result string) ([]report.Check, error) {
	rep, err := v.changes(parent, result)
	if err != nil {
		return nil, err
	}
	origCh, err := v.changes(orig.Base, orig.Tree)
	if err != nil {
		return nil, err
	}
	s := v.scope(orig, parent, result, origCh, rep)
	s.beforeRegen, s.ofCarry = true, true
	checks, marked, err := s.markers(rep, "the parent", "the parent's nor the original carry's", "no conflict markers beyond those in the parent")
	if err != nil {
		return nil, err
	}
	intent, err := v.intent(s, origCh, rep, marked)
	if err != nil {
		return nil, err
	}
	checks = append(checks, intent...)
	up, err := s.upstream(rep, marked, "every line upstream added or deleted since the original's parent survives, except the original's own deletions")
	return append(checks, up...), err
}

// Markers checks a commit that folds the replays of several carries, whose
// original changes origs are, for conflict markers beyond its parent. Carry
// checks each folded carry on its own trees; this checks the commit that
// ships them.
func (v *Verifier) Markers(origs []Change, parent, result string) ([]report.Check, error) {
	rep, err := v.changes(parent, result)
	if err != nil {
		return nil, err
	}
	// Other carries may lie between the originals, so only what each of
	// them did counts, not the change from the first to the last.
	s := v.scope(Change{Base: origs[0].Base, Tree: origs[len(origs)-1].Tree}, parent, result, nil, rep)
	s.steps, s.onlySteps = func() ([]Change, error) { return origs, nil }, true
	checks, _, err := s.markers(rep, "the parent", "the parent's nor a folded carry's", "the commit has no conflict markers beyond those in its parent")
	return checks, err
}

func (v *Verifier) intent(s *scope, origCh, rep []change, marked map[string]bool) ([]report.Check, error) {
	if len(origCh) == 0 && s.parent == s.result {
		return []report.Check{{Name: CheckIntent, Result: report.Pass, Evidence: "the original change is empty"}}, nil
	}
	gitTree, clean, conflicted, err := v.merge(s.orig.Base, s.parent, s.orig.Tree)
	if err != nil {
		return nil, err
	}
	if clean && gitTree == s.result {
		return []report.Check{{Name: CheckIntent, Result: report.Pass, Evidence: "the result equals plain Git's clean replay of the original on the same parent"}}, nil
	}
	if clean {
		diffs, err := v.changes(gitTree, s.result)
		if err != nil {
			return nil, err
		}
		var cs []report.Check
		for _, d := range diffs {
			if s.deferred(d.Path) {
				continue
			}
			cs = append(cs, report.Check{Name: CheckIntent, Result: report.Flag, Path: d.Path, Kind: "differs-from-git",
				Evidence: "plain Git replays the original cleanly on the same parent, and the result differs from it at this path"})
		}
		if len(cs) == 0 {
			return []report.Check{{Name: CheckIntent, Result: report.Pass, Evidence: "the result equals plain Git's clean replay of the original on the same parent, except in paths regenerate rebuilds, which are checked on the final tree"}}, nil
		}
		return dropPassIfFound(v.regenerated(cs, nil)), nil
	}
	if s.parent == s.result {
		c := report.Check{Name: CheckIntent, Result: report.Flag, Kind: "empty-after-conflict",
			Evidence: fmt.Sprintf("the replay conflicted in %s and the result leaves the parent unchanged; dropping the change needs a decision", strings.Join(conflicted, ", "))}
		if p := v.policy(); !slices.ContainsFunc(origCh, func(c change) bool { return !p.CoversGenerated(c.Path) }) {
			c.Result = report.Note
			c.Evidence = fmt.Sprintf("the replay conflicted in %s and the result leaves the parent unchanged; every path the original changed is declared generated and covered by regenerate's outputs, so regeneration rebuilds it", strings.Join(conflicted, ", "))
		}
		return []report.Check{c}, nil
	}
	cs, err := s.edits(origCh, marked, fmt.Sprintf("the replay conflicted in %s; every original addition and deletion is present at its original anchor", strings.Join(conflicted, ", ")))
	if err != nil {
		return nil, err
	}
	origPaths := map[string]bool{}
	for _, c := range origCh {
		origPaths[c.Path] = true
	}
	for _, c := range rep {
		if origPaths[c.Path] || s.deferred(c.Path) {
			continue
		}
		m, err := s.moved(c.Path, nil)
		if err != nil {
			return nil, err
		}
		if m == nil || !origPaths[m.from] {
			cs = append(cs, report.Check{Name: CheckIntent, Result: report.Flag, Path: c.Path, Kind: "outside-original",
				Evidence: "the result changes a path the original carry did not touch"})
		}
	}
	return dropPassIfFound(v.regenerated(cs, s.names)), nil
}

// Final checks the final tree against the fork's whole delta and upstream:
// fork is the old upstream to the old destination, upstream is the new
// upstream tree and final the candidate tree. steps returns the changes
// the fork made one after another, or is nil when fork is one change. They
// show what the whole delta does not: that a later step rewrote what
// upstream took from an earlier one, or that a file rewritten since is one
// a step renamed. It is called only when there is something to explain.
func (v *Verifier) Final(fork Change, steps func() ([]Change, error), upstream, final string) ([]report.Check, error) {
	pairs := [][2]string{{upstream, final}, {fork.Base, fork.Tree}}
	if v.Regenerate != nil && v.Replayed != "" {
		pairs = append(pairs, [2]string{v.Replayed, final})
	}
	lists, errs := make([][]change, len(pairs)), make([]error, len(pairs))
	v.each(len(pairs), 1, func(i int) { lists[i], errs[i] = v.changes(pairs[i][0], pairs[i][1]) })
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	out, forkCh := lists[0], lists[1]
	s := v.scope(fork, upstream, final, forkCh, out)
	s.steps = steps
	if len(lists) > 2 {
		s.wrote = map[string]bool{}
		for _, c := range lists[2] {
			s.wrote[c.Path] = true
		}
	}
	checks, marked, err := s.markers(out, "upstream and the destination", "upstream's nor the fork's", "the final tree has no conflict markers beyond upstream's and the destination's")
	if err != nil {
		return nil, err
	}
	up, err := s.upstream(out, marked, "every line upstream changed in this range survives in the final tree, except the fork's own deletions")
	if err != nil {
		return nil, err
	}
	in, err := s.edits(forkCh, marked, "every addition and deletion of the fork's delta is present in the final tree")
	if err != nil {
		return nil, err
	}
	re, err := s.rebuilt(forkCh, out, marked)
	if err != nil {
		return nil, err
	}
	return append(append(checks, up...), dropPassIfFound(append(in, re...))...), nil
}

// rebuilt checks what regenerate made of a file that a step changed although
// the whole delta shows no change there. The old upstream then has the step's
// change too, and the new one has taken it back. The step's own checks left
// the file to the final tree, so the change to keep there is what the replay
// made of upstream's file.
func (s *scope) rebuilt(forkCh, out []change, marked map[string]bool) ([]report.Check, error) {
	if s.steps == nil || len(s.wrote) == 0 {
		return nil, nil
	}
	cs, err := s.v.changes(s.parent, s.v.Replayed)
	if err != nil {
		return nil, err
	}
	shown := map[string]bool{}
	for _, c := range forkCh {
		shown[c.Path] = true
	}
	cs = slices.DeleteFunc(cs, func(c change) bool {
		return !s.wrote[c.Path] || !pathmatch.Any(s.v.Regenerate.Outputs, c.Path) ||
			shown[c.Path] || slices.ContainsFunc(s.names[c.Path], func(name string) bool { return shown[name] })
	})
	if len(cs) == 0 {
		return nil, nil
	}
	if err := s.readSteps(); err != nil {
		return nil, err
	}
	// Upstream may have moved the file. The step's parent shows that best, as
	// the old upstream has the step's lines besides.
	touched := map[string]bool{}
	for i, step := range s.each {
		by, err := s.v.renames(step.Base, s.parent)
		if err != nil {
			return nil, err
		}
		for path := range s.stepped[i] {
			touched[path] = true
			for _, to := range by.to[path] {
				touched[to] = true
			}
		}
	}
	cs = slices.DeleteFunc(cs, func(c change) bool { return !touched[c.Path] })
	found, err := s.v.scope(Change{Base: s.parent, Tree: s.v.Replayed}, s.parent, s.result, cs, out).edits(cs, marked, "")
	return slices.DeleteFunc(found, func(c report.Check) bool { return c.Result == report.Pass }), err
}

// Upstream lists the lines upstream changed since the fork's base that
// final lost or brought back on paths, with no fork change to excuse them.
// See Final for steps.
func (v *Verifier) Upstream(fork Change, steps func() ([]Change, error), upstream, final string, paths []string) ([]report.Check, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out, err := v.changes(upstream, final)
	if err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(c change) bool { return !slices.Contains(paths, c.Path) })
	s := v.scope(fork, upstream, final, nil, out)
	s.steps = steps
	_, marked, err := s.markers(out, "", "", "")
	if err != nil {
		return nil, err
	}
	return v.scope(Change{Base: fork.Base, Tree: fork.Base}, upstream, final, nil, out).upstream(out, marked, "")
}

// Advisory reports whether policy makes line findings on path notes,
// because its driver settled the path or regenerate rebuilds it.
func (v *Verifier) Advisory(path string) bool {
	_, generated := v.policy().Generated(path)
	_, driver := v.policy().Driver(path)
	return generated || driver && v.DriverSettled[git.Text([]byte(path))]
}

// Prepared checks a preparation commit, name being regenerate or refresh,
// against its parent. Every path it adds, deletes or changes, in content
// or mode, must match one of outputs; each side of a rename is its own
// path. It may add no conflict markers but text of the fork's own, whose
// change and steps are Final's, in a file that it rebuilds. Upstream and
// intent preservation of its result are Final's job, so a semantic file
// listed in outputs is still checked there.
func (v *Verifier) Prepared(name string, outputs []string, fork Change, steps func() ([]Change, error), parent, tree string) ([]report.Check, error) {
	cs, err := v.changes(parent, tree)
	if err != nil {
		return nil, err
	}
	var found []report.Check
	for _, c := range cs {
		if pathmatch.Any(outputs, c.Path) {
			continue
		}
		found = append(found, report.Check{Name: CheckOutputs, Result: report.Flag, Path: c.Path, Kind: "outside-declared-outputs",
			Evidence: fmt.Sprintf("%s %s, which its declared outputs do not cover", name, what(c))})
	}
	checks := orPass(found, CheckOutputs, fmt.Sprintf("every path %s changed is one of its declared outputs", name))
	s := v.scope(fork, parent, tree, nil, cs)
	s.steps = steps
	marks, _, err := s.markers(cs, "the parent", "the parent's nor the fork's", name+" adds no conflict markers")
	if err != nil {
		return nil, err
	}
	for i := range marks {
		if marks[i].Result == report.Fail {
			marks[i].Evidence = name + " leaves " + marks[i].Evidence
		}
	}
	return append(checks, marks...), nil
}

// what says how a preparation command changed a path.
func what(c change) string {
	switch {
	case c.OldMode == "000000":
		return fmt.Sprintf("adds this path (mode %s)", c.NewMode)
	case c.NewMode == "000000":
		return "deletes this path"
	case c.OldMode != c.NewMode && c.OldOID == c.NewOID:
		return fmt.Sprintf("changes this path's mode from %s to %s", c.OldMode, c.NewMode)
	case c.OldMode != c.NewMode:
		return fmt.Sprintf("changes this path and its mode from %s to %s", c.OldMode, c.NewMode)
	}
	return "changes this path"
}

// scope is one comparison: an original change, and the parent and result
// trees of its replay. It reads a file's content only while a check looks
// at it, because the files a sync vendors can come to a gigabyte.
type scope struct {
	v *Verifier
	// mu guards listed, the renames and what readSteps reads while several
	// goroutines look at files.
	mu             sync.Mutex
	orig           Change
	parent, result string
	// listed holds what the two diff listings say about a path: the
	// original's fills slots 0 and 1, the replay's slots 2 and 3.
	listed map[string]*listing
	// beforeRegen is set when result comes before regenerate, as a
	// carry's does: the line checks then leave regenerate's outputs to
	// the final tree.
	beforeRegen bool
	// ofCarry is set when result is one carry's replay, which must also
	// keep what neither side changed. The final tree is made of such
	// results and of preparation commands, whose changes Prepared checks.
	ofCarry bool
	// wrote has the paths that preparation commands wrote, or is nil when
	// none ran. The carries left the other outputs of regenerate unjudged.
	wrote map[string]bool
	// byUpstream and byOriginal are the renames from the original's base
	// to the parent and to the original's result, once read.
	byUpstream, byOriginal *renamed
	// steps returns the changes orig is made of, if any. Once read,
	// each has them, stepped holds what each one changed by path, and byStep
	// the renames they made one after another.
	steps func() ([]Change, error)
	// onlySteps is set when orig as a whole is no change of the fork's,
	// because the steps are only some of those between its two trees.
	onlySteps bool
	stepped   []map[string]change
	each      []Change
	byStep    *renamed
	// names holds every path of each file that judge followed through a
	// rename, by its path in the result.
	names map[string][]string
}

// move is one file that a rename took to another path: its path in the
// original's base, its path in the result, every path it had, and its
// four versions.
type move struct {
	from, to string
	names    []string
	e        [4]entry
	// kept is what the result has at from besides, where the side that did
	// not rename the file left something: its replacement, for example.
	kept entry
	// split is set on a path that stands for itself because of that. It is
	// the same file followed to its new name.
	split *move
}

// moved returns the file at path, which list has read, when upstream or
// the original renamed it, and nil when neither did. Where both renamed
// it, the original's name counts. It also returns nil when a tree holds
// another file at one of the names, because the renames then do not tell
// which file is which. Each path then stands for itself. byOriginal is the
// original's renames, or nil for those its whole change shows.
func (s *scope) moved(path string, byOriginal *renamed) (*move, error) {
	m, err := s.trace(path, byOriginal)
	if m == nil || m.kept.oid != "" {
		return nil, err
	}
	return m, err
}

// trace is moved for a file whose old name the result may still use.
func (s *scope) trace(path string, byOriginal *renamed) (*move, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.listed[path].e
	// Finding renames costs a listing of all that a side changed, so ask
	// only for a side that has this path where the base lacks it, or
	// lacks it where the base has it.
	upstream := func() (err error) {
		if s.byUpstream == nil {
			s.byUpstream, err = s.v.renames(s.orig.Base, s.parent)
		}
		return err
	}
	original := func() (err error) {
		if byOriginal == nil && s.byOriginal == nil {
			s.byOriginal, err = s.v.renames(s.orig.Base, s.orig.Tree)
		}
		if byOriginal == nil {
			byOriginal = s.byOriginal
		}
		return err
	}
	from := path
	var up, or string
	var err error
	if e[0].oid == "" {
		from = ""
		if e[1].oid != "" {
			if err := original(); err != nil {
				return nil, err
			}
			from = byOriginal.from[path]
		}
		if from == "" && e[2].oid != "" {
			if err := upstream(); err != nil {
				return nil, err
			}
			from = s.byUpstream.from[path]
		}
		if from == "" {
			return nil, nil
		}
	}
	if from != path || e[1].oid == "" {
		if err := original(); err != nil {
			return nil, err
		}
		if or, err = s.follow(byOriginal.to[from], 1); err != nil {
			return nil, err
		}
	}
	if from != path || e[2].oid == "" {
		if err := upstream(); err != nil {
			return nil, err
		}
		if up, err = s.follow(s.byUpstream.to[from], 2); err != nil {
			return nil, err
		}
	}
	m := &move{from: from, names: []string{from}}
	at := [4]string{from, from, from, from}
	if up != "" {
		at[2], at[3] = up, up
		m.names = append(m.names, up)
	}
	if or != "" {
		at[1], at[3] = or, or
		if or != up {
			m.names = append(m.names, or)
		}
	}
	if len(m.names) == 1 || !slices.Contains(m.names, path) {
		return nil, nil
	}
	m.to = at[3]
	if err := s.list(m.names); err != nil {
		return nil, err
	}
	for _, name := range m.names {
		for i, e := range s.listed[name].e {
			switch {
			case name == at[i]:
				m.e[i] = e
			case e.oid == "":
			case i == 3 && name == from && (at[1] == from || at[2] == from):
				m.kept = e
			default:
				return nil, nil
			}
		}
	}
	return m, nil
}

// follow picks the name a merge took a renamed file to, out of those that
// version has it under: of the ones that the result has, the one whose
// content it changed, else the first. The others are copies.
func (s *scope) follow(names []string, version int) (string, error) {
	if len(names) < 2 {
		return strings.Join(names, ""), nil
	}
	if err := s.list(names); err != nil {
		return "", err
	}
	pick := ""
	for _, name := range names {
		switch e := s.listed[name].e; {
		case e[3].oid == "":
		case e[version] != e[3]:
			return name, nil
		case pick == "":
			pick = name
		}
	}
	return cmp.Or(pick, names[0]), nil
}

// readSteps reads what each step of the original changed, and follows the
// files that steps renamed through all of them.
func (s *scope) readSteps() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byStep != nil {
		return nil
	}
	steps, err := s.steps()
	if err != nil {
		return err
	}
	stepped, moves, errs := make([]map[string]change, len(steps)), make([]*renamed, len(steps)), make([]error, len(steps))
	s.v.each(len(steps), 1, func(i int) { stepped[i], moves[i], errs[i] = s.v.step(steps[i]) })
	// from holds the path in the original's base of each renamed file, by
	// its path after the steps so far.
	from := map[string]string{}
	for i, by := range moves {
		if errs[i] != nil {
			return errs[i]
		}
		if by == nil {
			continue
		}
		next := maps.Clone(from)
		for old := range by.to {
			delete(next, old)
		}
		for name, old := range by.from {
			next[name] = old
			if first, ok := from[old]; ok {
				next[name] = first
			}
		}
		from = next
	}
	names := slices.Sorted(maps.Keys(from))
	if err := s.list(slices.Concat(names, slices.Collect(maps.Values(from)))); err != nil {
		return err
	}
	s.each, s.stepped = steps, stepped
	s.byStep = &renamed{to: map[string][]string{}, from: map[string]string{}}
	for _, name := range names {
		first := from[name]
		if name != first && s.listed[first].e[0].oid != "" && s.listed[name].e[1].oid != "" {
			s.byStep.to[first] = append(s.byStep.to[first], name)
			s.byStep.from[name] = first
		}
	}
	return nil
}

// step returns what one step changed, by path, and the files it renamed: nil
// when it cannot have renamed any, as it did not both add and delete some.
func (v *Verifier) step(st Change) (map[string]change, *renamed, error) {
	cs, err := v.changes(st.Base, st.Tree)
	if err != nil {
		return nil, nil, err
	}
	byPath := make(map[string]change, len(cs))
	for _, c := range cs {
		byPath[c.Path] = c
	}
	if !slices.ContainsFunc(cs, func(c change) bool { return c.OldMode == modeNone }) ||
		!slices.ContainsFunc(cs, func(c change) bool { return c.NewMode == modeNone }) {
		return byPath, nil, nil
	}
	by, err := v.renames(st.Base, st.Tree)
	return byPath, by, err
}

// explain adds to q what each step of the original deleted, added and
// turned the file into, under any of its names.
func (s *scope) explain(names []string, q *quad) error {
	q.deleted, q.added, q.cut, q.kinds = bag{}, bag{}, bag{}, map[string]bool{}
	base := sync.OnceValue(func() bag { return counts(q.b) })
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	for _, cs := range s.stepped {
		for _, pair := range stepPairs(cs, names) {
			old, now := pair[0], pair[1]
			sq, err := s.v.quad([4]entry{old, now})
			if err != nil {
				return err
			}
			for _, h := range sq.diff(0, 1) {
				gone := counts(sq.b[h.OldStart:h.OldEnd])
				if slices.ContainsFunc(sq.c[h.NewStart:h.NewEnd], func(l string) bool { return !blank(l) && base()[l] == 0 }) {
					q.deleted.join(gone)
					q.added.join(counts(sq.c[h.NewStart:h.NewEnd]))
				} else {
					q.cut.join(gone)
				}
			}
			if old.mode != now.mode {
				q.kinds[now.mode] = true
			}
		}
	}
	return nil
}

// stepPairs returns what a step that made the changes cs did to the file
// with these names: the versions before and after it. A step that takes the
// file from one name to another changes one file: it does not delete the
// lines that moved along.
func stepPairs(cs map[string]change, names []string) [][2]entry {
	var pairs [][2]entry
	var gone, come []entry
	for _, name := range names {
		c, ok := cs[name]
		if !ok {
			continue
		}
		old, now := entryOf(c.OldMode, c.OldOID), entryOf(c.NewMode, c.NewOID)
		switch {
		case now.oid == "":
			gone = append(gone, old)
		case old.oid == "":
			come = append(come, now)
		default:
			pairs = append(pairs, [2]entry{old, now})
		}
	}
	for i := range max(len(gone), len(come)) {
		var pair [2]entry
		if i < len(gone) {
			pair[0] = gone[i]
		}
		if i < len(come) {
			pair[1] = come[i]
		}
		pairs = append(pairs, pair)
	}
	return pairs
}

// file is what the checks compare for path: the path itself, or the file
// that a rename took from it or to it.
func (s *scope) file(path string, byOriginal *renamed) (*move, error) {
	m, err := s.trace(path, byOriginal)
	if err != nil {
		return nil, err
	}
	if m == nil || m.kept.oid != "" {
		m = &move{from: path, to: path, names: []string{path}, e: s.entries(path), split: m}
	}
	return m, nil
}

// entries returns what the four trees hold at path, which list has read.
func (s *scope) entries(path string) [4]entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listed[path].e
}

// lineCheck checks one file. alone looks at nothing but the file, so that
// files can be checked in any order. named, if set, adds what only the names
// that judge has followed so far tell.
type lineCheck struct {
	alone func(path string, q *quad) []report.Check
	named func(path string, e [4]entry, found []report.Check) []report.Check
	// bySteps is set when alone reads what explain adds to a quad. Otherwise
	// the steps matter only for the names they gave a file.
	bySteps bool
}

// verdict is what alone finds in one file: found by the whole change, and
// again in the file by, as the steps have it, once they are known.
type verdict struct {
	m, by     *move
	found     []report.Check
	explained []report.Check
	// err is the first error, and byErr one met with the steps.
	err, byErr error
}

// look checks one file against the whole change.
func (s *scope) look(d *verdict, alone func(string, *quad) []report.Check) {
	q, err := s.v.quad(d.m.e)
	if err != nil {
		d.err = err
		return
	}
	d.found = alone(d.m.to, q)
}

// lookAgain checks the file at path once the original's own steps are known.
func (s *scope) lookAgain(path string, d *verdict, check lineCheck) {
	if d.byErr = s.readSteps(); d.byErr != nil {
		return
	}
	if d.by, d.byErr = s.file(path, s.byStep); d.byErr != nil {
		return
	}
	if !check.bySteps && d.by.to == d.m.to && d.by.e == d.m.e {
		d.explained = d.found
		return
	}
	q, err := s.v.quad(d.by.e)
	if err == nil && check.bySteps {
		err = s.explain(d.by.names, q)
	}
	if err != nil {
		d.byErr = err
		return
	}
	d.explained = check.alone(d.by.to, q)
}

// judge runs check on each path of cs and returns what it finds. A file
// that was renamed is checked once, followed to its new path: neither
// path alone shows what its lines were. Where the result uses both names,
// each is checked by itself, and then both together, which shows old lines
// that one name kept although a side replaced them under the other. A
// finding must also hold once the original's own steps are known.
//
// Files are looked at in parallel. What depends on the files before one,
// such as whether it was followed already, is settled in the order of cs.
func (s *scope) judge(cs []change, marked map[string]bool, check lineCheck) ([]report.Check, int, error) {
	verdicts := make([]verdict, len(cs))
	var todo []int
	claimed := map[string]bool{}
	for i, c := range cs {
		if marked[c.Path] || s.deferred(c.Path) {
			continue
		}
		d := &verdicts[i]
		if d.m, d.err = s.file(c.Path, nil); d.err != nil {
			break // The loop below stops here too.
		}
		if len(d.m.names) > 1 {
			if claimed[d.m.to] || marked[d.m.to] || s.deferred(d.m.to) {
				continue // first turns these down as well.
			}
			claimed[d.m.to] = true
		}
		todo = append(todo, i)
	}
	s.v.each(len(todo), pathGrain, func(i int) { s.look(&verdicts[todo[i]], check.alone) })
	if todo = slices.DeleteFunc(todo, func(i int) bool { return len(verdicts[i].found) == 0 }); len(todo) > 0 && s.steps != nil {
		// Read the steps first, with every helper, and not while the helpers
		// wait for them. lookAgain reports an error.
		if s.readSteps() == nil {
			s.v.each(len(todo), 1, func(i int) { s.lookAgain(cs[todo[i]].Path, &verdicts[todo[i]], check) })
		}
	}
	complete := func(m *move, found []report.Check) []report.Check {
		if check.named == nil {
			return found
		}
		return check.named(m.to, m.e, found)
	}

	var found []report.Check
	later := 0
	followed := map[string]bool{}
	first := func(m *move) bool {
		if len(m.names) == 1 {
			return true
		}
		s.names[m.to] = m.names
		if followed[m.to] || marked[m.to] || s.deferred(m.to) {
			return false
		}
		followed[m.to] = true
		return true
	}
	var split []*move
	for i, c := range cs {
		if marked[c.Path] {
			continue
		}
		if s.deferred(c.Path) {
			later++
			continue
		}
		d := &verdicts[i]
		if d.m == nil {
			return nil, 0, d.err
		}
		if !first(d.m) {
			continue
		}
		if d.err != nil {
			return nil, 0, d.err
		}
		if d.m.split != nil && d.m.split.e[3].oid != "" {
			split = append(split, d.m.split)
		}
		fs := complete(d.m, d.found)
		if len(fs) > 0 && s.steps != nil {
			if d.by == nil && d.byErr == nil { // Only the names told, or the steps failed.
				s.lookAgain(c.Path, d, check)
			}
			if d.by == nil {
				return nil, 0, d.byErr
			}
			if !slices.Equal(d.by.names, d.m.names) && !first(d.by) {
				continue
			}
			if d.byErr != nil {
				return nil, 0, d.byErr
			}
			fs = complete(d.by, d.explained)
		}
		found = append(found, fs...)
	}
	for _, m := range split {
		if !first(m) || slices.ContainsFunc(found, func(c report.Check) bool { return c.Path == m.to }) {
			continue
		}
		q, err := s.v.quad(m.e)
		if err != nil {
			return nil, 0, err
		}
		kept, err := s.v.obj.content(m.kept)
		if err != nil {
			return nil, 0, err
		}
		// q.r is then no longer the lines of q.e[3], which diffs go by.
		q.r, q.diffs = slices.Concat(q.r, lines(kept)), nil
		fs := complete(m, check.alone(m.to, q))
		if len(fs) > 0 && s.steps != nil && check.bySteps {
			if err := s.readSteps(); err != nil {
				return nil, 0, err
			}
			if err := s.explain(m.names, q); err != nil {
				return nil, 0, err
			}
			fs = complete(m, check.alone(m.to, q))
		}
		found = append(found, fs...)
	}
	return found, later, nil
}

// deferred reports whether the line checks leave path to the final tree,
// because regenerate rebuilds it after this result.
func (s *scope) deferred(path string) bool {
	return s.beforeRegen && s.v.Regenerate != nil && pathmatch.Any(s.v.Regenerate.Outputs, path)
}

type listing struct {
	e   [4]entry
	has [2]bool
}

func (v *Verifier) scope(orig Change, parent, result string, origCh, rep []change) *scope {
	s := &scope{v: v, orig: orig, parent: parent, result: result, listed: map[string]*listing{}, names: map[string][]string{}}
	for pair, cs := range [2][]change{origCh, rep} {
		for _, c := range cs {
			l := s.listed[c.Path]
			if l == nil {
				l = &listing{}
				s.listed[c.Path] = l
			}
			l.e[2*pair], l.e[2*pair+1] = entryOf(c.OldMode, c.OldOID), entryOf(c.NewMode, c.NewOID)
			l.has[pair] = true
		}
	}
	return s
}

// list fills in what the four trees hold at each path. A path missing from
// one diff listing is the same in both of that listing's trees, so one
// lookup fills the pair.
func (s *scope) list(paths []string) error {
	var todo [2][]string
	for _, p := range paths {
		l := s.listed[p]
		if l == nil {
			l = &listing{}
			s.listed[p] = l
		}
		for pair := range 2 {
			if !l.has[pair] {
				todo[pair] = append(todo[pair], p)
			}
		}
	}
	for pair, tree := range [2]string{s.orig.Base, s.parent} {
		es, err := entries(s.v.g, tree, todo[pair])
		if err != nil {
			return err
		}
		for i, path := range todo[pair] {
			l := s.listed[path]
			l.e[2*pair], l.e[2*pair+1] = es[i], es[i]
			l.has[pair] = true
		}
	}
	return nil
}

func pathsOf(cs []change) []string {
	paths := make([]string, len(cs))
	for i, c := range cs {
		paths[i] = c.Path
	}
	return paths
}

func (s *scope) upstream(cs []change, marked map[string]bool, passEvidence string) ([]report.Check, error) {
	if err := s.list(pathsOf(cs)); err != nil {
		return nil, err
	}
	found, later, err := s.judge(cs, marked, lineCheck{alone: s.preserved, named: s.movedAway, bySteps: true})
	if err != nil {
		return nil, err
	}
	for i, f := range found {
		if rule, ok := s.v.policy().Owned(f.Path); ok {
			found[i].Result = report.Note
			found[i].Evidence = fmt.Sprintf("%s declares this path owned (line %d), so the fork's version stands; review upstream's change: %s", policy.File, rule.Line, f.Evidence)
		}
	}
	found = s.v.driverSettled(s.v.regenerated(found, s.names), s.names)
	return orPass(found, CheckUpstream, skipped(passEvidence, marked, later)), nil
}

func (s *scope) edits(cs []change, marked map[string]bool, passEvidence string) ([]report.Check, error) {
	if err := s.list(pathsOf(cs)); err != nil {
		return nil, err
	}
	found, later, err := s.judge(cs, marked, lineCheck{alone: editsPresent})
	if err != nil {
		return nil, err
	}
	found = s.v.driverSettled(s.v.regenerated(found, s.names), s.names)
	return orPass(found, CheckIntent, skipped(passEvidence, marked, later)), nil
}

// preserved is upstreamPreserved with what the scope tells of a path.
func (s *scope) preserved(path string, q *quad) []report.Check {
	return upstreamPreserved(path, q, s.ofCarry || s.wrote != nil && !s.wrote[path] && pathmatch.Any(s.v.Regenerate.Outputs, path))
}

// movedAway adds to what preserved found what the names of a file tell. A
// file that upstream only moved is unchanged to both sides' lines.
func (s *scope) movedAway(path string, e [4]entry, found []report.Check) []report.Check {
	if names := s.names[path]; len(found) == 0 && len(names) > 1 && !s.wrote[path] && s.byUpstream != nil && s.byUpstream.from[path] == names[0] &&
		e[1].oid != "" && e[2].oid != "" && e[3].oid == "" {
		found = append(found, report.Check{Name: CheckUpstream, Result: report.Flag, Path: path, Kind: "lost-kind",
			Evidence: "upstream has " + names[0] + " here, and the result has nothing here, though the original carry kept the file"})
	}
	return found
}

// skipped adds to a pass's evidence the paths the line checks left out:
// those with conflict markers, and later ones regenerate rebuilds.
func skipped(evidence string, marked map[string]bool, later int) string {
	if len(marked) > 0 {
		evidence = fmt.Sprintf("%s; %d paths with conflict markers are checked once resolved", evidence, len(marked))
	}
	switch {
	case later == 1:
		evidence += "; 1 path regenerate rebuilds is checked on the final tree"
	case later > 1:
		evidence = fmt.Sprintf("%s; %d paths regenerate rebuilds are checked on the final tree", evidence, later)
	}
	return evidence
}

func dropPassIfFound(cs []report.Check) []report.Check {
	found := slices.DeleteFunc(slices.Clone(cs), func(c report.Check) bool { return c.Result == report.Pass })
	if len(found) > 0 {
		return found
	}
	return cs
}

// quad holds one path in the four trees: the original's base (b) and
// result (c), and the replay's parent (p) and result (r). When the replay
// starts and ends where the original did (b equals p and c equals r) every
// line check passes by construction, so same is set and no content is read.
//
// The rest holds what the original's steps did to the path, when it was
// made of several: the lines deleted and added where a step wrote text the
// base does not have, those deleted where a step wrote nothing or put text
// of the base back, and the kinds a step turned the path into.
type quad struct {
	same                bool
	e                   [4]entry
	b, c, p, r          []string
	deleted, added, cut bag
	kinds               map[string]bool
	diffs               *cache[[2]entry, []hunk]
}

// diff returns the hunks from one version to another, by their place in e.
func (q *quad) diff(from, to int) []hunk {
	ls := [4][]string{q.b, q.c, q.p, q.r}
	return diffFiles(q.diffs, q.e[from], q.e[to], ls[from], ls[to])
}

// diffFiles is diff for the lines a and b of two files, which it compares
// once while known remembers them.
func diffFiles(known *cache[[2]entry, []hunk], from, to entry, a, b []string) []hunk {
	key := [2]entry{from.text(), to.text()}
	hs, ok := known.get(key)
	if !ok {
		hs = diff(a, b)
		known.put(key, hs, 32*len(hs))
	}
	return hs
}

func (v *Verifier) quad(es [4]entry) (*quad, error) {
	if es[0] == es[2] && es[1] == es[3] {
		return &quad{same: true, e: es}, nil
	}
	var ls [4][]string
	read := map[entry][]string{}
	for i, e := range es {
		l, ok := read[e]
		if !ok {
			var err error
			if l, err = v.text(e); err != nil {
				return nil, err
			}
			read[e] = l
		}
		ls[i] = l
	}
	return &quad{e: es, b: ls[0], c: ls[1], p: ls[2], r: ls[3], diffs: v.diffs}, nil
}

// text returns the lines of a file, or none when there is no file. They
// are shared: the caller must not change them.
func (v *Verifier) text(e entry) ([]string, error) {
	if e.oid == "" {
		return nil, nil
	}
	if ls, ok := v.files.get(e.text()); ok {
		return ls, nil
	}
	data, err := v.obj.content(e)
	if err != nil {
		return nil, err
	}
	ls := lines(data)
	v.files.put(e.text(), ls, len(data)+16*len(ls))
	return ls, nil
}

// lines splits a blob into lines. A binary blob is one line naming its hash.
func lines(data []byte) []string {
	head := data
	if len(head) > 8000 {
		head = head[:8000]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		sum := sha256.Sum256(data)
		return []string{"binary content " + hex.EncodeToString(sum[:8])}
	}
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

type bag map[string]int

func (m bag) take(s string) bool {
	if m[s] > 0 {
		m[s]--
		return true
	}
	return false
}

// takeAny takes s from the first of ms that has it.
func takeAny(ms []bag, s string) bool {
	return slices.ContainsFunc(ms, func(m bag) bool { return m.take(s) })
}

// beyond returns what m holds more of than o.
func (m bag) beyond(o bag) bag {
	d := bag{}
	for s, n := range m {
		if n > o[s] {
			d[s] = n - o[s]
		}
	}
	return d
}

func (m bag) join(o bag) {
	for s, n := range o {
		m[s] += n
	}
}

func removedLines(a []string, hs []hunk) bag {
	m := bag{}
	for _, h := range hs {
		m.join(counts(a[h.OldStart:h.OldEnd]))
	}
	return m
}

func addedLines(b []string, hs []hunk) bag {
	m := bag{}
	for _, h := range hs {
		m.join(counts(b[h.NewStart:h.NewEnd]))
	}
	return m
}

// upstreamPreserved counts, within each region upstream changed between
// the original's parent (b) and the replay's parent (p), the lines the
// replay removed or restored. A removed line is lost unless the replay
// adds the same text back in that region or the original carry deleted
// that text. A restored line upstream deleted is flagged unless the
// original carry added it. A line that only a step of the original deleted
// or put back is excused where the original as a whole has something of
// its own in that place (see claims). Elsewhere its steps cancel out, and
// what upstream has must stay. When no line tells, upstream's change of the
// file's kind (its mode, its type, or whether it exists) must survive too,
// unless the original changed the kind to what the result has. A line that
// the original only moved is upstream's to delete (see followedMove). With
// whole, what neither side changed must survive as well: a line of the
// parent that the replay removed is dropped when the file has fewer copies
// of it than the parent, beyond those the original deleted.
func upstreamPreserved(path string, q *quad, whole bool) []report.Check {
	if q.same {
		return nil
	}
	cs := upstreamLines(path, q, whole)
	if len(cs) > 0 && woven(q) {
		cs = nil
	}
	cs = append(cs, followedMove(path, q, cs)...)
	b, c, p, r := q.e[0].mode, q.e[1].mode, q.e[2].mode, q.e[3].mode
	if len(cs) > 0 || r == p || c != b && (r == c || p == b || q.kinds[r]) || q.kinds[r] && p == "" && q.e[0] != q.e[1] {
		return cs
	}
	ev := fmt.Sprintf("upstream changed this path from %s to %s, and the result has %s", q.e[0].kind(), q.e[2].kind(), q.e[3].kind())
	if p == b {
		if !whole || q.e[2].oid == "" { // The replay may add a file neither side has.
			return nil
		}
		ev = fmt.Sprintf("neither side changed this path from %s, and the result has %s", q.e[2].kind(), q.e[3].kind())
	}
	return append(cs, report.Check{Name: CheckUpstream, Result: report.Flag, Path: path, Kind: "lost-kind", Evidence: ev})
}

func upstreamLines(path string, q *quad, whole bool) []report.Check {
	up := q.diff(0, 2)
	if len(up) == 0 && !whole {
		return nil
	}
	rep := q.diff(2, 3)
	orig := q.diff(0, 1)
	origDel, origAdd := removedLines(q.b, orig), addedLines(q.c, orig)
	stepDel, stepAdd, stepCut := q.deleted.beyond(origDel), q.added.beyond(origAdd), q.cut.beyond(origDel)
	var mine claims
	if len(q.deleted)+len(q.added)+len(q.cut) > 0 {
		mine = q.claims(orig)
	}
	// short counts the copies the result misses that no deletion of the
	// original explains. Only whole checks read it, and counts(p)-counts(r)
	// equals the net deletion across rep's hunks.
	var short bag
	if whole {
		short = removedLines(q.p, rep)
		for _, m := range []bag{addedLines(q.r, rep), origDel} {
			for s, n := range m {
				if _, ok := short[s]; ok {
					short[s] -= n
				}
			}
		}
	}
	var lost, resurrected, dropped []int
	undone := false
	seen := map[int]bool{} // the result's lines matched with a deleted one
	// A hunk of the replay can span several of upstream's, and each of its
	// lines accounts for one line in one of them. added and removed hold those
	// that are left.
	added, removed := make([]bag, len(rep)), make([]bag, len(rep))
	for k, g := range rep {
		added[k], removed[k] = counts(q.r[g.NewStart:g.NewEnd]), counts(q.p[g.OldStart:g.OldEnd])
	}
	for _, u := range up {
		var readd, back []bag
		var gone, restored []int
		by := map[int]hunk{} // the replay's hunk of each line in gone and restored
		for k, g := range rep {
			if g.OldStart < u.NewEnd && g.OldEnd > u.NewStart ||
				g.OldStart == g.OldEnd && g.OldStart >= u.NewStart && g.OldStart <= u.NewEnd {
				for i := max(g.OldStart, u.NewStart); i < min(g.OldEnd, u.NewEnd); i++ {
					if !blank(q.p[i]) {
						gone = append(gone, i)
						by[i] = g
					}
				}
				readd = append(readd, added[k])
			}
			if u.OldStart < u.OldEnd && g.OldStart <= u.NewEnd && g.OldEnd >= u.NewStart {
				deleted := counts(q.b[u.OldStart:u.OldEnd])
				back = append(back, removed[k])
				for j := g.NewStart; j < g.NewEnd; j++ {
					if s := q.r[j]; !blank(s) && !seen[j] && deleted.take(s) {
						seen[j] = true
						restored = append(restored, j)
						by[-1-j] = g
					}
				}
			}
		}
		for _, i := range gone {
			s := q.p[i]
			if takeAny(readd, s) || origDel.take(s) {
				continue
			}
			if g := by[i]; mine.rewrote(g) && stepDel.take(s) || mine.cut(g, u) && (stepCut.take(s) || stepDel.take(s)) {
				continue
			}
			lost = append(lost, i)
			short.take(s)
			undone = undone || stepDel[s]+stepCut[s] > 0
		}
		for _, j := range restored {
			s := q.r[j]
			if !takeAny(back, s) && !origAdd.take(s) && !(mine.rewrote(by[-1-j]) && stepAdd.take(s)) {
				resurrected = append(resurrected, j)
			}
		}
	}
	for _, g := range rep {
		for i := g.OldStart; whole && i < g.OldEnd; i++ {
			if s := q.p[i]; !blank(s) && !within(i, up) && short.take(s) {
				dropped = append(dropped, i)
			}
		}
	}
	var cs []report.Check
	if len(lost) > 0 {
		why := "the original carry did not delete them"
		if undone {
			why = "though one carry deletes such a line, the carries together leave its place as it was"
		}
		cs = append(cs, report.Check{Name: CheckUpstream, Result: report.Flag, Path: path, Kind: "lost",
			Line: lost[0] + 1, Lines: texts(q.p, lost),
			Evidence: fmt.Sprintf("%s upstream changed since the original carry's parent missing from the result, and %s (line numbers refer to the parent)", report.Plural(len(lost), "line", "lines"), why)})
	}
	if len(dropped) > 0 {
		cs = append(cs, report.Check{Name: CheckUpstream, Result: report.Flag, Path: path, Kind: "dropped",
			Line: dropped[0] + 1, Lines: texts(q.p, dropped),
			Evidence: fmt.Sprintf("%s neither side changed missing from the result (line numbers refer to the parent)", report.Plural(len(dropped), "line", "lines"))})
	}
	if len(resurrected) > 0 {
		cs = append(cs, report.Check{Name: CheckUpstream, Result: report.Flag, Path: path, Kind: "resurrected",
			Line: resurrected[0] + 1, Lines: texts(q.r, resurrected),
			Evidence: fmt.Sprintf("%s upstream deleted since the original carry's parent back in the result, and the original carry did not add them", report.Plural(len(resurrected), "line", "lines"))})
	}
	return cs
}

// followedMove finds the lines that upstream deleted, the result has, and
// the base and the original both hold once. To a diff the original may add
// such a line, when it moved it or when the two are too far apart to compare
// line by line. That excuses nothing, even when both sides' changes are all
// in the result: the file had the line, upstream took it out, and the
// original added no copy. A line of which one of the original's steps added
// a copy is left to claims, and one that found names is not named again. A
// line is the same with either line ending, as a resolution can change all
// of a file's.
func followedMove(path string, q *quad, found []report.Check) []report.Check {
	bare := func(s string) string { return strings.TrimSuffix(s, "\r") }
	up := q.diff(0, 2)
	if len(up) == 0 {
		return nil
	}
	upDel := map[string]bool{}
	for _, u := range up {
		for i := u.OldStart; i < u.OldEnd; i++ {
			if s := bare(q.b[i]); !blank(s) {
				upDel[s] = true
			}
		}
	}
	if len(upDel) == 0 {
		return nil
	}
	rep := q.diff(2, 3)
	if len(rep) == 0 {
		return nil
	}
	named := map[string]bool{}
	for _, k := range found {
		for _, s := range k.Lines {
			named[bare(s)] = true
		}
	}
	var candIdx []int
	cand := map[string]bool{}
	for _, g := range rep {
		for i := g.NewStart; i < g.NewEnd; i++ {
			if s := bare(q.r[i]); !blank(s) && upDel[s] && q.added[s]+q.added[s+"\r"] == 0 && !named[s] {
				candIdx = append(candIdx, i)
				cand[s] = true
			}
		}
	}
	if len(candIdx) == 0 {
		return nil
	}
	countCand := func(ls []string) bag {
		m := make(bag, len(cand))
		for _, l := range ls {
			if s := bare(l); cand[s] {
				m[s]++
			}
		}
		return m
	}
	b, c, p := countCand(q.b), countCand(q.c), countCand(q.p)
	var at []int
	for _, i := range candIdx {
		if s := bare(q.r[i]); b[s] == 1 && c[s] == 1 && p[s] == 0 {
			at = append(at, i)
		}
	}
	if len(at) == 0 {
		return nil
	}
	return []report.Check{{Name: CheckUpstream, Result: report.Flag, Path: path, Kind: "resurrected", Line: at[0] + 1, Lines: texts(q.r, at),
		Evidence: fmt.Sprintf("%s upstream deleted since the original carry's parent back in the result, and the original carry added no copy: it has each of them once, as its parent does", report.Plural(len(at), "line", "lines"))}}
}

// claims says where the result holds something of the original's own: ours
// marks the result's lines that the original added, and emptied holds the
// places in the base that it left empty.
type claims struct {
	r       []string
	ours    []bool
	emptied []hunk
}

func (q *quad) claims(orig []hunk) claims {
	m := claims{r: q.r, ours: make([]bool, len(q.r))}
	at := kept(len(q.c), q.diff(1, 3))
	for _, h := range orig {
		if h.NewStart == h.NewEnd {
			m.emptied = append(m.emptied, h)
		}
		for i := h.NewStart; i < h.NewEnd; i++ {
			if at[i] >= 0 && !blank(q.c[i]) {
				m.ours[at[i]] = true
			}
		}
	}
	return m
}

// rewrote reports whether the replay's hunk g puts a line of the original's
// in place of what it removes.
func (m claims) rewrote(g hunk) bool {
	return len(m.ours) > 0 && slices.Contains(m.ours[g.NewStart:g.NewEnd], true)
}

// cut reports whether the replay's hunk g removes lines from inside a block
// of the original's, or lines that upstream's hunk u put where the original
// left nothing.
func (m claims) cut(g, u hunk) bool {
	if len(m.ours) > 0 {
		before, after := around(m.r, g.NewStart, -1), around(m.r, g.NewEnd-1, 1)
		if before >= 0 && after < len(m.r) && m.ours[before] && m.ours[after] {
			return true
		}
	}
	return slices.ContainsFunc(m.emptied, func(h hunk) bool { return h.OldStart < u.OldEnd && h.OldEnd > u.OldStart })
}

// within reports whether line i of the new side is part of a hunk.
func within(i int, hs []hunk) bool {
	return slices.ContainsFunc(hs, func(h hunk) bool { return h.NewStart <= i && i < h.NewEnd })
}

// editsPresent checks that the original's additions and deletions show up
// in the result and that each added block sits where the original put
// it. Presence compares how many copies of each line the four versions
// hold, allowing for upstream having made the same change, so it does
// not depend on how two separate diffs pair repeated or moved lines.
// Upstream may make the same change and also add or remove other copies of
// a line, which hides the change from the counts, so a line counts as
// missing only when a block it belongs to is not settled as a whole. It
// reads nothing that explain adds to q (see lineCheck.bySteps). When
// no line tells, the result must have the kind of file the original
// changed the path to: its mode, its type, or whether it exists.
func editsPresent(path string, q *quad) []report.Check {
	if q.same {
		return nil
	}
	cs := lineEditsPresent(path, q)
	if len(cs) > 0 && woven(q) {
		// Upstream may have moved lines the original took out altogether.
		if slices.ContainsFunc(cs, func(c report.Check) bool { return c.Kind == "lost-deletion" }) {
			left := counts(q.c)
			cs = slices.DeleteFunc(cs, func(c report.Check) bool {
				return c.Kind != "lost-deletion" || !slices.ContainsFunc(c.Lines, func(s string) bool { return left[s] == 0 })
			})
		} else {
			cs = nil
		}
	}
	if len(cs) == 0 && q.e[1].mode != q.e[0].mode && q.e[3].mode != q.e[1].mode {
		cs = append(cs, report.Check{Name: CheckIntent, Result: report.Flag, Path: path, Kind: "lost-kind",
			Evidence: fmt.Sprintf("the original carry changed this path from %s to %s, and the result has %s", q.e[0].kind(), q.e[1].kind(), q.e[3].kind())})
	}
	return cs
}

func lineEditsPresent(path string, q *quad) []report.Check {
	orig := q.diff(0, 1)
	rep := q.diff(2, 3)
	up := q.diff(0, 2)
	at := placement{up, rep, q.diff(1, 3)}
	origAdd, origDel := addedLines(q.c, orig), removedLines(q.b, orig)
	repAdd, repDel := addedLines(q.r, rep), removedLines(q.p, rep)
	upAdd, upDel := addedLines(q.p, up), removedLines(q.b, up)
	cb := sync.OnceValue(func() bag { return counts(q.b) })
	cc := sync.OnceValue(func() bag { return counts(q.c) })
	cr := sync.OnceValue(func() bag { return counts(q.r) })
	openAdd := sync.OnceValue(func() map[string]bool {
		return unsettled(orig, func(h hunk) []string { return q.c[h.NewStart:h.NewEnd] }, cc(), cb(),
			func(h hunk, _ []string) bool { return at.placed(q.c, h, q.r) })
	})
	openDel := sync.OnceValue(func() map[string]bool {
		crMap := cr()
		return unsettled(orig, func(h hunk) []string { return q.b[h.OldStart:h.OldEnd] }, cb(), cc(),
			func(_ hunk, own []string) bool {
				return !slices.ContainsFunc(own, func(s string) bool { return crMap[s] > 0 })
			})
	})
	moved := func(s string) bool { return origAdd[s] > 0 && origDel[s] > 0 }
	stayed := sync.OnceValue(func() map[string]bool { return inPlace(q, orig, moved) })
	var missingAdd, missingDel []string
	for _, s := range slices.Sorted(maps.Keys(origAdd)) {
		if origAdd[s]-origDel[s] > max(0, repAdd[s]-repDel[s])+max(0, upAdd[s]-upDel[s]) && openAdd()[s] {
			missingAdd = append(missingAdd, s)
		}
	}
	for _, s := range slices.Sorted(maps.Keys(origDel)) {
		if origDel[s]-origAdd[s] > max(0, repDel[s]-repAdd[s])+max(0, upDel[s]-upAdd[s]) && openDel()[s] ||
			moved(s) && stayed()[s] {
			missingDel = append(missingDel, s)
		}
	}
	var cs []report.Check
	if len(missingAdd) > 0 {
		cs = append(cs, report.Check{Name: CheckIntent, Result: report.Flag, Path: path, Kind: "lost-addition", Lines: missingAdd,
			Evidence: fmt.Sprintf("%s the original carry added missing from the result", report.Plural(len(missingAdd), "line", "lines"))})
	}
	if len(missingDel) > 0 {
		cs = append(cs, report.Check{Name: CheckIntent, Result: report.Flag, Path: path, Kind: "lost-deletion", Lines: missingDel,
			Evidence: fmt.Sprintf("%s the original carry deleted still in the result", report.Plural(len(missingDel), "line", "lines"))})
	}
	if len(missingAdd) == 0 {
		for _, h := range orig {
			if !at.placed(q.c, h, q.r) {
				block := slices.Clone(q.c[h.NewStart:h.NewEnd])
				cs = append(cs, report.Check{Name: CheckIntent, Result: report.Flag, Path: path, Kind: "moved-edit", Line: h.NewStart + 1, Lines: block,
					Evidence: "lines the original carry added are present, but not where the original put them"})
			}
		}
	}
	return cs
}

// unsettled returns the lines of every block for which done does not hold.
// A block is judged by its own lines, which its file (mine) holds once and
// the other side not at all, because a repeated line does not tell which
// copy it is. A block without any is never settled, which leaves its
// lines to their counts.
func unsettled(hs []hunk, block func(hunk) []string, mine, other bag, done func(h hunk, own []string) bool) map[string]bool {
	open := map[string]bool{}
	for _, h := range hs {
		ls := block(h)
		var own []string
		for _, l := range ls {
			if mine[l] == 1 && other[l] == 0 {
				own = append(own, l)
			}
		}
		if len(own) > 0 && done(h, own) {
			continue
		}
		for _, l := range ls {
			open[l] = true
		}
	}
	return open
}

// inPlace returns the lines of every deleted block that is still in its
// old place, next to either of its old neighbours, among the blocks that
// hold a moved line. A line the original both deleted and added moved, and
// counts cannot tell whether it left its old place, so this decides by
// position. Where text repeats, the same block may keep such neighbours
// elsewhere, so the result may show it as often as the original's own
// result does, and where upstream added it. Where it arrived is
// placement's question.
func inPlace(q *quad, hs []hunk, moved func(string) bool) map[string]bool {
	stayed := map[string]bool{}
	for _, h := range hs {
		block := q.b[h.OldStart:h.OldEnd]
		if !slices.ContainsFunc(block, moved) {
			continue
		}
		before, after := nearest(q.b, h.OldStart-1, -1), nearest(q.b, h.OldEnd, 1)
		near := func(ls []string) (n int) {
			for _, i := range occurrences(block, ls) {
				if nearest(ls, i-1, -1) == before || nearest(ls, i+len(block), 1) == after {
					n++
				}
			}
			return n
		}
		if near(q.r) > near(q.c)+max(0, near(q.p)-near(q.b)) {
			for _, s := range block {
				stayed[s] = true
			}
		}
	}
	return stayed
}

func occurrences(block, r []string) []int {
	var at []int
	for i := 0; i+len(block) <= len(r); i++ {
		if slices.Equal(r[i:i+len(block)], block) {
			at = append(at, i)
		}
	}
	return at
}

// nearest is the closest non-blank line from index from in direction step,
// or "" at the edge of the file.
func nearest(ls []string, from, step int) string {
	if i := around(ls, from-step, step); i >= 0 && i < len(ls) {
		return ls[i]
	}
	return ""
}

// placement carries positions in the original base through upstream's
// changes (base to parent) and then the replay's (parent to result).
// kept is the diff from the original's result to the replay's.
type placement struct{ upstream, replay, kept []hunk }

// placed reports whether the block hunk h added to c appears in r where
// the original put it. It does when the diff from c to r leaves the block
// and the nearest non-blank line on each side of it untouched, so the
// block still sits between the lines the original put it between.
// Otherwise it must appear in r inside the range its spot in the base
// maps to. A hunk that touches the spot widens the range to cover it, so
// a resolution may rewrite the lines around the block, but a copy of the
// block elsewhere does not count, however alike its neighbours look.
func (at placement) placed(c []string, h hunk, r []string) bool {
	block := c[h.NewStart:h.NewEnd]
	if !slices.ContainsFunc(block, func(s string) bool { return !blank(s) }) {
		return true
	}
	if untouched(at.kept, around(c, h.NewStart, -1), around(c, h.NewEnd-1, 1)+1) {
		return true
	}
	lo := max(0, mapPos(mapPos(h.OldStart, at.upstream, false), at.replay, false))
	hi := min(len(r), mapPos(mapPos(h.OldEnd, at.upstream, true), at.replay, true))
	if lo+len(block) > hi {
		return false
	}
	sub := r[lo:hi]
	for i := 0; i+len(block) <= len(sub); i++ {
		if slices.Equal(sub[i:i+len(block)], block) {
			return true
		}
	}
	return false
}

// around is the index of the nearest non-blank line beyond i in
// direction step: -1 or len(ls) past the edge of the file, which then
// stands as the neighbour.
func around(ls []string, i, step int) int {
	for i += step; i >= 0 && i < len(ls); i += step {
		if !blank(ls[i]) {
			break
		}
	}
	return i
}

// untouched reports whether no hunk of hs changes lines lo through hi-1
// of its old side or inserts after lo and before hi.
func untouched(hs []hunk, lo, hi int) bool {
	return !slices.ContainsFunc(hs, func(k hunk) bool {
		return k.OldStart < hi && k.OldEnd > lo || k.OldStart == k.OldEnd && k.OldStart > lo && k.OldStart < hi
	})
}

// mapPos maps gap x, between lines x-1 and x of a diff's old side, to its
// new side. A hunk that touches x maps it to the hunk's new start, or its
// new end when end is set; otherwise x shifts by the hunks before it.
func mapPos(x int, hs []hunk, end bool) int {
	shift := 0
	for _, h := range hs {
		if h.OldEnd < x {
			shift += (h.NewEnd - h.NewStart) - (h.OldEnd - h.OldStart)
			continue
		}
		if h.OldStart > x {
			break
		}
		if end {
			return h.NewEnd
		}
		return h.NewStart
	}
	return x + shift
}

// kept maps each of n lines on a diff's old side to its place on the new
// side, or to -1 when the diff removes it.
func kept(n int, hs []hunk) []int {
	at := make([]int, n)
	i, shift := 0, 0
	for _, h := range hs {
		for ; i < h.OldStart; i++ {
			at[i] = i + shift
		}
		for ; i < h.OldEnd; i++ {
			at[i] = -1
		}
		shift = h.NewEnd - h.OldEnd
	}
	for ; i < n; i++ {
		at[i] = i + shift
	}
	return at
}

func counts(ls []string) bag {
	m := bag{}
	for _, s := range ls {
		if !blank(s) {
			m[s]++
		}
	}
	return m
}

func texts(ls []string, idx []int) []string {
	out := make([]string, len(idx))
	for i, j := range idx {
		out[i] = ls[j]
	}
	return out
}

// orPass returns the findings, or one passing check when there are none.
func orPass(found []report.Check, name, evidence string) []report.Check {
	if len(found) > 0 {
		return found
	}
	return []report.Check{{Name: name, Result: report.Pass, Evidence: evidence}}
}
