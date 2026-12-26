package verify

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// vendorTree is a repository that vendors two files each of a.example/a
// and b.example/b at the versions given, as go mod vendor writes them.
// changes then replace files, and an empty one removes the file.
func vendorTree(a, b string, changes map[string]string) map[string]string {
	files := map[string]string{
		"go.mod":             "module m\n\ngo 1.24\n\nrequire (\n\ta.example/a " + a + "\n\tb.example/b " + b + " // indirect\n)\n",
		"vendor/modules.txt": "# a.example/a " + a + "\n## explicit; go 1.24\na.example/a\na.example/a/sub\n# b.example/b " + b + "\n## explicit\nb.example/b\n",
		"main.go":            numbered("main", 9),
	}
	for m, v := range map[string]string{"a.example/a": a, "b.example/b": b} {
		files["vendor/"+m+"/one.go"] = numbered(m+" one "+v, 9)
		files["vendor/"+m+"/LICENSE"] = numbered(m+" license "+v, 9)
	}
	files["vendor/a.example/a/sub/two.go"] = numbered("two "+a, 9)
	maps.Copy(files, changes)
	maps.DeleteFunc(files, func(_, body string) bool { return body == "" })
	return files
}

// vendored checks a carry and groups its findings.
func vendored(t *testing.T, b, c, p, r map[string]string) []report.Check {
	t.Helper()
	v, ts := verifier(t, b, c, p, r)
	checks, err := v.Carry(Change{Base: ts[0], Tree: ts[1]}, ts[2], ts[3])
	if err != nil {
		t.Fatal(err)
	}
	checks, err = v.Vendored(checks, ts[1], Side{"the result", ts[3]}, Side{"the original", ts[1]}, Side{"the original's parent", ts[0]}, Side{"the parent", ts[2]})
	if err != nil {
		t.Fatal(err)
	}
	return checks
}

var allOfA = []string{"vendor/a.example/a/LICENSE", "vendor/a.example/a/one.go", "vendor/a.example/a/sub/two.go"}

func TestVendoredGroupsFilesOfModulesAtAnotherVersion(t *testing.T) {
	t.Parallel()
	got := vendored(t, vendorTree("v1.0.0", "v1.0.0", nil), vendorTree("v1.1.0", "v1.0.0", nil), vendorTree("v1.2.0", "v1.0.0", nil), vendorTree("v1.3.0", "v1.0.0", nil))
	i := slices.IndexFunc(got, func(c report.Check) bool { return c.Name == CheckVendored })
	if i < 0 {
		t.Fatalf("no group in %+v", got)
	}
	c := got[i]
	if c.Result != report.Flag || c.Path != "" || !slices.Equal(c.Paths, allOfA) || !strings.Contains(c.Evidence, "6 findings in 3 files under vendor come from 1 Go module:") {
		t.Errorf("group %+v", c)
	}
	if want := "a.example/a v1.3.0, v1.1.0 in the original, v1.0.0 in the original's parent, v1.2.0 in the parent (3 files)"; !slices.Equal(c.Lines, []string{want}) {
		t.Errorf("modules %q, want %q", c.Lines, want)
	}
	// What chose the version is a person's to review, never grouped.
	for _, p := range []string{"go.mod", "vendor/modules.txt"} {
		if len(flagsOn(got, p)) == 0 {
			t.Errorf("%s is not flagged on its own: %v", p, flagged(got))
		}
	}
	if n := len(flagged(got)); n != 5 {
		t.Errorf("%d findings %v", n, flagged(got))
	}
}

// Each case hides a real loss among the files of a module that moved to
// another version. The loss must stay flagged on its own path.
func TestVendoredKeepsWhatVersionsDoNotExplain(t *testing.T) {
	t.Parallel()
	const one, two = "vendor/a.example/a/one.go", "vendor/b.example/b/one.go"
	patched := numbered("b.example/b one v1.0.0", 9) + "fork patch\n"
	mod := func(a, b string, change ...string) string {
		return strings.NewReplacer(change...).Replace(vendorTree(a, b, nil)["go.mod"])
	}
	list := func(a, b string, change ...string) string {
		return strings.NewReplacer(change...).Replace(vendorTree(a, b, nil)["vendor/modules.txt"])
	}
	onlySub := func(a, b string) string { return list(a, b, "\nb.example/b\n", "\nb.example/b/sub\n") }
	for _, c := range []struct {
		name string
		// b, c, p and r change the trees around a.example/a's move from
		// v1.0.0 to v1.1.0 in the original and v1.3.0 in the result.
		b, c, p, r map[string]string
		// version is b.example/b's in the parent and result.
		version string
		lost    string
		// alone lists files of the moved module the case also keeps apart.
		alone []string
	}{
		{name: "a hand-written file loses the carry's line", c: map[string]string{"main.go": numbered("main", 9) + "fork\n"}, p: map[string]string{"main.go": numbered("main", 8)}, r: map[string]string{"main.go": numbered("main", 8)}, lost: "main.go"},
		{name: "a fork patch to a vendored file is re-vendored away", c: map[string]string{two: patched}, p: map[string]string{two: "other\n"}, lost: two},
		{name: "a fork patch is lost as its module moves", version: "v1.5.0", c: map[string]string{two: patched}, lost: two},
		{name: "a file is deleted while its package is in use", b: map[string]string{two: ""}, r: map[string]string{two: ""}, lost: two},
		{name: "a file is deleted after its module moved", version: "v1.5.0", r: map[string]string{two: ""}, lost: two},
		{name: "a file in a directory no package needs", version: "v1.5.0",
			b: map[string]string{"vendor/modules.txt": onlySub("v1.0.0", "v1.0.0")}, p: map[string]string{"vendor/modules.txt": onlySub("v1.2.0", "v1.5.0")},
			c: map[string]string{"vendor/modules.txt": onlySub("v1.1.0", "v1.0.0"), "vendor/b.example/b/x/x.go": numbered("x", 9)},
			r: map[string]string{"vendor/modules.txt": onlySub("v1.3.0", "v1.5.0")}, lost: "vendor/b.example/b/x/x.go"},
		{name: "a file no module accounts for", c: map[string]string{"vendor/c.example/c/c.go": numbered("c", 9)}, p: map[string]string{"vendor/c.example/c/c.go": "other\n"}, lost: "vendor/c.example/c/c.go"},
		{name: "a file in a package the module does not list", c: map[string]string{"vendor/a.example/extra.go": numbered("c", 9)}, p: map[string]string{"vendor/a.example/extra.go": "other\n"}, lost: "vendor/a.example/extra.go"},
		{name: "go.mod names another version than was vendored", r: map[string]string{"go.mod": mod("v1.2.0", "v1.0.0")}, lost: one, alone: allOfA},
		{name: "go.mod does not require an explicit module", r: map[string]string{"go.mod": mod("v1.3.0", "v1.0.0", "\ta.example/a v1.3.0\n", "")}, lost: one, alone: allOfA},
		{name: "the module is replaced by a directory that lacks the file", r: map[string]string{
			"go.mod":             mod("v1.3.0", "v1.0.0") + "replace a.example/a => ./a\n",
			"vendor/modules.txt": list("v1.3.0", "v1.0.0", "a.example/a v1.3.0", "a.example/a v1.3.0 => ./a")}, lost: one, alone: allOfA},
		{name: "the module is replaced by a directory outside the repository", r: map[string]string{
			"go.mod":             mod("v1.3.0", "v1.0.0") + "replace a.example/a => ../a\n",
			"vendor/modules.txt": list("v1.3.0", "v1.0.0", "a.example/a v1.3.0", "a.example/a v1.3.0 => ../a")}, lost: one, alone: allOfA},
		{name: "go.mod replaces a module and modules.txt does not", r: map[string]string{"go.mod": mod("v1.3.0", "v1.0.0") + "replace a.example/a => c.example/c v1.0.0\n"}, lost: one, alone: allOfA},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := c.version
			if v == "" {
				v = "v1.0.0"
			}
			got := vendored(t, vendorTree("v1.0.0", "v1.0.0", c.b), vendorTree("v1.1.0", "v1.0.0", c.c), vendorTree("v1.2.0", v, c.p), vendorTree("v1.3.0", v, c.r))
			if len(flagsOn(got, c.lost)) == 0 {
				t.Errorf("%s is not flagged on its own: %v", c.lost, flagged(got))
			}
			var grouped []string
			for _, f := range got {
				if f.Name == CheckVendored {
					grouped = append(grouped, f.Paths...)
				}
			}
			if slices.Contains(grouped, c.lost) {
				t.Errorf("%s is grouped", c.lost)
			}
			for _, p := range allOfA {
				if want := !slices.Contains(c.alone, p); slices.Contains(grouped, p) != want {
					t.Errorf("%s grouped: %v, want %v", p, !want, want)
				}
			}
		})
	}
}

// The trees all name other versions, so only the fork's history tells a
// patch from the module's own changes.
func TestVendoredKeepsWhatAForkCommitPatched(t *testing.T) {
	t.Parallel()
	const one, patch = "vendor/a.example/a/one.go", "verifyServerCertificate()\n"
	at := func(v, extra string) map[string]string {
		return vendorTree(v, "v1.0.0", map[string]string{one: numbered("a.example/a one "+v, 9) + extra})
	}
	cut := vendorTree("v1.1.0", "v1.0.0", map[string]string{one: numbered("a.example/a one v1.1.0", 8)})
	base, moved, patched := at("v1.0.0", ""), at("v1.1.0", ""), at("v1.1.0", patch)
	// Without one.go: its package is in use in the first and not in the second.
	lacking, unused := at("v1.1.0", ""), at("v1.1.0", "")
	delete(lacking, one)
	delete(unused, one)
	unused["vendor/modules.txt"] = strings.Replace(unused["vendor/modules.txt"], "\na.example/a\n", "\n", 1)
	for _, c := range []struct {
		name string
		// fork is the fork's history, one tree for each commit.
		fork   []map[string]string
		result map[string]string
		alone  bool
	}{
		{name: "the patch is lost", fork: []map[string]string{moved, patched}, result: at("v1.3.0", ""), alone: true},
		{name: "the patch is there", fork: []map[string]string{moved, patched}, result: at("v1.3.0", patch)},
		{name: "the fork took its patch back", fork: []map[string]string{moved, patched, moved}, result: at("v1.3.0", "")},
		{name: "a line the fork took out is back", fork: []map[string]string{moved, cut}, result: at("v1.3.0", "a.example/a one v1.1.0 8\n"), alone: true},
		{name: "the version moved in the same commit", fork: []map[string]string{patched}, result: at("v1.3.0", "")},
		{name: "the file came with its package", fork: []map[string]string{unused, moved}, result: at("v1.3.0", "")},
		{name: "the fork added the file to a package in use", fork: []map[string]string{lacking, moved}, result: at("v1.3.0", ""), alone: true},
		{name: "a patch from before the version moved", fork: []map[string]string{at("v1.0.0", patch), patched}, result: at("v1.3.0", ""), alone: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v, ts := verifier(t, append([]map[string]string{base, at("v1.2.0", ""), c.result}, c.fork...)...)
			commit := func(tree string, parent ...string) string {
				args := append([]string{"-c", "user.name=x", "-c", "user.email=x@x", "commit-tree", "-m", "x", tree}, parent...)
				sha, err := v.g.Out(args...)
				if err != nil {
					t.Fatal(err)
				}
				return sha
			}
			from := commit(ts[0])
			tip := from
			for _, tree := range ts[3:] {
				tip = commit(tree, "-p", tip)
			}
			v.ForkRange = from + ".." + tip
			fork := ts[len(ts)-1]
			got, err := v.Final(Change{Base: ts[0], Tree: fork}, nil, ts[1], ts[2])
			if err != nil {
				t.Fatal(err)
			}
			got, err = v.Vendored(got, fork, Side{"the final tree", ts[2]}, Side{"the new upstream", ts[1]}, Side{"the destination", fork}, Side{"their merge base", ts[0]})
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(got, func(c report.Check) bool { return c.Name == CheckVendored })
			if i < 0 || slices.Contains(got[i].Paths, one) == c.alone || (len(flagsOn(got, one)) > 0) != c.alone {
				t.Errorf("findings %v, want %s on its own: %v", flagged(got), one, c.alone)
			}
			if i >= 0 && !slices.Contains(got[i].Paths, allOfA[0]) {
				t.Errorf("%s is not grouped: %v", allOfA[0], flagged(got))
			}
		})
	}
}

// A module replaced by a directory of the repository is vendored as a
// copy. The copies are grouped while they are copies, and their source is
// checked on its own path.
func TestVendoredGroupsCopiesOfTheRepositorysOwnDirectory(t *testing.T) {
	t.Parallel()
	const src, dst, other = "lib/one.go", "vendor/a.example/a/one.go", "vendor/a.example/a/sub/two.go"
	set := func(one, copied string) map[string]string {
		files := vendorTree("v1.0.0", "v1.0.0", map[string]string{dst: copied, src: one, "lib/sub/two.go": one, other: copied, "vendor/a.example/a/LICENSE": ""})
		files["go.mod"] += "replace a.example/a => ./lib\n"
		files["vendor/modules.txt"] = strings.Replace(files["vendor/modules.txt"], "a.example/a v1.0.0", "a.example/a v1.0.0 => ./lib", 1)
		return files
	}
	b, c, p := numbered("lib", 9), numbered("lib", 9)+"fork line\n", "upstream line\n"+numbered("lib", 9)
	got := vendored(t, set(b, b), set(c, c), set(p, p), set(p, p))
	i := slices.IndexFunc(got, func(c report.Check) bool { return c.Name == CheckVendored })
	if i < 0 || !slices.Equal(got[i].Paths, []string{dst, other}) || len(flagsOn(got, src)) == 0 {
		t.Errorf("findings %v, want the copies grouped and %s flagged", flagged(got), src)
	}
	// The copy lost the fork's line and its source did not.
	got = vendored(t, set(b, b), set(c, c), set(p, p), set(p+"fork line\n", p))
	if len(flagsOn(got, dst)) == 0 || len(flagsOn(got, src)) != 0 {
		t.Errorf("findings %v, want %s flagged on its own", flagged(got), dst)
	}
}

// go work vendor takes versions from every module go.work uses, and a
// module of the workspace is the repository's own code.
func TestVendoredReadsWorkspaces(t *testing.T) {
	t.Parallel()
	set := func(v, lost string, change map[string]string) map[string]string {
		files := vendorTree(v, "v1.0.0", map[string]string{"vendor/b.example/b/one.go": lost})
		files["sub/go.mod"] = files["go.mod"]
		files["go.mod"] = "module m\n"
		files["go.work"] = "go 1.24\n\nuse (\n\t.\n\t./sub\n)\n"
		files["vendor/modules.txt"] = "## workspace\n" + files["vendor/modules.txt"]
		maps.Copy(files, change)
		return files
	}
	grouped := func(cs []report.Check) []string {
		if i := slices.IndexFunc(cs, func(c report.Check) bool { return c.Name == CheckVendored }); i >= 0 {
			return cs[i].Paths
		}
		return nil
	}
	const two = "vendor/b.example/b/one.go"
	got := vendored(t, set("v1.0.0", "b\n", nil), set("v1.1.0", "b\npatch\n", nil), set("v1.2.0", "b\n", nil), set("v1.3.0", "b\n", nil))
	if !slices.Equal(grouped(got), allOfA) || len(flagsOn(got, two)) == 0 {
		t.Errorf("findings %v, grouped %v", flagged(got), grouped(got))
	}
	// Go refuses a use without a directory, but a fork's history can hold one.
	broken := map[string]string{"go.work": "go 1.24\n\nuse\n"}
	got = vendored(t, set("v1.0.0", "b\n", nil), set("v1.1.0", "b\n", broken), set("v1.2.0", "b\n", nil), set("v1.3.0", "b\n", nil))
	if len(grouped(got)) != 0 || len(flagsOn(got, allOfA[0])) == 0 {
		t.Errorf("findings %v, grouped %v though go.work names no go.mod", flagged(got), grouped(got))
	}
	stale := map[string]string{"sub/go.mod": vendorTree("v1.4.0", "v1.0.0", nil)["go.mod"]}
	got = vendored(t, set("v1.0.0", "b\n", nil), set("v1.1.0", "b\n", nil), set("v1.2.0", "b\n", nil), set("v1.3.0", "b\n", stale))
	if len(grouped(got)) != 0 {
		t.Errorf("grouped %v though no go.mod names the vendored version", grouped(got))
	}
}

// A directory called vendor that Go did not write is ordinary code.
func TestVendoredNeedsModulesTxt(t *testing.T) {
	t.Parallel()
	set := func(v string) map[string]string {
		files := vendorTree(v, "v1.0.0", nil)
		delete(files, "vendor/modules.txt")
		return files
	}
	got := vendored(t, set("v1.0.0"), set("v1.1.0"), set("v1.2.0"), set("v1.3.0"))
	for _, p := range allOfA {
		if len(flagsOn(got, p)) == 0 {
			t.Errorf("%s is not flagged on its own: %v", p, flagged(got))
		}
	}
}

// Policy already decided a note, so it never joins an open flag. A flag
// on files every tree holds alike, such as one about their mode, has
// another cause than their module's version.
func TestVendoredLeavesOtherCausesAlone(t *testing.T) {
	t.Parallel()
	v, ts := verifier(t, vendorTree("v1.0.0", "v1.0.0", nil), vendorTree("v1.1.0", "v1.0.0", nil))
	for _, c := range []struct {
		level  report.Level
		parent string
	}{{report.Note, ts[0]}, {report.Flag, ts[1]}} {
		var cs []report.Check
		for _, p := range allOfA {
			cs = append(cs, report.Check{Name: CheckIntent, Result: c.level, Path: p})
		}
		got, err := v.Vendored(cs, "", Side{"the result", ts[1]}, Side{"the parent", c.parent})
		if err != nil || len(got) != len(cs) || got[0].Path != allOfA[0] {
			t.Errorf("%v: %v %+v", c, err, got)
		}
	}
}

// Files leave with a package the result no longer uses, at one version.
func TestVendoredGroupsPackagesNoLongerUsed(t *testing.T) {
	t.Parallel()
	const two, three = "vendor/a.example/a/sub/two.go", "vendor/a.example/a/sub/three.go"
	without := vendorTree("v1.0.0", "v1.0.0", nil)
	delete(without, two)
	without["vendor/modules.txt"] = strings.Replace(without["vendor/modules.txt"], "a.example/a/sub\n", "", 1)
	got := vendored(t, without, vendorTree("v1.0.0", "v1.0.0", map[string]string{three: numbered("three", 9)}), without, without)
	i := slices.IndexFunc(got, func(c report.Check) bool { return c.Name == CheckVendored })
	if i < 0 || !slices.Equal(got[i].Paths, []string{three, two}) {
		t.Fatalf("findings %+v", got)
	}
	if want := "a.example/a v1.0.0 without its package, v1.0.0 in the original (2 files)"; !slices.Equal(got[i].Lines, []string{want}) {
		t.Errorf("modules %q, want %q", got[i].Lines, want)
	}
}
