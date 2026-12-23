package main

import (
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

// A kept commit stays named until a person deletes its ref: in the PR of a
// later sync, and when a run stopped before it opened the PR. A fresh clone
// gets it with the printed command and folds it into its carry.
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

	f.bare("update-ref", "-d", kept)
	if rep, code = person.json("publish"); code != 0 || len(rep.Publish.Kept) > 0 || strings.Contains(f.pr(2).Body, "Not in this PR") {
		t.Errorf("without the ref: exit %d %q\n%s", code, rep.Summary, f.pr(2).Body)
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
