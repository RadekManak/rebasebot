package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// fixture is marker text that a fork keeps on purpose. Its labels are those
// that `git merge upstream` writes, so a conflict left by hand reads alike.
const fixture = "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> upstream\n"

// withFixture is numbered with the fixture after line 3.
func withFixture(over map[int]string) string {
	return strings.Replace(numbered(20, over), "line 4\n", fixture+"line 4\n", 1)
}

// fixtureFork has a fork whose first commit adds the fixture to f and to a
// file of its own, and whose second edits line 15 of f. Upstream edits the
// lines of up in f.
func fixtureFork(t *testing.T, policy string, up map[int]string) *repo {
	t.Helper()
	r := newRepo(t)
	base := map[string]string{"f": numbered(20, nil)}
	if policy != "" {
		base[".rebasebot.yaml"] = policy
	}
	r.commit("base", base)
	r.git("branch", "upstream")
	r.commit("carry: test data", map[string]string{"f": withFixture(nil), "testdata/merge.txt": fixture})
	r.commit("carry: edit f", map[string]string{"f": withFixture(map[int]string{15: "fork 15"})})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream", map[string]string{"f": numbered(20, up)})
	r.git("checkout", "-q", "main")
	return r
}

// markerFailures lists the paths on which an open finding is about markers.
func markerFailures(rep report.Report) []string {
	var out []string
	for _, c := range failing(rep) {
		if c.Name == "no-new-markers" {
			out = append(out, c.Path)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// landOn makes the sync's head the tip of main, as merging its PR does, and
// adds a commit to upstream.
func (r *repo) landOn(rep report.Report) {
	r.t.Helper()
	r.git("merge", "-q", "--ff-only", rep.Head)
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: later", map[string]string{"later": lines("later")})
	r.git("checkout", "-q", "main")
}

var strategies = map[string]string{"rebase": "", "merge": "strategy: merge\n"}

// A fork that keeps marker text on purpose syncs, its sync audits, and so
// does the next one, under either strategy.
func TestMarkerTextOfTheForkSyncs(t *testing.T) {
	t.Parallel()
	for name, policy := range strategies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := fixtureFork(t, policy, map[int]string{10: "upstream 10"})
			for range 2 {
				rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
				if code != 0 || rep.Outcome != report.Ready {
					t.Fatalf("exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
				}
				if got, want := r.blob(rep.Head, "f"), withFixture(map[int]string{10: "upstream 10", 15: "fork 15"}); got != want {
					t.Fatalf("f:\n%s\nwant:\n%s", got, want)
				}
				r.landOn(rep)
				if rep, code := r.json("audit", "--sync", rep.SyncMerge, "--landed", rep.Head, "--onto", "upstream~1"); code != 0 || rep.Outcome != report.Ready {
					t.Fatalf("audit: exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
				}
			}
		})
	}
}

// The fork's marker text excuses no conflict in the same file: not one that
// is continued as Git wrote it, and not one whose labels read like the
// text's.
func TestConflictLeftBesideMarkerTextFails(t *testing.T) {
	t.Parallel()
	merged := withFixture(map[int]string{15: "upstream 15\nfork 15"})
	for name, policy := range strategies {
		for how, edit := range map[string]func(string) string{
			"as it is":              func(s string) string { return s },
			"without the fork text": func(s string) string { return strings.Replace(s, fixture, "", 1) },
			"with only its end": func(s string) string {
				return s[:strings.Index(s, "<<<<<<< upstream")] + s[strings.Index(s, ">>>>>>> "):]
			},
			"with the same labels": func(string) string {
				return strings.Replace(merged, "upstream 15\nfork 15\n", strings.NewReplacer("ours", "upstream 15", "theirs", "fork 15").Replace(fixture), 1)
			},
			"with the same labels, in place of the text": func(string) string {
				return numbered(20, map[int]string{15: strings.TrimSuffix(strings.NewReplacer("ours", "upstream 15", "theirs", "fork 15").Replace(fixture), "\n")})
			},
			"with a separator inside the text": func(string) string { return strings.Replace(merged, "ours\n", "ours\n=======\n", 1) },
			"resolved":                         func(string) string { return merged },
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				r := fixtureFork(t, policy, map[int]string{15: "upstream 15"})
				rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
				if rep.Outcome != report.NeedsResolver || !slices.Equal(markerFailures(rep), []string{"f"}) {
					t.Fatalf("outcome %s (%s), markers in %v", rep.Outcome, rep.Reason, markerFailures(rep))
				}
				n, _ := r.json("next")
				f := filepath.Join(n.Repair.Worktree, "f")
				r.write(f, edit(r.read(f)))
				r.git("-C", n.Repair.Worktree, "add", "f")
				rep, _ = r.json("continue", "--allow-unchanged")
				want := []string{"f"}
				if how == "resolved" {
					want = nil
				}
				if got := markerFailures(rep); !slices.Equal(got, want) || (rep.Outcome == report.Ready) != (want == nil) {
					t.Errorf("outcome %s (%s), markers in %v, want %v", rep.Outcome, rep.Reason, got, want)
				}
			})
		}
	}
}

// Someone merges a sync with its conflict unresolved. The block is now in a
// commit of the fork's, and still no text that it keeps on purpose: every
// later sync fails until it is gone.
func TestConflictThatLandedStillFails(t *testing.T) {
	t.Parallel()
	for name, policy := range strategies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := fixtureFork(t, policy, map[int]string{15: "upstream 15"})
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			r.landOn(rep)
			audit, _ := r.json("audit", "--sync", rep.SyncMerge, "--landed", rep.Head, "--onto", "upstream~1")
			if got := markerFailures(audit); !slices.Equal(got, []string{"f"}) {
				t.Errorf("audit: markers in %v, want f", got)
			}
			for range 2 {
				rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
				if got := markerFailures(rep); code == 0 || !slices.Equal(got, []string{"f"}) {
					t.Fatalf("exit %d outcome %s (%s), markers in %v, want f", code, rep.Outcome, rep.Reason, got)
				}
				if !slices.ContainsFunc(failing(rep), func(c report.Check) bool {
					return strings.Contains(c.Evidence, "an earlier sync left the conflict unresolved")
				}) {
					t.Errorf("nothing says where the conflict is from: %+v", failing(rep))
				}
				r.landOn(rep)
			}
		})
	}
}

// A person who merges upstream by hand and commits the conflict leaves
// markers that read like the fork's own text.
func TestAuditFindsAConflictBesideMarkerText(t *testing.T) {
	t.Parallel()
	r := fixtureFork(t, "", map[int]string{15: "upstream 15"})
	left := strings.NewReplacer("ours", "fork 15", "theirs", "upstream 15").Replace(fixture)
	r.git("merge", "-q", "--no-ff", "-s", "ours", "--no-commit", "upstream")
	m := r.commit("Merge upstream", map[string]string{"f": withFixture(map[int]string{15: strings.TrimSuffix(left, "\n")})})
	if rep, _ := r.json("audit", "--sync", m, "--onto", "upstream"); !slices.Equal(markerFailures(rep), []string{"f"}) {
		t.Errorf("outcome %s (%s), markers in %v, want f", rep.Outcome, rep.Reason, markerFailures(rep))
	}
	r.git("reset", "-q", "--hard", "main~1")
}

// A commit that folds several carries may hold what each of them adds, also
// where a later one renames the file.
func TestMarkerTextInAFoldedCommit(t *testing.T) {
	t.Parallel()
	for name, policy := range map[string]string{"rename": "", "removed again": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := fixtureFork(t, policy, map[int]string{10: "upstream 10"})
			if name == "rename" {
				r.git("mv", "f", "g")
				r.git("mv", "testdata/merge.txt", "testdata/conflict.txt")
				r.commit("carry: rename", nil)
			} else {
				r.commit("carry: no test data", map[string]string{"f": numbered(20, map[int]string{15: "fork 15"}), "testdata/merge.txt": ""})
			}
			shas := strings.Fields(r.git("rev-list", "--reverse", "upstream..main"))
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			if code != 0 {
				t.Fatalf("sync: exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
			}
			rep, code = r.arrangeFile("pick " + shas[0] + "\nfixup " + shas[1] + "\nfixup " + shas[2] + "\n")
			if code != 0 || rep.Outcome != report.Ready {
				t.Fatalf("arrange: exit %d outcome %s (%s) %+v", code, rep.Outcome, rep.Reason, failing(rep))
			}
			// Without the last carry, the text is where the first one put it.
			rep, code = r.json("drop", shas[2], "--reason", "not needed")
			if got := markerFailures(rep); len(got) > 0 || !strings.Contains(r.blob(rep.Head, "f"), fixture) {
				t.Errorf("drop: exit %d outcome %s (%s), markers in %v", code, rep.Outcome, rep.Reason, got)
			}
		})
	}
}

// Regenerate may write the fork's marker text again, and no other.
func TestMarkerTextInARebuiltFile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		run  string
		want []string
	}{
		"the fork's":     {"cat f testdata/merge.txt > gen.txt", nil},
		"something else": {"(cat f testdata/merge.txt; printf '<<<<<<< a\\nx\\n=======\\ny\\n>>>>>>> b\\n') > gen.txt", []string{"gen.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t)
			r.commit("base", map[string]string{"f": numbered(20, nil), "gen.txt": numbered(20, nil), ".rebasebot.yaml": lines(
				"rules:", "  - {paths: [gen.txt], as: generated}", "regenerate:", "  run: \""+strings.ReplaceAll(tc.run, `\`, `\\`)+"\"", "  outputs: [gen.txt]")})
			r.git("branch", "upstream")
			r.commit("carry: test data", map[string]string{"testdata/merge.txt": fixture, "gen.txt": numbered(20, nil) + fixture})
			r.git("checkout", "-q", "upstream")
			r.commit("upstream", map[string]string{"f": numbered(20, map[int]string{20: "upstream 20"}), "gen.txt": numbered(20, map[int]string{20: "upstream 20"})})
			r.git("checkout", "-q", "main")
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			if got := markerFailures(rep); !slices.Equal(got, tc.want) || (code == 0) != (tc.want == nil) {
				t.Errorf("exit %d outcome %s (%s), markers in %v, want %v: %+v", code, rep.Outcome, rep.Reason, got, tc.want, failing(rep))
			}
		})
	}
}

// verify --pr says of a published sync what the sync said.
func TestVerifyPRAllowsMarkerText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		up   map[int]string
		want string
	}{
		"clean":    {map[int]string{10: "upstream 10"}, "pass"},
		"conflict": {map[int]string{15: "upstream 15"}, "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &publishFork{repairFork: &repairFork{repo: fixtureFork(t, "", tc.up)}, remote: filepath.Join(t.TempDir(), "fork.git")}
			f.git("init", "-q", "--bare", "-b", "main", f.remote)
			f.remote, _ = filepath.EvalSymlinks(f.remote)
			f.git("remote", "add", "origin", f.remote)
			f.git("push", "-q", "origin", "main", "upstream")
			f.url = local.URL(f.remote, 1)
			if rep, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 {
				t.Fatalf("sync: exit %d (%s)", code, rep.Reason)
			}
			rep, code := f.clone().json("verify", "--pr", f.url)
			if rep.Publish == nil || rep.Publish.Check == nil || rep.Publish.Check.Conclusion != tc.want || (len(markerFailures(rep)) > 0) != (tc.want == "fail") {
				t.Errorf("exit %d outcome %s (%s), markers in %v, publish %+v", code, rep.Outcome, rep.Reason, markerFailures(rep), rep.Publish)
			}
		})
	}
}
