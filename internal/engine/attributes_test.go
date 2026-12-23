package engine_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

const attributes = ".gitattributes"

// of is a regular file with one line for each word of s.
func of(s string) file { return file{modeFile, strings.Join(strings.Fields(s), "\n") + "\n"} }

// Under merge=union Git keeps both sides of a conflict and calls the merge
// clean, so nobody is asked about a line that a later carry replaced and
// that the merge keeps. Attributes come from the destination, whatever
// upstream's say.
func TestUnionMergeThatKeepsAReplacedLineIsFlagged(t *testing.T) {
	t.Parallel()
	union := file{modeFile, "*.txt merge=union\n"}
	restored := []string{"intent-preserved lost-deletion f.txt [fork-one]"}
	for name, c := range map[string]struct {
		base, up tree
		fork     []tree
		policy   string
		want     []string
		outcome  report.Outcome
		final    string
	}{
		"replay": {
			base: tree{attributes: union, "f.txt": of("base")}, up: tree{"f.txt": of("up")},
			fork: []tree{{"f.txt": of("fork-one")}, {"f.txt": of("fork-two")}},
			want: restored, final: "up fork-one fork-two",
		},
		"the attribute comes with the last carry": {
			base: tree{"f.txt": of("base")}, up: tree{"f.txt": of("up")},
			fork: []tree{{"f.txt": of("fork-one")}, {"f.txt": of("fork-two"), attributes: union}},
			want: restored, final: "up fork-one fork-two",
		},
		"upstream removes the attribute": {
			base: tree{attributes: union, "f.txt": of("base")}, up: tree{"f.txt": of("up"), attributes: {}},
			fork: []tree{{"f.txt": of("fork-one")}, {"f.txt": of("fork-two")}},
			want: restored, final: "up fork-one fork-two",
		},
		"only upstream has the attribute": {
			base: tree{"f.txt": of("base")}, up: tree{"f.txt": of("up"), attributes: union},
			fork:    []tree{{"f.txt": of("fork-one")}, {"f.txt": of("fork-two")}},
			outcome: report.NeedsResolver, want: slices.Repeat([]string{"no-new-markers  f.txt []"}, 3),
		},
		"a macro sets the attribute": {
			base: tree{attributes: {modeFile, "[attr]log merge=union\n*.txt log\n"}, "f.txt": of("base")}, up: tree{"f.txt": of("up")},
			fork: []tree{{"f.txt": of("fork-one")}, {"f.txt": of("fork-two")}},
			want: restored, final: "up fork-one fork-two",
		},
		"upstream renames the file to a name that has the attribute": {
			base: tree{attributes: union, "f.md": of("one two three four five six base")}, up: tree{"f.md": {}, "f.txt": of("one two three four five six up")},
			fork: []tree{{"f.md": of("one two three four five six fork-one")}, {"f.md": of("one two three four five six fork-two")}},
			want: restored, final: "one two three four five six up fork-one fork-two",
		},
		"beside a file that conflicts": {
			base: tree{attributes: union, "f.txt": of("base"), "g": of("base")}, up: tree{"f.txt": of("up"), "g": of("up")},
			fork: []tree{{"f.txt": of("fork-one")}, {"f.txt": of("fork-two"), "g": of("fork")}},
			want: restored, outcome: report.NeedsResolver,
		},
		"upstream's deletion": {
			base: tree{attributes: union, "f.txt": of("a gone b")}, up: tree{"f.txt": of("a up b")},
			fork: []tree{{"f.txt": of("a gone-too b")}, {"f.txt": of("a gone b")}},
			want: []string{"intent-preserved lost-deletion f.txt [gone-too]", "upstream-preserved resurrected f.txt [gone]"}, final: "a up gone-too gone b",
		},
		"one merge": {
			base: tree{attributes: union, "f.txt": of("a gone b")}, up: tree{"f.txt": of("a up b")},
			fork: []tree{{"f.txt": of("a gone-too b")}, {"f.txt": of("a fork b")}}, policy: "strategy: merge\n",
			outcome: report.Ready, final: "a up fork b",
		},
		"both sides edit the line": {
			base: tree{attributes: union, "f.txt": of("a base b")}, up: tree{"f.txt": of("a up b")},
			fork: []tree{{"f.txt": of("a fork b")}}, outcome: report.Ready, final: "a up fork b",
		},
		"both sides append": {
			base: tree{attributes: union, "f.txt": of("a b")}, up: tree{"f.txt": of("a b up up-two")},
			fork: []tree{{"f.txt": of("a b fork")}, {"f.txt": of("a b fork fork-two")}}, outcome: report.Ready, final: "a b up up-two fork fork-two",
		},
		"both sides add an entry under the same heading": {
			base: tree{attributes: union, "f.txt": of("one a")}, up: tree{"f.txt": of("two up one a")},
			fork: []tree{{"f.txt": of("two fork one a")}}, outcome: report.Ready, final: "two up fork one a",
		},
		"a line between two conflicts": {
			base: tree{attributes: union, "f.txt": of("a b m c d")}, up: tree{"f.txt": of("a up m up-two d")},
			fork: []tree{{"f.txt": of("a fork m fork-two d")}},
			want: []string{"upstream-preserved repeated f.txt [m]"}, final: "a up m up-two fork m fork-two d",
		},
		"a real three-way merge": {
			base: tree{attributes: union, "f.txt": of("a b c d e")}, up: tree{"f.txt": of("up a b c d e")},
			fork: []tree{{"f.txt": of("a b c d fork-one")}, {"f.txt": of("a b c d fork-two")}}, outcome: report.Ready, final: "up a b c d fork-two",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if c.policy != "" {
				c.base = c.base.with(tree{".rebasebot.yaml": {modeFile, c.policy}})
			}
			var fork []tree
			at := c.base
			for _, f := range c.fork {
				at = at.with(f)
				fork = append(fork, at)
			}
			dir := repository(t, c.base, []tree{c.base.with(c.up)}, fork)
			r := syncUpstream(t, dir)
			if c.outcome == "" {
				c.outcome = report.VerificationFailed
			}
			wantOutcome(t, r, c.outcome)
			if got := openOn(r, "f.txt"); !slices.Equal(got, c.want) {
				t.Errorf("open findings on f.txt:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			if got := readTree(t, dir, r.Head)["f.txt"]; c.final != "" && got != of(c.final) {
				t.Errorf("f.txt is %q, want %q", strings.Fields(got.data), strings.Fields(c.final))
			}
		})
	}
}

// A person who takes the restored line out has nothing left to explain. One
// who also loses a line, moves the carry's own or edits another file is told.
func TestRepairOfAUnionMerge(t *testing.T) {
	t.Parallel()
	base := tree{attributes: {modeFile, "*.txt merge=union\n"}, "f.txt": of("a b c base d e f"), "g": of("g")}
	up := base.with(tree{"f.txt": of("a b c up d e f")})
	fork := []tree{base.with(tree{"f.txt": of("a b c fork-one d e f")}), base.with(tree{"f.txt": of("a b c fork-two d e f")})}
	for name, c := range map[string]struct {
		repair tree
		want   []string
	}{
		"right":                  {tree{"f.txt": of("a b c up fork-two d e f")}, nil},
		"loses upstream's line":  {tree{"f.txt": of("a b c fork-two d e f")}, slices.Repeat([]string{"upstream-preserved lost f.txt [up]"}, 2)},
		"moves the carry's line": {tree{"f.txt": of("a fork-two b c up d e f")}, []string{"intent-preserved moved-edit f.txt [fork-two]"}},
		"edits another file":     {tree{"f.txt": of("a b c up fork-two d e f"), "g": of("g more")}, []string{"intent-preserved differs-from-git g []"}},
	} {
		dir := repository(t, base, []tree{up}, fork)
		syncUpstream(t, dir)
		r, err := engine.Next(dir, "", "", false, "next")
		if err != nil || r.Repair == nil {
			t.Fatalf("next opens nothing: %v", err)
		}
		for p, f := range c.repair {
			if err := os.WriteFile(filepath.Join(r.Repair.Worktree, p), []byte(f.data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if r, err = engine.Continue(dir, "", true); err != nil {
			t.Fatal(err)
		}
		got := append(openOn(r, "f.txt"), openOn(r, "g")...)
		if !slices.Equal(got, c.want) || (c.want == nil) != (r.Outcome == report.Ready) {
			t.Errorf("%s: %s, open findings %q, want %q", name, r.Outcome, got, c.want)
		}
		for _, k := range r.Results[1].Checks {
			if k.Name == "intent-preserved" && k.Result == report.Pass && slices.ContainsFunc(c.want, func(w string) bool { return strings.HasPrefix(w, k.Name) }) {
				t.Errorf("%s: passes beside a finding: %s", name, k.Evidence)
			}
		}
	}
}

// The checks of a file that regenerate writes are on what it writes.
func TestRegenerateReplacesAUnionMerge(t *testing.T) {
	t.Parallel()
	base := tree{attributes: {modeFile, "*.txt merge=union\n"}, "f.txt": of("base"), ".rebasebot.yaml": {modeFile, "regenerate:\n  run: printf 'up\\nfork-two\\n' > f.txt\n  outputs: [f.txt]\n"}}
	dir := repository(t, base, []tree{base.with(tree{"f.txt": of("up")})}, []tree{base.with(tree{"f.txt": of("fork-one")}), base.with(tree{"f.txt": of("fork-two")})})
	r := syncUpstream(t, dir)
	if got := openOn(r, "f.txt"); len(got) > 0 || readTree(t, dir, r.Head)["f.txt"] != of("up fork-two") {
		t.Errorf("open findings %q\n%s", got, evidence(r))
	}
}

// openOn lists the open findings on path, of each carry and of the final
// tree, and their lines.
func openOn(r *report.Report, path string) []string {
	var out []string
	add := func(cs []report.Check) {
		for _, c := range cs {
			if c.Open() && c.Path == path {
				out = append(out, strings.TrimSpace(c.Name+" "+c.Kind+" "+c.Path)+" ["+strings.Join(c.Lines, " ")+"]")
			}
		}
	}
	for _, res := range r.Results {
		add(res.Checks)
	}
	add(r.FinalChecks)
	slices.Sort(out)
	return out
}

// Git's union merge puts lines that both sides have into the file once.
// The markers of a conflict need another conflict style, under which it
// repeats them, so a sync must not merge these files in that style.
func TestUnionMergeIsGitsOwn(t *testing.T) {
	t.Parallel()
	union := file{modeFile, "*.txt merge=union\n"}
	for name, c := range map[string]struct {
		base, up, fork string
		// beside puts a conflict in another file of the same commit.
		beside bool
	}{
		"both add the file":                  {"", "a b c d up", "a b c d fork", false},
		"both add the file, with a conflict": {"", "a b c d up", "a b c d fork", true},
		"both rewrite a block":               {"a b c d e", "a x y up z d e", "a x y fork z d e", false},
		"two edits with a line between them": {"a b m c d", "a up m up-two d", "a fork m fork-two d", false},
	} {
		for _, strategy := range []string{"replay", "merge"} {
			t.Run(name+", "+strategy, func(t *testing.T) {
				t.Parallel()
				base := tree{attributes: union, ".rebasebot.yaml": {modeFile, "strategy: " + strategy + "\n"}, "g": of("base")}
				up, fork := base.with(tree{"f.txt": of(c.up)}), base.with(tree{"f.txt": of(c.fork)})
				if c.base != "" {
					base["f.txt"] = of(c.base)
				}
				if c.beside {
					up["g"], fork["g"] = of("up"), of("fork")
				}
				dir := repository(t, base, []tree{up}, []tree{fork})
				r := syncUpstream(t, dir)
				if conflicts := r.Outcome == report.NeedsResolver; conflicts != c.beside {
					t.Errorf("outcome %s\n%s", r.Outcome, evidence(r))
				}
				out, _ := try(dir, nil, "--attr-source=main", "-c", "merge.conflictStyle=merge", "merge-tree", "--write-tree", "upstream", "main")
				tree, _, _ := strings.Cut(out, "\n")
				want, got := run(t, dir, nil, "show", tree+":f.txt"), readTree(t, dir, r.Head)["f.txt"].data
				if got != want {
					t.Errorf("f.txt is %q, and Git's own merge gives %q", strings.Fields(got), strings.Fields(want))
				}
			})
		}
	}
}

// A merge driver in a maintainer's own configuration chooses nothing about
// a sync, whatever its name and whatever the file holds.
func TestConfiguredDriversDoNotChangeASync(t *testing.T) {
	t.Parallel()
	base := tree{attributes: {modeFile, "*.union merge=union\n*.binary merge=binary\n*.text merge=text\n*.ours merge=ours\n"}}
	up, fork := base.with(nil), base.with(nil)
	for _, name := range []string{"union", "binary", "text", "ours"} {
		base["f."+name], up["f."+name], fork["f."+name] = of("a b c d e"), of("a up c d e"), of("a fork c d fork-two")
		base["apart."+name], up["apart."+name], fork["apart."+name] = of("a b c d e"), of("up b c d e"), of("a b c d fork")
		// Whether these conflict depends on how a diff matches the equal lines.
		base["equal."+name], up["equal."+name], fork["equal."+name] = of("} 3 3 3"), of("} } 3 3"), of("} 3 3 a 3")
		base["nul."+name], up["nul."+name], fork["nul."+name] = file{modeFile, "a\x00b\n"}, file{modeFile, "a\x00up\n"}, file{modeExec, "a\x00fork\n"}
	}
	plain := repository(t, base, []tree{up}, []tree{fork})
	want := syncUpstream(t, plain)
	wantOutcome(t, want, report.NeedsResolver)
	for _, name := range []string{"union", "binary", "text", "ours"} {
		dir := repository(t, base, []tree{up}, []tree{fork})
		run(t, dir, nil, "config", "merge."+name+".driver", "true")
		got, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{})
		if err != nil {
			t.Errorf("merge.%s.driver: %v", name, err)
			continue
		}
		if was, is := readTree(t, plain, want.Head), readTree(t, dir, got.Head); got.Head != want.Head || !slices.Equal(flags(got), flags(want)) {
			for _, p := range slices.Sorted(maps.Keys(was)) {
				if was[p] != is[p] {
					t.Errorf("merge.%s.driver changes %s from %q to %q", name, p, was[p].data, is[p].data)
				}
			}
			t.Errorf("merge.%s.driver changes the sync:\n%s\nwithout it:\n%s", name, evidence(got), evidence(want))
		}
	}
}
