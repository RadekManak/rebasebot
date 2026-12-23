package engine_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

const attributes = ".gitattributes"

// of is a regular file with one line for each word of s.
func of(s string) file { return file{modeFile, strings.Join(strings.Fields(s), "\n") + "\n"} }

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
