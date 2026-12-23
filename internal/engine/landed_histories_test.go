package engine_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"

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
