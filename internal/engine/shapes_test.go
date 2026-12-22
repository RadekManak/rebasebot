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
