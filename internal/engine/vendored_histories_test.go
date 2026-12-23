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
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// vendorPatch is one change of the fork to a vendored file: a line it adds
// after line at, or line at that it takes out.
type vendorPatch struct {
	path  string
	at    int
	added string
	// alone is false when the commit that made it also moved the module.
	alone bool
}

func (p vendorPatch) line() string {
	if p.added != "" {
		return p.added
	}
	return vendoredLine(p.path, p.at)
}

func vendoredLine(p string, i int) string { return fmt.Sprintf("%s line %d", p, i) }

// vendorState is a repository that vendors two modules of four files each.
// The fork patches the .go files only, so two stay to be gathered. sub says
// of which modules it also uses the package sub, which has two more files.
type vendorState struct {
	version map[string]int
	sub     map[string]bool
	patches []vendorPatch
	notes   string
}

func (s vendorState) clone() vendorState {
	return vendorState{maps.Clone(s.version), maps.Clone(s.sub), slices.Clone(s.patches), s.notes}
}

var vendoredModules = []string{"a.example/a", "b.example/b"}

func (s vendorState) tree() tree {
	mod, list := "module m\n\ngo 1.24\n\nrequire (\n", ""
	t := tree{"main.go": {modeFile, "package main\n" + s.notes}}
	for _, m := range vendoredModules {
		v := fmt.Sprintf("v1.%d.0", s.version[m])
		mod += "\t" + m + " " + v + "\n"
		list += "# " + m + " " + v + "\n## explicit; go 1.24\n" + m + "\n"
		names := []string{"one.go", "two.go", "three.s", "four.s"}
		if s.sub[m] {
			list += m + "/sub\n"
			names = append(names, "sub/five.go", "sub/six.go")
		}
		for _, name := range names {
			p := "vendor/" + m + "/" + name
			var b strings.Builder
			for i := range 10 {
				if !slices.ContainsFunc(s.patches, func(c vendorPatch) bool { return c.path == p && c.at == i && c.added == "" }) {
					b.WriteString(vendoredLine(p, i) + "\n")
				}
				for _, c := range s.patches {
					if c.path == p && c.at == i && c.added != "" {
						b.WriteString(c.added + "\n")
					}
				}
				if i == 4 {
					fmt.Fprintf(&b, "%s at %s\n", p, v)
				}
			}
			t[p] = file{modeFile, b.String()}
		}
	}
	t["go.mod"], t["vendor/modules.txt"] = file{modeFile, mod + ")\n"}, file{modeFile, list}
	return t
}

// TestGeneratedVendoredMerges merges by hand forks that patch vendored
// modules and move them to other versions, and audits the merge. A patch
// that a commit of its own made, and that the merge lost, must be named on
// its path. A file the fork never patched must raise nothing of its own.
func TestGeneratedVendoredMerges(t *testing.T) {
	t.Parallel()
	for seed := range uint64(24) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			vendoredMerge(t, seed)
		})
	}
}

func vendoredMerge(t *testing.T, seed uint64) {
	h := &history{seed: seed, shapes: map[string]int{}, rng: rand.New(rand.NewPCG(seed, 5))}
	newest := 0
	move := func(s *vendorState, keep int) {
		newest++
		m := h.pick(vendoredModules)
		s.version[m] = newest
		s.patches = slices.DeleteFunc(s.patches, func(p vendorPatch) bool {
			return strings.HasPrefix(p.path, "vendor/"+m+"/") && h.rng.IntN(4) >= keep
		})
	}
	patch := func(s *vendorState, alone bool) {
		m := h.pick(vendoredModules)
		if !alone {
			move(s, 3)
			m = vendoredModules[slices.IndexFunc(vendoredModules, func(m string) bool { return s.version[m] == newest })]
		}
		p := vendorPatch{path: "vendor/" + m + "/" + h.pick([]string{"one.go", "two.go"}), at: h.rng.IntN(10), alone: alone}
		if h.rng.IntN(3) > 0 {
			p.added = h.line("f")
		}
		if !slices.ContainsFunc(s.patches, func(o vendorPatch) bool { return o.path == p.path && o.at == p.at }) {
			s.patches = append(s.patches, p)
		}
	}
	// use takes package sub of a module into use, or out of it.
	use := func(s *vendorState) {
		m := h.pick(vendoredModules)
		s.sub[m] = !s.sub[m]
	}
	base := vendorState{version: map[string]int{}, sub: map[string]bool{"a.example/a": h.rng.IntN(2) == 0}}
	first := h.commit("base\n", base.tree())
	up, upstream := base.clone(), first
	for range 1 + h.rng.IntN(3) {
		switch h.rng.IntN(6) {
		case 0:
			use(&up)
		case 1:
			up.notes += h.line("u") + "\n"
		default:
			move(&up, 0)
		}
		upstream = h.commit("upstream\n", up.tree(), upstream)
	}
	ours, fork := base.clone(), first
	ours.notes = h.line("f") + "\n"
	for range 2 + h.rng.IntN(4) {
		switch n := h.rng.IntN(9); {
		case n < 3:
			patch(&ours, true)
		case n < 4:
			patch(&ours, false)
		case n < 6:
			move(&ours, 3)
		case n < 7:
			use(&ours)
		case len(ours.patches) > 0:
			i := h.rng.IntN(len(ours.patches))
			ours.patches = slices.Delete(ours.patches, i, i+1)
		default:
			ours.notes = h.line("f") + "\n" + ours.notes
		}
		fork = h.commit("carry\n", ours.tree(), fork)
	}
	merged := ours.clone()
	merged.notes += up.notes
	for _, m := range vendoredModules {
		merged.version[m] = max(ours.version[m], up.version[m])
		if h.rng.IntN(2) == 0 {
			merged.sub[m] = up.sub[m]
		}
	}
	for range h.rng.IntN(4) {
		move(&merged, 4)
	}
	merged.patches = slices.DeleteFunc(merged.patches, func(vendorPatch) bool { return h.rng.IntN(2) == 0 })
	merge := h.commit("Merge upstream\n", merged.tree(), fork, upstream)
	h.dest, h.onto = merge, upstream

	dir := t.TempDir()
	h.write(t, dir)
	r, err := engine.Audit(dir, engine.PastOptions{Sync: merge.sha, Onto: "upstream"})
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	open := slices.DeleteFunc(slices.Concat(r.FinalChecks, r.Results[0].Checks), func(c report.Check) bool { return !c.Open() })
	for _, p := range ours.patches {
		lost := !slices.Contains(merged.patches, p)
		if named := slices.ContainsFunc(open, func(c report.Check) bool { return c.Path == p.path && slices.Contains(c.Lines, p.line()) }); lost && p.alone && !named {
			t.Errorf("seed %d: the merge lost %q in %s, and no finding names it:\n%s", seed, p.line(), p.path, evidence(r))
		}
	}
	for _, c := range open {
		if strings.HasPrefix(c.Path, "vendor/") && c.Path != "vendor/modules.txt" && c.Name != verify.CheckVendored &&
			!slices.ContainsFunc(ours.patches, func(p vendorPatch) bool { return p.path == c.Path }) {
			t.Errorf("seed %d: %s was never patched and has a finding of its own:\n%s", seed, c.Path, evidence(r))
		}
	}
}
