package engine_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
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
//   - a second repository with other Git settings gives the same commits
//     and flag IDs, verify agrees with the sync, and audit agrees with
//     both once the result landed.
func checkHistory(t *testing.T, seed uint64, tally *tally) {
	h := generate(seed)
	c := &checker{t: t, h: h, rng: rand.New(rand.NewPCG(seed, 2)), events: map[string]int{}}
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
	if r.Head == "" {
		return
	}
	c.sound("sync", r)
	c.independent(r)
	c.repeated(root, r)
	c.verified(r)
	c.audited(r)
	c.resolved(r)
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
		if res.Outcome != report.Clean && res.Outcome != report.Empty || r.Plan.Carries[i].Kind == report.KindRecovered {
			return false
		}
	}
	return true
}

// sound checks a verdict against what each side changed. A ready result
// may miss nothing. A clean one may raise nothing, unless Git's own merge
// lost something: when one side renames a file to a name the other side
// added, it may keep either file.
func (c *checker) sound(command string, r *report.Report) {
	c.t.Helper()
	if r.Outcome == report.Ready {
		if lost := c.losses(r); len(lost) > 0 {
			c.errorf("%s is ready, but:\n%s\n%s", command, strings.Join(lost, "\n"), evidence(r))
		}
	}
	if command == "sync" && clean(r) && r.Outcome != report.Ready && !c.excused(r) {
		if len(c.losses(r)) > 0 {
			c.saw("Git's clean merge lost a line")
			return
		}
		c.errorf("a clean sync is %s:\n%s", r.Outcome, evidence(r))
	}
}

// excused reports whether every open finding of a clean sync is one that
// belongs there: the fork itself commits marker lines, its attributes make
// Git keep both sides of a conflict, or Git kept a file the fork removed.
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
	flagged := func(k report.Check) bool {
		paths := []string{k.Path}
		if k.Name == "empty-replay" {
			paths = k.Lines
		}
		return k.Open() && !(k.Name == "no-new-markers" && c.h.shapes["marker-text"] > 0) && !stays(k) &&
			slices.ContainsFunc(paths, func(p string) bool { return !c.union(p) })
	}
	for _, res := range r.Results {
		if slices.ContainsFunc(res.Checks, flagged) {
			return false
		}
	}
	return !slices.ContainsFunc(r.FinalChecks, flagged)
}

// union reports whether the fork's attributes merge path with Git's union
// driver.
func (c *checker) union(path string) bool {
	c.t.Helper()
	out := run(c.t, c.dir, nil, "--attr-source=refs/heads/main", "check-attr", "-z", "merge", "--", path)
	return strings.HasSuffix(out, "\x00merge\x00union\x00")
}

// losses compares the final tree with the old upstream, the destination
// and the new upstream, and lists what one side changed and the result
// does not have, or has again.
func (c *checker) losses(r *report.Report) []string {
	c.t.Helper()
	b, d := readTree(c.t, c.dir, r.Plan.SourceOld), c.h.dest.tree
	o, f := c.h.onto.tree, readTree(c.t, c.dir, r.Head)
	up, _ := c.renamed(r.Plan.SourceOld, r.Inputs.Onto, o)
	down, _ := c.renamed(r.Plan.SourceOld, r.Inputs.DestTip, d)
	fresh := tokens(up)
	for k, n := range tokens(down) {
		fresh[k] = max(fresh[k], n)
	}
	lost := missing(b, d, o, f, fresh, nil)
	if len(lost) == 0 || r.Plan.Merge() {
		return lost
	}
	var steps [][2]tree
	for _, k := range r.Plan.Carries {
		steps = append(steps, [2]tree{readTree(c.t, c.dir, k.BaseTree), readTree(c.t, c.dir, k.Tree)})
	}
	return missing(b, d, o, f, fresh, steps)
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

// missing does the comparison. A carry may undo what upstream took from
// an earlier one, which the destination no longer shows, so with steps,
// the trees before and after each carry, the result may also be as the
// destination has it where a carry changed that. fresh counts the tokens in
// new files that Git does not pair with a removed one. One side may have
// moved text there that the other deleted, but nothing tells such a file
// from an unrelated one.
func missing(b, d, o, f tree, fresh map[string]int, steps [][2]tree) []string {
	lowered, raised, touched := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range steps {
		was, is := tokens(s[0]), tokens(s[1])
		for k := range was {
			lowered[k] = lowered[k] || is[k] < was[k]
		}
		for k := range is {
			raised[k] = raised[k] || is[k] > was[k]
		}
		for i := range s {
			for p := range s[i] {
				touched[p] = touched[p] || s[0][p] != s[1][p]
			}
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
		lo, hi := min(nd[k], no[k]), max(nd[k], no[k])
		both := max(0, nd[k]+no[k]-nb[k])
		switch {
		case nd[k] == nb[k]:
			lo, hi = no[k], no[k]
		case no[k] == nb[k]:
			lo, hi = nd[k], nd[k]
		default:
			lo, hi = min(lo, both), max(hi, both)
		}
		if lowered[k] {
			lo = min(lo, nd[k])
		}
		if raised[k] {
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
		if nf[k] < lo || nf[k] > 0 && hi == 0 && (nb[k] > 0 || nf[k] > spare[k]) {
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
		if touched[p] && ef == ed {
			continue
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
		if k.Kind == report.KindRecovered {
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
`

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
	if a.Outcome != r.Outcome {
		c.errorf("audit is %s, the sync was %s\n--- audit\n%s--- sync\n%s", a.Outcome, r.Outcome, evidence(a), evidence(r))
	}
}

// resolved settles conflicts, or edits a clean carry, through repair
// worktrees with a careless hand, and checks that a ready verdict still
// means nothing is missing.
func (c *checker) resolved(r *report.Report) {
	c.t.Helper()
	if r.Plan.Merge() && r.Outcome != report.NeedsResolver || len(r.Results) == 0 {
		return
	}
	for range 8 {
		carry := ""
		if r.Outcome != report.NeedsResolver {
			carry = r.Results[c.rng.IntN(len(r.Results))].Carry.SHA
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
		c.edit(n.Repair)
		k, err := c.guard("continue", func() (*report.Report, error) { return engine.Continue(c.dir, "", true) })
		if err != nil {
			if !known(err) {
				c.errorf("continue failed: %v", err)
			}
			return
		}
		c.outcome("continue", k)
		c.sound("continue", k)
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

// edit settles every conflicted path in a repair worktree by picking a
// side, and sometimes damages one more path.
func (c *checker) edit(rep *report.Repair) {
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
	if len(stages) == 0 || c.rng.IntN(4) == 0 {
		c.damage(wt, stages, set)
	}
	if info.Len() == 0 {
		return
	}
	if _, err := try(wt, []byte(info.String()), "update-index", "--add", "--replace", "-z", "--index-info"); err != nil {
		// Two sides of a file and directory conflict cannot both stay.
		c.saw("resolution impossible in the index")
		return
	}
	tree := strings.TrimSpace(run(c.t, wt, nil, "write-tree"))
	run(c.t, wt, nil, "read-tree", "--reset", "-u", tree)
}

// bothSides keeps both sides of a conflicted file and writes it as a blob.
func (c *checker) bothSides(s [4]file) string {
	c.t.Helper()
	dir := c.t.TempDir()
	var names []string
	for _, i := range []int{2, 1, 3} {
		data := ""
		if s[i].mode != "" {
			data = run(c.t, c.dir, nil, "cat-file", "blob", s[i].data)
		}
		name := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
			c.t.Fatal(err)
		}
		names = append(names, name)
	}
	out, err := try(c.dir, nil, append([]string{"merge-file", "-p", "--union"}, names...)...)
	if err != nil {
		return s[2].data
	}
	return strings.TrimSpace(run(c.t, c.dir, []byte(out), "hash-object", "-w", "--stdin"))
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
