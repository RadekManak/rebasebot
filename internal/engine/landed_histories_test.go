package engine_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// landed merges the result into a branch that gained a change of its own
// meanwhile, as whoever lands a pull request does, and audits the sync.
// Git's own merge must raise nothing. One that somebody damaged, or that
// settled its conflicts by taking a side, must have a finding when it lost
// something of either.
func (c *checker) landed(r *report.Report) {
	c.t.Helper()
	if r.Outcome == report.NeedsResolver || c.t.Failed() {
		return
	}
	// Numbers of its own, so the steps after this one keep theirs.
	h := *c.h
	h.rng = rand.New(rand.NewPCG(h.seed, 7))
	work := maps.Clone(h.dest.tree)
	for range 1 + h.rng.IntN(3) {
		h.ops[h.rng.IntN(len(h.ops))].run(&h, work, "f")
	}
	commit := func(tree string, parents ...string) string {
		args := []string{"commit-tree", tree, "-m", "landing"}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		return strings.TrimSpace(run(c.t, c.dir, nil, args...))
	}
	before := commit(writeTree(c.t, c.dir, "", work), h.dest.sha)
	merge := []string{"--attr-source=" + before, "merge-tree", "--write-tree", "--no-messages", "--name-only", before, r.Head}
	out, err := try(c.dir, nil, merge...)
	how := "Git's own merge"
	if err != nil {
		side := h.pick([]string{"ours", "theirs"})
		how = "taking " + side
		if out, err = try(c.dir, nil, slices.Insert(merge, 3, "-X"+side)...); err != nil {
			c.saw("landing: conflicts that no side settles")
			return
		}
	}
	tree := strings.Fields(out)[0]
	if h.rng.IntN(3) > 0 {
		t := readTree(c.t, c.dir, tree)
		if ps := t.paths(file.text); len(ps) > 0 {
			p := h.pick(ps)
			ls := strings.SplitAfter(t[p].data, "\n")
			i := h.rng.IntN(len(ls))
			if ls[i] != "" {
				how += fmt.Sprintf(", without %q in %q", ls[i], p)
				t[p] = file{t[p].mode, strings.Join(slices.Delete(ls, i, i+1), "")}
				tree = writeTree(c.t, c.dir, "", t)
			}
		}
	}
	run(c.t, c.dir, nil, "update-ref", "refs/remotes/gen/main", commit(tree, before, r.Head))
	defer run(c.t, c.dir, nil, "update-ref", "-d", "refs/remotes/gen/main")
	a, err := c.guard("audit of the landing", func() (*report.Report, error) {
		return engine.Audit(c.dir, engine.PastOptions{Sync: r.SyncMerge, Onto: "upstream"})
	})
	if err != nil {
		c.errorf("the audit after the landing failed: %v", err)
		return
	}
	if len(a.LandedBy) != 1 {
		c.errorf("the audit checked %d landing merges, want 1", len(a.LandedBy))
		return
	}
	l := a.LandedBy[0]
	open := slices.DeleteFunc(slices.Clone(l.Checks), func(k report.Check) bool { return !k.Open() })
	kind, _, damaged := strings.Cut(how, ", ")
	c.saw(fmt.Sprintf("landing: %s, damaged %t", kind, damaged))
	if how == "Git's own merge" {
		if !l.Own || len(open) > 0 {
			c.errorf("the landing is Git's own merge, and the audit says %q with %+v", l.Evidence, open)
		}
		return
	}
	fresh := map[string]int{}
	for _, side := range []string{before, r.Head} {
		added, _ := c.renamed(h.dest.sha, side, readTree(c.t, c.dir, side))
		for k, n := range tokens(added) {
			fresh[k] = max(fresh[k], n)
		}
	}
	lost := missing(h.dest.tree, work, readTree(c.t, c.dir, r.Head), readTree(c.t, c.dir, tree), fresh, nil)
	if len(lost) > 0 {
		c.saw("landing: lost something")
	}
	if len(lost) > 0 && len(open) == 0 {
		c.errorf("the landing, %s, lost this and no finding of it says so:\n%s\n%+v", how, strings.Join(lost, "\n"), l)
	}
}

// mergeKind is what a merge in a forkWalk joined.
type mergeKind struct {
	name string
	// other says that plain audit has to list it under other merges, and
	// sync under the syncs.
	other, sync, own bool
	// onto is the commit it brought in, and lost a file it left out.
	onto *node
	lost string
}

// TestGeneratedForkMerges builds forks that merge upstream, a release
// branch of upstream, their own features and branches that somebody started
// from an upstream commit, straight on main or by pull request, as Git
// merges them or with a file left out. Plain audit has to put each merge
// of upstream among the syncs and each merge of a line the fork did not
// have among the other merges, and mention no merge of the fork's own work
// or of upstream's. The command it gives for an other merge has to find
// what that lost.
func TestGeneratedForkMerges(t *testing.T) {
	t.Parallel()
	for seed := range uint64(24) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			forkMerges(t, seed)
		})
	}
}

func forkMerges(t *testing.T, seed uint64) {
	h := &history{seed: seed, shapes: map[string]int{}, rng: rand.New(rand.NewPCG(seed, 9))}
	files := 0
	// Every commit adds one file, so Git merges any two commits cleanly, and
	// whether their merge base has a file decides about one that only a side
	// has.
	work := func(side string, parent *node) *node {
		files++
		tr := maps.Clone(parent.tree)
		tr[fmt.Sprintf("%s%d", side, files)] = file{modeFile, h.line(side) + "\n"}
		return h.commit(side+" work\n", tr, parent)
	}
	kinds := map[*node]mergeKind{}
	ancestors := func(n *node) map[*node]bool {
		seen := map[*node]bool{}
		for next := []*node{n}; len(next) > 0; {
			n, next = next[len(next)-1], next[:len(next)-1]
			if !seen[n] {
				seen[n] = true
				next = append(next, n.parents...)
			}
		}
		return seen
	}
	// join merges what came in into dest, by hand with one of its files left
	// out or as Git does.
	join := func(k mergeKind, dest *node, reversed bool) *node {
		ours, theirs := ancestors(dest), ancestors(k.onto)
		maps.DeleteFunc(ours, func(n *node, _ bool) bool { return !theirs[n] })
		based := func(p string) bool {
			for n := range ours {
				if _, has := n.tree[p]; has && !slices.ContainsFunc(slices.Collect(maps.Keys(ours)), func(o *node) bool { return o != n && ancestors(o)[n] }) {
					return true
				}
			}
			return false
		}
		tr := maps.Clone(dest.tree)
		var fresh []string
		for _, p := range k.onto.tree.paths(file.text) {
			if _, had := dest.tree[p]; !had && !based(p) {
				tr[p], fresh = k.onto.tree[p], append(fresh, p)
			}
		}
		for p := range dest.tree {
			if _, has := k.onto.tree[p]; !has && based(p) {
				delete(tr, p)
			}
		}
		if k.own = h.rng.IntN(2) == 0 || len(fresh) == 0; !k.own {
			k.lost = h.pick(fresh)
			delete(tr, k.lost)
			files++
			tr[fmt.Sprintf("merged%d", files)] = file{modeFile, h.line("m") + "\n"}
		}
		ps := []*node{dest, k.onto}
		if reversed {
			slices.Reverse(ps)
		}
		m := h.commit("Merge "+k.name+"\n", tr, ps...)
		kinds[m] = k
		return m
	}
	up := h.commit("base\n", tree{"base": {modeFile, "base\n"}})
	mains := []*node{work("fork", up)}
	ups := []*node{up}
	var release *node
	for range 8 + h.rng.IntN(8) {
		main := mains[len(mains)-1]
		up := ups[len(ups)-1]
		has := ancestors(main)
		var k mergeKind
		switch n := h.rng.IntN(10); {
		case n < 2:
			ups = append(ups, work("up", up))
			continue
		case n < 3:
			if release == nil {
				release = up
			}
			release = work("release", release)
			if h.rng.IntN(3) == 0 {
				release = join(mergeKind{name: "upstream's own", onto: work("release", ups[h.rng.IntN(len(ups))])}, release, false)
			}
			continue
		case n < 4:
			mains = append(mains, work("fork", main))
			continue
		case n < 6 && !has[up]:
			k = mergeKind{name: "upstream", sync: true, onto: up}
		case n < 8 && release != nil && !has[release]:
			k = mergeKind{name: "release", other: true, onto: release}
		case n < 9:
			k = mergeKind{name: "feature", onto: work("feature", mains[h.rng.IntN(len(mains))])}
		default:
			k = mergeKind{name: "stray", other: true, onto: work("stray", ups[h.rng.IntN(len(ups))])}
		}
		h.saw(k.name)
		if h.rng.IntN(2) == 0 {
			mains = append(mains, join(k, main, false))
			continue
		}
		// By pull request, and the branch may have moved on.
		head := join(k, main, h.rng.IntN(2) == 0)
		if h.rng.IntN(2) == 0 {
			main = work("fork", main)
		}
		mains = append(mains, join(mergeKind{name: "pull request", onto: head}, main, false))
	}
	h.dest, h.onto = mains[len(mains)-1], ups[len(ups)-1]
	dir := t.TempDir()
	h.write(t, dir)
	got, err := engine.AuditHistory(dir, "upstream", 0)
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	syncs, others := map[string]bool{}, map[string]report.OtherMerge{}
	for _, s := range got.Syncs {
		syncs[s.SyncMerge] = true
	}
	for _, o := range got.Others {
		others[o.SHA] = o
	}
	n, asked := 0, false
	for m := range ancestors(h.dest) {
		k, merge := kinds[m]
		if !merge {
			continue
		}
		o, listed := others[m.sha]
		if syncs[m.sha] != k.sync || listed != k.other || listed && o.Own != k.own {
			t.Errorf("seed %d: merge %.7s of %s (Git's own: %t) is listed as a sync: %t, as another merge: %t %+v", seed, m.sha, k.name, k.own, syncs[m.sha], listed, o)
			continue
		}
		if !listed || k.own {
			continue
		}
		n++
		if asked || !strings.HasSuffix(o.Command, "--onto "+k.onto.sha[:12]) {
			if !asked {
				t.Errorf("seed %d: merge %.7s brought in %.7s, and the audit says %q", seed, m.sha, k.onto.sha, o.Command)
			}
			continue
		}
		asked = true
		a, err := engine.Audit(dir, engine.PastOptions{Sync: m.sha, Onto: k.onto.sha})
		if err != nil {
			t.Errorf("seed %d: %s: %v", seed, o.Command, err)
		} else if !slices.ContainsFunc(a.Results[0].Checks, func(c report.Check) bool { return c.Open() && c.Path == k.lost }) {
			t.Errorf("seed %d: %s names no loss of %s:\n%s", seed, o.Command, k.lost, evidence(a))
		}
	}
	if got.UncheckedOthers() != n || n > 0 != strings.Contains(got.Reason, "not checked") {
		t.Errorf("seed %d: %d merges are not checked, the audit counts %d: %s", seed, n, got.UncheckedOthers(), got.Reason)
	}
}
