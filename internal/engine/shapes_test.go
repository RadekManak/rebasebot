package engine_test

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// text is a regular file with n numbered lines, of which edits replaces
// some.
func text(prefix string, n int, edits map[int]string) file {
	var b strings.Builder
	for i := range n {
		if l, ok := edits[i]; ok {
			b.WriteString(l + "\n")
			continue
		}
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}
	return file{modeFile, b.String()}
}

// with is t with changes put over it. An empty file removes its path.
func (t tree) with(changes tree) tree {
	out := maps.Clone(t)
	for _, p := range slices.Sorted(maps.Keys(changes)) {
		if f := changes[p]; f.mode == "" {
			delete(out, p)
		} else {
			out.put(p, f)
		}
	}
	return out
}

// repository writes base with one commit for each upstream and fork tree
// on top of it, checked out at the fork.
func repository(t *testing.T, base tree, upstream, fork []tree) string {
	t.Helper()
	h := &history{shapes: map[string]int{}}
	first := h.commit("base\n", base)
	h.onto, h.dest = first, first
	for i, u := range upstream {
		h.onto = h.commit(fmt.Sprintf("upstream %d\n", i+1), u, h.onto)
	}
	for i, f := range fork {
		h.dest = h.commit(fmt.Sprintf("carry %d\n", i+1), f, h.dest)
	}
	dir := filepath.Join(t.TempDir(), "repo")
	mkdir(t, dir)
	h.write(t, dir)
	return dir
}

func syncUpstream(t *testing.T, dir string) *report.Report {
	t.Helper()
	r, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// repair opens carry i, applies each git command in its worktree and
// continues.
func repair(t *testing.T, dir string, r *report.Report, i int, cmds ...[]string) *report.Report {
	t.Helper()
	n, err := engine.Next(dir, "", r.Results[i].Carry.SHA, false, "next")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		run(t, n.Repair.Worktree, nil, c...)
	}
	out, err := engine.Continue(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// repairWith opens carry i, writes files over its worktree and continues.
func repairWith(t *testing.T, dir string, r *report.Report, i int, files tree) *report.Report {
	t.Helper()
	n, err := engine.Next(dir, "", r.Results[i].Carry.SHA, false, "next")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		f, full := files[p], filepath.Join(n.Repair.Worktree, p)
		if err := os.RemoveAll(full); err != nil {
			t.Fatal(err)
		}
		switch f.mode {
		case "":
			continue
		case modeLink:
			err = os.Symlink(f.data, full)
		case modeExec:
			err = os.WriteFile(full, []byte(f.data), 0o755)
		default:
			err = os.WriteFile(full, []byte(f.data), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	run(t, n.Repair.Worktree, nil, "add", "-A")
	out, err := engine.Continue(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func wantOutcome(t *testing.T, r *report.Report, want report.Outcome) {
	t.Helper()
	if r.Outcome != want {
		t.Errorf("outcome %s, want %s\n%s", r.Outcome, want, evidence(r))
	}
}

// A maintainer's own Git settings choose nothing about a sync: each of
// these changes how Git merges, compares or prints.
func TestMaintainerSettingsDoNotChangeASync(t *testing.T) {
	t.Parallel()
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	crlf := func(f file) file { return file{f.mode, strings.ReplaceAll(f.data, "\n", "\r\n")} }
	base := tree{"dir/a.txt": body(nil), "dir/b.txt": text("b", 20, nil), "c.txt": text("c", 20, nil), "attr/x.txt": body(nil), "CASE.LOG": text("case", 20, nil),
		".gitattributes": {modeFile, "attr/* text\n*.log -merge\n"}}
	up := base.with(tree{"dir/a.txt": {}, "dir/b.txt": {}, "moved/a.txt": body(nil), "moved/b.txt": text("b", 20, nil), "attr/x.txt": crlf(body(nil)), "CASE.LOG": text("case", 20, map[int]string{3: "upstream"})})
	fork := base.with(tree{"dir/new.txt": text("new", 5, nil), "dir/a.txt": body(map[int]string{3: "fork"}), "attr/x.txt": body(map[int]string{5: "fork"}), "CASE.LOG": text("case", 20, map[int]string{15: "fork"})})
	want := syncUpstream(t, repository(t, base, []tree{up}, []tree{fork}))
	for _, set := range []string{"merge.directoryRenames=true", "merge.directoryRenames=false", "merge.renames=false", "merge.renameLimit=1",
		"merge.renormalize=true", "diff.algorithm=patience", "diff.renames=false", "merge.conflictStyle=merge", "color.ui=always",
		"i18n.logOutputEncoding=UTF-16", "log.showSignature=true", "core.autocrlf=true", "core.ignoreCase=true", "diff.ignoreSubmodules=all"} {
		dir := repository(t, base, []tree{up}, []tree{fork})
		name, value, _ := strings.Cut(set, "=")
		run(t, dir, nil, "config", name, value)
		got := syncUpstream(t, dir)
		if got.Head != want.Head || !slices.Equal(flags(got), flags(want)) {
			t.Errorf("%s changes the sync:\n%s\nwithout it:\n%s", set, evidence(got), evidence(want))
		}
	}
}

// Git names a file that a directory replaced as a conflict even in a clean
// merge, when upstream left that file alone and deleted another that the
// fork replaced the same way.
func TestFileReplacedByADirectorySyncs(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("a", 5, nil), "f": {modeFile, ""}, "gone.txt": text("gone", 5, nil)}
	for name, other := range map[string]tree{"empty file": base, "file": base.with(tree{"f": text("f", 9, nil)})} {
		r := syncUpstream(t, repository(t, other, []tree{other.with(tree{"a.txt": text("a", 6, nil), "gone.txt": {}})},
			[]tree{other.with(tree{"f/inner.txt": text("inner", 5, nil), "gone.txt/inner.txt": text("other", 5, nil)})}))
		if r.Outcome != report.Ready {
			t.Errorf("%s: %s\n%s", name, r.Outcome, evidence(r))
		}
	}
}

// An originally empty carry has no change to preserve, so whatever a
// repair adds to it needs a review.
func TestEditToAnEmptyCarryIsFlagged(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("a", 5, nil), "b.txt": text("b", 5, nil)}
	dir := repository(t, base, []tree{base.with(tree{"a.txt": text("a", 6, nil)})}, []tree{base})
	r := syncUpstream(t, dir)
	wantOutcome(t, r, report.Ready)
	wantOutcome(t, repair(t, dir, r, 0, []string{"rm", "-q", "b.txt"}), report.VerificationFailed)
}

// The saved record holds text as UTF-8, so a finding on other text must
// keep its ID, and its acceptance, once the session is read back.
func TestFlagOnTextThatIsNotUTF8KeepsItsID(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("a", 9, nil)}
	up := base.with(tree{"a.txt": text("a", 9, map[int]string{4: "upstream caf\xe9 \xff\xfe"})})
	dir := repository(t, base, []tree{up}, []tree{base.with(tree{"a.txt": text("a", 9, map[int]string{4: "fork"})})})
	r := syncUpstream(t, dir)
	r = repair(t, dir, r, 0, []string{"checkout", "-q", "--theirs", "a.txt"}, []string{"add", "a.txt"})
	wantOutcome(t, r, report.VerificationFailed)
	var ids []string
	for _, c := range append(slices.Clone(r.Results[0].Checks), r.FinalChecks...) {
		if c.Open() {
			ids = append(ids, c.ID)
		}
	}
	v, err := engine.Verify(dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(flags(r), flags(v)) {
		t.Errorf("verify renames the findings:\n%s\nafter continue:\n%s", strings.Join(flags(v), "\n"), strings.Join(flags(r), "\n"))
	}
	a, err := engine.Accept(dir, "", "", "", ids, "the fork's line stands", false)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, a, report.Ready)
}

// The fork merged a project that shares no history with it.
func TestMergeOfUnrelatedHistorySyncs(t *testing.T) {
	t.Parallel()
	h := &history{shapes: map[string]int{}}
	base := tree{"a.txt": text("a", 9, nil)}
	first := h.commit("base\n", base)
	h.onto = h.commit("upstream\n", base.with(tree{"a.txt": text("a", 9, map[int]string{1: "upstream"})}), first)
	other := h.commit("another project\n", tree{"lib/x.txt": text("x", 5, nil)})
	h.dest = h.commit("Merge another project\n", base.with(other.tree), first, other)
	dir := filepath.Join(t.TempDir(), "repo")
	mkdir(t, dir)
	h.write(t, dir)
	r := syncUpstream(t, dir)
	wantOutcome(t, r, report.Ready)
	if got := readTree(t, dir, r.Head); !maps.Equal(got, h.onto.tree.with(other.tree)) {
		t.Errorf("the result lacks a side: %v", slices.Sorted(maps.Keys(got)))
	}
}

// An octopus merge is refused before anything is written, with a way on.
func TestOctopusMergeIsRefusedWithAWayOn(t *testing.T) {
	t.Parallel()
	h := &history{shapes: map[string]int{}}
	base := tree{"a.txt": text("a", 9, nil)}
	first := h.commit("base\n", base)
	h.onto = h.commit("upstream\n", base.with(tree{"a.txt": text("a", 9, map[int]string{1: "upstream"})}), first)
	x := h.commit("x\n", base.with(tree{"x.txt": text("x", 3, nil)}), first)
	y := h.commit("y\n", base.with(tree{"y.txt": text("y", 3, nil)}), first)
	h.dest = h.commit("Merge x and y\n", base.with(x.tree).with(y.tree), first, x, y)
	dir := filepath.Join(t.TempDir(), "repo")
	mkdir(t, dir)
	h.write(t, dir)
	_, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{})
	if err == nil {
		t.Fatal("the sync did not refuse")
	}
	for _, want := range []string{h.dest.sha[:12], "3 parents", "strategy: merge"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q: %v", want, err)
		}
	}
	if refs := run(t, dir, nil, "for-each-ref", "refs/rebasebot"); refs != "" {
		t.Errorf("the refused sync wrote %s", refs)
	}
	if ds, _ := filepath.Glob(filepath.Join(dir, ".git", "rebasebot", "[^.]*")); len(ds) > 0 {
		t.Errorf("the refused sync wrote %v", ds)
	}
	if err := os.WriteFile(filepath.Join(dir, ".rebasebot.yaml"), []byte("strategy: merge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, nil, "add", ".rebasebot.yaml")
	run(t, dir, nil, "commit", "-qm", "merge upstream instead")
	wantOutcome(t, syncUpstream(t, dir), report.Ready)
}

// A clean sync stays free of findings when one side renames a file the
// other edits, in either strategy.
func TestCleanSyncAcrossARenameHasNoFlags(t *testing.T) {
	t.Parallel()
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	exec := func(f file) file { return file{modeExec, f.data} }
	base := tree{"a.txt": body(nil), "other.txt": text("other", 5, nil)}
	up, fork := body(map[int]string{3: "upstream"}), body(map[int]string{15: "fork"})
	for name, c := range map[string]struct{ upstream, fork []tree }{
		"upstream renames": {[]tree{base.with(tree{"a.txt": {}, "b.txt": up})}, []tree{base.with(tree{"a.txt": fork})}},
		"fork renames":     {[]tree{base.with(tree{"a.txt": up})}, []tree{base.with(tree{"a.txt": {}, "b.txt": fork})}},
		"both rename":      {[]tree{base.with(tree{"a.txt": {}, "b.txt": up})}, []tree{base.with(tree{"a.txt": {}, "b.txt": fork})}},
		"case only":        {[]tree{base.with(tree{"a.txt": {}, "A.TXT": up})}, []tree{base.with(tree{"a.txt": fork})}},
		"directory": {[]tree{base.with(tree{"a.txt": {}, "dir/sub/a.txt": up})},
			[]tree{base.with(tree{"a.txt": fork}), base.with(tree{"a.txt": body(map[int]string{15: "fork", 17: "fork again"})})}},
		"fork renames later": {[]tree{base.with(tree{"a.txt": up})}, []tree{base.with(tree{"a.txt": fork}), base.with(tree{"a.txt": {}, "b.txt": fork})}},
		"two copies":         {[]tree{base.with(tree{"a.txt": {}, "x/a.txt": body(nil), "y/a.txt": body(nil)})}, []tree{base.with(tree{"a.txt": fork})}},
		"mode":               {[]tree{base.with(tree{"a.txt": {}, "b.txt": up})}, []tree{base.with(tree{"a.txt": exec(body(nil))})}},
		"upstream has the edit": {[]tree{base.with(tree{"a.txt": {}, "b.txt": body(map[int]string{3: "upstream", 15: "fork"})})},
			[]tree{base.with(tree{"a.txt": fork})}},
	} {
		for _, strategy := range []string{"replay", "merge"} {
			forks := slices.Clone(c.fork)
			for i := range forks {
				forks[i] = forks[i].with(tree{".rebasebot.yaml": {modeFile, "strategy: " + strategy + "\n"}})
			}
			r := syncUpstream(t, repository(t, base, c.upstream, forks))
			if r.Outcome != report.Ready {
				t.Errorf("%s, %s: %s\n%s", name, strategy, r.Outcome, evidence(r))
			}
		}
	}
}

// A resolver that drops either side's lines across a rename is flagged on
// the file's new name.
func TestLossAcrossARenameIsFlagged(t *testing.T) {
	t.Parallel()
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	base := tree{"a.txt": body(nil)}
	dir := func() string {
		return repository(t, base, []tree{base.with(tree{"a.txt": {}, "b.txt": body(map[int]string{3: "upstream", 9: "upstream too"})})},
			[]tree{base.with(tree{"a.txt": body(map[int]string{9: "fork", 15: "fork too"})})})
	}
	for name, c := range map[string]struct {
		result file
		check  string
	}{
		"fork line":     {body(map[int]string{3: "upstream", 9: "fork"}), "intent-preserved"},
		"upstream line": {body(map[int]string{9: "fork", 15: "fork too"}), "upstream-preserved"},
	} {
		d := dir()
		r := syncUpstream(t, d)
		wantOutcome(t, r, report.NeedsResolver)
		r = repairWith(t, d, r, 0, tree{"b.txt": c.result})
		wantOutcome(t, r, report.VerificationFailed)
		if !slices.ContainsFunc(r.FinalChecks, func(f report.Check) bool { return f.Open() && f.Name == c.check && f.Path == "b.txt" }) {
			t.Errorf("%s: no final %s flag on b.txt\n%s", name, c.check, evidence(r))
		}
	}
	// Neither name alone shows a deletion undone.
	without := file{modeFile, strings.Replace(body(nil).data, "line 15\n", "", 1)}
	added := body(map[int]string{15: "line 15\nadded"})
	for name, c := range map[string]struct {
		upstream, fork tree
		check          string
	}{
		"the fork's deletion": {tree{"a.txt": added}, tree{"a.txt": {}, "b.txt": without}, "intent-preserved"},
		"upstream's deletion": {tree{"a.txt": {}, "b.txt": without}, tree{"a.txt": added}, "upstream-preserved"},
	} {
		d := repository(t, base, []tree{base.with(c.upstream)}, []tree{base.with(c.fork)})
		r := repairWith(t, d, syncUpstream(t, d), 0, tree{"b.txt": added})
		for where, cs := range map[string][]report.Check{"carry": r.Results[0].Checks, "final": r.FinalChecks} {
			if !slices.ContainsFunc(cs, func(f report.Check) bool {
				return f.Open() && f.Name == c.check && f.Path == "b.txt" && slices.Contains(f.Lines, "line 15")
			}) {
				t.Errorf("%s undone has no %s %s flag\n%s", name, where, c.check, evidence(r))
			}
		}
	}
	d := dir()
	r := repairWith(t, d, syncUpstream(t, d), 0, tree{"b.txt": body(map[int]string{3: "upstream", 9: "fork", 15: "fork too"})})
	for _, c := range append(slices.Clone(r.Results[0].Checks), r.FinalChecks...) {
		if c.Open() && !slices.Equal(c.Lines, []string{"upstream too"}) {
			t.Errorf("a resolution that keeps the fork's line on an overlap is flagged beyond upstream's line there: %+v", c)
		}
	}
}

// When one side replaces a file that the other renames, the replacement
// stays under the old name. A result that also keeps the file's old lines
// under the new name undoes the replacement, which neither name shows.
func TestReplacementUndoneUnderANewNameIsFlagged(t *testing.T) {
	t.Parallel()
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	base := tree{"a.txt": body(nil), "target": text("target", 3, nil)}
	renamed := base.with(tree{"a.txt": {}, "b.txt": body(map[int]string{3: "edited"})})
	for name, replacement := range map[string]file{
		"link": {modeLink, "target"},
		"text": text("other", 20, nil),
	} {
		replaced := base.with(tree{"a.txt": replacement})
		for side, c := range map[string]struct {
			upstream, fork tree
			check          string
		}{
			"the fork's": {renamed, replaced, "intent-preserved"},
			"upstream's": {replaced, renamed, "upstream-preserved"},
		} {
			d := repository(t, base, []tree{c.upstream}, []tree{c.fork})
			r := syncUpstream(t, d)
			wantOutcome(t, r, report.NeedsResolver)
			r = repairWith(t, d, r, 0, tree{"a.txt": replacement, "b.txt": renamed["b.txt"]})
			for where, cs := range map[string][]report.Check{"carry": r.Results[0].Checks, "final": r.FinalChecks} {
				if !slices.ContainsFunc(cs, func(f report.Check) bool {
					return f.Open() && f.Name == c.check && f.Path == "b.txt" && slices.Contains(f.Lines, "line 9")
				}) {
					t.Errorf("%s %s undone has no %s %s flag\n%s", side, name, where, c.check, evidence(r))
				}
			}
			// Without the new name nothing is undone. That the result removes
			// a file the carry does not name is a finding of its own.
			d = repository(t, base, []tree{c.upstream}, []tree{c.fork})
			r = repairWith(t, d, syncUpstream(t, d), 0, tree{"a.txt": replacement, "b.txt": {}})
			for _, f := range append(slices.Clone(r.Results[0].Checks), r.FinalChecks...) {
				if f.Open() && f.Name == c.check && f.Path == "b.txt" && f.Kind != "outside-original" {
					t.Errorf("%s %s kept is flagged: %+v", side, name, f)
				}
			}
		}
	}
}

// A mode, a file type and an empty file have no lines to miss, so they
// are compared by themselves.
func TestLostFileKindIsFlagged(t *testing.T) {
	t.Parallel()
	clash := func(s string) file { return text("clash", 9, map[int]string{4: s}) }
	run := text("run", 9, nil)
	exec := file{modeExec, run.data}
	empty := file{modeFile, ""}
	base := tree{"clash.txt": clash("base"), "x": run, "gone": empty, "keep.txt": text("keep", 3, nil)}
	for name, c := range map[string]struct {
		upstream, fork, damage tree
		check                  string
	}{
		"upstream's exec bit":      {tree{"x": exec}, nil, tree{"x": run}, "upstream-preserved"},
		"the fork's exec bit":      {nil, tree{"x": exec}, tree{"x": run}, "intent-preserved"},
		"upstream's empty file":    {tree{"new": empty}, nil, tree{"new": {}}, "upstream-preserved"},
		"the fork's empty file":    {nil, tree{"new": empty}, tree{"new": {}}, "intent-preserved"},
		"upstream's deleted empty": {tree{"gone": {}}, nil, tree{"gone": empty}, "upstream-preserved"},
		"the fork's deleted empty": {nil, tree{"gone": {}}, tree{"gone": empty}, "intent-preserved"},
		"upstream's symlink":       {tree{"link": {modeLink, "x"}}, nil, tree{"link": {modeFile, "x"}}, "upstream-preserved"},
		"the fork's symlink":       {nil, tree{"link": {modeLink, "x"}}, tree{"link": {modeFile, "x"}}, "intent-preserved"},
	} {
		dir := repository(t, base, []tree{base.with(tree{"clash.txt": clash("upstream")}).with(c.upstream)},
			[]tree{base.with(tree{"clash.txt": clash("fork")}).with(c.fork)})
		r := syncUpstream(t, dir)
		wantOutcome(t, r, report.NeedsResolver)
		files := maps.Clone(c.damage)
		files["clash.txt"] = clash("fork")
		r = repairWith(t, dir, r, 0, files)
		wantOutcome(t, r, report.VerificationFailed)
		path := slices.Collect(maps.Keys(c.damage))[0]
		for where, cs := range map[string][]report.Check{"carry": r.Results[0].Checks, "final": r.FinalChecks} {
			if !slices.ContainsFunc(cs, func(f report.Check) bool { return f.Open() && f.Name == c.check && f.Path == path }) {
				t.Errorf("%s: no %s %s flag on %s\n%s", name, where, c.check, path, evidence(r))
			}
		}
	}
}

func submodule(n int) file { return file{modeSub, fmt.Sprintf("%040x", n)} }

// Two bumps of one submodule leave no file to edit and no markers. The
// repair opens, takes nothing for a resolution until one is staged, and
// flags the side it drops.
func TestSubmoduleBumpedTwiceIsRepaired(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("a", 5, nil), "sub": submodule(1)}
	dir := repository(t, base, []tree{base.with(tree{"sub": submodule(2)})}, []tree{base.with(tree{"sub": submodule(3)})})
	r := syncUpstream(t, dir)
	wantOutcome(t, r, report.NeedsResolver)
	n, err := engine.Next(dir, "", r.Results[0].Carry.SHA, false, "next")
	if err != nil {
		t.Fatal(err)
	}
	for _, unchanged := range []bool{false, true} {
		if r, err := engine.Continue(dir, "", unchanged); err == nil {
			t.Errorf("continue with allow-unchanged %v took an unresolved submodule for a resolution: %s\n%s", unchanged, r.Outcome, evidence(r))
		} else if unchanged {
			var amb *engine.AmbiguousError
			if !errors.As(err, &amb) || !slices.ContainsFunc(amb.Choices, func(a report.Action) bool { return strings.HasSuffix(a.Command, "160000,"+submodule(3).data+",sub") }) {
				t.Errorf("the refusal does not offer the fork's commit: %v", err)
			}
		}
	}
	run(t, n.Repair.Worktree, nil, "update-index", "--cacheinfo", "160000,"+submodule(3).data+",sub")
	r, err = engine.Continue(dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, r, report.VerificationFailed)
	if got := readTree(t, dir, r.Head)["sub"]; got != submodule(3) {
		t.Errorf("the result has %v, want the staged commit", got)
	}
	if !slices.ContainsFunc(r.FinalChecks, func(c report.Check) bool { return c.Open() && c.Name == "upstream-preserved" && c.Path == "sub" }) {
		t.Errorf("upstream's bump is dropped without a flag\n%s", evidence(r))
	}
}

// Git leaves submodules set to ignore = all out of every listing of
// changes. A bump of one is still a change.
func TestIgnoredSubmoduleIsStillCompared(t *testing.T) {
	t.Parallel()
	clash := func(s string) file { return text("clash", 9, map[int]string{4: s}) }
	base := tree{"clash.txt": clash("base"), "sub": submodule(1),
		".gitmodules": {modeFile, "[submodule \"sub\"]\n\tpath = sub\n\turl = ../sub\n\tignore = all\n"}}
	for name, c := range map[string]struct {
		upstream, fork tree
		check          string
	}{
		"upstream's bump": {tree{"sub": submodule(2)}, nil, "upstream-preserved"},
		"the fork's bump": {nil, tree{"sub": submodule(2)}, "intent-preserved"},
	} {
		dir := repository(t, base, []tree{base.with(tree{"clash.txt": clash("upstream")}).with(c.upstream)},
			[]tree{base.with(tree{"clash.txt": clash("fork")}).with(c.fork)})
		run(t, dir, nil, "config", "submodule.sub.ignore", "all")
		r := repair(t, dir, syncUpstream(t, dir), 0, []string{"checkout", "-q", "--theirs", "clash.txt"}, []string{"add", "clash.txt"},
			[]string{"update-index", "--cacheinfo", "160000," + submodule(1).data + ",sub"})
		if !slices.ContainsFunc(r.FinalChecks, func(f report.Check) bool { return f.Open() && f.Name == c.check && f.Path == "sub" }) {
			t.Errorf("%s: its loss has no %s flag\n%s", name, c.check, evidence(r))
		}
	}
}

// A replayed commit has the original's message and author as text, though
// the original stored them in another encoding. Its audit pairs them.
func TestReplayKeepsAMessageInAnotherEncoding(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("a", 9, nil), "b.txt": text("b", 9, nil)}
	dir := repository(t, base, []tree{base.with(tree{"a.txt": text("a", 10, nil)})}, []tree{base.with(tree{"b.txt": text("b", 10, nil)})})
	message := filepath.Join(t.TempDir(), "message")
	if err := os.WriteFile(message, []byte("Caf\xe9 au lait\n\nTr\xe8s bon.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, nil, "-c", "i18n.commitEncoding=ISO-8859-1", "commit", "-q", "--amend", "-F", message, "--author", "Ren\xe9 <rene@example.com>")
	r := syncUpstream(t, dir)
	wantOutcome(t, r, report.Ready)
	const format = "--format=%an <%ae> %at%n%B"
	want, got := run(t, dir, nil, "log", "-1", format, "main"), run(t, dir, nil, "log", "-1", format, r.Head)
	if want != got || !strings.Contains(got, "Café au lait\n\nTrès bon.") {
		t.Errorf("the replayed commit says %q, want %q", got, want)
	}
	a, err := engine.Audit(dir, engine.PastOptions{Sync: r.SyncMerge, Landed: r.Head})
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, a, report.Ready)
}

// Upstream took a carry that a later carry rewrites. Every commit replays
// as written, so the final tree owes no explanation for the lines and
// modes upstream has and the fork no longer does. When the later carry only
// undoes the first, the fork's delta no longer says anything about that
// place, and what upstream has there is gone: a person decides.
func TestLaterCarryRewritesWhatUpstreamTook(t *testing.T) {
	t.Parallel()
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	exec := func(f file) file { return file{modeExec, f.data} }
	base := tree{"a.txt": body(nil), "b.txt": text("b", 9, nil), "run.sh": text("run", 9, nil)}
	added := body(map[int]string{5: "line 5\nfirst\nsecond\nthird"})
	for name, c := range map[string]struct {
		taken, later tree
		// path and lines are what the finding names, if there is one.
		path  string
		lines []string
	}{
		"rewritten line":               {tree{"a.txt": body(map[int]string{5: "first try"})}, tree{"a.txt": body(map[int]string{5: "second try"})}, "", nil},
		"removed line":                 {tree{"a.txt": body(map[int]string{5: "first try"})}, tree{"a.txt": {modeFile, strings.Replace(body(nil).data, "line 5\n", "", 1)}}, "", nil},
		"shortened block":              {tree{"a.txt": added}, tree{"a.txt": body(map[int]string{5: "line 5\nfirst\nthird"})}, "", nil},
		"renamed again":                {tree{"a.txt": {}, "c.txt": body(nil)}, tree{"a.txt": {}, "c.txt": {}, "d.txt": body(map[int]string{5: "fork"})}, "", nil},
		"submodule":                    {tree{"sub": submodule(2)}, tree{"sub": submodule(3)}, "", nil},
		"reverted line":                {tree{"a.txt": body(map[int]string{5: "first try"})}, tree{"a.txt": body(nil)}, "a.txt", []string{"first try"}},
		"reverted block":               {tree{"a.txt": added}, tree{"a.txt": body(nil)}, "a.txt", []string{"first", "second", "third"}},
		"reverted deletion":            {tree{"a.txt": {modeFile, strings.Replace(body(nil).data, "line 5\n", "", 1)}}, tree{"a.txt": body(nil)}, "a.txt", []string{"line 5"}},
		"reverted beside another edit": {tree{"a.txt": added}, tree{"a.txt": body(map[int]string{4: "fork 4"})}, "a.txt", []string{"first", "second", "third"}},
		"reverted mode":                {tree{"run.sh": exec(base["run.sh"])}, tree{"run.sh": base["run.sh"]}, "run.sh", nil},
		"reverted file":                {tree{"new.txt": text("new", 2, nil)}, tree{"new.txt": {}}, "new.txt", []string{"new 0", "new 1"}},
	} {
		up := base.with(c.taken).with(tree{"b.txt": text("b", 10, nil)})
		r := syncUpstream(t, repository(t, base, []tree{up}, []tree{base.with(c.taken), base.with(c.later)}))
		if c.path == "" {
			if r.Outcome != report.Ready {
				t.Errorf("%s: %s\n%s", name, r.Outcome, evidence(r))
			}
			continue
		}
		if !slices.ContainsFunc(r.FinalChecks, func(k report.Check) bool { return k.Open() && k.Path == c.path && slices.Equal(k.Lines, c.lines) }) {
			t.Errorf("%s: %s, and no finding names %q\n%s", name, r.Outcome, c.lines, evidence(r))
		}
	}
}

// One carry renames a file and a later one changes it so much, or copies it
// too, that the whole delta no longer pairs its two names. Each carry
// alone still does, so upstream's edit under the old name is no finding.
// A line of the fork's that a resolver drops there still is one.
func TestRenameThatOnlyTheCarriesShow(t *testing.T) {
	t.Parallel()
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	long := strings.Repeat("fork's own words ", 200)
	base := tree{"a.txt": body(nil)}
	without := file{modeFile, strings.Replace(body(nil).data, "line 3\n", "", 1)}
	moved := base.with(tree{"a.txt": {}, "b.txt": body(nil)})
	copied := moved.with(tree{"c.txt": body(nil)})
	for name, fork := range map[string][]tree{
		"rewritten": {moved, base.with(tree{"a.txt": {}, "b.txt": body(map[int]string{15: long})})},
		"copied":    {copied, copied.with(tree{"b.txt": body(map[int]string{15: "fork"})})},
	} {
		for what, up := range map[string]file{"a deletion": without, "an edit": body(map[int]string{3: "upstream"})} {
			r := syncUpstream(t, repository(t, base, []tree{base.with(tree{"a.txt": up})}, fork))
			if r.Outcome != report.Ready {
				t.Errorf("%s, %s: %s\n%s", name, what, r.Outcome, evidence(r))
			}
		}
	}
	dir := repository(t, base, []tree{base.with(tree{"a.txt": without})}, []tree{moved, base.with(tree{"a.txt": {}, "b.txt": body(map[int]string{9: "fork", 15: long})})})
	r := repairWith(t, dir, syncUpstream(t, dir), 1, tree{"b.txt": {modeFile, strings.Replace(body(map[int]string{15: long}).data, "line 3\n", "", 1)}})
	if !slices.ContainsFunc(r.FinalChecks, func(c report.Check) bool {
		return c.Open() && c.Path == "b.txt" && slices.Equal(c.Lines, []string{"fork"})
	}) {
		t.Errorf("the fork's dropped line has no final flag of its own\n%s", evidence(r))
	}
}

// A file name that is not UTF-8 replays like any other. A decision about
// one could not be saved, so a sync that needs one is refused and leaves
// nothing behind.
func TestFileNameThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	const name = "caf\xe9.txt"
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	base := tree{name: body(nil)}
	up := base.with(tree{name: body(map[int]string{3: "upstream"})})
	wantOutcome(t, syncUpstream(t, repository(t, base, []tree{up}, []tree{base.with(tree{name: body(map[int]string{15: "fork"})})})), report.Ready)
	dir := repository(t, base, []tree{up}, []tree{base.with(tree{name: body(map[int]string{3: "fork"})})})
	_, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{})
	if err == nil || !strings.Contains(err.Error(), "not UTF-8") || !strings.Contains(err.Error(), `"caf\xe9.txt"`) {
		t.Errorf("the refusal does not say which name and why: %v", err)
	}
	if refs := run(t, dir, nil, "for-each-ref", "refs/rebasebot"); refs != "" {
		t.Errorf("the refused sync left %s", refs)
	}
}

// A line break in a file name is unusual but legal, and must neither hide
// a loss nor raise a flag.
func TestFileNameWithALineBreak(t *testing.T) {
	t.Parallel()
	const name = "two\nlines.txt"
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	base := tree{name: body(nil)}
	up := base.with(tree{name: body(map[int]string{3: "upstream"})})
	dir := repository(t, base, []tree{up}, []tree{base.with(tree{name: body(map[int]string{15: "fork"})})})
	r := syncUpstream(t, dir)
	wantOutcome(t, r, report.Ready)
	r = repairWith(t, dir, r, 0, tree{name: body(map[int]string{15: "fork"})})
	wantOutcome(t, r, report.VerificationFailed)
	if !slices.ContainsFunc(r.Results[0].Checks, func(c report.Check) bool { return c.Open() && c.Path == name }) {
		t.Errorf("no finding names %q:\n%s", name, evidence(r))
	}
}

// A fork may keep files that hold conflict markers on purpose, such as a
// merge tool's test data.
func TestForkThatKeepsConflictMarkerTextSyncs(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("line", 20, nil)}
	up := base.with(tree{"a.txt": text("line", 20, map[int]string{3: "upstream"})})
	fork := base.with(tree{"testdata/conflict.txt": {modeFile, "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic\n"}})
	wantOutcome(t, syncUpstream(t, repository(t, base, []tree{up}, []tree{fork})), report.Ready)
}

// A replay's own labels tell a conflict that landed unresolved from text that
// the fork keeps on purpose, whatever the sync was onto and whichever carry
// had the conflict.
func TestConflictWithAnyReplayLabelIsNotTheForksText(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("0123456789abcdef", 3)[:40]
	base := tree{"a.txt": text("line", 20, nil)}
	fork := base.with(nil)
	for _, onto := range []string{"main", "refs/remotes/upstream/release-1.2", "refs/tags/v1 (final)", sha} {
		for _, kind := range []string{"", report.KindMerge, report.KindRecovered} {
			for i := range 2 {
				r := &report.Report{Inputs: report.Inputs{OntoArg: onto, Onto: sha, DestTip: sha, DestBranch: "main"}, Plan: report.Plan{SourceOld: sha}}
				l := engine.CarryLabels(r, report.Carry{SHA: sha, Subject: "a carry", Kind: kind}, i)
				for _, line := range []string{"<<<<<<< " + l.Ours, "||||||| " + l.Base, "<<<<<<< " + l.Ours + ":dir/old.txt"} {
					fork[fmt.Sprintf("%d.txt", len(fork))] = file{modeFile, line + "\n"}
				}
			}
		}
	}
	r := syncUpstream(t, repository(t, base, []tree{base.with(tree{"a.txt": text("line", 20, map[int]string{3: "upstream"})})}, []tree{fork}))
	for p, f := range fork {
		if p != "a.txt" && !slices.ContainsFunc(r.Results[0].Checks, func(c report.Check) bool { return c.Name == "no-new-markers" && c.Result == report.Fail && c.Path == p }) {
			t.Errorf("%q reads as the fork's text", strings.TrimSpace(f.data))
		}
	}
}

// What neither side touched must survive a resolution as well: a resolver
// that drops it makes a change nobody asked for.
func TestLossOfWhatNeitherSideChangedIsFlagged(t *testing.T) {
	t.Parallel()
	// Line 10 is where the sides conflict.
	at := func(edits map[int]string) file { return text("line", 20, edits) }
	both := map[int]string{10: "upstream\nfork"}
	cut := func(f file, line string) file { return file{f.mode, strings.Replace(f.data, line+"\n", "", 1)} }
	base := tree{"clash.txt": at(nil), "keep.txt": text("keep", 9, nil), "empty": {modeFile, ""}, "dir/old.txt": text("moved", 20, nil)}
	upstream := base.with(tree{"clash.txt": at(map[int]string{10: "upstream"})})
	fork := base.with(tree{"clash.txt": at(map[int]string{10: "fork"})})
	for name, c := range map[string]struct {
		upstream, fork tree
		damage         tree
		path           string
	}{
		"a line of the conflicted file": {upstream, fork, tree{"clash.txt": cut(at(both), "line 2")}, "clash.txt"},
		"a line of another file":        {upstream, fork, tree{"clash.txt": at(both), "keep.txt": cut(text("keep", 9, nil), "keep 4")}, "keep.txt"},
		"another file":                  {upstream, fork, tree{"clash.txt": at(both), "keep.txt": {}}, "keep.txt"},
		"another empty file":            {upstream, fork, tree{"clash.txt": at(both), "empty": {}}, "empty"},
		"another file's mode":           {upstream, fork, tree{"clash.txt": at(both), "keep.txt": {modeExec, text("keep", 9, nil).data}}, "keep.txt"},
		"a file both sides only cut": {
			base.with(tree{"clash.txt": cut(at(nil), "line 10")}), base.with(tree{"clash.txt": cut(at(nil), "line 11")}),
			tree{"clash.txt": {}}, "clash.txt"},
		"a file both sides renamed": {
			base.with(tree{"dir/old.txt": {}, "dir/up.txt": base["dir/old.txt"]}), base.with(tree{"dir/old.txt": {}, "dir/fork.txt": base["dir/old.txt"]}),
			tree{"dir/old.txt": {}, "dir/up.txt": {}, "dir/fork.txt": {}}, "dir/fork.txt"},
	} {
		dir := repository(t, base, []tree{c.upstream}, []tree{c.fork})
		r := syncUpstream(t, dir)
		wantOutcome(t, r, report.NeedsResolver)
		r = repairWith(t, dir, r, 0, c.damage)
		if r.Outcome != report.VerificationFailed {
			t.Errorf("%s was lost and the result is %s", name, r.Outcome)
		}
		if !slices.ContainsFunc(r.Results[0].Checks, func(f report.Check) bool { return f.Open() && f.Path == c.path }) {
			t.Errorf("%s: no flag on %s\n%s", name, c.path, evidence(r))
		}
	}
}
