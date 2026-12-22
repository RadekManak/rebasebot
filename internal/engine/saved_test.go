package engine_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
)

// A session with the same inputs as an earlier one numbers its decisions
// from the start again. The resolutions of the earlier one keep their refs.
func TestNewSessionKeepsEarlierResolutions(t *testing.T) {
	t.Parallel()
	base := tree{"a.txt": text("a", 40, nil)}
	edit := func(s string) tree { return base.with(tree{"a.txt": text("a", 40, map[int]string{5: s})}) }
	dir := repository(t, base, []tree{edit("upstream five")}, []tree{edit("fork five")})
	moved := 0
	resolve := func(s string) string {
		t.Helper()
		syncUpstream(t, dir)
		n, err := engine.Next(dir, "", "", false, "next")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(n.Repair.Worktree, "a.txt"), []byte(edit(s)["a.txt"].data), 0o644); err != nil {
			t.Fatal(err)
		}
		r, err := engine.Continue(dir, "", false)
		if err != nil {
			t.Fatal(err)
		}
		moved++
		if err := os.Rename(r.Session.Dir, fmt.Sprintf("%s.%d", r.Session.Dir, moved)); err != nil {
			t.Fatal(err)
		}
		return r.Decisions[0].Saved
	}
	first := resolve("upstream five\nfork five")
	want := run(t, dir, nil, "show", first+":a.txt")
	other := "fork five\nupstream five"
	second := resolve(other)
	if got := run(t, dir, nil, "show", first+":a.txt"); got != want {
		t.Errorf("a second session replaced the resolution at %s", first)
	}
	if again := resolve(other); again != second {
		t.Errorf("the same resolution is saved at %s and at %s", second, again)
	}
}
