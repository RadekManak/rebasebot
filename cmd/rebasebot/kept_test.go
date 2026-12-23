package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// end closes or merges the newest PR. A merge is a merge commit on main, and
// a squash one commit with the same files.
func (f *publishFork) end(n int, how string) {
	f.t.Helper()
	state := forge.Merged
	c := f.clone()
	switch how {
	case "closed":
		state = forge.Closed
	case "merged":
		c.git("merge", "-q", "--no-ff", "-m", "Merge the sync", "origin/rebase-main")
	case "squashed":
		c.git("merge", "-q", "--squash", "origin/rebase-main")
		c.git("commit", "-q", "--allow-empty", "-m", "Sync")
	}
	c.git("push", "-q", "origin", "main")
	lf, err := local.Open(f.remote, "")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := lf.SetState(n, state); err != nil {
		f.t.Fatal(err)
	}
}

// pushWork commits on top of the PR branch as a person does.
func (f *publishFork) pushWork(subject, file string) string {
	f.t.Helper()
	p := f.clone()
	p.git("checkout", "-q", "rebase-main")
	sha := p.commit(subject, map[string]string{file: lines("by hand", subject)})
	p.git("push", "-q", "origin", "rebase-main")
	return sha
}

// job is the unattended sync, in a clone of its own.
func (f *publishFork) job() (report.Report, int) {
	f.t.Helper()
	return f.clone().json("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main")
}

// ready is a fork whose sync has no conflict and a published, open PR.
func readyFork(t *testing.T) *publishFork {
	f := newPublishFork(t)
	c := f.clone()
	c.commit("Take prefer-fork", map[string]string{".rebasebot.yaml": "rules:\n  - {paths: [\"**\"], as: prefer-fork}\n"})
	c.git("push", "-q", "origin", "main")
	if rep, code := f.job(); code != 0 || rep.Publish == nil || rep.Publish.PR.Number != 1 {
		t.Fatalf("the first sync: exit %d %s %+v", code, rep.Reason, rep.Publish)
	}
	return f
}

// Whenever a PR is over, the next sync goes on, and every commit that people
// pushed to its branch stays on a ref of the remote. The output and the new
// PR name those that no PR has.
func TestSyncKeepsWhatPeoplePushedToAPRThatIsOver(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		do   func(f *publishFork) string
		// named is set when the pushed commit is in neither PR.
		named bool
	}{
		{"pushed and closed", func(f *publishFork) string { sha := f.pushWork("Fix the notes", "fix"); f.end(1, "closed"); return sha }, true},
		{"closed and pushed", func(f *publishFork) string { f.end(1, "closed"); return f.pushWork("Fix the notes", "fix") }, true},
		{"merged and pushed", func(f *publishFork) string { f.end(1, "merged"); return f.pushWork("Fix the notes", "fix") }, true},
		{"squashed and pushed", func(f *publishFork) string { f.end(1, "squashed"); return f.pushWork("Fix the notes", "fix") }, true},
		{"pushed and merged", func(f *publishFork) string { sha := f.pushWork("Fix the notes", "fix"); f.end(1, "merged"); return sha }, false},
		{"pushed and squashed", func(f *publishFork) string {
			sha := f.pushWork("Fix the notes", "fix")
			f.end(1, "squashed")
			return sha
		}, false},
		{"rewritten and closed", func(f *publishFork) string {
			p := f.clone()
			p.git("checkout", "-q", "rebase-main")
			p.git("reset", "-q", "--hard", "HEAD~1")
			sha := p.commit("Fix the notes", map[string]string{"fix": lines("by hand")})
			p.git("push", "-q", "-f", "origin", "rebase-main")
			f.end(1, "closed")
			return sha
		}, true},
		{"closed and updated from main", func(f *publishFork) string {
			m := f.clone()
			m.commit("Add the extra tool", map[string]string{"extra": lines("tool")})
			m.git("push", "-q", "origin", "main")
			p := f.clone()
			p.git("checkout", "-q", "rebase-main")
			p.git("merge", "-q", "-m", "Merge main", "origin/main")
			p.git("push", "-q", "origin", "rebase-main")
			f.end(1, "closed")
			return p.git("rev-parse", "HEAD")
		}, false},
		{"another person's PR closed last", func(f *publishFork) string {
			f.end(1, "closed")
			f.pushWork("Fix the notes", "fix")
			lf, _ := local.Open(f.remote, "")
			if _, err := lf.Create(forge.PR{HeadRepo: f.pr(1).HeadRepo, HeadBranch: "rebase-main", BaseBranch: "main", State: forge.Open, Title: "By hand"}); err != nil {
				f.t.Fatal(err)
			}
			f.end(2, "closed")
			return f.pushWork("Fix more", "more")
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := readyFork(t)
			work := c.do(f)
			f.advanceUpstream()
			rep, code := f.job()
			if code != 0 || rep.Publish.Action != "pushed" || rep.Publish.PR == nil || rep.Publish.PR.Action != "created" {
				t.Fatalf("the next sync: exit %d %s %q", code, rep.Reason, rep.Summary)
			}
			if f.bare("rev-parse", "rebase-main") != rep.Head {
				t.Error("the branch does not hold the new sync")
			}
			refs := strings.Fields(f.bare("for-each-ref", "--contains", work, "--format=%(refname)"))
			if len(refs) == 0 {
				t.Fatalf("no ref holds %s any more: %q", work[:12], rep.Summary)
			}
			kept := "refs/rebasebot/kept/rebase-main/" + f.bare("rev-parse", work)
			body := f.pr(rep.Publish.PR.Number).Body
			if !c.named {
				if len(rep.Publish.Kept) > 0 || strings.Contains(body, "Not in this PR") || slices.Contains(refs, kept) {
					t.Errorf("%s is named as missing: %+v\n%s", work[:12], rep.Publish.Kept, body)
				}
				return
			}
			if k := rep.Publish.Kept; len(k) != 1 || k[0].Ref != kept || !k[0].New || k[0].PR == "" || k[0].Commits[k[0].Total-1].SHA != work {
				t.Errorf("the report says %+v", k)
			}
			if !summaryHas(rep, work[:12]) || !summaryHas(rep, kept) || !strings.Contains(body, work[:12]) || !strings.Contains(body, kept) {
				t.Errorf("the output or the new PR does not name %s and %s:\n%q\n%s", work[:12], kept, rep.Summary, body)
			}
		})
	}
}

// The output and the new PR name each commit that people brought to a branch
// whose PR is over, also through a merge, and nothing else. A second run
// changes nothing.
func TestSyncNamesExactlyTheCommitsThatNoPRHas(t *testing.T) {
	t.Parallel()
	// side merges a branch with one commit into the PR branch in p.
	side := func(p *repo, args ...string) string {
		p.git("checkout", "-q", "-b", "side", "origin/rebase-main")
		sha := p.commit("Fix on a side branch", map[string]string{"side": lines("by hand")})
		p.git("checkout", "-q", "rebase-main")
		p.git(append([]string{"merge", "-q", "--no-ff", "-m", "Merge side", "side"}, args...)...)
		return sha
	}
	for _, c := range []struct {
		name string
		// do changes the PR branch, which p has checked out, and returns the
		// commits to name. Without them, it is followed by a push.
		do func(f *publishFork, p *repo) []string
		// first ends the PR before that, instead of after it.
		first string
	}{
		{name: "a merged branch", do: func(f *publishFork, p *repo) []string { return []string{side(p)} }},
		{name: "a merged branch, after the PR was merged", first: "merged", do: func(f *publishFork, p *repo) []string { return []string{side(p)} }},
		{name: "a merged branch and a commit on top", do: func(f *publishFork, p *repo) []string {
			return []string{side(p), p.commit("Fix the notes", map[string]string{"fix": lines("by hand")})}
		}},
		{name: "a commit, a merged branch and an empty commit", do: func(f *publishFork, p *repo) []string {
			first := p.commit("Fix the notes", map[string]string{"fix": lines("by hand")})
			sha := side(p)
			p.git("commit", "-q", "--allow-empty", "-m", "Run CI again")
			return []string{first, sha}
		}},
		{name: "a merge with a change of its own", do: func(f *publishFork, p *repo) []string {
			sha := side(p, "--no-commit")
			return []string{sha, p.commit("Merge side", map[string]string{"extra": lines("in the merge")})}
		}},
		{name: "a merge of main", do: func(f *publishFork, p *repo) []string {
			p.git("merge", "-q", "--no-ff", "-m", "Merge main", "origin/main")
			return nil
		}},
		{name: "a merge of a newer main", do: func(f *publishFork, p *repo) []string {
			for i := range 3 {
				f.advanceMain(fmt.Sprint("Add tool ", i), map[string]string{fmt.Sprint("tool", i): lines("tool")})
			}
			p.git("fetch", "-q", "origin")
			p.git("merge", "-q", "--no-ff", "-m", "Merge main", "origin/main")
			return nil
		}},
		{name: "a merge of a newer upstream", do: func(f *publishFork, p *repo) []string {
			f.advanceUpstream()
			p.git("fetch", "-q", "origin")
			p.git("merge", "-q", "--no-ff", "-m", "Merge upstream", "origin/upstream")
			return nil
		}},
		{name: "a reworded commit", do: func(f *publishFork, p *repo) []string {
			p.git("commit", "-q", "--amend", "-m", "Say it better")
			return nil
		}},
		{name: "an amended commit", do: func(f *publishFork, p *repo) []string {
			p.write("extra", lines("amended"))
			p.git("add", "extra")
			p.git("commit", "-q", "--amend", "-m", "Do more")
			return []string{p.git("rev-parse", "HEAD")}
		}},
		{name: "an older revision", do: func(f *publishFork, p *repo) []string {
			old := p.git("rev-parse", "HEAD")
			f.advanceMain("Add a tool", map[string]string{"tool": lines("tool")})
			if rep, code := f.job(); code != 0 || rep.Publish.Action != "pushed" || rep.Head == old {
				f.t.Fatalf("a newer revision: exit %d %+v", code, rep.Publish)
			}
			p.git("fetch", "-q", "origin")
			return nil
		}},
		{name: "a commit that somebody took to main", do: func(f *publishFork, p *repo) []string {
			sha := p.commit("Fix the notes", map[string]string{"fix": lines("by hand")})
			p.git("checkout", "-q", "main")
			p.git("commit", "-q", "--allow-empty", "-m", "Something else")
			p.git("cherry-pick", sha)
			// Later work on the same lines does not make it missing again.
			p.commit("Fix the notes again", map[string]string{"fix": lines("by hand", "and better")})
			p.git("push", "-q", "origin", "main")
			p.git("checkout", "-q", "rebase-main")
			return nil
		}},
		{name: "many commits", do: func(f *publishFork, p *repo) []string {
			var shas []string
			for i := range 23 {
				shas = append(shas, p.commit(fmt.Sprint("Fix ", i), map[string]string{fmt.Sprint("fix", i): lines("by hand")}))
			}
			return shas
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := readyFork(t)
			if c.first != "" {
				f.end(1, c.first)
			}
			p := f.clone()
			p.git("checkout", "-q", "rebase-main")
			want := c.do(f, p)
			p.git("push", "-q", "-f", "origin", "rebase-main")
			head := p.git("rev-parse", "HEAD")
			if c.first == "" {
				f.end(1, "closed")
			}
			for run := range 2 {
				up := f.clone()
				up.git("checkout", "-q", "-b", "up", "origin/upstream")
				up.commit("Move upstream", map[string]string{"README": lines("move", fmt.Sprint(run))})
				up.git("push", "-q", "origin", "up:upstream")
				rep, code := f.job()
				if code != 0 || rep.Publish.Action != "pushed" || f.bare("for-each-ref", "--contains", head) == "" {
					t.Fatalf("the next sync: exit %d %s %+v", code, rep.Reason, rep.Publish)
				}
				named(t, f, rep, want...)
				state := f.remoteState()
				if rep, _ := f.job(); f.remoteState() != state {
					t.Errorf("one more run changes something: %q", rep.Summary)
				} else {
					named(t, f, rep, want...)
				}
			}
		})
	}
}

// A person can merge a newer upstream than the sync replays onto. Its commits
// are upstream's, whatever revision the sync names.
func TestSyncDoesNotNameTheCommitsOfANewerUpstream(t *testing.T) {
	t.Parallel()
	f := readyFork(t)
	up := filepath.Join(t.TempDir(), "upstream.git")
	f.git("init", "-q", "--bare", "-b", "main", up)
	f.bare("push", "-q", up, "upstream:main")
	next := f.clone()
	next.git("remote", "add", "upstream", up)
	next.git("fetch", "-q", "upstream")
	next.git("checkout", "-q", "-b", "up", "upstream/main")
	onto := next.commit("Release it", map[string]string{"README": lines("release")})
	for i := range 3 {
		next.commit(fmt.Sprint("Go on ", i), map[string]string{"next": lines("on", fmt.Sprint(i))})
	}
	next.git("push", "-q", "upstream", "up:main")

	next.git("checkout", "-q", "rebase-main")
	next.git("merge", "-q", "--no-ff", "-m", "Merge upstream", "up")
	work := next.commit("Fix the notes", map[string]string{"fix": lines("by hand")})
	next.git("push", "-q", "origin", "rebase-main")
	f.end(1, "closed")
	c := f.clone()
	c.git("remote", "add", "upstream", up)
	c.git("fetch", "-q", "upstream")
	rep, code := c.json("sync", "--onto", onto, "--to", "origin/rebase-main")
	if code != 0 || rep.Publish.Action != "pushed" {
		t.Fatalf("the next sync: exit %d %s", code, rep.Reason)
	}
	named(t, f, rep, work)
}

// named checks that rep and the PR it wrote name the commits in want, and no
// other, as those that no PR has.
func named(t *testing.T, f *publishFork, rep report.Report, want ...string) {
	t.Helper()
	var got []string
	total := 0
	for _, k := range rep.Publish.Kept {
		total += k.Total
		for _, c := range k.Commits {
			got = append(got, c.SHA)
		}
	}
	first := want[:min(len(want), 20)]
	if total != len(want) || !slices.Equal(got, first) {
		t.Errorf("the report names %d %q, want %d %q", total, got, len(want), want)
	}
	body := f.pr(rep.Publish.PR.Number).Body
	if strings.Contains(body, "Not in this PR") != (len(want) > 0) || summaryHas(rep, "no PR has") != (len(want) > 0) {
		t.Errorf("with %d commits to name, the output and the PR say:\n%q\n%s", len(want), rep.Summary, body)
	}
	for _, sha := range first {
		if !strings.Contains(body, "- "+sha[:12]+" ") {
			t.Errorf("the PR does not name %s:\n%s", sha[:12], body)
		}
	}
}

// foldKept resumes PR n in a new clone and folds sha, which is on a kept ref
// or on the branch, into the PR's first carry. edit changes the files before
// they are saved.
func (f *publishFork) foldKept(n int, sha string, edit func(p *repo, dir string)) *repo {
	f.t.Helper()
	p := f.clone()
	rep, code := p.json("resume", local.URL(f.remote, n))
	if code == 1 {
		f.t.Fatalf("resume: %s", rep.Reason)
	}
	p.git("fetch", "-q", "origin", "refs/rebasebot/kept/*:refs/kept/*")
	f.edit(p, rep.Results[0].Carry.SHA, edit, "--fold-in", sha)
	return p
}

// edit saves a carry of the session in p with what do makes of it.
func (f *publishFork) edit(p *repo, carry string, do func(p *repo, dir string), args ...string) {
	f.t.Helper()
	rep, code := p.json(append([]string{"edit", carry}, args...)...)
	if code == 1 {
		f.t.Fatalf("edit %q: %s", args, rep.Reason)
	}
	if do != nil {
		do(p, rep.Repair.Worktree)
	}
	if rep, code := settle(p, "it belongs to that commit"); code != 0 {
		f.t.Fatalf("continue: exit %d %s", code, rep.Reason)
	}
}

func (f *publishFork) publish(p *repo) report.Report {
	f.t.Helper()
	rep, code := p.json("publish")
	if code != 0 || rep.Publish.Action != "pushed" {
		f.t.Fatalf("publish: exit %d %s %+v", code, rep.Reason, rep.Publish)
	}
	return rep
}

// A PR that has a kept commit does not call it missing. Taking the fold back
// brings the mention back, and so does closing that PR. When it landed, by a
// merge or a squash, no later PR mentions the commit, whatever becomes of the
// carry that it was folded into.
func TestAFoldEndsTheMentionOfAKeptCommit(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"closed", "merged", "squashed"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := readyFork(t)
			f.end(1, "closed")
			work := f.pushWork("Fix the notes", "fix")
			other := f.pushWork("Fix more", "more")
			move := func(n int) report.Report {
				t.Helper()
				c := f.clone()
				c.git("checkout", "-q", "-b", "up", "origin/upstream")
				c.commit("Move upstream", map[string]string{"README": lines("move", fmt.Sprint(n))})
				c.git("push", "-q", "origin", "up:upstream")
				rep, code := f.job()
				if code != 0 || rep.Publish.Action != "pushed" || rep.Publish.PR.Number != n {
					t.Fatalf("the sync for PR %d: exit %d %s %+v", n, code, rep.Reason, rep.Publish)
				}
				return rep
			}
			named(t, f, move(2), work, other)

			// The carry takes the change in other words.
			adapt := func(p *repo, dir string) {
				p.write(filepath.Join(dir, "fix"), lines("by hand", "as the carry says it"))
			}
			p := f.foldKept(2, work, adapt)
			rep := f.publish(p)
			named(t, f, rep, other)
			carry := rep.Results[0].Carry.SHA
			f.edit(p, carry, func(p *repo, dir string) {
				if err := os.Remove(filepath.Join(dir, "fix")); err != nil {
					t.Fatal(err)
				}
			})
			named(t, f, f.publish(p), work, other)
			f.edit(p, carry, adapt, "--fold-in", work)
			f.edit(p, carry, nil, "--fold-in", other)
			rep = f.publish(p)
			named(t, f, rep)
			if again, _ := p.json("publish"); again.Publish.Action != "unchanged" || len(again.Publish.Kept) > 0 {
				t.Errorf("publishing again: %+v", again.Publish)
			}

			f.end(2, how)
			if how == "closed" {
				named(t, f, move(3), work, other)
				return
			}
			f.advanceMain("Reword the fix", map[string]string{"fix": lines("in the fork's words"), "more": lines("something else")})
			rep = move(3)
			named(t, f, rep)
			// Its carry goes, and the review note says so now.
			p = f.clone()
			p.json("resume", local.URL(f.remote, 3))
			i := slices.IndexFunc(rep.Results, func(res report.Result) bool { return strings.Contains(res.Carry.Subject, "Reword the fix") })
			for _, res := range slices.Backward(rep.Results[:i+1]) {
				if got, code := p.json("drop", res.Carry.SHA, "--reason", "upstream has it"); code == 1 {
					t.Fatalf("drop: %s", got.Reason)
				}
			}
			named(t, f, f.publish(p))
			f.end(3, "closed")
			named(t, f, move(4))
		})
	}
}

// A commit folded into an open PR is in no PR any more when that PR is closed.
// One whose fold was taken back is in none either, also when the PR landed
// after a push that left its text as it was.
func TestSyncNamesACommitWhoseFoldIsGone(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"closed", "taken back", "taken back and merged", "taken back and squashed"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := readyFork(t)
			work := f.pushWork("Fix the notes", "fix")
			p := f.foldKept(1, work, nil)
			rep := f.publish(p)
			named(t, f, rep)
			if how != "closed" {
				f.edit(p, rep.Results[0].Carry.SHA, func(p *repo, dir string) {
					if err := os.Remove(filepath.Join(dir, "fix")); err != nil {
						t.Fatal(err)
					}
				})
			}
			switch how {
			case "closed":
				f.end(1, "closed")
			case "taken back":
				named(t, f, f.publish(p), work)
				return
			default:
				if rep, code := p.json("push"); code != 0 || rep.Publish.Action != "pushed" || len(rep.Publish.Kept) != 1 {
					t.Fatalf("push: exit %d %s %+v", code, rep.Reason, rep.Publish)
				}
				f.end(1, strings.TrimPrefix(how, "taken back and "))
			}
			f.advanceUpstream()
			rep, _ = f.job()
			named(t, f, rep, work)
			if k := rep.Publish.Kept; len(k) != 1 || k[0].New || k[0].Number != 1 || how == "closed" && k[0].State != "closed" {
				t.Errorf("the report says %+v", k)
			}
		})
	}
}

// A squash takes a fold to main, also when somebody pushed to the PR after it
// and that head is gone with the branch.
func TestAFoldLandsWithASquashOfAHeadThatIsGone(t *testing.T) {
	t.Parallel()
	f := readyFork(t)
	work := f.pushWork("Fix the notes", "fix")
	f.publish(f.foldKept(1, work, func(p *repo, dir string) {
		p.write(filepath.Join(dir, "fix"), lines("by hand", "as the carry says it"))
	}))
	f.pushWork("Fix more", "more")
	f.end(1, "squashed")
	f.clone().git("push", "-q", "origin", "--delete", "rebase-main")
	f.advanceMain("Reword the fix", map[string]string{"fix": lines("in the fork's words")})
	f.advanceUpstream()
	rep, _ := f.job()
	named(t, f, rep)
}

// A kept commit that no PR has stays named until a person deletes its ref: in
// the PR of a later sync, and when a run stopped before it opened the PR. A
// fresh clone gets it with the printed command and folds it into its carry,
// which ends the mention and leaves the ref.
// A job may decide by publish.kept whether a PR can merge without a person.
// So a run that looked for kept commits says so when it found none, and one
// that did not look says nothing.
func TestTheReportSaysWhetherItLookedForKeptCommits(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	job := func(action string) string {
		t.Helper()
		res := f.clone().cli("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--json")
		var rep struct{ Publish map[string]json.RawMessage }
		if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil || res.code != 0 || string(rep.Publish["action"]) != `"`+action+`"` {
			t.Fatalf("exit %d, %v, action %s; want %s", res.code, err, rep.Publish["action"], action)
		}
		return string(rep.Publish["kept"])
	}
	for _, action := range []string{"pushed", "unchanged"} {
		if kept := job(action); kept != "[]" {
			t.Errorf("%s: kept is %q, not an empty list", action, kept)
		}
	}
	f.label(1, "hold")
	if kept := job("paused"); kept != "" {
		t.Errorf("paused: kept is %s", kept)
	}
	f.end(1, "closed")
	if kept := job("up-to-date"); kept != "" {
		t.Errorf("up-to-date: kept is %s", kept)
	}
	work := f.pushWork("Fix the notes", "fix")
	f.advanceUpstream()
	for _, action := range []string{"pushed", "unchanged"} {
		if kept := job(action); !strings.Contains(kept, work) {
			t.Errorf("%s: kept is %q without %s", action, kept, work)
		}
	}
	p := f.clone()
	p.json("resume", local.URL(f.remote, 2))
	decide(f, p)
	f.publish(p)
	if kept := job("left-alone"); kept != "" {
		t.Errorf("left-alone: kept is %s", kept)
	}
}

func TestKeptCommitStaysNamedUntilItsRefIsGone(t *testing.T) {
	t.Parallel()
	f := readyFork(t)
	f.end(1, "closed")
	work := f.pushWork("Fix the notes", "fix")
	kept := "refs/rebasebot/kept/rebase-main/" + work

	f.advanceUpstream()
	before := f.remoteState()
	dry, code := f.clone().json("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--dry-run")
	if code != 0 || len(dry.Publish.Kept) != 1 || !summaryHas(dry, "would replace the branch and keep it on origin as "+kept) || f.remoteState() != before {
		t.Errorf("a dry run: exit %d %q", code, dry.Summary)
	}

	// The forge fails after the push.
	pulls := filepath.Join(f.remote, local.DirName, "pulls")
	if err := os.Chmod(pulls, 0o555); err != nil {
		t.Fatal(err)
	}
	rep, code := f.job()
	if err := os.Chmod(pulls, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 && (code != 1 || f.bare("rev-parse", "rebase-main") == work) {
		t.Fatalf("with a forge that fails: exit %d %s", code, rep.Reason)
	}
	rep, code = f.job()
	if code != 0 || rep.Publish.PR.Number != 2 || !strings.Contains(f.pr(2).Body, kept) || !summaryHas(rep, kept) {
		t.Fatalf("after a run that stopped before it opened the PR: exit %d %q\n%s", code, rep.Summary, f.pr(2).Body)
	}
	state := f.remoteState()
	if rep, _ = f.job(); f.remoteState() != state || len(rep.Publish.Kept) != 1 || rep.Publish.Kept[0].New || rep.Publish.Kept[0].Number != 1 {
		t.Errorf("one more run changes something, or says %+v", rep.Publish.Kept)
	}

	c := f.clone()
	c.git("checkout", "-q", "-b", "up", "origin/upstream")
	c.commit("Document it again", map[string]string{"README": lines("again")})
	c.git("push", "-q", "origin", "up:upstream")
	if rep, code = f.job(); code != 0 || rep.Publish.PR.Action != "updated" || !strings.Contains(f.pr(2).Body, kept) {
		t.Fatalf("the PR of a later sync: exit %d %q\n%s", code, rep.Summary, f.pr(2).Body)
	}

	tag := f.bare("rev-parse", kept)
	f.bare("update-ref", "-d", kept)
	if rep, code = f.job(); code != 0 || len(rep.Publish.Kept) > 0 || strings.Contains(f.pr(2).Body, "Not in this PR") {
		t.Errorf("without the ref: exit %d %q\n%s", code, rep.Summary, f.pr(2).Body)
	}
	f.bare("update-ref", kept, tag)
	if rep, code = f.job(); code != 0 || len(rep.Publish.Kept) != 1 || !strings.Contains(f.pr(2).Body, kept) {
		t.Errorf("with the ref again: exit %d %q\n%s", code, rep.Summary, f.pr(2).Body)
	}

	person := f.clone()
	person.json("resume", local.URL(f.remote, 2))
	i := slices.IndexFunc(rep.NextActions, func(a report.Action) bool { return strings.HasPrefix(a.Command, "git fetch ") })
	if i < 0 {
		t.Fatalf("no command that fetches the commit: %+v", rep.NextActions)
	}
	person.git(strings.Fields(rep.NextActions[i].Command)[1:]...)
	if rep, code = person.json("edit", rep.Results[0].Carry.SHA, "--fold-in", work); code != 2 && code != 0 {
		t.Fatalf("edit --fold-in: exit %d %s", code, rep.Reason)
	}
	settle(person, "the fix belongs to it")
	if rep, code = person.json("publish"); code != 0 || f.bare("show", "rebase-main:fix") == "" {
		t.Fatalf("publish with the kept commit: exit %d %s", code, rep.Reason)
	}
	if len(rep.Publish.Kept) > 0 || strings.Contains(f.pr(2).Body, "Not in this PR") || f.bare("rev-parse", kept) != tag {
		t.Errorf("the PR has the commit: %q\n%s", rep.Summary, f.pr(2).Body)
	}
}

// With more than one kept commit, a run without news leaves the PR as it is.
func TestKeptCommitsAreNamedInOneOrder(t *testing.T) {
	t.Parallel()
	f := readyFork(t)
	for n := 1; n <= 2; n++ {
		f.end(n, "closed")
		// The later one comes last by name.
		for i := 0; ; i++ {
			if work := f.pushWork(fmt.Sprintf("Fix %d, part %d", n, i), "fix"); (work < "8") == (n == 1) {
				break
			}
		}
		c := f.clone()
		c.git("checkout", "-q", "-b", "up", "origin/upstream")
		c.commit("Move upstream", map[string]string{"README": lines("move", fmt.Sprint(n))})
		c.git("push", "-q", "origin", "up:upstream")
		if rep, code := f.job(); code != 0 || rep.Publish.Action != "pushed" || len(rep.Publish.Kept) != n {
			t.Fatalf("the sync after PR %d: exit %d %s %+v", n, code, rep.Reason, rep.Publish)
		}
		state, body := f.remoteState(), f.pr(n+1).Body
		if rep, code := f.job(); code != 0 || rep.Publish.Action != "unchanged" || rep.Publish.PR.Action != "unchanged" || f.remoteState() != state || f.pr(n+1).Body != body {
			t.Errorf("one more run with %d kept refs: exit %d, PR %s\n%s", n, code, rep.Publish.PR.Action, f.pr(n+1).Body)
		}
	}
}

// The branch is replaced only together with the ref that keeps its commits.
func TestNothingReplacesACommitThatCannotBeKept(t *testing.T) {
	t.Parallel()
	f := readyFork(t)
	work := f.pushWork("Fix the notes", "fix")
	f.end(1, "closed")
	f.advanceUpstream()
	hook := filepath.Join(f.remote, "hooks", "update")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncase \"$1\" in refs/rebasebot/kept/*) echo 'no such refs here' >&2; exit 1 ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rep, code := f.job()
	if code != 1 || f.bare("rev-parse", "rebase-main") != work {
		t.Errorf("exit %d %s, and the branch is at %s", code, rep.Reason, f.bare("rev-parse", "rebase-main"))
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if rep, code = f.job(); code != 0 || len(rep.Publish.Kept) != 1 || f.bare("for-each-ref", "--contains", work) == "" {
		t.Errorf("once it can be kept: exit %d %s %q", code, rep.Reason, rep.Summary)
	}
}

// A commit that a person folded into a carry stays on a ref too.
func TestPublishKeepsACommitThatItFoldedIn(t *testing.T) {
	t.Parallel()
	f := readyFork(t)
	work := f.pushWork("Fix the notes", "fix")
	p := f.clone()
	rep, _ := p.json("resume", f.url)
	if rep, code := p.json("edit", rep.Results[0].Carry.SHA, "--fold-in", work); code != 2 && code != 0 {
		t.Fatalf("edit --fold-in: exit %d %s", code, rep.Reason)
	}
	settle(p, "the fix belongs to it")
	pub, code := p.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" || len(pub.Publish.Kept) > 0 {
		t.Fatalf("publish: exit %d %s %+v", code, pub.Reason, pub.Publish)
	}
	if f.bare("for-each-ref", "--contains", work) == "" {
		t.Errorf("no ref holds %s", work[:12])
	}
}
