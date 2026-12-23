package verify

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// CheckVendored is one finding for every vendored file that differs only
// because its Go module is at another version.
const CheckVendored = "vendored-modules"

// Side is a tree a finding compares, and what to call it in evidence.
type Side struct {
	Name, Tree string
}

// edit is one change of a vendored file by a commit of the fork that left
// the file's module at its version.
type edit struct{ old, new entry }

// Vendored gathers the flags on vendored files that one cause explains
// into one flag, which names the modules and lists every path. The cause
// is a Go module at another version, or with other packages in use, in
// result than in others, as each tree's own vendor/modules.txt and go.mod
// say. A path under vendor/ is never reason enough. The flag stays open:
// this compares trees with each other, not with the published modules.
//
// A file stays on its own when anything contradicts the cause:
//   - two trees name one version of its module and hold different bytes, or
//     one lacks the file while it still uses the package. Someone edited
//     the vendored copy, so its lines may exist nowhere else.
//   - a tree that has it does not vendor a module it could come from.
//   - go.mod and vendor/modules.txt disagree on the module. For go work
//     vendor, go.work and the go.mod files it uses decide.
//   - its module is replaced by a directory of the repository and the file
//     is not the same as its source there. A copy of the source hides
//     nothing, since the source is checked on its own path.
//   - a commit in ForkRange edited the file and left the module at its
//     version, and the result lacks what fork still has of that edit. No
//     two of the trees need to share a version for it.
//
// fork is the tree among the others that holds the fork's changes.
func (v *Verifier) Vendored(cs []report.Check, fork string, result Side, others ...Side) ([]report.Check, error) {
	sides := append([]Side{result}, others...)
	files, err := v.vendoredFiles(cs, sides)
	if err != nil {
		return nil, err
	}
	type cause struct{ root, commit string }
	groups := map[cause]*vendorGroup{}
	in := map[int]cause{}
	for i, c := range cs {
		f := files[c.Path]
		if f == nil || !groupable(c) {
			continue
		}
		module, states := f.explain()
		if module == "" {
			continue
		}
		if j := slices.IndexFunc(sides, func(s Side) bool { return s.Tree == fork }); j > 0 {
			if lost, err := v.lostEdit(f, c.Path, f.entries[j]); err != nil {
				return nil, err
			} else if lost {
				continue
			}
		}
		k := cause{f.root, c.Commit}
		if groups[k] == nil {
			groups[k] = &vendorGroup{paths: map[string]bool{}, modules: map[string]map[string]bool{}}
		}
		groups[k].add(c.Path, module+" "+describe(states, sides))
		in[i] = k
	}
	out := make([]report.Check, 0, len(cs))
	for i, c := range cs {
		k, ok := in[i]
		switch {
		case !ok || len(groups[k].paths) < 2:
			out = append(out, c)
		case !groups[k].done:
			groups[k].done = true
			out = append(out, groups[k].check(k.root, k.commit))
		}
	}
	return out, nil
}

// lostEdit reports whether the result lacks an edit of the file that a
// commit in ForkRange made and fork, the file on the fork's side, still has.
func (v *Verifier) lostEdit(f *vendoredFile, p string, fork entry) (bool, error) {
	byPath, err := v.edits(f.root)
	if err != nil || len(byPath[p]) == 0 || fork == f.entries[0] {
		return false, err
	}
	has, err := v.text(fork)
	if err != nil {
		return false, err
	}
	kept, err := v.text(f.entries[0])
	if err != nil {
		return false, err
	}
	ours, result := counts(has), counts(kept)
	for _, e := range byPath[p] {
		a, err := v.text(e.old)
		if err != nil {
			return false, err
		}
		b, err := v.text(e.new)
		if err != nil {
			return false, err
		}
		hs := diff(a, b)
		was, is, added := counts(a), counts(b), addedLines(b, hs)
		// Lines that are new to the file say more than a brace does.
		if fresh := maps.Clone(added); len(fresh) > 0 {
			maps.DeleteFunc(fresh, func(l string, _ int) bool { return was[l] > 0 })
			if len(fresh) > 0 {
				added = fresh
			}
		}
		for l := range added {
			if ours[l] > result[l] {
				return true, nil
			}
		}
		for l := range removedLines(a, hs) {
			if is[l] == 0 && ours[l] == 0 && result[l] > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// edits lists by path what the commits in ForkRange changed below a vendor
// directory without moving the module. A file that came or went with a
// package of the module is no edit. Every merge is left out: a branch it
// brought in has its own commits.
func (v *Verifier) edits(root string) (map[string][]edit, error) {
	if es, ok := v.edited[root]; ok || v.ForkRange == "" {
		return es, nil
	}
	es := map[string][]edit{}
	commits, err := v.g.Lines("rev-list", "--no-merges", "--parents", v.ForkRange, "--", root)
	if err != nil {
		return nil, err
	}
	for _, line := range commits {
		sha, parent, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		cs, err := changes(v.g, parent, sha)
		if err != nil {
			return nil, err
		}
		was, err := v.vendorModules(parent, root)
		if err != nil {
			return nil, err
		}
		is, err := v.vendorModules(sha, root)
		if err != nil {
			return nil, err
		}
		if was == nil || is == nil {
			continue
		}
		for _, c := range cs {
			rel, ok := strings.CutPrefix(c.Path, root+"/")
			if !ok {
				continue
			}
			a, b := was.owner(rel), is.owner(rel)
			if a == nil || b == nil || a.id() != b.id() || a.dir != "" {
				continue
			}
			// go mod vendor adds and removes files with the packages in use.
			e := edit{entryOf(c.OldMode, c.OldOID), entryOf(c.NewMode, c.NewOID)}
			dir := path.Dir(rel)
			before, after := a.using(dir), b.using(dir)
			slices.Sort(before)
			slices.Sort(after)
			if len(before) == 0 || len(after) == 0 || (e.old.oid == "" || e.new.oid == "") && !slices.Equal(before, after) {
				continue
			}
			es[c.Path] = append(es[c.Path], e)
		}
	}
	v.edited[root] = es
	return es, nil
}

func groupable(c report.Check) bool {
	return c.Result == report.Flag && c.Accepted == nil && (c.Name == CheckUpstream || c.Name == CheckIntent)
}

type vendorGroup struct {
	findings int
	paths    map[string]bool
	// modules holds the paths behind each line about a module.
	modules map[string]map[string]bool
	done    bool
}

func (g *vendorGroup) add(p, line string) {
	g.findings++
	g.paths[p] = true
	if g.modules[line] == nil {
		g.modules[line] = map[string]bool{}
	}
	g.modules[line][p] = true
}

func (g *vendorGroup) check(root, commit string) report.Check {
	c := report.Check{Name: CheckVendored, Result: report.Flag, Commit: commit}
	for p := range g.paths {
		c.Paths = append(c.Paths, p)
	}
	sort.Strings(c.Paths)
	names := map[string]bool{}
	for line := range g.modules {
		c.Lines = append(c.Lines, line)
		name, _, _ := strings.Cut(line, " ")
		names[name] = true
	}
	// The modules behind most files come first.
	sort.Slice(c.Lines, func(i, j int) bool {
		a, b := c.Lines[i], c.Lines[j]
		if m, n := len(g.modules[a]), len(g.modules[b]); m != n {
			return m > n
		}
		return a < b
	})
	for i, line := range c.Lines {
		c.Lines[i] = fmt.Sprintf("%s (%s)", line, count(len(g.modules[line]), "file"))
	}
	where := path.Dir(root)
	if where == "." {
		where = "the repository's root"
	}
	c.Evidence = fmt.Sprintf("%s in %s under %s come from %s: go.mod and %s/modules.txt name another version of each, or other packages, than the trees compared with, or a directory of this repository that the files are copies of. The files were not compared with the published modules. `go mod vendor` in %s changes nothing when they match, but it cannot show a fork's patch that is gone: a file is listed on its own when a commit of the fork patched it without moving the module, and not when one commit did both",
		count(g.findings, "finding"), count(len(g.paths), "file"), root, count(len(names), "Go module"), root, where)
	return c
}

// describe says what the result holds of a module and where the other
// trees differ.
func describe(states []string, sides []Side) string {
	var b strings.Builder
	b.WriteString(states[0])
	for i := 1; i < len(states); i++ {
		if states[i] == states[0] || slices.Contains(states[1:i], states[i]) {
			continue
		}
		var where []string
		for j := i; j < len(states); j++ {
			if states[j] == states[i] {
				where = append(where, sides[j].Name)
			}
		}
		fmt.Fprintf(&b, ", %s in %s", states[i], strings.Join(where, " and "))
	}
	return b.String()
}

// vendoredFile is one flagged path under a vendor directory, as each tree
// holds it.
type vendoredFile struct {
	root, rel string
	entries   []entry
	modules   []*modules
	// sources are the files a tree copies it from, where its module is
	// replaced by a directory of the repository.
	sources []entry
}

// vendoredFiles looks up the flagged paths under a directory named vendor
// that has a modules.txt in one of the trees.
func (v *Verifier) vendoredFiles(cs []report.Check, sides []Side) (map[string]*vendoredFile, error) {
	files := map[string]*vendoredFile{}
	var paths []string
	for _, c := range cs {
		if !groupable(c) || files[c.Path] != nil {
			continue
		}
		parts := strings.Split(c.Path, "/")
		n := slices.Index(parts, "vendor")
		if n < 0 || len(parts) < n+3 {
			continue
		}
		f := &vendoredFile{root: strings.Join(parts[:n+1], "/"), rel: strings.Join(parts[n+1:], "/")}
		for _, s := range sides {
			m, err := v.vendorModules(s.Tree, f.root)
			if err != nil {
				return nil, err
			}
			f.modules = append(f.modules, m)
		}
		if slices.ContainsFunc(f.modules, func(m *modules) bool { return m != nil }) {
			files[c.Path] = f
			paths = append(paths, c.Path)
		}
	}
	for _, s := range sides {
		es, err := entries(v.g, s.Tree, paths)
		if err != nil {
			return nil, err
		}
		for i, p := range paths {
			files[p].entries = append(files[p].entries, es[i])
		}
	}
	for i, s := range sides {
		var copied []string
		var of []*vendoredFile
		for _, p := range paths {
			f := files[p]
			f.sources = append(f.sources, entry{})
			if f.modules[i] == nil {
				continue
			}
			if m := f.modules[i].owner(f.rel); m != nil && m.dir != "" {
				// A directory outside the repository is not in its trees.
				if src := path.Join(path.Dir(f.root), m.dir, strings.TrimPrefix(f.rel, m.path+"/")); !strings.HasPrefix(src, "../") {
					copied = append(copied, src)
					of = append(of, f)
				}
			}
		}
		es, err := entries(v.g, s.Tree, copied)
		if err != nil {
			return nil, err
		}
		for j, f := range of {
			f.sources[i] = es[j]
		}
	}
	return files, nil
}

// explain names the module the file belongs to and what each tree holds
// of it, or returns "" when the versions do not account for the file.
func (f *vendoredFile) explain() (string, []string) {
	name := ""
	states := make([]string, len(f.entries))
	content := map[string]entry{}
	packages := map[string][]string{}
	for i, e := range f.entries {
		if e.oid == "" {
			continue
		}
		if f.modules[i] == nil || !e.file() {
			return "", nil
		}
		m := f.modules[i].owner(f.rel)
		if m == nil || !m.sound {
			return "", nil
		}
		used := m.using(path.Dir(f.rel))
		if len(used) == 0 {
			return "", nil
		}
		packages[m.id()] = append(packages[m.id()], used...)
		if name == "" {
			name = m.path
		}
		states[i] = m.source
		if m.dir != "" {
			// go mod vendor copies content and not the executable bit.
			if f.sources[i].oid != e.oid {
				return "", nil
			}
			continue
		}
		if had, ok := content[m.id()]; ok && had != e {
			return "", nil
		}
		content[m.id()] = e
	}
	for i, e := range f.entries {
		if e.oid != "" {
			continue
		}
		if f.modules[i] == nil {
			states[i] = "nothing vendored"
			continue
		}
		m := f.modules[i].owner(f.rel)
		if m == nil {
			states[i] = "unused"
			continue
		}
		used := slices.ContainsFunc(packages[m.id()], func(p string) bool { return m.packages[p] })
		if !m.sound || used && (m.dir == "" || f.sources[i].oid != "") {
			return "", nil
		}
		states[i] = m.source
		if len(packages[m.id()]) > 0 && !used {
			states[i] += " without its package"
		}
	}
	// Copies of the repository's own directory change with it.
	copied := slices.ContainsFunc(f.sources, func(e entry) bool { return e.oid != "" })
	if !copied && !slices.ContainsFunc(states, func(s string) bool { return s != states[0] }) {
		return "", nil
	}
	return name, states
}

// modules is what one tree's vendor/modules.txt says it vendors.
type modules struct {
	byPath map[string]*module
}

type module struct {
	path string
	// version is the one modules.txt selects, and source where the files
	// come from: the version, or the replacement and its version.
	version, source string
	packages        map[string]bool
	explicit        bool
	// dir is the directory that replaces it, relative to go.mod.
	dir string
	// sound is set when go.mod agrees.
	sound bool
}

// id names the published content of a module's files.
func (m *module) id() string { return m.path + " " + m.source }

// owner is the module a file of the vendor directory belongs to.
func (ms *modules) owner(rel string) *module {
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if m := ms.byPath[d]; m != nil {
			return m
		}
	}
	return nil
}

// using returns the packages that make go mod vendor copy the files in
// dir: the package itself, else the packages under it, whose license
// files it copies from every parent directory, else the nearest package
// above, which can embed files from its subdirectories.
func (m *module) using(dir string) []string {
	if m.packages[dir] {
		return []string{dir}
	}
	var under []string
	for p := range m.packages {
		if strings.HasPrefix(p, dir+"/") {
			under = append(under, p)
		}
	}
	if len(under) > 0 {
		return under
	}
	for d := dir; d != "." && d != path.Dir(m.path); d = path.Dir(d) {
		if m.packages[d] {
			return []string{d}
		}
	}
	return nil
}

// vendorModules reads what tree vendors in root, or returns nil when it
// has no modules.txt there.
func (v *Verifier) vendorModules(tree, root string) (*modules, error) {
	key := tree + ":" + root
	if ms, ok := v.vendor[key]; ok {
		return ms, nil
	}
	dir := path.Dir(root)
	list, err := v.texts(tree, root+"/modules.txt")
	if err != nil {
		return nil, err
	}
	var ms *modules
	if list[0] != "" {
		mod := goMod{map[string][]string{}, map[string]string{}, nil}
		names := []string{path.Join(dir, "go.mod")}
		if strings.HasPrefix(list[0], "## workspace") {
			// go work vendor takes the versions from every module in go.work.
			work, err := v.texts(tree, path.Join(dir, "go.work"))
			if err != nil {
				return nil, err
			}
			mod.parse(work[0])
			names = nil
			for _, use := range mod.use {
				names = append(names, path.Join(dir, use, "go.mod"))
			}
		}
		mods, err := v.texts(tree, names...)
		if err != nil {
			return nil, err
		}
		for _, text := range mods {
			mod.parse(text)
		}
		ms = parseModules(list[0], mod)
	}
	v.vendor[key] = ms
	return ms, nil
}

// texts reads files of a tree. One it lacks is empty.
func (v *Verifier) texts(tree string, paths ...string) ([]string, error) {
	es, err := entries(v.g, tree, paths)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(paths))
	for i, e := range es {
		if !e.file() {
			continue
		}
		data, err := v.obj.content(e)
		if err != nil {
			return nil, err
		}
		out[i] = string(data)
	}
	return out, nil
}

// parseModules reads vendor/modules.txt and marks the modules mod agrees
// with.
func parseModules(text string, mod goMod) *modules {
	ms := &modules{byPath: map[string]*module{}}
	var m *module
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "## "):
			if m != nil && strings.HasPrefix(line, "## explicit") {
				m.explicit = true
			}
		case strings.HasPrefix(line, "# "):
			m = nil
			f := strings.Fields(line[2:])
			// "# path => other" records a replacement that vendors nothing.
			if len(f) < 2 || f[1] == "=>" {
				continue
			}
			m = &module{path: f[0], version: f[1], source: f[1], packages: map[string]bool{}}
			if len(f) > 3 && f[2] == "=>" {
				m.source = strings.Join(f[2:], " ")
				if len(f) == 4 {
					m.dir = f[3]
				}
			}
			ms.byPath[m.path] = m
		case line != "" && m != nil:
			m.packages[line] = true
		}
	}
	for _, m := range ms.byPath {
		m.sound = mod.agrees(m)
	}
	return ms
}

// goMod holds the requirements and replacements of go.mod, or of go.work
// and every go.mod it uses. A replacement of one version has the key
// "path version".
type goMod struct {
	require map[string][]string
	replace map[string]string
	use     []string
}

// parse adds what a go.mod or go.work file says.
func (mod *goMod) parse(text string) {
	block := ""
	for line := range strings.Lines(text) {
		line, _, _ = strings.Cut(line, "//")
		f := strings.Fields(strings.ReplaceAll(line, `"`, ""))
		if len(f) == 0 {
			continue
		}
		switch {
		case f[0] == ")":
			block = ""
			continue
		case len(f) == 2 && f[1] == "(":
			block = f[0]
			continue
		case block == "":
			mod.add(f[0], f[1:])
			continue
		}
		mod.add(block, f)
	}
}

func (mod *goMod) add(directive string, f []string) {
	switch directive {
	case "require":
		if len(f) == 2 {
			mod.require[f[0]] = append(mod.require[f[0]], f[1])
		}
	case "replace":
		if i := slices.Index(f, "=>"); i > 0 {
			mod.replace[strings.Join(f[:i], " ")] = strings.Join(f[i:], " ")
		}
	case "use":
		mod.use = append(mod.use, f[0])
	}
}

// agrees reports whether go.mod selects what modules.txt says of m. go.mod files before Go 1.17 leave indirect
// modules out, and modules.txt then does not mark them explicit.
func (mod goMod) agrees(m *module) bool {
	want := mod.require[m.path]
	if len(want) > 0 && !slices.Contains(want, m.version) || len(want) == 0 && m.explicit {
		return false
	}
	source := m.version
	for _, k := range []string{m.path, m.path + " " + m.version} {
		if r, ok := mod.replace[k]; ok {
			source = r
		}
	}
	return source == m.source
}
