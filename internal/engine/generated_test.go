package engine_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// normalSeeds is how many histories the ordinary test run covers.
const normalSeeds = 60

// TestGeneratedHistories syncs generated histories and judges each run by
// properties (see checkHistory). The ordinary run covers seeds 1 to
// normalSeeds. Two variables change that:
//
//	REBASEBOT_SEED=<n>           run only seed n, or start the long run there
//	REBASEBOT_HISTORIES=<time>   run new seeds for that long, such as 1h
//
// REBASEBOT_KEEP=<dir> writes each history below dir and keeps it. A long
// run needs go test's -timeout raised past its duration.
func TestGeneratedHistories(t *testing.T) {
	var tally tally
	defer func() { t.Log(tally.String()) }()
	first, last := uint64(1), uint64(normalSeeds)
	seed := os.Getenv("REBASEBOT_SEED")
	if seed != "" {
		n, err := strconv.ParseUint(seed, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		first, last = n, n
	}
	if long := os.Getenv("REBASEBOT_HISTORIES"); long != "" {
		d, err := time.ParseDuration(long)
		if err != nil {
			t.Fatal(err)
		}
		end := time.Now().Add(d)
		for n := first; time.Now().Before(end); n++ {
			t.Run(fmt.Sprint(n), func(t *testing.T) { checkHistory(t, n, &tally) })
			if (n-first)%500 == 499 {
				t.Logf("%s", tally.String())
			}
		}
		return
	}
	t.Run("seeds", func(t *testing.T) {
		for n := first; n <= last; n++ {
			t.Run(fmt.Sprint(n), func(t *testing.T) {
				t.Parallel()
				checkHistory(t, n, &tally)
			})
		}
	})
}

// tally counts what the histories covered and how their syncs ended.
type tally struct {
	mu             sync.Mutex
	n              int
	shapes, events map[string]int
}

func (c *tally) add(h *history, events map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shapes == nil {
		c.shapes, c.events = map[string]int{}, map[string]int{}
	}
	c.n++
	for s := range h.shapes {
		c.shapes[s]++
	}
	for e, n := range events {
		c.events[e] += n
	}
}

func (c *tally) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "%d histories\n", c.n)
	for _, m := range []map[string]int{c.shapes, c.events} {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			fmt.Fprintf(&b, "%8d  %s\n", m[k], k)
		}
	}
	return b.String()
}

// digits and hexes blank out what differs between two runs' messages.
var (
	hexes  = regexp.MustCompile(`\b[0-9a-fN]{7,}\b`)
	digits = regexp.MustCompile(`\d+`)
)

// checker is one history's run.
type checker struct {
	t      *testing.T
	h      *history
	rng    *rand.Rand
	leaves *rand.Rand // decides when a repair leaves a conflict in
	dir    string
	events map[string]int
}

// checkHistory builds the history of seed and checks that:
//
//   - no command crashes, hangs or changes the user's checkout, index or
//     branches;
//   - a refusal says why and writes nothing;
//   - a clean sync has the tree plain cherry-picks or a plain merge give,
//     and is ready with no flags;
//   - a ready result holds every line, mode, link and submodule that either
//     side changed, also after careless resolutions and planted losses;
//   - a finding names each line that Git's union driver repeats;
//   - a finding names each line that one side of a merge in the fork had
//     added or taken out, and that the merge does not have so;
//   - text of the fork's own that looks like conflict markers fails no
//     check, and a conflict left in does, also beside such text;
//   - the plan starts from the upstream whose text the fork has, or a
//     finding says what that costs, and a shallow clone either plans the
//     same or refuses;
//   - a second repository with other Git settings gives the same commits
//     and flag IDs, verify agrees with the sync, and audit agrees with
//     both once the result landed;
//   - audit has nothing to say about a landing merge that Git made, and
//     names what any other one lost.
func checkHistory(t *testing.T, seed uint64, tally *tally) {
	h := generate(seed)
	c := &checker{t: t, h: h, rng: rand.New(rand.NewPCG(seed, 2)), leaves: rand.New(rand.NewPCG(seed, 11)), events: map[string]int{}}
	defer tally.add(h, c.events)
	root := t.TempDir()
	if keep := os.Getenv("REBASEBOT_KEEP"); keep != "" {
		root = filepath.Join(keep, fmt.Sprint(seed))
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("seed %d: panic: %v\n%s", seed, p, debug.Stack())
		}
	}()
	c.dir = filepath.Join(root, "repo")
	mkdir(t, c.dir)
	h.write(t, c.dir)
	c.dirty()

	r, err := c.guard("sync", func() (*report.Report, error) {
		return engine.Sync(c.dir, "upstream", "sync", engine.SyncOptions{})
	})
	if err != nil {
		c.refused(err)
		return
	}
	c.outcome("sync", r)
	if r.Plan.Reproduction.Result == report.Fail {
		c.errorf("no plan gives the fork's tree: %s\n%s", r.Plan.Reproduction.Evidence, strings.Join(r.Plan.Explain, "\n"))
	}
	if r.Head == "" {
		return
	}
	c.sound("sync", r)
	c.independent(r)
	c.shallow(root, r)
	c.repeated(root, r)
	c.verified(r)
	c.audited(r)
	c.landed(r)
	c.resolved(r)
	c.dropped(r)
}

func (c *checker) errorf(format string, args ...any) {
	c.t.Helper()
	c.t.Errorf("seed %d (%s): %s", c.h.seed, strings.Join(slices.Sorted(maps.Keys(c.h.shapes)), " "), fmt.Sprintf(format, args...))
}

func (c *checker) saw(event string) { c.events["= "+event]++ }

func (c *checker) outcome(command string, r *report.Report) {
	c.saw(command + ": " + string(r.Outcome) + ": " + digits.ReplaceAllString(r.Reason, "N"))
}

// dirty leaves edits, staged changes and an untracked file in the user's
// checkout.
func (c *checker) dirty() {
	if c.rng.IntN(2) == 0 {
		return
	}
	for name, data := range map[string]string{"untracked file": "mine\n", "staged": "staged\n", "a.txt": "edited\n"} {
		if fi, err := os.Lstat(filepath.Join(c.dir, name)); err == nil && !fi.Mode().IsRegular() {
			continue
		}
		if err := os.WriteFile(filepath.Join(c.dir, name), []byte(data), 0o644); err != nil {
			c.t.Fatal(err)
		}
	}
	run(c.t, c.dir, nil, "add", "staged")
}

// guard runs one command, which may take a minute and must leave the
// user's checkout, index, HEAD and branches as they were.
func (c *checker) guard(name string, f func() (*report.Report, error)) (*report.Report, error) {
	c.t.Helper()
	before := c.user()
	timer := time.AfterFunc(2*time.Minute, func() { panic(fmt.Sprintf("seed %d: %s still runs after 2 minutes", c.h.seed, name)) })
	r, err := f()
	timer.Stop()
	if after := c.user(); after != before {
		c.errorf("%s changed the user's repository:\n--- before\n%s\n--- after\n%s", name, before, after)
	}
	return r, err
}

// user describes everything of the repository that belongs to the user.
func (c *checker) user() string {
	var b strings.Builder
	b.WriteString(run(c.t, c.dir, nil, "for-each-ref", "refs/heads", "refs/tags", "refs/stash"))
	err := filepath.WalkDir(c.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(c.dir, p)
		if d.IsDir() {
			if rel == ".rebasebot" || rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		data := []byte{}
		if fi.Mode()&fs.ModeSymlink != 0 {
			s, _ := os.Readlink(p)
			data = []byte(s)
		} else if data, err = os.ReadFile(p); err != nil {
			return err
		}
		fmt.Fprintf(&b, "%q %s %x\n", rel, fi.Mode(), sha256.Sum256(data))
		return nil
	})
	if err != nil {
		c.t.Fatal(err)
	}
	for _, p := range []string{"HEAD", "index", "config"} {
		data, err := os.ReadFile(filepath.Join(c.dir, ".git", p))
		fmt.Fprintf(&b, "%s %x %v\n", p, sha256.Sum256(data), err)
	}
	return b.String()
}

// refused checks that a sync that gave up wrote nothing.
func (c *checker) refused(err error) {
	c.saw("sync refused: " + hexes.ReplaceAllString(digits.ReplaceAllString(err.Error(), "N"), "X"))
	if refs := run(c.t, c.dir, nil, "for-each-ref", "refs/rebasebot"); refs != "" {
		c.errorf("the refused sync left refs:\n%s\nerror: %v", refs, err)
	}
	ds, _ := os.ReadDir(filepath.Join(c.dir, ".git", "rebasebot"))
	for _, d := range ds {
		if d.IsDir() {
			c.errorf("the refused sync left the session directory %s\nerror: %v", d.Name(), err)
		}
	}
	if !known(err) {
		c.errorf("sync failed: %v", err)
	}
}

// refusals are the messages a history may be turned away with.
var refusals = []string{
	"supports merges of two",
	"a file name that is not UTF-8",
}

func known(err error) bool {
	return slices.ContainsFunc(refusals, func(s string) bool { return strings.Contains(err.Error(), s) })
}

// clean reports whether plain Git replayed every carry on its own.
func clean(r *report.Report) bool {
	for i, res := range r.Results {
		if res.Outcome != report.Clean && res.Outcome != report.Empty || r.Plan.Carries[i].Kind == report.KindRecovered ||
			slices.ContainsFunc(res.Checks, func(k report.Check) bool { return k.Name == report.CheckFolded && k.Result == report.Flag }) {
			return false
		}
	}
	return true
}

// sound checks a verdict against what each side changed. A ready result
// may miss nothing, and otherwise an open finding names what is missing.
// A clean one may raise nothing, unless Git's own merge
// lost something: when one side renames a file to a name the other side
// added, it may keep either file.
func (c *checker) sound(command string, r *report.Report) {
	c.t.Helper()
	if r.Outcome == report.Ready {
		if lost := c.losses(r); len(lost) > 0 {
			c.errorf("%s is ready, but:\n%s\n%s", command, strings.Join(lost, "\n"), evidence(r))
		}
	}
	c.planned(command, r)
	c.crossed(command, r)
	c.settled(command, r)
	if r.Outcome == report.VerificationFailed {
		if lost := c.unnamed(r, c.losses(r)); len(lost) > 0 {
			c.errorf("no open finding of %s names what is lost:\n%s\n%s", command, strings.Join(lost, "\n"), evidence(r))
		}
	}
	c.shown(command, r)
	if command == "sync" && clean(r) {
		if again := c.repeats(r); len(again) > 0 {
			c.errorf("no open finding of %s names what Git repeated:\n%s\n%s", command, strings.Join(again, "\n"), evidence(r))
		}
	}
	if command == "sync" && clean(r) && r.Outcome != report.Ready && !c.excused(r) {
		if len(c.differences(r, r.Plan.SourceOld, nil)) > 0 {
			c.saw("Git's clean merge lost a line")
			return
		}
		c.errorf("a clean sync is %s:\n%s", r.Outcome, evidence(r))
	}
}

// crossed checks that a sync names what goes of the fork's commit that upstream
// merged itself, when that merge left it out or upstream has gone back on the
// merge, also in a sync after the one that took it.
// What upstream took and has worked on since is upstream's.
func (c *checker) crossed(command string, r *report.Report) {
	c.t.Helper()
	h := c.h
	if h.crossed == nil || command != "sync" || r.Outcome == report.NeedsResolver || r.Outcome == report.UpToDate {
		return
	}
	was, is, merged := tokens(h.crossed.parents[0].tree), tokens(h.crossed.tree), tokens(h.crossing.tree)
	landed := h.shapes["crossed-merge-landed"] > 0
	back := h.shapes["crossed-merge-reverted"] > 0 || landed && h.shapes["force-moved-upstream"] > 0
	dest, onto, final := tokens(h.dest.tree), tokens(h.onto.tree), tokens(readTree(c.t, c.dir, r.Head))
	var lost []string
	for _, k := range slices.Sorted(maps.Keys(is)) {
		if was[k] > 0 || dest[k] == 0 || onto[k]+final[k] > 0 || merged[k] > 0 && !back || merged[k] == 0 && landed {
			continue
		}
		c.saw("upstream has a commit of the fork without its change")
		if !slices.ContainsFunc(allChecks(r), func(f report.Check) bool {
			return (f.Open() || f.Advisory() && !landed) && (strings.Contains(f.Evidence, h.crossed.sha[:12]) || slices.ContainsFunc(f.Lines, func(l string) bool { return strings.Contains(l, k) }))
		}) {
			lost = append(lost, k)
		}
	}
	if len(lost) > 0 {
		c.errorf("%s loses %q of %s, which upstream merged itself, and no finding says so:\n%s", command, lost, h.crossed.sha, evidence(r))
	}
}

// shown checks that the check a publish would post has an annotation on
// each path of every open finding, and names the finding in its text. What
// only waits for a conflict to be settled needs no words there.
func (c *checker) shown(command string, r *report.Report) {
	c.t.Helper()
	post := engine.CheckRun(r)
	look := func(cs []report.Check, listed bool) {
		for _, k := range cs {
			if !k.Open() {
				continue
			}
			if listed && k.Name != "dependencies-resolved" && !strings.Contains(post.Summary, k.ID+" · "+k.Name) && !strings.Contains(post.Summary, "not shown here") {
				c.errorf("the check after %s lacks %s %s:\n%s", command, k.Name, k.Evidence, post.Summary)
			}
			for _, p := range append(slices.Clone(k.Paths), k.Path) {
				if p != "" && !slices.ContainsFunc(post.Annotations, func(a forge.Annotation) bool { return a.Path == p && strings.Contains(a.Message, k.Name) }) {
					c.errorf("the check after %s has no annotation on %q for %s", command, p, k.Name)
				}
			}
		}
	}
	for _, res := range r.Results {
		look(res.Checks, true)
	}
	look(r.FinalChecks, r.Outcome != report.NeedsResolver)
}

// planned checks the plan against what the generator knows: which commits
// are the fork's, and what the fork had of upstream, since a loss
// against the plan's own old upstream cannot show a wrong plan. The base is
// the upstream whose text the fork has. A result that lost something
// against it is not ready. Unless a careless hand or a rule lost it, a
// finding on a carry or on a change that leaves the fork says so. A note
// names the upstream commit that goes.
func (c *checker) planned(command string, r *report.Report) {
	c.t.Helper()
	taken := c.taken(command, r)
	c.reviewed(command, r)
	if r.Outcome != report.UpToDate && !r.Plan.Merge() && r.Plan.Reproduction.Result == report.Pass {
		var got []string
		for i, k := range r.Plan.Carries {
			if k.Kind == report.KindCommit {
				got = append(got, k.SHA)
			}
			for _, x := range k.FoldedCommits() {
				got = append(got, x.SHA)
			}
			for _, x := range append(k.FoldedCommits(), k) {
				if slices.ContainsFunc(c.h.fixes, func(n *node) bool { return n.sha == x.SHA }) && x.Absorbed() != c.h.fixed {
					c.errorf("%s omits %s: %v, and upstream has it: %v\n%s", command, x.SHA, x.Absorbed(), c.h.fixed, evidence(r))
				}
			}
			if k.Kind == report.KindFolded && command == "sync" {
				c.saw("folded merge")
				c.partly(r, i, k)
			}
		}
		want, spare := c.h.carries(c.replacedNothing())
		spare = append(spare, taken...)
		got = slices.DeleteFunc(got, func(sha string) bool { return slices.Contains(spare, sha) })
		want = slices.DeleteFunc(want, func(sha string) bool { return slices.Contains(taken, sha) })
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			c.errorf("%s plans %q as the fork's commits, want %q:\n%s", command, got, want, evidence(r))
		}
	}
	about := func(k report.Check) bool {
		return (k.Name == report.CheckCarryOrigin || k.Name == report.CheckForkChange) && (k.Open() || k.Advisory())
	}
	// What upstream removed, brought back and then moved is under neither name
	// that the plan compares. The replay conflicts there, which asks as well.
	moved := func(n *node) bool {
		for p := range n.parents[0].tree {
			if n.tree[p].mode == "" && c.h.onto.tree[p].mode == "" {
				return true
			}
		}
		return false
	}
	for i, res := range r.Results {
		if command == "sync" && c.h.mixed != nil && res.Outcome != report.Empty && (r.Plan.Merge() || r.Plan.Carries[i].SHA == c.h.mixed.sha) && !slices.ContainsFunc(res.Checks, about) {
			if res.Outcome == report.Pending && moved(c.h.mixed) {
				c.saw("upstream moved what the copied commit removed")
				continue
			}
			c.errorf("%s replays %s, which holds upstream's changes, and no finding says so:\n%s", command, c.h.mixed.sha, evidence(r))
		}
	}
	if r.Outcome == report.NeedsResolver {
		return
	}
	told := slices.ContainsFunc(r.FinalChecks, about) ||
		slices.ContainsFunc(r.Results, func(res report.Result) bool { return slices.ContainsFunc(res.Checks, about) })
	careless := command != "sync" || slices.ContainsFunc(r.Results, func(res report.Result) bool { return res.Outcome == report.Rule })
	told = told || careless && r.Outcome != report.Ready
	// Git's merge keeps what the old upstream brought in.
	if h := c.h; h.base != nil && !told && !(h.left != nil && r.Plan.Merge()) && !maps.Equal(h.base.tree, readTree(c.t, c.dir, r.Plan.SourceOld)) {
		var steps [][2]tree
		for _, k := range r.Plan.Carries {
			steps = append(steps, [2]tree{readTree(c.t, c.dir, k.BaseTree), readTree(c.t, c.dir, k.Tree)})
		}
		if lost := c.unnamed(r, c.differences(r, h.base.sha, steps)); len(lost) > 0 {
			c.errorf("the plan of %s starts from %s and not from %s, and no finding says so:\n%s\n%s", command, r.Plan.SourceOld, h.base.sha, strings.Join(lost, "\n"), evidence(r))
		}
	}
	if left := c.h.left; left != nil && !r.Plan.Merge() && !slices.Contains(taken, left.sha) && !c.noop(left, c.h.onto) {
		c.saw("old upstream commit leaves")
		note := r.OldUpstream()
		if note == nil || !slices.ContainsFunc(note.Lines, func(l string) bool { return strings.HasPrefix(l, c.h.left.sha[:12]) }) {
			c.errorf("%s does not say that %s leaves:\n%s", command, c.h.left.sha, evidence(r))
		}
	}
}

// settled checks each merge of the fork that the plan replays against its two
// sides, since the plan takes a merge's own result for the fork's change, and
// so losses does too. What a side had added and the merge lacks, or a side had
// taken out and the merge has, an open finding on that merge has to name,
// unless a later commit of the fork settled it. The last sync's own merge
// leaves the fork's side to the copies of its carries.
func (c *checker) settled(command string, r *report.Report) {
	c.t.Helper()
	if command != "sync" || r.Outcome == report.UpToDate || r.Plan.Merge() || r.Plan.Reproduction.Result != report.Pass {
		return
	}
	seen := map[*node]bool{nil: true}
	var walk func(n *node, do func(*node))
	walk = func(n *node, do func(*node)) {
		if !seen[n] {
			seen[n] = true
			do(n)
			for _, p := range n.parents {
				walk(p, do)
			}
		}
	}
	for _, n := range []*node{c.h.onto, c.h.oldUp, c.h.replaced} {
		walk(n, func(*node) {})
	}
	written := func(t tree) tree { // without what regenerate writes
		if c.h.policy == generatedPolicy {
			t = maps.Clone(t)
			maps.DeleteFunc(t, func(p string, _ file) bool { return strings.HasPrefix(p, "gen/") })
		}
		return t
	}
	dest := written(c.h.dest.tree)
	walk(c.h.dest, func(n *node) {
		if len(n.parents) != 2 || n == c.h.copied || omits(r, n) {
			return
		}
		bases, _ := try(c.dir, nil, "merge-base", "--all", n.parents[0].sha, n.parents[1].sha)
		if len(strings.Fields(bases)) > 1 {
			c.saw("merge of the fork with several bases")
			return
		}
		was := tree{}
		if bases != "" {
			was = written(readTree(c.t, c.dir, strings.TrimSpace(bases)))
		}
		a, b, is := written(n.parents[0].tree), written(n.parents[1].tree), written(n.tree)
		// A finding names a line, or a file as a whole.
		named := func(k string) func(l string) bool {
			return func(l string) bool {
				p, what, _ := strings.Cut(l, ": ")
				_, what, _ = strings.Cut(what, ": ")
				whole := what != "" && !strings.ContainsAny(what[:1], "+-")
				return strings.Contains(what, strings.TrimSuffix(k, " with CRLF")) ||
					whole && slices.ContainsFunc([]tree{was, a, b, is}, func(t tree) bool {
						for q, f := range t { // The shapes rename directories, and a side can have the old name.
							if path.Base(q) == path.Base(p) && tokens(tree{q: f})[k] > 0 {
								return true
							}
						}
						return false
					})
			}
		}
		nw, na, nb, ni, nd := tokens(was), tokens(a), tokens(b), tokens(is), tokens(dest)
		all := maps.Clone(nw)
		maps.Copy(all, na)
		maps.Copy(all, nb)
		for _, k := range slices.Sorted(maps.Keys(all)) {
			lo, hi := span(nw[k], na[k], nb[k])
			lost := ni[k] < lo && nd[k] < lo
			// Where the sides renamed a file apart, the merge may keep both.
			back := ni[k] > hi && nd[k] > hi && min(na[k], nb[k]) < nw[k]
			if !lost && !back || inPlace(k, was, a, b, is) {
				continue
			}
			c.saw(fmt.Sprintf("merge without what a side changed: lost %t", lost))
			if !slices.ContainsFunc(allChecks(r), func(x report.Check) bool { return x.Open() && x.OfMerge() && slices.ContainsFunc(x.Lines, named(k)) }) {
				c.errorf("merge %s %q has %s %d times, its base %d and its sides %d and %d, and no open finding says so:\n%s", n.sha[:7], strings.TrimSpace(n.message), k, ni[k], nw[k], na[k], nb[k], evidence(r))
			}
		}
	})
}

// noop reports whether a pick of n onto tip changes nothing there.
func (c *checker) noop(n, tip *node) bool {
	c.t.Helper()
	out, err := try(c.dir, nil, "merge-tree", "--write-tree", "--merge-base="+n.parents[0].sha, tip.sha, n.sha)
	return tip.has(n) || err == nil && out == run(c.t, c.dir, nil, "rev-parse", tip.sha+"^{tree}")
}

// replacedNothing reports whether the merge of the last sync is what Git
// makes of its parents, though it has upstream's tree.
func (c *checker) replacedNothing() bool {
	c.t.Helper()
	if c.h.replaced == nil {
		return false
	}
	out, err := try(c.dir, nil, "merge-tree", "--write-tree", c.h.replaced.sha, c.h.oldUp.sha)
	return err == nil && out == run(c.t, c.dir, nil, "rev-parse", c.h.oldUp.sha+"^{tree}")
}

// taken are upstream's commits that the plan has as the fork's and that a
// flag on the merge which took them names. It may name none of the fork's.
func (c *checker) taken(command string, r *report.Report) []string {
	c.t.Helper()
	var shas []string
	for _, k := range r.FinalChecks {
		if k.Name != report.CheckCarryOrigin {
			continue
		}
		c.saw("merge took upstream's commits")
		for _, l := range k.Lines {
			prefix, _, _ := strings.Cut(l, " ")
			sha, ok := c.h.theirs(prefix)
			if !ok {
				c.errorf("%s says of the fork's %s that a merge took it from upstream:\n%s", command, l, evidence(r))
			}
			shas = append(shas, sha)
		}
	}
	return shas
}

// reviewed checks that a note names each file of a dropped fix where
// upstream's version does not contain all that the fork's has, and no line
// that upstream took.
func (c *checker) reviewed(command string, r *report.Report) {
	c.t.Helper()
	if !c.h.fixed {
		return
	}
	count := func(fs ...file) map[string]int {
		m := map[string]int{}
		for _, f := range fs {
			for _, k := range tokenRE.FindAllString(f.data, -1) {
				m[k]++
			}
		}
		return m
	}
	all := func(t tree) map[string]int { return count(slices.Collect(maps.Values(t))...) }
	was, theirs, final := all(c.h.merged.parents[0].tree), all(c.h.merged.tree), readTree(c.t, c.dir, r.Head)
	dest, onto, now := all(c.h.dest.tree), all(c.h.onto.tree), all(final)
	// Each side can have its copy in a file of its own, and the result both.
	more := func(k string) bool {
		if now[k] <= max(dest[k], onto[k]) {
			return false
		}
		for p, f := range final {
			if n := count(f)[k]; n > max(count(c.h.dest.tree[p])[k], count(c.h.onto.tree[p])[k]) {
				return true
			}
		}
		return false
	}
	for _, k := range r.FinalChecks {
		if k.Name != report.CheckForkChange || k.Kind != "restored" {
			continue
		}
		c.saw("line back without a dropped fix")
		for _, l := range k.Lines {
			if ks := tokenRE.FindAllString(l, -1); len(ks) > 0 && !slices.ContainsFunc(ks, more) {
				c.errorf("%s says that %s comes back:\n%s", command, l, evidence(r))
			}
		}
	}
	for _, n := range c.h.fixes {
		if !omits(r, n) {
			continue
		}
		had, has := all(n.parents[0].tree), all(n.tree)
		// A fix that moved a file took nothing out of it, and an earlier
		// carry's line follows upstream's own move of that file.
		follows := func(k, p string) bool {
			for q, f := range final {
				if n := count(f)[k]; n > max(count(c.h.dest.tree[q])[k], count(c.h.onto.tree[q])[k]) && (q == p || c.h.onto.tree[q].mode == "") {
					return false
				}
			}
			return has[k] >= had[k]
		}
		for p, f := range n.parents[0].tree {
			left := count(n.tree[p])
			for k, m := range count(f) {
				if m > left[k] && more(k) && follows(k, p) {
					c.saw("carry follows a file that the dropped fix had moved")
					continue
				}
				if m > left[k] && more(k) && r.Outcome != report.NeedsResolver && !slices.ContainsFunc(allChecks(r), func(x report.Check) bool {
					// A resolution can keep a file under the name that Git gave it in a conflict.
					return x.Open() && (x.Kind == "outside-original" && count(final[x.Path])[k] > 0 ||
						slices.ContainsFunc(x.Lines, func(l string) bool { return strings.Contains(l, k) || l == p+" as a whole" }))
				}) {
					c.errorf("%s drops %s, which took out %s in %q, and no finding says that it is back:\n%s", command, n.sha, k, p, evidence(r))
				}
			}
		}
		i := slices.IndexFunc(r.FinalChecks, func(k report.Check) bool {
			return k.Kind == report.ForkChangePartlyMerged && k.Commit == n.sha && (k.Open() || command == "plan" && k.Advisory())
		})
		var asked report.Check
		if i >= 0 {
			asked = r.FinalChecks[i]
			c.saw("upstream merged a fix in another form")
		}
		for _, l := range asked.Lines {
			if _, add, ok := strings.Cut(l, ": +"); ok {
				for _, k := range tokenRE.FindAllString(add, -1) {
					if theirs[k] > was[k] {
						c.errorf("%s says that upstream's version of %s lacks %s:\n%s", command, n.sha, l, evidence(r))
					}
				}
			}
		}
		for p, f := range n.tree {
			old, up, left, has := count(n.parents[0].tree[p]), count(c.h.merged.tree[p]), count(final[p]), c.h.dest.tree[p] == f
			if !has && slices.Contains(slices.Collect(maps.Values(c.h.dest.tree)), f) {
				// The fork has renamed it since, so look at every file.
				up, left, has = theirs, now, true
			}
			for k, m := range count(f) {
				if m > old[k] && has && theirs[k] <= was[k] && up[k] < m && left[k] < m && !slices.Contains(asked.Paths, p) {
					c.errorf("%s drops %s, upstream's version lacks %s in %q, and nobody is asked:\n%s", command, n.sha, k, p, evidence(r))
				}
			}
		}
	}
}

// partly checks that folded carry i stays when the policy keeps one of its
// commits, and that a person is told of those that it omits.
func (c *checker) partly(r *report.Report, i int, k report.Carry) {
	c.t.Helper()
	cs := k.FoldedCommits()
	omits := slices.ContainsFunc(cs, report.Carry.Omitted)
	if !omits || !slices.ContainsFunc(cs, func(x report.Carry) bool { return !x.Omitted() }) {
		return
	}
	c.saw("folded merge that the policy omits in part")
	told := k.BaseTree == k.Tree || len(r.Results) == 0 ||
		slices.ContainsFunc(r.Results[i].Checks, func(x report.Check) bool { return x.Name == report.CheckFolded && x.Kind == "policy" && x.Open() })
	if k.Omitted() || !told {
		c.errorf("the policy omits a part of %s; it omits the carry: %v, and a finding says so: %v\n%s", k.SHA, k.Omitted(), told, evidence(r))
	}
}

// unnamed lists those of lost that no open finding shows: by its lines, or by
// the path of a file that has the text. The path is enough when the finding
// has no lines, only a carry in between has the text, or a carry deleted,
// added or moved the line itself. A path below that of the file will do, since
// a file and a directory of one name cannot both be there.
func (c *checker) unnamed(r *report.Report, lost []string) []string {
	c.t.Helper()
	// A generated file that is new upstream gets a note: Git does not pair it
	// with one that somebody wrote.
	_, moved := c.renamed(r.Plan.SourceOld, r.Inputs.Onto, c.h.onto.tree)
	open := slices.DeleteFunc(allChecks(r), func(k report.Check) bool {
		return !k.Open() && !(k.Advisory() && c.h.policy == generatedPolicy && strings.HasPrefix(k.Path, "gen/") && moved[k.Path] == "")
	})
	trees := []tree{readTree(c.t, c.dir, r.Plan.SourceOld), c.h.dest.tree, c.h.onto.tree, readTree(c.t, c.dir, r.Head)}
	var edits []string
	for _, k := range r.Plan.Carries {
		out := run(c.t, c.dir, nil, "diff-tree", "-p", "-U0", "--no-renames", "--text", k.BaseTree, k.Tree)
		edits = append(edits, slices.DeleteFunc(strings.Split(out, "\n"), func(l string) bool { return !strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "-") })...)
	}
	// A finding gives the hash of binary content in place of its lines.
	binary := map[string]string{}
	for _, n := range c.h.nodes {
		for _, f := range n.tree {
			if f.binary() {
				sum := sha256.Sum256([]byte(f.data))
				binary["binary content "+hex.EncodeToString(sum[:8])] = f.data
			}
		}
	}
	return slices.DeleteFunc(lost, func(loss string) bool {
		k := tokenRE.FindString(strings.TrimPrefix(loss, "  the final tree has "))
		pathIsEnough := !slices.ContainsFunc(trees[:3], func(t tree) bool { return tokens(t)[k]+tokens(t)[k+" with CRLF"] > 0 }) ||
			slices.ContainsFunc(edits, func(l string) bool { return strings.Contains(l, k) })
		return !strings.HasPrefix(loss, "  the final tree has T") || slices.ContainsFunc(open, func(f report.Check) bool {
			lines := len(f.Lines) > 0 && f.Name != "empty-replay"
			return lines && slices.ContainsFunc(f.Lines, func(l string) bool { return strings.Contains(l, k) || strings.Contains(binary[l], k) }) ||
				slices.ContainsFunc(slices.Concat(f.Paths, f.Lines, []string{f.Path}), func(p string) bool {
					return slices.ContainsFunc(trees, func(t tree) bool {
						for q := p; q != "" && q != "." && q != "/"; q = path.Dir(q) {
							if strings.Contains(t[q].data, k) {
								return !lines || pathIsEnough
							}
						}
						return false
					})
				})
		})
	})
}

// excused reports whether every open finding of a clean sync is one that
// belongs there: Git kept a file the fork removed, kept what both sides made
// of a line or repeated one, a revert took out what upstream has, regenerate
// wrote upstream's version of a file that the fork patched where it was
// before, or the history has a shape that a finding on the plan is for.
func (c *checker) excused(r *report.Report) bool {
	c.t.Helper()
	_, upstream := c.renamed(r.Plan.SourceOld, r.Inputs.Onto, c.h.onto.tree)
	dest, fork := c.h.dest.tree, map[string]bool{}
	_, by := c.renamed(r.Plan.SourceOld, r.Inputs.DestTip, dest)
	for _, from := range by {
		fork[from] = true
	}
	// stays: upstream renamed the file, and the fork emptied it before it
	// renamed or deleted it. Git does not follow an empty file.
	stays := func(k report.Check) bool {
		from, ok := upstream[k.Path]
		_, has := dest[from]
		return ok && !has && !fork[from] && k.Kind == "lost-kind" && k.Name == "intent-preserved"
	}
	// reverted: under that name the final tree has fewer of the line than
	// upstream put there, more than upstream left, or the file that upstream
	// changed as a whole. The fork's text may still have copies elsewhere.
	base, up, final := readTree(c.t, c.dir, r.Plan.SourceOld), c.h.onto.tree, readTree(c.t, c.dir, r.Head)
	n := func(t tree, p, l string) int {
		f := t[p]
		if f.mode == modeSub {
			return occurs([]string{"commit " + f.data}, l)
		}
		if f.binary() {
			sum := sha256.Sum256([]byte(f.data))
			return occurs([]string{"binary content " + hex.EncodeToString(sum[:8])}, l)
		}
		return occurs(strings.Split(f.data, "\n"), l)
	}
	all := func(k report.Check, ok func(l string) bool) bool {
		return len(k.Lines) > 0 && !slices.ContainsFunc(k.Lines, func(l string) bool { return !ok(l) })
	}
	reverted := func(k report.Check) bool {
		p := k.Path
		switch {
		case k.Name != "upstream-preserved":
			return false
		case k.Kind == "lost":
			return all(k, func(l string) bool { return n(up, p, l) > max(n(base, p, l), n(final, p, l)) })
		case k.Kind == "resurrected":
			return all(k, func(l string) bool { return n(up, p, l) < min(n(base, p, l), n(final, p, l)) })
		}
		return k.Kind == "lost-kind" && up[p].mode != base[p].mode && final[p].mode != up[p].mode && dest[p].mode == base[p].mode
	}
	// both: Git's union driver kept what each side made of the same lines. So
	// the line that the fork replaced stays as upstream has it, and marker
	// text of one side can land within the other's. A carry that only
	// deletes such lines replays to nothing.
	both := func(k report.Check) bool {
		stands := func(l string) bool { return n(up, k.Path, l) >= n(final, k.Path, l) }
		if k.Name == "no-new-markers" {
			return c.h.shapes["marker-text-in-a-conflict"] > 0 && c.union(k.Path)
		}
		if k.Name == "empty-replay" {
			return k.Kind == "union" && all(k, func(l string) bool { return l[0] == '-' && stands(l[1:]) })
		}
		return k.Kind == "lost-deletion" && c.union(k.Path) && all(k, stands)
	}
	// repeated: Git's union driver wrote the line more often than both sides
	// together have it.
	repeated := func(k report.Check) bool {
		return k.Kind == "repeated" && c.union(k.Path) && all(k, func(l string) bool {
			_, hi := span(n(base, k.Path, l), n(dest, k.Path, l), n(up, k.Path, l))
			return n(final, k.Path, l) > hi
		})
	}
	// undid: carries made for something else can undo each other too.
	undid := func(k report.Check) bool {
		return dest[k.Path] == base[k.Path] || k.Kind == "lost-kind" && dest[k.Path].mode == base[k.Path].mode
	}
	rebuilt := func(k report.Check) bool {
		return k.Name == "intent-preserved" && strings.HasPrefix(k.Path, "gen/") && final[k.Path] == up[k.Path]
	}
	shaped := func(names ...string) bool {
		return slices.ContainsFunc(names, func(s string) bool { return c.h.shapes[s] > 0 })
	}
	// takenBack: the fork and the last upstream it merged have the change of
	// the commit that k names first, and upstream has worked on a file of it
	// since. Git's merge then takes upstream's version.
	takenBack := func(k report.Check) bool {
		if k.Name != report.CheckForkChange || !r.Plan.Merge() {
			return false
		}
		sha, _, _ := strings.Cut(k.Evidence, " ")
		files := run(c.t, c.dir, nil, "diff-tree", "-r", "--no-commit-id", "--name-only", "-z", sha)
		return slices.ContainsFunc(strings.Split(files, "\x00"), func(p string) bool {
			return p != "" && dest[p] == base[p] && up[p] != base[p] && final[p] == up[p]
		})
	}
	flagged := func(k report.Check) bool {
		if k.Name == report.CheckCarryOrigin && k.Kind == "upstream-merge" || // See taken.
			k.Name == report.CheckForkChange && (k.Kind == "restored" || k.Kind == report.ForkChangeMergedItself || shaped("crossed-merge-reverted")) || // See reviewed and crossed.
			k.Name == report.CheckForkChange && shaped("merge-replaces-nothing", "release-line", "force-moved-upstream") ||
			// A squashed sync is a commit of the fork, and upstream can take
			// back what it brought.
			k.Name == report.CheckForkChange && r.Plan.Merge() && shaped("squashed-sync") ||
			k.Name == report.CheckCarryOrigin && shaped("squashed-sync", "rebased-sync", "reverted-sync") {
			return false
		}
		if (c.h.shapes["reverted-carry"] > 0 || undid(k)) && reverted(k) || c.h.shapes["moved-to-generated"] > 0 && rebuilt(k) {
			return false
		}
		return k.Open() && !stays(k) && !both(k) && !repeated(k) && !takenBack(k)
	}
	for _, res := range r.Results {
		if slices.ContainsFunc(res.Checks, flagged) {
			return false
		}
	}
	return !slices.ContainsFunc(r.FinalChecks, flagged)
}

// repeats lists the lines that Git's union driver put into a file more often
// than both sides together have them and that no open finding names.
func (c *checker) repeats(r *report.Report) []string {
	c.t.Helper()
	b, d, o, f := readTree(c.t, c.dir, r.Plan.SourceOld), c.h.dest.tree, c.h.onto.tree, readTree(c.t, c.dir, r.Head)
	checks := allChecks(r)
	var out []string
	for _, p := range f.paths(file.text) {
		if !c.union(p) {
			continue
		}
		n := func(t tree) map[string]int { return tokens(tree{p: t[p]}) }
		nb, nd, no := n(b), n(d), n(o)
		for k, nf := range n(f) {
			_, hi := span(nb[k], nd[k], no[k])
			if hi == 0 || nf <= hi || slices.ContainsFunc(checks, func(q report.Check) bool {
				return q.Open() && q.Path == p && slices.ContainsFunc(q.Lines, func(l string) bool { return strings.Contains(l, k) })
			}) {
				continue
			}
			out = append(out, fmt.Sprintf("  %q has %s %d times: old upstream %d, destination %d, new upstream %d", p, k, nf, nb[k], nd[k], no[k]))
		}
	}
	slices.Sort(out)
	return out
}

// union reports whether the fork's attributes merge path with Git's union
// driver.
func (c *checker) union(path string) bool {
	c.t.Helper()
	out := run(c.t, c.dir, nil, "--attr-source=refs/heads/main", "check-attr", "-z", "merge", "--", path)
	return strings.HasSuffix(out, "\x00merge\x00union\x00")
}

// losses lists what the final tree misses, or has again, that a person
// must hear of.
func (c *checker) losses(r *report.Report) []string {
	c.t.Helper()
	if r.Plan.Merge() {
		return c.differences(r, r.Plan.SourceOld, nil)
	}
	var steps [][2]tree
	for _, k := range r.Plan.Carries {
		steps = append(steps, [2]tree{readTree(c.t, c.dir, k.BaseTree), readTree(c.t, c.dir, k.Tree)})
	}
	return c.differences(r, r.Plan.SourceOld, steps)
}

// differences compares the final tree with commit base, the old upstream,
// the destination and the new upstream, and lists what one side changed and
// the result does not have, or has again. See missing for steps.
func (c *checker) differences(r *report.Report, base string, steps [][2]tree) []string {
	c.t.Helper()
	b, d := readTree(c.t, c.dir, base), c.landedFixes(r)
	o, f := c.h.onto.tree, readTree(c.t, c.dir, r.Head)
	up, _ := c.renamed(base, r.Inputs.Onto, o)
	down, _ := c.renamed(base, r.Inputs.DestTip, d)
	fresh := tokens(up)
	for k, n := range tokens(down) {
		fresh[k] = max(fresh[k], n)
	}
	return missing(b, d, o, f, fresh, steps)
}

// landedFixes is the destination's tree without the last changes of the
// fixes that r omits. Upstream may have merged them with a difference, and
// its version is the one to keep.
func (c *checker) landedFixes(r *report.Report) tree {
	d := maps.Clone(c.h.dest.tree)
	for _, n := range c.h.fixes {
		if !omits(r, n) {
			continue
		}
		was, is := n.parents[0].tree, n.tree
		// Without a merge that settled it, the other side's version is there.
		for _, k := range r.Plan.Carries {
			if k.Kind == report.KindFolded && slices.ContainsFunc(k.FoldedCommits(), func(x report.Carry) bool { return x.SHA == n.sha }) {
				was, is = readTree(c.t, c.dir, k.BaseTree), readTree(c.t, c.dir, k.Tree)
			}
		}
		for p := range union(was, is) {
			if f, ok := was[p]; was[p] == is[p] || d[p] != is[p] {
				continue
			} else if ok {
				d[p] = f
			} else {
				delete(d, p)
			}
		}
	}
	return d
}

// omits reports whether r drops n, alone or folded into a carry.
func omits(r *report.Report, n *node) bool {
	for i, x := range r.Results {
		if x.Outcome == report.Dropped && (x.Carry.SHA == n.sha || i < len(r.Plan.Carries) &&
			slices.ContainsFunc(r.Plan.Carries[i].FoldedCommits(), func(k report.Carry) bool { return k.SHA == n.sha })) {
			return true
		}
	}
	return false
}

// allChecks are those of every carry and of the final tree.
func allChecks(r *report.Report) []report.Check {
	cs := slices.Clone(r.FinalChecks)
	for _, res := range r.Results {
		cs = append(cs, res.Checks...)
	}
	return cs
}

// union has the paths of both trees.
func union(a, b tree) map[string]bool {
	out := map[string]bool{}
	for _, t := range []tree{a, b} {
		for p := range t {
			out[p] = true
		}
	}
	return out
}

// renamed splits the files that commit b, whose tree is t, has and a lacks:
// new ones, and by their new path the old paths of those Git finds renamed.
// A copy of a renamed file is in neither.
func (c *checker) renamed(a, b string, t tree) (tree, map[string]string) {
	c.t.Helper()
	files, pairs, from := tree{}, map[file]bool{}, map[string]string{}
	out := strings.Split(run(c.t, c.dir, nil, "diff-tree", "-r", "-z", "-M", "-l0", "--no-rename-empty", "--diff-filter=AR", "--name-status", a, b), "\x00")
	for i := 0; i+1 < len(out); i += 2 {
		if out[i] == "A" {
			files[out[i+1]] = t[out[i+1]]
			continue
		}
		i++
		pairs[t[out[i+1]]], from[out[i+1]] = true, out[i]
	}
	maps.DeleteFunc(files, func(_ string, f file) bool { return pairs[f] })
	return files, from
}

// missing does the comparison. A carry may rewrite what upstream took from
// an earlier one, which the destination no longer shows, so with steps,
// the trees before and after each carry, the result may also be as the
// destination has it where a carry changed that and the destination has
// something of its own there (see beside). Where it has nothing, the
// carries undid each other, and upstream's text is lost. fresh counts the tokens in
// new files that Git does not pair with a removed one. One side may have
// moved text there that the other deleted, but nothing tells such a file
// from an unrelated one.
func missing(b, d, o, f tree, fresh map[string]int, steps [][2]tree) []string {
	lowered, raised := map[string]bool{}, map[string]bool{}
	for _, s := range steps {
		was, is := tokens(s[0]), tokens(s[1])
		for k := range was {
			lowered[k] = lowered[k] || is[k] < was[k]
		}
		for k := range is {
			raised[k] = raised[k] || is[k] > was[k]
		}
	}
	added, stayed := tree{}, tree{}
	for p, of := range o {
		if bf, ok := b[p]; ok {
			stayed[p] = bf
		} else {
			added[p] = of
		}
	}
	copied, kept := tokens(added), tokens(stayed)
	// When both sides rename a file, a resolution may keep both names, and
	// a later carry then edits only the fork's.
	twice := tree{}
	for p, ff := range f {
		if _, ok := d[p]; !ok && added[p].mode != "" && renames(b, d) && renames(b, o) {
			twice[p] = ff
		}
	}
	spare := tokens(twice)
	var lost []string
	nb, nd, no, nf := tokens(b), tokens(d), tokens(o), tokens(f)
	all := maps.Clone(nb)
	for _, m := range []map[string]int{nd, no, nf} {
		maps.Copy(all, m)
	}
	for _, k := range slices.Sorted(maps.Keys(all)) {
		lo, hi := span(nb[k], nd[k], no[k])
		if lowered[k] && nf[k] < lo && (beside(k, o, f, nb, nd) || relinked(k, b, d, o, f)) {
			lo = min(lo, nd[k])
		}
		if raised[k] && nf[k] > hi && (beside(k, f, o, nb, nd) || putBack(k, b, d, f)) {
			hi = max(hi, nd[k])
		}
		// Upstream may copy text to a new file and then cut it from the
		// old one: the copy stands, whatever the fork did to the original.
		if kept[k] > 0 {
			hi = max(hi, copied[k])
		}
		hi = max(hi, fresh[k])
		// More copies than either side has are no loss: Git keeps both
		// files when each side rewrote and renamed one.
		if (nf[k] < lo || nf[k] > 0 && hi == 0 && (nb[k] > 0 || nf[k] > spare[k])) && !inPlace(k, b, d, o, f) {
			lost = append(lost, fmt.Sprintf("  the final tree has %s %d times: old upstream %d, destination %d, new upstream %d", k, nf[k], nb[k], nd[k], no[k]))
		}
	}
	if renames(b, d) || renames(b, o) {
		return lost
	}
	paths := map[string]bool{}
	for _, t := range []tree{b, d, o, f} {
		for p := range t {
			paths[p] = true
		}
	}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		eb, ed, eo, ef := b[p], d[p], o[p], f[p]
		if len(steps) > 0 && ed == eb && ef == ed && plain(ef) == plain(eo) {
			continue // The checks do not count blank lines.
		}
		switch {
		case ed == eb && ef != eo:
			lost = append(lost, fmt.Sprintf("  only upstream changed %q: %s to %s, and the final tree has %s", p, brief(eb), brief(eo), brief(ef)))
		case eo == eb && ef != ed:
			lost = append(lost, fmt.Sprintf("  only the fork changed %q: %s to %s, and the final tree has %s", p, brief(eb), brief(ed), brief(ef)))
		case ed == eo && ef != ed:
			lost = append(lost, fmt.Sprintf("  both sides made %q %s, and the final tree has %s", p, brief(ed), brief(ef)))
		}
	}
	return lost
}

// span is how often the result may hold a token that the old upstream, the
// destination and the new upstream hold this often.
func span(b, d, o int) (lo, hi int) {
	switch both := max(0, d+o-b); {
	case d == b:
		return o, o
	case o == b:
		return d, d
	default:
		return min(d, o, both), max(d, o, both)
	}
}

// inPlace reports whether every path has token k as often as the changes to
// that path allow. A copy one side made and a deletion on the other can
// cancel out in the whole tree.
func inPlace(k string, b, d, o, f tree) bool {
	paths := map[string]bool{}
	for _, t := range []tree{b, d, o, f} {
		for p := range t {
			paths[p] = true
		}
	}
	for p := range paths {
		n := func(t tree) int { return tokens(tree{p: t[p]})[k] }
		lo, hi := span(n(b), n(d), n(o))
		if n(f) < lo || n(f) > hi {
			return false
		}
	}
	return true
}

// beside reports whether the fork's own text is where token k is in the
// trees of have and not in those of lack: within or next to the lines
// around k that lack does not have, or in what lack has in their place. A
// submodule's commit has another one in its place. nb and nd count the
// tokens of the old upstream and the destination.
func beside(k string, have, lack tree, nb, nd map[string]int) bool {
	// However a line ends, its text is whose it is.
	n := func(count map[string]int, t string) int { return count[t] + count[t+" with CRLF"] }
	own := func(l string) bool {
		return slices.ContainsFunc(tokenRE.FindAllString(l, -1), func(t string) bool { return n(nd, t) != n(nb, t) })
	}
	if sha, ok := strings.CutPrefix(k, "commit "); ok {
		for p, f := range have {
			if own := "commit " + lack[p].data; f.mode == modeSub && f.data == sha && lack[p].mode == modeSub && nd[own] != nb[own] {
				return true
			}
		}
		return false
	}
	name, _, _ := strings.Cut(k, " with CRLF")
	other := tokens(lack)
	in := func(l string, count map[string]int) bool {
		return slices.ContainsFunc(tokenRE.FindAllString(l, -1), func(t string) bool { return n(count, t) > 0 })
	}
	for p, f := range have {
		ls := strings.Split(f.data, "\n")
		i := slices.IndexFunc(ls, func(l string) bool { return strings.Contains(l, name) })
		if i < 0 {
			continue
		}
		lo, hi := i, i
		for lo > 0 && !in(ls[lo], other) {
			lo--
		}
		for hi < len(ls)-1 && !in(ls[hi], other) {
			hi++
		}
		if slices.ContainsFunc(ls[lo:hi+1], own) {
			return true
		}
		// What the other version has between the same two lines.
		os := strings.Split(lack[p].data, "\n")
		from, to := slices.Index(os, ls[lo]), slices.Index(os, ls[hi])
		if from < 0 {
			from = 0
		}
		if to < from {
			to = len(os) - 1
		}
		if slices.ContainsFunc(os[from:to+1], own) {
			return true
		}
	}
	return false
}

// relinked reports whether k is the target that upstream gave a symlink,
// and the final tree has the fork's own in its place. That can be a target
// without a token, such as another file's name.
func relinked(k string, b, d, o, f tree) bool {
	for p, x := range o {
		if x.mode == modeLink && strings.Contains(x.data, k) && f[p].mode == modeLink && f[p] == d[p] && d[p] != b[p] {
			return true
		}
	}
	return false
}

// putBack reports whether token k stands in a file of the fork's that the
// old upstream does not have. When a carry adds such a file, its text is
// the fork's, wherever else that text was before.
func putBack(k string, b, d, f tree) bool {
	return slices.ContainsFunc(f.paths(func(e file) bool { return tokens(tree{"": e})[k] > 0 }), func(p string) bool {
		_, ok := b[p]
		return !ok && d[p] == f[p]
	})
}

// plain is f without the blank lines and the final newline.
func plain(f file) file {
	if !f.text() {
		return f
	}
	ls := slices.DeleteFunc(strings.Split(f.data, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	return file{f.mode, strings.Join(ls, "\n")}
}

func brief(f file) string {
	if f.mode == "" {
		return "nothing"
	}
	return fmt.Sprintf("%s %x %.40q", f.mode, sha256.Sum256([]byte(f.data)), f.data)
}

// renames reports whether a change from a to b could hold a rename: it
// removes a path and adds one.
func renames(a, b tree) bool {
	return len(a.paths(func(file) bool { return true })) > 0 && lacks(a, b) && lacks(b, a)
}

func lacks(a, b tree) bool {
	for p := range a {
		if _, ok := b[p]; !ok {
			return true
		}
	}
	return false
}

// tokens counts every token in a tree's blobs and every submodule commit.
// A token on a line that ends in CRLF counts apart: whoever converted a
// file changed each line of it. The last line may lack its newline.
func tokens(t tree) map[string]int {
	m := map[string]int{}
	for _, f := range t {
		if f.mode == modeSub {
			m["commit "+f.data]++
			continue
		}
		for l := range strings.Lines(f.data) {
			for _, k := range tokenRE.FindAllString(l, -1) {
				if strings.HasSuffix(strings.TrimSuffix(l, "\n"), "\r") {
					k += " with CRLF"
				}
				m[k]++
			}
		}
	}
	return m
}

// independent repeats the sync with cherry-pick, or merge under
// strategy: merge, in a scratch clone and compares every tree. The merge
// starts from upstream, as rebasebot's does: Git may write the sides of a
// clean merge in another order from the other side.
func (c *checker) independent(r *report.Report) {
	c.t.Helper()
	for _, res := range r.Results {
		if len(res.Rules) > 0 {
			return
		}
	}
	for _, k := range r.Plan.Carries {
		if k.Kind == report.KindRecovered || k.Kind == report.KindFolded {
			return
		}
	}
	clone := filepath.Join(c.t.TempDir(), "clone")
	run(c.t, c.dir, nil, "clone", "-q", "--shared", "--no-checkout", c.dir, clone)
	attrs := "--attr-source=" + r.Inputs.DestTip
	step := func(args ...string) bool {
		_, err := try(clone, nil, append([]string{attrs, "-c", "advice.mergeConflict=false"}, args...)...)
		return err == nil
	}
	// Attributes that convert line endings make a fresh checkout look
	// edited, and Git then refuses to start.
	refused := func(ok bool) bool {
		return !ok && run(c.t, clone, nil, "ls-files", "-u") == ""
	}
	if r.Plan.Merge() {
		bases := strings.Fields(run(c.t, c.dir, nil, "merge-base", "--all", r.Inputs.DestTip, r.Inputs.Onto))
		if len(bases) > 1 {
			c.saw("merge with several bases")
			return
		}
		run(c.t, clone, nil, "checkout", "-q", "-f", "--detach", r.Inputs.Onto)
		ok := step("merge", "-q", "--no-ff", "--no-edit", r.Inputs.DestTip)
		if !refused(ok) {
			c.sameAs("git merge", clone, ok, r.Results[0])
		}
		return
	}
	run(c.t, clone, nil, "checkout", "-q", "-f", "--detach", r.Inputs.Onto)
	for _, res := range r.Results {
		if res.Outcome == report.Dropped {
			continue
		}
		sha := res.Carry.SHA
		ok := step("cherry-pick", "--allow-empty", "--allow-empty-message", "--keep-redundant-commits", sha)
		if refused(ok) {
			c.saw("cherry-pick could not start")
			return
		}
		if !c.sameAs("git cherry-pick "+sha[:7], clone, ok, res) || !ok {
			return
		}
	}
	c.saw("cherry-picks agree")
}

func (c *checker) sameAs(what, clone string, ok bool, res report.Result) bool {
	c.t.Helper()
	if ok != (res.Outcome != report.Pending) {
		c.errorf("%s succeeds: %t, but the replay of %q is %s", what, ok, res.Carry.Subject, res.Outcome)
		return false
	}
	if !ok {
		return true
	}
	got := strings.TrimSpace(run(c.t, clone, nil, "rev-parse", "HEAD^{tree}"))
	if got != res.FinalTree {
		c.errorf("%s gives tree %s, the replay of %q has %s:\n%s", what, got, res.Carry.Subject, res.FinalTree,
			run(c.t, clone, nil, "diff-tree", "-r", res.FinalTree, got))
		return false
	}
	return true
}

// otherSettings are configuration a maintainer may have, none of which
// may change a result.
const otherSettings = `[merge]
	renames = false
	directoryRenames = true
	conflictStyle = merge
	renormalize = true
	renameLimit = 1
[diff]
	renames = copies
	algorithm = patience
	noprefix = true
	external = false
	ignoreSubmodules = all
[core]
	autocrlf = true
	quotePath = false
	ignoreCase = true
	abbrev = 5
[log]
	showSignature = true
	date = relative
[i18n]
	commitEncoding = ISO-8859-1
	logOutputEncoding = ISO-8859-1
[status]
	showUntrackedFiles = no
[commit]
	gpgSign = false
[color]
	ui = always
[submodule]
	recurse = true
[merge "ours"]
	driver = true
[merge "nosuch"]
	driver = false
[merge "binary"]
	driver = true
`

// shallow syncs a clone that holds only the newest commits. It plans the
// carries of the full one, or says that it is shallow.
func (c *checker) shallow(root string, r *report.Report) {
	c.t.Helper()
	other := &checker{t: c.t, h: c.h, rng: c.rng, events: c.events, dir: filepath.Join(root, "shallow")}
	depth := 1 + c.rng.IntN(8)
	run(c.t, root, nil, "clone", "-q", "--no-single-branch", "--depth", strconv.Itoa(depth), "file://"+c.dir, other.dir)
	run(c.t, other.dir, nil, "branch", "-q", "upstream", "origin/upstream")
	got, err := other.guard("a sync in a shallow clone", func() (*report.Report, error) {
		return engine.Sync(other.dir, "upstream", "sync", engine.SyncOptions{})
	})
	if err != nil {
		if !strings.Contains(err.Error(), "this clone is shallow") {
			c.errorf("a sync at depth %d failed: %v", depth, err)
		}
		c.saw("shallow clone refused")
		return
	}
	c.saw("shallow clone synced")
	carries := func(r *report.Report) (out []string) {
		for _, k := range r.Plan.Carries {
			out = append(out, k.SHA+" "+string(k.Kind))
		}
		return out
	}
	if a, b := carries(r), carries(got); !slices.Equal(a, b) || r.FinalTree != got.FinalTree {
		c.errorf("a sync at depth %d plans %v and gives %s, the full one %v and %s", depth, b, got.FinalTree, a, r.FinalTree)
	}
}

// repeated syncs the same history in another repository, whose Git
// settings differ, and again in this one.
func (c *checker) repeated(root string, r *report.Report) {
	c.t.Helper()
	other := &checker{t: c.t, h: c.h, rng: c.rng, events: c.events, dir: filepath.Join(root, "other")}
	mkdir(c.t, other.dir)
	c.h.write(c.t, other.dir)
	cfg, err := os.OpenFile(filepath.Join(other.dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err == nil {
		_, err = cfg.WriteString(otherSettings)
		err = errors.Join(err, cfg.Close())
	}
	if err != nil {
		c.t.Fatal(err)
	}
	for name, k := range map[string]*checker{"a sync with other Git settings": other, "a second sync": c} {
		again, err := k.guard(name, func() (*report.Report, error) {
			return engine.Sync(k.dir, "upstream", "sync", engine.SyncOptions{})
		})
		if err != nil {
			c.errorf("%s failed: %v", name, err)
			continue
		}
		c.agree(name, r, again)
	}
}

// agree checks that two reports of the same sync have the same commits,
// verdict and flag IDs.
func (c *checker) agree(name string, r, again *report.Report) {
	c.t.Helper()
	if r.Head != again.Head || r.FinalTree != again.FinalTree || r.Outcome != again.Outcome {
		c.errorf("%s gives %s %s %s, the sync gave %s %s %s", name, again.Outcome, again.Head, again.FinalTree, r.Outcome, r.Head, r.FinalTree)
	}
	if a, b := flags(r), flags(again); !slices.Equal(a, b) {
		c.errorf("%s has other findings:\n%s\nthe sync had:\n%s", name, strings.Join(b, "\n"), strings.Join(a, "\n"))
	}
}

func (c *checker) verified(r *report.Report) {
	c.t.Helper()
	v, err := c.guard("verify", func() (*report.Report, error) { return engine.Verify(c.dir, "", false) })
	if err != nil {
		c.errorf("verify failed: %v", err)
		return
	}
	c.agree("verify", r, v)
}

// audited lands the result and audits it.
func (c *checker) audited(r *report.Report) {
	c.t.Helper()
	if r.Outcome == report.NeedsResolver {
		return
	}
	a, err := c.guard("audit", func() (*report.Report, error) {
		return engine.Audit(c.dir, engine.PastOptions{Sync: r.SyncMerge, Landed: r.Head, Onto: "upstream"})
	})
	if err != nil {
		c.errorf("audit failed: %v", err)
		return
	}
	c.outcome("audit", a)
	// An audit runs no repository command, so what regenerate committed
	// stays unverified there.
	regenerated := r.Outcome == report.Ready && a.Outcome == report.VerificationFailed && slices.ContainsFunc(a.Results, func(res report.Result) bool {
		return res.Carry.Subject == "rebasebot: regenerate"
	})
	for _, res := range a.Results {
		for _, k := range res.Checks {
			regenerated = regenerated && (!k.Open() || res.Carry.Subject == "rebasebot: regenerate" && k.Name == report.CheckInventory)
		}
	}
	for _, k := range a.FinalChecks {
		regenerated = regenerated && !k.Open()
	}
	// What a merge changed itself asks for a review before the landing.
	reviewed := a.Outcome == report.Ready && r.Outcome == report.VerificationFailed
	for _, k := range allChecks(r) {
		reviewed = reviewed && (!k.Open() || k.Name == "recovered-merge" || k.Name == report.CheckFolded && k.Kind != "given-up")
	}
	if a.Outcome != r.Outcome && !regenerated && !reviewed {
		c.errorf("audit is %s, the sync was %s\n--- audit\n%s--- sync\n%s", a.Outcome, r.Outcome, evidence(a), evidence(r))
	}
}

// resolved settles conflicts, or edits a clean carry, through repair
// worktrees with a careless hand, and checks that a ready verdict still
// means nothing is missing.
func (c *checker) resolved(r *report.Report) {
	c.t.Helper()
	var kept []string // A policy's drops have nothing to edit.
	for _, res := range r.Results {
		if res.Outcome != report.Dropped {
			kept = append(kept, res.Carry.SHA)
		}
	}
	if r.Plan.Merge() && r.Outcome != report.NeedsResolver || len(kept) == 0 {
		return
	}
	for range 8 {
		carry := ""
		if r.Outcome != report.NeedsResolver {
			carry = kept[c.rng.IntN(len(kept))]
		}
		n, err := c.guard("next", func() (*report.Report, error) { return engine.Next(c.dir, "", carry, false, "next") })
		if err != nil {
			c.errorf("next failed: %v", err)
			return
		}
		if n.Repair == nil {
			c.errorf("next opened no repair")
			return
		}
		planted := c.edit(n.Repair, r.Plan)
		k, err := c.guard("continue", func() (*report.Report, error) { return engine.Continue(c.dir, "", true) })
		if err != nil {
			if !known(err) {
				c.errorf("continue failed: %v", err)
			}
			return
		}
		c.outcome("continue", k)
		c.sound("continue", k)
		c.named(planted, k)
		if c.t.Failed() {
			return
		}
		r = k
		if r.Outcome != report.NeedsResolver {
			break
		}
		if r.Repair != nil {
			// The carry still has findings: a second attempt starts over.
			if _, err := c.guard("next --reset", func() (*report.Report, error) { return engine.Next(c.dir, "", "", true, "next") }); err != nil {
				c.errorf("next --reset failed: %v", err)
				return
			}
		}
	}
	c.verified(r)
}

// dropped drops one carry of several. Where a kept one changed the same
// lines, the check has to say so.
func (c *checker) dropped(r *report.Report) {
	c.t.Helper()
	if r.Plan.Merge() || len(r.Results) < 2 || c.t.Failed() {
		return
	}
	carry := r.Results[c.rng.IntN(len(r.Results))].Carry.SHA
	d, err := c.guard("drop", func() (*report.Report, error) {
		return engine.Drop(c.dir, "", carry, "no longer needed", false, false)
	})
	if err != nil {
		// A resolution that could not be saved is still open.
		if !strings.Contains(err.Error(), "has unsaved edits") && !known(err) {
			c.errorf("drop failed: %v", err)
		}
		return
	}
	c.outcome("drop", d)
	if slices.ContainsFunc(d.FinalChecks, func(k report.Check) bool { return k.Kind == "overlap" && k.Open() }) {
		c.saw("a kept carry overlaps a dropped one")
	}
	c.shown("drop", d)
}

// edit settles every conflicted path in a repair worktree by picking a
// side, and sometimes leaves a conflict in or damages one more path. It
// returns what unsettled or miscount planted.
func (c *checker) edit(rep *report.Repair, plan report.Plan) *plant {
	c.t.Helper()
	wt := rep.Worktree
	stages := map[string][4]file{}
	for _, rec := range strings.Split(run(c.t, wt, nil, "ls-files", "-u", "-z"), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		s := stages[p]
		s[f[2][0]-'0'] = file{f[0], f[1]}
		stages[p] = s
	}
	var info strings.Builder
	set := func(p string, f file) {
		fmt.Fprintf(&info, "0 %040d\t%s\x00", 0, p)
		if f.mode != "" {
			fmt.Fprintf(&info, "%s %s\t%s\x00", f.mode, f.data, p)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(stages)) {
		s := stages[p]
		pick := s[1+c.rng.IntN(3)]
		if c.rng.IntN(4) > 0 {
			pick = s[2+c.rng.IntN(2)]
		}
		if c.rng.IntN(3) == 0 && s[1].mode != modeSub && file(s[2]).regular() && file(s[3]).regular() {
			pick = file{s[2].mode, c.bothSides(s)}
		}
		set(p, pick)
	}
	planted := c.unsettled(rep, stages, set)
	if planted == nil && (len(stages["clash.txt"][2].mode) > 0 || c.rng.IntN(2) == 0) {
		planted = c.miscount(rep, plan, stages, set)
	}
	if planted == nil && (len(stages) == 0 || c.rng.IntN(4) == 0) {
		c.damage(wt, stages, set)
	}
	if info.Len() == 0 {
		return nil
	}
	if _, err := try(wt, []byte(info.String()), "update-index", "--add", "--replace", "-z", "--index-info"); err != nil {
		// Two sides of a file and directory conflict cannot both stay.
		c.saw("resolution impossible in the index")
		return nil
	}
	tree := strings.TrimSpace(run(c.t, wt, nil, "write-tree"))
	run(c.t, wt, nil, "read-tree", "--reset", "-u", tree)
	return planted
}

// unsettled leaves Git's conflict in a file, under labels that read like
// those of the marker text that a fork keeps.
func (c *checker) unsettled(rep *report.Repair, conflicted map[string][4]file, set func(string, file)) *plant {
	c.t.Helper()
	for _, p := range slices.Sorted(maps.Keys(conflicted)) {
		s := conflicted[p]
		if s[1].mode == modeSub || !s[2].regular() || !s[3].regular() || c.leaves.IntN(6) > 0 {
			continue
		}
		style := []string{"-q", "--diff3"}[c.leaves.IntN(2)]
		blob, clean := c.merged(s, style, "-L", "HEAD", "-L", "base", "-L", "topic")
		if clean || blob == "" {
			continue
		}
		c.saw(fmt.Sprintf("planted: left a conflict in (marker text %t)", c.h.shapes["marker-text"] > 0))
		set(p, file{s[2].mode, blob})
		return &plant{what: "left a conflict in", carry: rep.Carry, path: p}
	}
	return nil
}

// plant is one line that a resolution got wrong. It is hard when the file
// has a copy of the line that could stand in for it.
type plant struct {
	what, carry, path, line string
	hard                    bool
}

// miscount changes how often a line stands in a file that Git merged and
// that at most one side had changed: it drops one of several copies, or
// puts back a line that the side deleted. Nothing excuses either. The
// lines hardest to place come first: a copy beside one that the side
// added, and a deleted line of which the file still has another, or that
// comes back in another place.
func (c *checker) miscount(rep *report.Repair, plan report.Plan, conflicted map[string][4]file, set func(string, file)) *plant {
	c.t.Helper()
	i := slices.IndexFunc(plan.Carries, func(k report.Carry) bool { return k.SHA == rep.Carry })
	if i < 0 {
		return nil
	}
	b, d := readTree(c.t, c.dir, plan.Carries[i].BaseTree), readTree(c.t, c.dir, plan.Carries[i].Tree)
	p := readTree(c.t, c.dir, rep.ParentTree)
	type change struct {
		plant
		data string
	}
	var all []change
	for _, name := range p.paths(file.text) {
		if _, bad := conflicted[name]; bad || b[name].data != d[name].data && b[name].data != p[name].data || !b[name].text() || !d[name].text() {
			continue
		}
		data := d[name].data
		if b[name].data == data {
			data = p[name].data
		}
		was, is := strings.SplitAfter(b[name].data, "\n"), strings.SplitAfter(data, "\n")
		for i, l := range is {
			if strings.TrimSpace(l) != "" && occurs(is, l) > 1 {
				all = append(all, change{plant{"dropped a copy of", rep.Carry, name, l, occurs(was, l) > 0 && occurs(is, l) > occurs(was, l)}, strings.Join(slices.Delete(slices.Clone(is), i, i+1), "")})
			}
		}
		// The block that changed, when none of its lines stayed.
		lo, hi := 0, 0
		for lo < min(len(was), len(is)) && was[lo] == is[lo] {
			lo++
		}
		for hi < min(len(was), len(is))-lo && was[len(was)-1-hi] == is[len(is)-1-hi] {
			hi++
		}
		gone, now := was[lo:len(was)-hi], is[lo:len(is)-hi]
		for _, l := range gone {
			if strings.TrimSpace(l) != "" && strings.HasSuffix(l, "\n") && !slices.ContainsFunc(now, func(n string) bool { return occurs(gone, n) > 0 }) {
				all = append(all, change{plant{"put back", rep.Carry, name, l, occurs(is, l) > 0}, strings.Join(slices.Insert(slices.Clone(is), lo, l), "")})
				if occurs(was, l) == 1 && occurs(is, l) == 0 {
					// What SplitAfter leaves last has no line ending.
					at := c.rng.IntN(len(is))
					all = append(all, change{plant{"put back elsewhere", rep.Carry, name, l, true}, strings.Join(slices.Insert(slices.Clone(is), at, l), "")})
				}
			}
		}
	}
	if len(all) == 0 {
		return nil
	}
	c.rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	m := all[0]
	if i := slices.IndexFunc(all, func(m change) bool { return m.hard }); i >= 0 {
		m = all[i]
	}
	c.saw(fmt.Sprintf("planted: %s a line (hard %t)", m.what, m.hard))
	set(m.path, file{p[m.path].mode, strings.TrimSpace(run(c.t, c.dir, []byte(m.data), "hash-object", "-w", "--stdin"))})
	return &m.plant
}

// occurs counts the lines equal to l, with or without a line ending.
func occurs(ls []string, l string) int {
	n := 0
	for _, o := range ls {
		if strings.TrimRight(o, "\r\n") == strings.TrimRight(l, "\r\n") {
			n++
		}
	}
	return n
}

// named checks that an open finding names a planted line, or says that the
// file differs from Git's clean merge or still has conflict markers. Only
// the last will do for a planted conflict. When the resolution also changed
// the file's line endings, as upstream's attributes can make Git do, any
// finding on the file will do.
func (c *checker) named(p *plant, r *report.Report) {
	c.t.Helper()
	if p == nil {
		return
	}
	line := strings.TrimRight(p.line, "\r\n")
	converted := strings.HasSuffix(p.line, "\r\n") && !strings.Contains(readTree(c.t, c.dir, r.Head)[p.path].data, "\r\n")
	names := func(k report.Check) bool {
		return k.Open() && k.Path == p.path && (k.Name == "no-new-markers" || p.line != "" && (converted || k.Kind == "differs-from-git" ||
			slices.ContainsFunc(k.Lines, func(l string) bool { return strings.TrimRight(l, "\r") == line })))
	}
	checks := slices.Clone(r.FinalChecks)
	for _, res := range r.Results {
		if res.Carry.SHA == p.carry {
			checks = append(checks, res.Checks...)
		}
	}
	if !slices.ContainsFunc(checks, names) {
		c.errorf("the resolution %s %q in %q, and no open finding names it:\n%s", p.what, line, p.path, evidence(r))
	}
}

// bothSides keeps both sides of a conflicted file and writes it as a blob.
func (c *checker) bothSides(s [4]file) string {
	c.t.Helper()
	if blob, _ := c.merged(s, "--union"); blob != "" {
		return blob
	}
	return s[2].data
}

// merged merges the sides of a conflicted file as Git does with args. It
// returns the blob it writes, or nothing if Git cannot merge such a file, and
// whether the merge is clean.
func (c *checker) merged(s [4]file, args ...string) (string, bool) {
	c.t.Helper()
	dir := c.t.TempDir()
	args = append([]string{"merge-file", "-p"}, args...)
	for _, i := range []int{2, 1, 3} {
		data := ""
		if s[i].mode != "" {
			data = run(c.t, c.dir, nil, "cat-file", "blob", s[i].data)
		}
		name := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
			c.t.Fatal(err)
		}
		args = append(args, name)
	}
	out, err := try(c.dir, nil, args...)
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() > 127) {
		return "", false
	}
	return strings.TrimSpace(run(c.t, c.dir, []byte(out), "hash-object", "-w", "--stdin")), err == nil
}

// damage plants a loss: it removes a path, drops one line, flips a mode or
// swaps an entry's type.
func (c *checker) damage(wt string, conflicted map[string][4]file, set func(string, file)) {
	c.t.Helper()
	var ps []string
	entries := map[string]file{}
	for _, rec := range strings.Split(run(c.t, wt, nil, "ls-files", "-s", "-z"), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if _, bad := conflicted[p]; !ok || bad {
			continue
		}
		f := strings.Fields(meta)
		entries[p] = file{f[0], f[1]}
		ps = append(ps, p)
	}
	if len(ps) == 0 {
		return
	}
	p := ps[c.rng.IntN(len(ps))]
	if _, ok := entries[c.h.hot]; ok && c.rng.IntN(2) == 0 {
		p = c.h.hot
	}
	f := entries[p]
	switch c.rng.IntN(4) {
	case 0:
		c.saw("planted: removed path")
		set(p, file{})
	case 1:
		if f.regular() {
			c.saw("planted: flipped mode")
			set(p, file{map[string]string{modeFile: modeExec, modeExec: modeFile}[f.mode], f.data})
		}
	case 2:
		if f.mode == modeLink || f.regular() && linkable(run(c.t, wt, nil, "cat-file", "blob", f.data)) {
			c.saw("planted: swapped type")
			set(p, file{map[string]string{modeFile: modeLink, modeExec: modeLink, modeLink: modeFile}[f.mode], f.data})
		}
	default:
		if !f.regular() {
			return
		}
		ls := strings.SplitAfter(run(c.t, wt, nil, "cat-file", "blob", f.data), "\n")
		i := c.rng.IntN(len(ls))
		c.saw("planted: dropped line")
		data := strings.Join(slices.Delete(ls, i, i+1), "")
		set(p, file{f.mode, strings.TrimSpace(run(c.t, wt, []byte(data), "hash-object", "-w", "--stdin"))})
	}
}

// linkable reports whether a file system takes data as a link's target.
func linkable(data string) bool {
	return data != "" && len(data) < 200 && !strings.Contains(data, "\x00")
}
