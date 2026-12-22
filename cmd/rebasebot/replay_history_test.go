package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// replayFork is a fork that replays its two carries onto upstream in
// each sync.
type replayFork struct {
	*repo
	carries []string
	n       int
}

func newReplayFork(t *testing.T) *replayFork {
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(12, nil)})
	r.git("branch", "upstream")
	return &replayFork{repo: r, carries: []string{
		r.commit("UPSTREAM: <carry>: add x", map[string]string{"x.txt": lines("x")}),
		r.commit("UPSTREAM: <carry>: edit line 2", map[string]string{"up.txt": numbered(12, map[int]string{2: "fork 2"})})}}
}

// upstream commits to the branch of upstream that name says.
func (f *replayFork) upstream(name string, n int, line string) string {
	f.git("checkout", "-q", name)
	text := strings.Split(strings.TrimSuffix(f.git("show", "HEAD:up.txt"), "\n"), "\n")
	text[n-1] = line
	return f.commit(line, map[string]string{"up.txt": lines(text...)})
}

// sync replays the carries onto up in a PR, the last commit of which also
// writes the files in lose, and returns the sync merge.
func (f *replayFork) sync(up string, lose map[string]string) string {
	f.t.Helper()
	f.n++
	branch := "sync" + string(rune('0'+f.n))
	f.tick++
	m := f.git("commit-tree", up+"^{tree}", "-p", "main", "-p", up, "-m", "merge upstream/"+up+" into main")
	f.git("checkout", "-q", "-b", branch, m)
	for i, c := range f.carries {
		f.git("cherry-pick", c)
		if lose != nil && i == len(f.carries)-1 {
			for p, s := range lose {
				f.write(f.dir+"/"+p, s)
			}
			f.git("commit", "-q", "-a", "--amend", "--no-edit")
		}
		f.carries[i] = f.git("rev-parse", "HEAD")
	}
	f.land(branch, "Merge pull request #"+branch[4:]+" from bot/"+branch)
	return m
}

// Plain audit checks the newest replay syncs, says how many it left and
// how to check them, and never calls one it did not check passed.
func TestAuditChecksTheNewestReplaySyncs(t *testing.T) {
	t.Parallel()
	f := newReplayFork(t)
	f.upstream("upstream", 4, "up 4")
	oldest := f.sync("upstream", nil)
	f.upstream("upstream", 6, "up 6")
	lossy := f.sync("upstream", map[string]string{"up.txt": numbered(12, map[int]string{2: "fork 2"})})
	f.upstream("upstream", 8, "up 8")
	second := f.sync("upstream", nil)
	f.upstream("upstream", 10, "up 10")
	newest := f.sync("upstream", nil)
	want := []string{newest, second, lossy, oldest}

	if h, code := f.history("--onto", "upstream"); code != 3 || !slices.Equal(syncIDs(h), want) || h.Unchecked != 1 || h.Syncs[2].Outcome == "" || h.Syncs[3].Outcome != "" {
		t.Fatalf("exit %d %+v", code, h)
	}
	h, code := f.history("--onto", "upstream", "--replays", "all")
	if code != 3 || !slices.Equal(syncIDs(h), want) || h.Unchecked != 0 || h.Outcome != report.VerificationFailed {
		t.Fatalf("exit %d %+v", code, h)
	}
	for i, s := range h.Syncs {
		if s.Strategy != "replay" || s.Outcome != []report.Outcome{report.Ready, report.Ready, report.VerificationFailed, report.Ready}[i] || s.Error != "" {
			t.Errorf("sync %d: %+v", i, s)
		}
	}
	if s := h.Syncs[2]; s.Findings == 0 || !slices.Equal(s.Flagged, []string{"up.txt"}) {
		t.Errorf("the lossy sync: %+v", s)
	}
	if !strings.Contains(h.Reason, "1 replay sync has findings to review") {
		t.Errorf("reason %q", h.Reason)
	}

	h, code = f.history("--onto", "upstream", "--replays", "1")
	if code != 0 || !slices.Equal(syncIDs(h), want) || h.Unchecked != 3 || h.Syncs[0].Outcome != report.Ready || h.Syncs[1].Outcome != "" || h.Syncs[2].Outcome != "" {
		t.Fatalf("--replays 1: exit %d %+v", code, h)
	}
	if !strings.Contains(h.Reason, "3 older replay syncs were not checked") {
		t.Errorf("reason %q", h.Reason)
	}
	next := h.NextActions[len(h.NextActions)-1]
	if out := f.sh(next.Command); out.code != 3 || !strings.Contains(out.stdout, "up.txt") || strings.Contains(out.stdout, "not checked") {
		t.Errorf("%s: exit %d\n%s%s", next.Command, out.code, out.stdout, out.stderr)
	}
	text := f.cli("audit", "--onto", "upstream", "--replays", "1").stdout
	if strings.Count(text, "[replay sync, not checked]") != 3 || !strings.Contains(text, "3 older replay syncs were not checked") {
		t.Errorf("--replays 1 text:\n%s", text)
	}

	if h, code := f.history("--onto", "upstream", "--replays", "0"); code != 0 || h.Unchecked != 4 || len(h.Syncs) != 4 {
		t.Errorf("--replays 0: exit %d %+v", code, h)
	}
	for _, args := range [][]string{{"--replays", "-1"}, {"--replays", "some"}, {"--replays", "2", "--sync", newest}} {
		if out := f.cli(append([]string{"audit", "--onto", "upstream"}, args...)...); out.code != 1 || !strings.Contains(out.stderr, "--replays") {
			t.Errorf("%v: exit %d %s", args, out.code, out.stderr)
		}
	}
}

// A replay sync of an upstream release branch has no parent in upstream's
// main branch. Its merge has the release's tree, and the two last met in
// upstream. A merge that lands a PR met its branch in the fork, and
// upstream's own merges on a release branch are not the fork's.
func TestAuditFindsReplaySyncsOfReleaseBranches(t *testing.T) {
	t.Parallel()
	f := newReplayFork(t)
	f.upstream("upstream", 4, "up 4")
	f.git("checkout", "-q", "-b", "release-1")
	f.git("checkout", "-q", "-b", "libs", "upstream~1")
	f.commit("release 1", map[string]string{"libs.txt": lines("1")})
	f.git("checkout", "-q", "release-1")
	f.mergeNoFF("libs", "Merge pull request #7 from dev/libs")
	one := f.sync("release-1", nil)
	f.upstream("release-1", 8, "release 1.1")
	patch := f.sync("release-1", nil)
	f.git("checkout", "-q", "-b", "release-2", "upstream~1")
	f.commit("start release 2", map[string]string{"release.txt": lines("2")})
	f.mergeNoFF("upstream", "Merge pull request #8 from upstream/main")
	f.git("checkout", "-q", "-b", "feature", "main")
	f.commit("feature", map[string]string{"feature.txt": lines("feature")})
	f.land("feature", "Merge pull request #9 from dev/feature")
	f.carries = append(f.carries, f.git("rev-parse", "feature"))
	two := f.sync("release-2", nil)

	h, code := f.history("--onto", "upstream")
	if !slices.Equal(syncIDs(h), []string{two, patch, one}) {
		t.Fatalf("exit %d found %v\nwant %v\n%s", code, syncIDs(h), []string{two, patch, one}, f.git("log", "--graph", "--format=%h %s", "main"))
	}
	for _, s := range h.Syncs {
		if s.Strategy != "replay" || s.Outcome != report.Ready || s.Error != "" {
			t.Errorf("%+v", s)
		}
		if out := f.sh(s.Command); out.code != 0 {
			t.Errorf("%s: exit %d\n%s%s", s.Command, out.code, out.stdout, out.stderr)
		}
	}
	if code != 0 {
		t.Errorf("exit %d %s", code, h.Reason)
	}
}
