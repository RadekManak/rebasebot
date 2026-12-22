package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
)

// A refresh overwrites the fork's pin of a line that an earlier refresh
// had changed too, so the one finding is the overlap with the dropped
// refresh. Someone who sees only the PR has to learn where it is.
func TestOverlapIsNamedInTheCheck(t *testing.T) {
	t.Parallel()
	isolate(t)
	r := upToDateFork(t, refreshPolicy("echo v2 > deps.txt"))
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	r.git("merge", "-q", "--ff-only", rep.Head)
	r.commit("carry: refresh to v3", map[string]string{".rebasebot.yaml": refreshPolicy("echo v3 > deps.txt")})
	r.commit("carry: pin deps", map[string]string{"deps.txt": lines("fork pin")})
	f := &publishFork{repairFork: &repairFork{repo: r}, remote: filepath.Join(t.TempDir(), "bot.git")}
	r.git("init", "-q", "--bare", f.remote)
	r.git("remote", "add", "bot", f.remote)
	r.git("push", "-q", "bot", "main")

	rep, _ = r.json("sync", "--onto", "upstream", "--to", "bot/rebase-main")
	if bad := failing(rep); len(bad) != 1 || bad[0].Kind != "overlap" {
		t.Fatalf("findings %+v", bad)
	}
	c := f.check(rep.Head)
	if !strings.Contains(c.Summary, "deps.txt") && !slices.ContainsFunc(c.Annotations, func(a forge.Annotation) bool { return a.Path == "deps.txt" }) {
		t.Errorf("the check says only %q, with annotations %+v", c.Summary, c.Annotations)
	}
}
