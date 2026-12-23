package engine

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// unpaired holds an audit's inventory check for each original carry with
// no landed commit of its own, by plan index, and for each landed commit
// that replays no original, or holds more originals than the one it is
// paired with, by commit.
type unpaired struct {
	originals map[int]report.Check
	landed    map[string]report.Check
}

// explainUnpaired says why each original and each landed commit has no
// pair. An original is a note only when the policy drops it or Git shows
// that nothing of it is missing; every other one, and every unpaired
// landed commit, stays a flag.
func explainUnpaired(g git.Repo, v *verify.Verifier, r *report.Report, pairs map[int]landedCommit, landed []landedCommit, tip string) (*unpaired, error) {
	e, err := newExplainer(g, v, r, landed, tip)
	if err != nil {
		return nil, err
	}
	u := &unpaired{originals: map[int]report.Check{}, landed: map[string]report.Check{}}
	folded := map[string][]string{}
	for i, c := range r.Plan.Carries {
		if _, ok := pairs[i]; ok {
			continue
		}
		k, err := e.original(c, before(pairs, i))
		if err != nil {
			return nil, err
		}
		u.originals[i] = k
		if k.Commit != "" {
			folded[k.Commit] = append(folded[k.Commit], short(c.SHA))
		}
	}
	taken := map[string]bool{}
	for _, l := range pairs {
		taken[l.sha] = true
	}
	for _, l := range landed {
		also := folded[l.sha]
		if taken[l.sha] {
			if len(also) > 0 {
				u.landed[l.sha] = report.Check{Name: report.CheckInventory, Result: report.Note, Kind: report.InventorySquash,
					Evidence: "it also holds the whole change of " + strings.Join(also, ", ") + ", which the checks against its own original count as extra"}
			}
			continue
		}
		c, err := e.commit(l, also)
		if err != nil {
			return nil, err
		}
		for i, o := range r.Plan.Carries {
			k, ok := u.originals[i]
			if !ok || k.Kind != report.InventoryUnexplained || bareSubject(o.Subject) != bareSubject(l.subject) {
				continue
			}
			how := "the same subject by another author"
			if o.Subject != l.subject {
				how = "the same subject under another tag"
			}
			c.Evidence += fmt.Sprintf("; original %s has %s", short(o.SHA), how)
			k.Evidence += fmt.Sprintf("; landed commit %s has %s", short(l.sha), how)
			u.originals[i] = k
		}
		u.landed[l.sha] = c
	}
	return u, nil
}

// before is the landed commit that carry i would follow: the one paired with
// the nearest carry before it in the plan. It is nil at the start.
func before(pairs map[int]landedCommit, i int) *landedCommit {
	for i--; i >= 0; i-- {
		if l, ok := pairs[i]; ok {
			return &l
		}
	}
	return nil
}

// explainer holds the trees and dates explainUnpaired asks about.
type explainer struct {
	g                      git.Repo
	v                      *verify.Verifier
	landed                 []landedCommit
	old, onto, dest, final string
	destDate               int64
}

func newExplainer(g git.Repo, v *verify.Verifier, r *report.Report, landed []landedCommit, tip string) (*explainer, error) {
	e := &explainer{g: g, v: v, landed: landed}
	for tree, rev := range map[*string]string{&e.old: r.Plan.SourceOld, &e.onto: r.Inputs.Onto, &e.dest: r.Inputs.DestTip, &e.final: tip} {
		var err error
		if *tree, err = g.Tree(rev); err != nil {
			return nil, err
		}
	}
	date, err := g.Out("show", "-s", "--format=%ct", r.Inputs.DestTip)
	if err != nil {
		return nil, err
	}
	e.destDate, err = strconv.ParseInt(date, 10, 64)
	return e, err
}

// original explains why carry c has no landed commit of its own. prev is
// the landed commit it would follow, or nil.
func (e *explainer) original(c report.Carry, prev *landedCommit) (report.Check, error) {
	k := report.Check{Name: report.CheckInventory, Result: report.Note}
	orig, err := originalOf(e.v, c)
	if err != nil {
		return k, err
	}
	switch {
	case c.Absorbed():
		k.Kind, k.Evidence = report.InventoryDrop, fmt.Sprintf("the policy omits it: %s, which tags it %s, and upstream merged #%d in %s", c.Classified, c.Label(), c.AbsorbedPR, short(c.AbsorbedBy))
		return k, nil
	case c.Tag == "drop":
		k.Kind, k.Evidence = report.InventoryDrop, "the policy omits it: "+c.Classified+", which tags it drop"
		return k, nil
	case orig.Base == orig.Tree:
		k.Kind, k.Evidence = report.InventoryUpstream, "the original commit changes nothing"
		return k, nil
	}
	restored, back, err := e.v.Restored(orig, e.old, e.dest, e.onto, e.final)
	if err != nil {
		return k, err
	}
	held, _, err := e.v.Held(orig, e.onto)
	if err != nil {
		return k, err
	}
	// A tree that never had a line holds its removal too.
	onlyBack := held && len(back) > 0
	if held && !onlyBack {
		k.Kind, k.Evidence = report.InventoryUpstream, "the new upstream already has this whole change: Git replays it there to no change"
		return k, nil
	}
	held, missing, err := e.v.Held(orig, e.final)
	if err != nil {
		return k, err
	}
	if held {
		k.Kind = report.InventoryFolded
		l, err := e.first(orig)
		if err != nil {
			return k, err
		}
		if l == nil {
			k.Evidence = "the landed tree holds this whole change: Git replays it there to no change"
			return k, nil
		}
		k.Commit, k.Evidence = l.sha, fmt.Sprintf("landed commit %s holds this whole change: Git replays it to no change there, and not on its parent", short(l.sha))
		return k, nil
	}
	if prev != nil {
		// A later carry may change it again, so the end does not show it.
		if held, _, err = e.v.Held(orig, prev.tree); err != nil {
			return k, err
		}
		onlyBack = onlyBack || held && len(back) > 0
		if held && !onlyBack {
			k.Kind, k.Evidence = report.InventoryFolded, fmt.Sprintf("landed commit %s, which it would follow, already holds this whole change: Git replays it to no change there", short(prev.sha))
			return k, nil
		}
	}
	undone, _, err := e.v.Held(verify.Change{Base: orig.Tree, Tree: orig.Base}, e.dest)
	if err != nil {
		return k, err
	}
	if undone {
		k.Kind, k.Evidence = report.InventoryUndone, "a later commit undid it before the sync: Git reverts it on the destination tip to no change"
		return k, nil
	}
	superseded, err := e.v.Superseded(orig, e.dest, e.final)
	if err != nil {
		return k, err
	}
	if superseded {
		k.Kind, k.Evidence = report.InventorySuperseded, "later commits replaced it before the sync: the destination tip has none of the lines it added, and the landed tree restores none it deleted"
		return k, nil
	}
	k.Result, k.Kind, k.Paths = report.Flag, report.InventoryUnexplained, missing
	k.Evidence = fmt.Sprintf("no landed commit replays it, and Git's replay of it onto the landed tree changes or conflicts in %s", some(missing))
	if onlyBack {
		k.Paths, k.Lines = slices.Compact(slices.Sorted(slices.Values(slices.Concat(missing, restored)))), back
		k.Evidence = fmt.Sprintf("no landed commit replays it, and the landed tree has %d %s again that it deletes, more often than the destination and the new upstream account for", len(back), plural(len(back), "line", "lines"))
	}
	return k, nil
}

// first is the landed commit that brings in orig's whole change, which
// the new upstream lacks and the landed tree holds. It is nil when no one
// commit does, as when a merge brought it in.
func (e *explainer) first(orig verify.Change) (*landedCommit, error) {
	lo, hi := -1, len(e.landed)
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		held, _, err := e.v.Held(orig, e.landed[mid].tree)
		if err != nil {
			return nil, err
		}
		if held {
			hi = mid
		} else {
			lo = mid
		}
	}
	if hi == len(e.landed) {
		return nil, nil
	}
	parent, err := e.g.Tree(e.landed[hi].sha + "^")
	if err != nil {
		return nil, err
	}
	if before, _, err := e.v.Held(orig, parent); err != nil || before {
		return nil, err
	}
	return &e.landed[hi], nil
}

// pickSubject matches the subject OpenShift forks give a commit picked
// from an upstream pull request, as in "UPSTREAM: 1234: fix".
var pickSubject = regexp.MustCompile(`^UPSTREAM: ([0-9]+):`)

// commit explains why landed commit l replays no single original.
// folded are the originals whose whole change it holds.
func (e *explainer) commit(l landedCommit, folded []string) (report.Check, error) {
	k := report.Check{Name: report.CheckInventory, Result: report.Flag}
	date, err := strconv.ParseInt(l.date, 10, 64)
	if err != nil {
		return k, err
	}
	during := ""
	if date > e.destDate {
		during = fmt.Sprintf("written %s, after the destination tip of %s", day(date), day(e.destDate))
	}
	paths, err := diffPaths(e.g, l.sha+"^", l.sha)
	if err != nil {
		return k, err
	}
	modules, err := e.onlyModules(l, paths)
	if err != nil {
		return k, err
	}
	pick := pickSubject.FindStringSubmatch(l.subject)
	switch {
	case len(folded) > 0:
		k.Kind = report.InventorySquash
		k.Evidence = fmt.Sprintf("it holds the whole change of %s, and anything else it changes is unverified", strings.Join(folded, ", "))
	case pick != nil:
		k.Kind = report.InventoryPick
		k.Evidence = fmt.Sprintf("its subject says it picks upstream's #%s, which no original carry left to pair does, so its changes are unverified", pick[1])
	case modules:
		k.Kind = report.InventoryModules
		k.Evidence = fmt.Sprintf("it changes only Go module files and vendored modules (%s), and no original carry pairs with it, so its changes are unverified", some(paths))
	case during != "":
		k.Kind = report.InventoryNew
		k.Evidence = "no original carry pairs with it, since it was " + during + ", so its changes are unverified"
		return k, nil
	default:
		k.Kind = report.InventoryUnexplained
		k.Evidence = "no original carry pairs with this landed commit, so its changes are unverified"
	}
	if during != "" {
		k.Evidence += "; it was " + during
	}
	return k, nil
}

// onlyModules reports whether paths, what l changed, are all Go module
// files or files below a vendor directory that go mod vendor wrote.
func (e *explainer) onlyModules(l landedCommit, paths []string) (bool, error) {
	vendored := map[string]bool{}
	for _, p := range paths {
		if b := path.Base(p); b == "go.mod" || b == "go.sum" {
			continue
		}
		root := vendorRoot(p)
		if root == "" {
			return false, nil
		}
		ok, known := vendored[root]
		if !known {
			for _, rev := range []string{l.sha, l.sha + "^"} {
				out, err := e.g.Out("ls-tree", "--name-only", rev, "--", root+"/modules.txt")
				if err != nil {
					return false, err
				}
				ok = ok || out != ""
			}
			vendored[root] = ok
		}
		if !ok {
			return false, nil
		}
	}
	return len(paths) > 0, nil
}

// vendorRoot is the first vendor directory above p, or "".
func vendorRoot(p string) string {
	parts := strings.Split(p, "/")
	if i := slices.Index(parts, "vendor"); i >= 0 && i < len(parts)-1 {
		return strings.Join(parts[:i+1], "/")
	}
	return ""
}

var subjectTag = regexp.MustCompile(`^UPSTREAM: *(<[a-z]+>|[0-9]+): *`)

func bareSubject(s string) string { return subjectTag.ReplaceAllString(s, "") }

func day(unix int64) string { return time.Unix(unix, 0).UTC().Format(time.DateOnly) }

// some names a few of paths and counts the rest.
func some(paths []string) string {
	const n = 3
	if len(paths) <= n {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:n], ", "), len(paths)-n)
}
