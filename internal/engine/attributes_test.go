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

// Under merge=union Git keeps both sides of a conflict and calls the merge
// clean, so a line that the carry replaced would come back. A sync leaves such
// a conflict to a person, and merges the rest of the file as usual.
func TestUnionAttributeLeavesAConflict(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		up      string
		outcome report.Outcome
	}{
		"both change a line": {"a up c d e", report.NeedsResolver},
		"apart":              {"a base c d up", report.Ready},
	} {
		for _, strategy := range []string{"replay", "merge"} {
			base := tree{attributes: {modeFile, "*.txt merge=union\n"}, "f.txt": of("a base c d e"), ".rebasebot.yaml": {modeFile, "strategy: " + strategy + "\n"}}
			dir := repository(t, base, []tree{base.with(tree{"f.txt": of(c.up)})}, []tree{base.with(tree{"f.txt": of("a fork c d e")})})
			if r := syncUpstream(t, dir); r.Outcome != c.outcome {
				t.Errorf("%s, %s: outcome %s, want %s\n%s", name, strategy, r.Outcome, c.outcome, evidence(r))
			}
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
