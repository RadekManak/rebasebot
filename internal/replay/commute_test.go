package replay

import (
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// treeWriter writes trees for tests. A body is a file's content, "-" to
// delete the path, or content after one of the prefixes "x:" for an
// executable, "l:" for a symlink and "s:" for a submodule.
type treeWriter struct {
	t *testing.T
	o *objects
}

func newTreeWriter(t *testing.T) treeWriter {
	t.Helper()
	g := git.Repo{Dir: t.TempDir()}
	if _, err := g.Run(nil, []string{"init", "-q", "--bare", "--object-format=sha1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run([]byte{}, []string{"mktree"}); err != nil {
		t.Fatal(err)
	}
	w := treeWriter{t, &objects{g: g}}
	t.Cleanup(func() { w.o.close() })
	return w
}

func (w treeWriter) write(tree string, fs files) string {
	w.t.Helper()
	if tree == "" {
		tree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	}
	var gone, kept strings.Builder
	for p, body := range fs {
		if body == "-" {
			gone.WriteString(remove(p, tree))
			continue
		}
		mode := "100644"
		for prefix, m := range map[string]string{"x:": "100755", "l:": "120000", "s:": "160000"} {
			if b, ok := strings.CutPrefix(body, prefix); ok {
				mode, body = m, b
			}
		}
		oid := blobOID([]byte(body), 40)
		if mode != "160000" {
			var err error
			if oid, err = w.o.WriteBlob([]byte(body)); err != nil {
				w.t.Fatal(err)
			}
		}
		fmt.Fprintf(&kept, "%s %s\t%s\x00", mode, oid, p)
	}
	out, err := w.o.updateTree(tree, []byte(gone.String()+kept.String()))
	skipGitCrash(w.t, err)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// carries makes one carry per step, each on the tree before it.
func (w treeWriter) carries(base string, steps ...files) []report.Carry {
	var cs []report.Carry
	for i, step := range steps {
		tree := w.write(base, step)
		cs = append(cs, report.Carry{SHA: fmt.Sprintf("%040d", i+1), Subject: fmt.Sprintf("carry %d", i+1), BaseTree: base, Tree: tree})
		base = tree
	}
	return cs
}

func testLabels(cs []report.Carry) func(int) Labels {
	return func(i int) Labels { return Labels{Ours: "upstream", Base: "base", Theirs: cs[i].Subject} }
}

// skipGitCrash skips a random case that Git itself cannot handle: it aborts
// on some conflicts of files with different types, and gives others a tree
// with a null blob, which it then refuses to write again.
func skipGitCrash(t *testing.T, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), "Assertion `") || strings.Contains(err.Error(), strings.Repeat("0", 40)+" is unavailable")) {
		t.Skip(err)
	}
}

// compare replays cs onto start with and without the results prev and
// fails unless both agree. It returns the carries that commute with the
// change.
func compare(t *testing.T, g git.Repo, start string, cs []report.Carry, fix Fixer, pol policy.Policy, drv *policy.Drivers, prev []report.Result) []int {
	t.Helper()
	want, err := Run(g, start, cs, fix, pol, drv, testLabels(cs))
	skipGitCrash(t, err)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RunWithPrefix(g, start, cs, fix, pol, drv, testLabels(cs), prev)
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("carry %d:\ngot  %+v\nwant %+v\nprev %+v", i+1, got[i], want[i], prev[i])
		}
	}
	m := &commuter{objs: &objects{g: g}, pol: pol}
	defer m.objs.close()
	var reused []int
	for i, r := range want {
		if r.Outcome == report.Dropped || r.Outcome == report.Proposed {
			continue
		}
		moved, _, ok, err := m.reuse(prev[i], cs[i], r.ParentTree, true, drv)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		reused = append(reused, i+1)
		moved.BlockedBy = r.BlockedBy
		if !reflect.DeepEqual(moved, r) {
			t.Errorf("carry %d moved:\ngot  %+v\nwant %+v", i+1, moved, r)
		}
	}
	return reused
}

// Each case replays carries onto the base with the changes up, and again
// with the changes edit on top, as an edited earlier carry gives.
func TestReuseAfterAnEdit(t *testing.T) {
	t.Parallel()
	text := lines("a b c d e f g h i j")
	edited := strings.Replace(text, "a\n", "A\n", 1)
	other := lines("k l m n o p q r s t")
	base := files{"f": text, "g": other, "d/1": "one\n", "d/2": "two\n", "e/1": "three\n", "z": "z\n"}
	rules := func(rs ...policy.Rule) policy.Policy { return policy.Policy{Rules: rs} }
	for _, tc := range []struct {
		name     string
		base, up files
		edit     files
		carry    files
		pol      policy.Policy
		outcome  report.CarryOutcome
		reused   bool
	}{
		{name: "modify beside a modification", edit: files{"z": "y\n"}, carry: files{"f": edited}, outcome: report.Clean, reused: true},
		{name: "add beside a modification", edit: files{"n/n": "n\n"}, carry: files{"f": edited}, outcome: report.Clean, reused: true},
		{name: "delete beside a modification", edit: files{"d/1": "-"}, carry: files{"f": edited}, outcome: report.Clean, reused: true},
		{name: "directory rename beside a modification", edit: files{"d/1": "-", "d/2": "-", "n/1": "one\n", "n/2": "two\n"}, carry: files{"f": edited}, outcome: report.Clean, reused: true},
		{name: "file for a directory beside a modification", edit: files{"d/1": "-", "d/2": "-", "d": "d\n"}, carry: files{"f": edited}, outcome: report.Clean, reused: true},
		{name: "modify beside a rename", edit: files{"z": "y\n"}, carry: files{"f": "-", "new": edited}, outcome: report.Clean, reused: true},
		{name: "add beside a rename", edit: files{"n": text}, carry: files{"f": "-", "new": edited}, outcome: report.Clean},
		{name: "delete beside a rename", edit: files{"z": "-"}, carry: files{"f": "-", "new": edited}, outcome: report.Clean},
		{name: "same path", edit: files{"f": text + "k\n"}, carry: files{"f": edited}, outcome: report.Clean},
		{name: "modify a file the base lacks", up: files{"u": "u\n"}, edit: files{"u": "v\n"}, carry: files{"new": "n\n"}, outcome: report.Clean},
		{name: "modify a file the base lacks beside a modification", up: files{"u": "u\n"}, edit: files{"u": "v\n"}, carry: files{"f": edited}, outcome: report.Clean, reused: true},
		{name: "upstream renamed the carry's file", up: files{"f": "-", "moved": text}, edit: files{"n": "n\n"}, carry: files{"f": edited}, outcome: report.Clean},
		{name: "delete beside an addition", edit: files{"e/1": "-"}, carry: files{"d/3": "3\n"}, outcome: report.Clean, reused: true},
		{name: "delete in the directory of an addition", edit: files{"d/1": "-"}, carry: files{"d/3": "3\n"}, outcome: report.Clean},
		{name: "delete below the directory of an addition", base: files{"d/s/1": "s\n"}, edit: files{"d/s/1": "-"}, carry: files{"d/3": "3\n"}, outcome: report.Clean},
		{name: "delete beside an addition at the root", edit: files{"d/1": "-"}, carry: files{"new": "n\n"}, outcome: report.Clean},
		{name: "add beside an addition", edit: files{"e/2": "n\n"}, carry: files{"d/3": "3\n"}, outcome: report.Clean},
		{name: "directory rename below an addition", edit: files{"d/1": "-", "d/2": "-", "n/1": "one\n", "n/2": "two\n"}, carry: files{"d/3": "3\n"}, outcome: report.Clean},
		// Git pairs q/x with p/x, whose name it keeps, once p/x is gone. Then
		// nothing says that s became q, and the addition stays in s.
		{name: "deletion elsewhere that undoes a directory rename", base: files{"s/1": other, "p/x": other}, up: files{"s/1": "-", "q/x": other},
			edit: files{"p/x": "-"}, carry: files{"s/new": "n\n"}, outcome: report.Pending},
		{name: "conflict of two renames", up: files{"f": "-", "f1": strings.Replace(text, "a\n", "X\n", 1)}, edit: files{"z": "y\n"},
			carry: files{"f": "-", "f2": edited}, outcome: report.Pending},
		{name: "attributes", edit: files{"d/.gitattributes": "* -text\n"}, carry: files{"f": edited}, outcome: report.Clean},
		{name: "mode change in the edit", edit: files{"z": "x:z\n"}, carry: files{"f": edited}, outcome: report.Clean},
		{name: "type change in the edit", edit: files{"z": "l:z"}, carry: files{"f": edited}, outcome: report.Clean},
		{name: "submodule in the edit", edit: files{"sub": "s:1"}, carry: files{"f": edited}, outcome: report.Clean},
		{name: "mode change in the carry", edit: files{"z": "y\n"}, carry: files{"f": "x:" + text}, outcome: report.Clean, reused: true},
		{name: "type change in the carry", edit: files{"z": "y\n"}, carry: files{"f": "l:z"}, outcome: report.Clean},
		{name: "submodule in the carry", edit: files{"z": "y\n"}, carry: files{"sub": "s:1"}, outcome: report.Clean},
		{name: "edit below a file of the carry", up: files{"d/1": "-", "d/2": "-"}, edit: files{"d/9": "9\n"}, carry: files{"d/1": "-", "d/2": "-", "d": "file\n"}, outcome: report.Clean},
		{name: "conflict", up: files{"f": strings.Replace(text, "a\n", "X\n", 1)}, edit: files{"n": "n\n"}, carry: files{"f": edited}, outcome: report.Pending, reused: true},
		{name: "conflict of a file and a directory", up: files{"n/1": "1\n"}, edit: files{"z": "y\n"}, carry: files{"n": "n\n"}, outcome: report.Pending, reused: true},
		{name: "conflict that names the parent tree", up: files{"n": "n\n"}, edit: files{"z": "y\n"}, carry: files{"n/1": "1\n"}, outcome: report.Pending},
		{name: "modify/delete conflict", up: files{"f": "-"}, edit: files{"z": "y\n"}, carry: files{"f": edited}, outcome: report.Pending, reused: true},
		{name: "binary conflict", base: files{"b": "\x00a"}, up: files{"b": "\x00b"}, edit: files{"n": "n\n"}, carry: files{"b": "\x00c"}, outcome: report.Pending, reused: true},
		{name: "empty", up: files{"f": edited}, edit: files{"n": "n\n"}, carry: files{"f": edited}, outcome: report.Empty, reused: true},
		{name: "rules settle all", up: files{"f": "X\n"}, edit: files{"n": "n\n"}, carry: files{"f": "Y\n"},
			pol: rules(policy.Rule{Paths: []string{"f"}, As: policy.RuleOwned, Line: 3}), outcome: report.Rule, reused: true},
		{name: "rules settle some, beside a binary and a generated conflict", base: files{"b": "\x00a"},
			up: files{"f": "X\n", "g": "X\n", "b": "\x00b", "d/1": "X\n", "d/2": "X\n"}, edit: files{"n": "n\n"},
			carry: files{"f": "Y\n", "g": "Y\n", "b": "\x00c", "d/1": "Y\n", "d/2": "Y\n"},
			pol: policy.Policy{Regenerate: &policy.Command{Outputs: []string{"d/1"}, Line: 9}, Rules: []policy.Rule{
				{Paths: []string{"f"}, As: policy.RuleUnion, Line: 3}, {Paths: []string{"d/**"}, As: policy.RuleGenerated, Line: 4}}},
			outcome: report.Pending, reused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newTreeWriter(t)
			from := w.write(w.write("", base), tc.base)
			cs := w.carries(from, tc.carry)
			start := w.write(from, tc.up)
			prev, err := Run(w.o.g, start, cs, nil, tc.pol, nil, testLabels(cs))
			if err != nil {
				t.Fatal(err)
			}
			if prev[0].Outcome != tc.outcome {
				t.Errorf("outcome is %s, want %s", prev[0].Outcome, tc.outcome)
			}
			if got := len(compare(t, w.o.g, w.write(start, tc.edit), cs, nil, tc.pol, nil, prev)) == 1; got != tc.reused {
				t.Errorf("reused is %v, want %v", got, tc.reused)
			}
		})
	}
}

// Every carry after a resolved one keeps its result, with the blockers
// that are left.
func TestReuseChain(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	base := w.write("", files{"a": "a\n", "b": "b\n", "c": "c\n", "d": "d\n", "e": "e\n"})
	cs := w.carries(base,
		files{"a": "a1\n"},
		files{"b": "b1\n"},
		files{"b": "b2\n", "c": "c1\n"},
		files{"c": "c2\n"},
		files{"d": "d1\n"},
		files{"a": "a2\n"},
		files{"e": "e1\n"})
	start := w.write(base, files{"a": "up\n", "b": "up\n", "d": "d1\n"})
	prev, err := Run(w.o.g, start, cs, nil, policy.Policy{}, nil, testLabels(cs))
	if err != nil {
		t.Fatal(err)
	}
	fix := func(i int, parent string) Fix {
		if i == 0 {
			return Fix{Tree: w.write(parent, files{"a": "a1\n"}), Evidence: "resolved"}
		}
		return Fix{}
	}
	if got := fmt.Sprint(compare(t, w.o.g, start, cs, fix, policy.Policy{}, nil, prev)); got != "[2 3 4 5 7]" {
		t.Errorf("reused %s", got)
	}

	// Replay itself takes the earlier results, which a mark in one shows.
	// Without labels, the markers of a conflict name the parent tree.
	for i := range prev {
		if prev[i].GitTree == "" {
			prev[i].Evidence = "earlier"
		}
	}
	for _, tc := range []struct {
		label func(int) Labels
		want  string
	}{{testLabels(cs), "[2 3 4 5 7]"}, {nil, "[4 5 7]"}} {
		rs, err := RunWithPrefix(w.o.g, start, cs, fix, policy.Policy{}, nil, tc.label, prev)
		if err != nil {
			t.Fatal(err)
		}
		var reused []int
		for i, r := range rs {
			if r.Evidence == "earlier" {
				reused = append(reused, i+1)
			}
		}
		if fmt.Sprint(reused) != tc.want {
			t.Errorf("replay reused %v, want %s", reused, tc.want)
		}
	}
}

// A replay whose parent trees come back to the earlier ones after an edited
// carry takes the earlier results, with BlockedBy worked out again.
func TestReuseOnTheSameParent(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	base := w.write("", files{"a": "a\n", "b": "b\n", "c": "c\n", "d": "d\n", "e": "e\n", "x": "x\n"})
	cs := w.carries(base,
		files{"a": "a1\n"},
		files{"a": "a2\n", "x": "x1\n"},
		files{"x": "x2\n"},
		files{"c": "c1\n", "x": "x3\n"},
		files{"e": "e1\n"},
		files{"d": "d1\n", "x": "x4\n"},
		files{"b": "b1\n"},
		files{"d": "d2\n"})
	start := w.write(base, files{"a": "up\n", "c": "up\n", "d": "up\n", "e": "e1\n"})
	pol := policy.Policy{Rules: []policy.Rule{{Paths: []string{"c"}, As: policy.RuleOwned, Line: 1}}}
	resolveD := func(i int, parent string) Fix {
		if i == 5 {
			return Fix{Tree: w.write(parent, files{"d": "d1\n", "x": "x4\n"}), Evidence: "resolved d"}
		}
		return Fix{}
	}
	pending, err := Run(w.o.g, start, cs, resolveD, pol, nil, testLabels(cs))
	if err != nil {
		t.Fatal(err)
	}
	// Accepting the tree with markers changes no later parent, but carry 1
	// no longer blocks any.
	accept := func(i int, parent string) Fix {
		if i == 0 {
			return Fix{Tree: pending[0].FinalTree, Evidence: "accepted"}
		}
		return resolveD(i, parent)
	}
	accepted, err := Run(w.o.g, start, cs, accept, pol, nil, testLabels(cs))
	if err != nil {
		t.Fatal(err)
	}
	want := []report.CarryOutcome{report.Pending, report.Pending, report.Clean, report.Rule, report.Empty, report.Proposed, report.Clean, report.Clean}
	for i, r := range pending {
		if r.Outcome != want[i] {
			t.Errorf("carry %d is %s, want %s", i+1, r.Outcome, want[i])
		}
	}
	for _, i := range []int{1, 2, 3, 5} {
		if reflect.DeepEqual(pending[i].BlockedBy, accepted[i].BlockedBy) {
			t.Errorf("carry %d has the same blockers %v either way", i+1, pending[i].BlockedBy)
		}
	}
	if len(pending[5].Conflicts) == 0 {
		t.Error("the resolved carry has no conflict")
	}
	for _, tc := range []struct {
		name       string
		fix        Fixer
		prev, want []report.Result
	}{{"a blocker goes", accept, pending, accepted}, {"a blocker comes", resolveD, accepted, pending}} {
		// A mark in the earlier results shows which ones replay takes.
		marked := make([]report.Result, len(tc.prev))
		for i, r := range tc.prev {
			marked[i] = clonePrefixResult(r)
			marked[i].GitTree = "earlier"
		}
		for _, prev := range [][]report.Result{tc.prev, marked} {
			got, err := RunWithPrefix(w.o.g, start, cs, tc.fix, pol, nil, testLabels(cs), prev)
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range got {
				if i > 0 && r.GitTree != prev[i].GitTree {
					t.Errorf("%s: carry %d was replayed again", tc.name, i+1)
				}
				r.GitTree = tc.want[i].GitTree
				if !reflect.DeepEqual(r, tc.want[i]) {
					t.Errorf("%s: carry %d:\ngot  %+v\nwant %+v", tc.name, i+1, r, tc.want[i])
				}
			}
		}
	}

	proposed := pending[5]
	f := Fix{Tree: proposed.FinalTree, Evidence: proposed.Evidence}
	lossy := clonePrefixResult(pending[1])
	lossy.Conflicts[0].Path = "\uFFFD"
	moved := pending[4]
	moved.FinalTree = base
	for _, tc := range []struct {
		name string
		p    report.Result
		f    Fix
		want bool
	}{
		{"the same resolution", proposed, f, true},
		{"no resolution now", proposed, Fix{}, false},
		{"another tree", proposed, Fix{Tree: base, Evidence: f.Evidence}, false},
		{"other evidence", proposed, Fix{Tree: f.Tree, Evidence: "other"}, false},
		{"other rules", proposed, Fix{Tree: f.Tree, Evidence: f.Evidence, Rules: []report.PathRule{{Path: "c"}}}, false},
		{"a resolution of a pending carry", pending[1], Fix{Tree: pending[1].FinalTree}, false},
		{"a path that a report cannot hold", lossy, Fix{}, false},
		{"an empty carry with a change", moved, Fix{}, false},
		{"a dropped carry", report.Result{Carry: pending[4].Carry, Outcome: report.Dropped, ParentTree: start, FinalTree: start}, Fix{}, false},
	} {
		c := report.Carry{SHA: tc.p.Carry.SHA, Subject: tc.p.Carry.Subject}
		if got := canReuse(tc.p, c, tc.p.ParentTree, tc.f, pol, nil); got != tc.want {
			t.Errorf("%s: reuse is %v", tc.name, got)
		}
	}
}

func TestReuseRerunsDrivers(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	base := w.write("", files{"a": "a\n", "j": "j\n", "k": "k\n"})
	cs := w.carries(base, files{"a": "a1\n"}, files{"j": "fork\n", "k": "fork\n"})
	start := w.write(base, files{"j": "up\n", "k": "up\n"})
	pol := policy.Policy{Rules: []policy.Rule{{Paths: []string{"j", "k"}, As: policy.RuleDriver, Driver: "cat %B >> %A", Line: 2}}}
	dest := commits(t, w.o.g, base)[0]
	drivers := func() *policy.Drivers {
		d := policy.NewDrivers(w.o.g, dest, pol, time.Minute)
		t.Cleanup(d.Close)
		return d
	}
	prev, err := Run(w.o.g, start, cs, nil, pol, drivers(), testLabels(cs))
	if err != nil {
		t.Fatal(err)
	}
	if prev[1].Outcome != report.Rule {
		t.Fatalf("the driver did not settle the conflict: %+v", prev[1])
	}
	// Same-parent and changed-parent reuse must both replay driver-dependent carries fresh.
	for _, tc := range []struct {
		name string
		fix  Fixer
	}{
		{"same parent", nil},
		{"changed parent", func(i int, parent string) Fix {
			if i == 0 {
				return Fix{Tree: w.write(parent, files{"a": "a2\n", "new": "n\n"}), Evidence: "resolved"}
			}
			return Fix{}
		}},
	} {
		rs, err := RunWithPrefix(w.o.g, start, cs, tc.fix, pol, nil, testLabels(cs), prev)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rs[1].Outcome != report.Pending {
			t.Errorf("%s: driver carry was reused without drivers: %+v", tc.name, rs[1])
		}
		// A previously declined (Pending) driver carry must also re-run when drivers are available.
		settled, err := RunWithPrefix(w.o.g, start, cs, tc.fix, pol, drivers(), testLabels(cs), rs)
		if err != nil {
			t.Fatalf("%s retry: %v", tc.name, err)
		}
		if settled[1].Outcome != report.Rule {
			t.Errorf("%s: declined driver carry was not re-run: %+v", tc.name, settled[1])
		}
	}
}

func TestReuseReplaysWhenGitTreePruned(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	base := w.write("", files{"a": "a\n", "f": "base\n"})
	cs := w.carries(base, files{"a": "a1\n"}, files{"f": "fork\n"})
	start := w.write(base, files{"f": "up\n"})
	pol := policy.Policy{Rules: []policy.Rule{{Paths: []string{"f"}, As: policy.RuleOwned, Line: 1}}}
	prev, err := Run(w.o.g, start, cs, nil, pol, nil, testLabels(cs))
	if err != nil {
		t.Fatal(err)
	}
	if prev[1].Outcome != report.Rule || prev[1].GitTree == "" {
		t.Fatalf("expected owned rule with GitTree, got %+v", prev[1])
	}
	// Simulate git gc pruning the unpinned intermediate GitTree.
	pruned := slices.Clone(prev)
	pruned[1] = clonePrefixResult(prev[1])
	pruned[1].GitTree = strings.Repeat("1", len(prev[1].GitTree))

	// Both same-parent and changed-parent replays must fall back cleanly instead of failing.
	for _, tc := range []struct {
		name string
		fix  Fixer
	}{
		{"same parent", nil},
		{"changed parent", func(i int, parent string) Fix {
			if i == 0 {
				return Fix{Drop: true, Evidence: "dropped"}
			}
			return Fix{}
		}},
	} {
		want, err := Run(w.o.g, start, cs, tc.fix, pol, nil, testLabels(cs))
		if err != nil {
			t.Fatalf("%s fresh: %v", tc.name, err)
		}
		got, err := RunWithPrefix(w.o.g, start, cs, tc.fix, pol, nil, testLabels(cs), pruned)
		if err != nil {
			t.Fatalf("%s pruned: %v", tc.name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s mismatch:\ngot  %+v\nwant %+v", tc.name, got, want)
		}
	}
}

// fuzzer makes random changes to few paths with few contents, so that
// renames, directory renames and conflicts are common.
type fuzzer struct {
	*rand.Rand
	w treeWriter
}

func (f fuzzer) body() string {
	switch f.IntN(40) {
	case 0:
		return "s:" + strconv.Itoa(f.IntN(3))
	case 1:
		return "l:target"
	case 2, 3:
		return "\x00" + strconv.Itoa(f.IntN(4))
	}
	ls := strings.Fields("1 2 3 4 5 6 7 8")
	for i := range ls {
		ls[i] = ls[i] + strings.Repeat("-", 8)
	}
	ls[0] = strconv.Itoa(f.IntN(4)) + strings.Repeat("+", 20)
	for range f.IntN(3) {
		ls[1+f.IntN(7)] = strconv.Itoa(f.IntN(3))
	}
	body := strings.Join(ls, "\n") + "\n"
	if f.IntN(20) == 0 {
		return "x:" + body
	}
	return body
}

func (f fuzzer) path() string {
	dirs := []string{"", "a/", "b/", "c/", "a/s/", "b/s/", "d/"}
	names := []string{"1", "2", "3", "4", "s", "a"}
	if f.IntN(60) == 0 {
		return dirs[f.IntN(len(dirs))] + ".gitattributes"
	}
	return dirs[f.IntN(len(dirs))] + names[f.IntN(len(names))]
}

// edit changes tree up to n times.
func (f fuzzer) edit(tree string, n int) string {
	t := f.w.t
	for range 1 + f.IntN(n) {
		entries, err := f.w.o.treeChanges(f.w.write("", nil), tree)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 0 {
			tree = f.w.write(tree, files{f.path(): f.body()})
			continue
		}
		e := entries[f.IntN(len(entries))]
		gone := remove(e.path, tree)
		info := ""
		switch f.IntN(9) {
		case 0, 1:
			tree = f.w.write(tree, files{f.path(): f.body()})
		case 2, 3, 4:
			tree = f.w.write(tree, files{e.path: f.body()})
		case 5:
			info = gone
		case 6, 7:
			info = gone + fmt.Sprintf("%s %s\t%s\x00", e.newMode, e.newOID, f.path())
		case 8:
			from, to := f.path(), f.path()
			from, to = from[:strings.LastIndex(from, "/")+1], to[:strings.LastIndex(to, "/")+1]
			if from == "" || from == to {
				continue
			}
			for _, e := range entries {
				if rest, ok := strings.CutPrefix(e.path, from); ok {
					info += remove(e.path, tree)
					info += fmt.Sprintf("%s %s\t%s\x00", e.newMode, e.newOID, to+rest)
				}
			}
		}
		tree, err = f.w.o.updateTree(tree, []byte(info))
		skipGitCrash(t, err)
		if err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

// Random replays give the same results with and without earlier ones. Set
// REBASEBOT_REPLAY_FUZZ to a number of rounds to run more of them, from the
// seed REBASEBOT_REPLAY_SEED or a random one.
func TestReuseMatchesFullRunOnRandomCarries(t *testing.T) {
	t.Parallel()
	rounds, first := 40, uint64(0)
	if v, err := strconv.Atoi(os.Getenv("REBASEBOT_REPLAY_FUZZ")); err == nil {
		rounds, first = v, rand.Uint64()
	}
	if v, err := strconv.ParseUint(os.Getenv("REBASEBOT_REPLAY_SEED"), 10, 64); err == nil {
		first = v
	}
	pol := policy.Policy{
		Regenerate: &policy.Command{Outputs: []string{"c/1"}, Line: 1},
		Rules: []policy.Rule{
			{Paths: []string{"a/**"}, As: policy.RuleUnion, Line: 2},
			{Paths: []string{"b/**"}, As: policy.RuleOwned, Line: 3},
			{Paths: []string{"c/**"}, As: policy.RuleGenerated, Line: 4},
		},
	}
	type tally struct {
		reused   int
		outcomes []report.CarryOutcome
		// same are the outcomes taken on the same parent after an edit.
		same []report.CarryOutcome
	}
	tallies := make([]tally, rounds)
	t.Run("rounds", func(t *testing.T) {
		for n := range rounds {
			seed := first + uint64(n)
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				f := fuzzer{rand.New(rand.NewPCG(seed, 1)), newTreeWriter(t)}
				g := f.w.o.g
				base := f.w.write("", nil)
				for range 12 {
					base = f.w.write(base, files{f.path(): f.body()})
				}
				start := f.edit(base, 5)
				var cs []report.Carry
				for i := range 6 {
					tree := f.edit(base, 2)
					cs = append(cs, report.Carry{SHA: fmt.Sprintf("%040d", i+1), Subject: fmt.Sprintf("carry %d", i+1), BaseTree: base, Tree: tree})
					sameTreeChanges(t, f.w.o, base, tree)
					sameTreeChanges(t, f.w.o, start, tree)
					base = tree
				}
				p := policy.Policy{}
				if f.IntN(2) == 0 {
					p = pol
				}
				prev, err := Run(g, start, cs, nil, p, nil, testLabels(cs))
				skipGitCrash(t, err)
				if err != nil {
					t.Fatal(err)
				}
				trees := map[int]uint64{}
				for range 3 {
					// Decide the first carry differently, and at times others.
					// Some resolutions stay from the replay before.
					fixes := map[int]Fix{}
					for i := range cs {
						if f.IntN(3) == 0 {
							delete(trees, i)
						}
					}
					for i := 0; i < len(cs); i += 2 + f.IntN(8) {
						delete(trees, i)
						switch f.IntN(6) {
						case 0:
							fixes[i] = Fix{Drop: true, Evidence: "dropped"}
						case 1, 2:
							// The later carries get their earlier parents back.
							fixes[i] = Fix{Tree: prev[i].FinalTree, Evidence: "accepted"}
						default:
							trees[i] = f.Uint64()
						}
					}
					fix := func(i int, parent string) Fix {
						if s, ok := trees[i]; ok {
							// Most edits are small changes to the earlier result.
							e := fuzzer{rand.New(rand.NewPCG(s, 2)), f.w}
							if i == 0 {
								parent = prev[0].FinalTree
							}
							return Fix{Tree: e.edit(parent, 2), Evidence: "resolved"}
						}
						return fixes[i]
					}
					reused := compare(t, g, start, cs, fix, p, nil, prev)
					tallies[n].reused += len(reused)
					for _, i := range reused {
						tallies[n].outcomes = append(tallies[n].outcomes, prev[i-1].Outcome)
					}
					next, err := RunWithPrefix(g, start, cs, fix, p, nil, testLabels(cs), prev)
					if err != nil {
						t.Fatal(err)
					}
					edited := false
					for i, r := range next {
						decided := fix(i, r.ParentTree)
						same := !decided.Drop && canReuse(prev[i], cs[i], r.ParentTree, decided, p, nil)
						if edited && same {
							tallies[n].same = append(tallies[n].same, r.Outcome)
						}
						edited = edited || !same
					}
					prev = next
				}
			})
		}
	})
	total := 0
	outcomes, same := map[report.CarryOutcome]int{}, map[report.CarryOutcome]int{}
	for _, c := range tallies {
		total += c.reused
		for _, o := range c.outcomes {
			outcomes[o]++
		}
		for _, o := range c.same {
			same[o]++
		}
	}
	t.Logf("reused %d results of %d carries: %v, and on the same parent %v", total, 3*6*rounds, outcomes, same)
	if rounds >= 40 && (outcomes[report.Clean] == 0 || outcomes[report.Pending] == 0) {
		t.Errorf("too few results were reused: %v", outcomes)
	}
	if rounds >= 40 && (same[report.Clean] == 0 || same[report.Pending] == 0 || same[report.Proposed] == 0) {
		t.Errorf("too few results were reused on the same parent: %v", same)
	}
}

// A directory that the parent lost can have been renamed, and a deletion
// anywhere can change where Git thinks it went.
func TestDeltaIndependentOfAdditionInLostDirectory(t *testing.T) {
	t.Parallel()
	w := newTreeWriter(t)
	base := w.write("", files{"s/1": "same\n", "p/x": "same\n", "k/1": "k\n"})
	from := w.write(base, files{"s/1": "-", "q/x": "same\n"})
	d, err := newDelta(w.o, from, w.write(from, files{"p/x": "-"}))
	if err != nil || !d.usable {
		t.Fatal(d, err)
	}
	for path, want := range map[string]bool{"s/new": false, "k/new": true, "new/dir/f": true} {
		own, err := w.o.treeChanges(base, w.write(base, files{path: "n\n"}))
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := d.independent(w.o, own, base); err != nil || ok != want {
			t.Errorf("%s: got %v %v, want %v", path, ok, err, want)
		}
	}
}
