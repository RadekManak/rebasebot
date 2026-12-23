package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// setDraft makes PR n a draft, or ready for review, as a person does.
func (f *publishFork) setDraft(n int, draft bool) {
	f.t.Helper()
	lf, err := local.Open(f.remote, "")
	if err != nil {
		f.t.Fatal(err)
	}
	was := f.pr(n)
	pr := was
	pr.Draft = draft
	if _, err := lf.Update(was, pr); err != nil {
		f.t.Fatal(err)
	}
}

// A person turns the ready PR into a draft to stop it, and the next job must
// not take that back. The report says that it is one.
func TestADraftThatAPersonMadeStays(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		moved bool
		pr    []string
	}{
		{"same inputs", false, nil},
		{"new upstream", true, nil},
		{"same inputs, marked by labels", false, []string{"  needs-resolver: [labels]", "  needs-resolver-labels: [manual]"}},
		{"new upstream, marked by labels", true, []string{"  needs-resolver: [labels]", "  needs-resolver-labels: [manual]"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := prFork(t, true, c.pr...)
			f.sync()
			f.setDraft(1, true)
			if c.moved {
				f.advanceUpstream()
			}
			if rep := f.sync(); !f.pr(1).Draft || !rep.Publish.PR.Draft {
				t.Errorf("a person made PR #1 a draft; after the job (%s) it is one: %v, and in the report: %v", rep.Publish.Action, f.pr(1).Draft, rep.Publish.PR.Draft)
			}
		})
	}
}

// notReady publishes from p a session that waits for an acceptance, and
// returns what accepts it.
func notReady(f *publishFork, p *repo, carry string) (accept func() report.Report) {
	f.t.Helper()
	opened, _ := p.json("edit", carry)
	if opened.Repair == nil {
		f.t.Fatalf("edit: %s", opened.Reason)
	}
	p.write(filepath.Join(opened.Repair.Worktree, settings), settingsCarry)
	rep, code := p.json("continue")
	if code != 3 {
		f.t.Fatalf("continue: exit %d %s", code, rep.Reason)
	}
	f.publish(p)
	return func() report.Report {
		f.t.Helper()
		for _, a := range rep.NextActions {
			if args, ok := strings.CutPrefix(a.Command, "rebasebot accept"); ok {
				p.json(append([]string{"accept"}, append(strings.Fields(strings.TrimSuffix(args, ` --reason "explain why"`)), "--reason", "it is right")...)...)
			}
		}
		return f.publish(p)
	}
}

// A person's draft outlives every later revision, also one that rebasebot
// would have made a draft itself. It ends when a person ends it.
func TestADraftThatAPersonMadeOutlivesLaterRevisions(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	f.sync()
	f.setDraft(1, true)
	expect := func(when string, rep report.Report, draft bool) {
		t.Helper()
		if f.pr(1).Draft != draft || rep.Publish.PR.Draft != draft {
			t.Errorf("%s (%s): draft is %v, and %v in the report, want %v", when, rep.Publish.Action, f.pr(1).Draft, rep.Publish.PR.Draft, draft)
		}
	}
	p := f.clone()
	p.json("resume", f.url)
	accept := notReady(f, p, f.third)
	expect("not ready", f.sync(), true)
	rep := accept()
	expect("ready", rep, true)
	if said := strings.Join(rep.Summary, " "); !strings.Contains(said, "still a draft, because a person made it one") || !slices.Contains(rep.Publish.PR.Kept, "draft") {
		t.Errorf("publish says %q and keeps %q", said, rep.Publish.PR.Kept)
	}
	expect("left alone", f.sync(), true)
	f.setDraft(1, false)
	expect("marked ready", f.sync(), false)
	rep, _ = p.json("publish")
	expect("published again", rep, false)
	if record(t, f.pr(1)).DraftByHand {
		t.Error("the PR still says that a person keeps it a draft")
	}
}

// The PR's record is behind the branch when a publication stopped before it
// updated the PR. A draft from before that is a person's when the revision
// that the record names needed none.
func TestADraftFromBeforeAStoppedPublicationStays(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	f.sync()
	f.setDraft(1, true)
	f.advanceUpstream()
	if rep, code := f.withoutForge(f.job); code != 1 || record(t, f.pr(1)).PublishedHead == f.bare("rev-parse", "rebase-main") {
		t.Fatalf("exit %d %s; want a failure after the push", code, rep.Reason)
	}
	if rep := f.sync(); !f.pr(1).Draft || record(t, f.pr(1)).PublishedHead != rep.Head {
		t.Errorf("draft is %v, and the PR describes %+v", f.pr(1).Draft, record(t, f.pr(1)))
	}
}

// withoutForge runs do while no PR can be written.
func (f *publishFork) withoutForge(do func() (report.Report, int)) (report.Report, int) {
	f.t.Helper()
	pulls := filepath.Join(f.remote, local.DirName, "pulls")
	if err := os.MkdirAll(pulls, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(pulls, 0o555); err != nil {
		f.t.Fatal(err)
	}
	defer os.Chmod(pulls, 0o755)
	return do()
}

// raceGit puts a git on the PATH of t's commands that runs the shell command
// do once, before the first call whose arguments match pattern.
func raceGit(t *testing.T, pattern, do string) (ran func() bool) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	hit := filepath.Join(dir, "hit")
	program(t, filepath.Join(dir, "git"), fmt.Sprintf("#!/bin/sh\ncase \"$*\" in %s)\nif [ ! -e '%s' ]; then : > '%s'\n%s\nfi;; esac\nexec '%s' \"$@\"\n", pattern, hit, hit, do, git))
	setenv(t, "PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() bool { _, err := os.Stat(hit); return err == nil }
}

// A person sets the pause label after the job read the PR, right before its
// push.
func TestAPauseLabelSetDuringTheRunStays(t *testing.T) {
	t.Parallel()
	f := prFork(t, true)
	f.sync()
	f.advanceUpstream()
	path := filepath.Join(f.remote, local.DirName, "pulls", "1.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	paused := filepath.Join(t.TempDir(), "paused.json")
	f.label(1, "hold")
	if err := os.Rename(path, paused); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	ran := raceGit(t, "*--atomic*", fmt.Sprintf("cp '%s' '%s'", paused, path))
	f.sync()
	if !ran() {
		t.Fatal("the label was not set during the run")
	}
	if pr := f.pr(1); !slices.Contains(pr.Labels, "hold") {
		t.Errorf("the labels are %q; the person set hold", pr.Labels)
	}
}

// People act on the PR while rebasebot writes it. What they did stays, also
// after the next run.
func TestWhatPeopleDoWhileThePRIsWrittenStays(t *testing.T) {
	t.Parallel()
	label := func(p *githubtest.PR) { p.Labels = append(p.Labels, "hold") }
	labeled := func(p githubtest.PR) bool { return slices.Contains(p.Labels, "hold") }
	draft := func(p *githubtest.PR) { p.Draft = true }
	drafted := func(p githubtest.PR) bool { return p.Draft }
	for _, c := range []struct {
		name, method, path string
		do                 func(p *githubtest.PR)
		kept               func(p githubtest.PR) bool
	}{
		{"a label before the text", "PATCH", "/pulls/1", label, labeled},
		{"a label after it", "POST", "/check-runs", label, labeled},
		{"a draft before the text", "PATCH", "/pulls/1", draft, drafted},
		{"a draft after it", "POST", "/check-runs", draft, drafted},
		{"text in the description", "GET", "/pulls/1", func(p *githubtest.PR) { p.Body = "Look at the port.\n\n" + p.Body }, func(p githubtest.PR) bool { return strings.HasPrefix(p.Body, "Look at the port.\n") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubFork(t)
			f.commit("Set the policy", map[string]string{".rebasebot.yaml": lines("pr:", "  pause-labels: [hold]", "rules:", "  - {paths: [\"service settings.ini\"], as: owned}")})
			f.git("push", "-q", "origin", "main")
			job := []string{"sync", "--onto", "upstream", "--to", "origin/rebase-main"}
			if rep, _ := f.json(job...); rep.Outcome != report.Ready {
				t.Fatalf("a new PR: %s", rep.Reason)
			}
			f.advanceUpstream()
			done := false
			f.gh.Set(func(s *githubtest.Server) {
				s.Meanwhile = func(r githubtest.Request, prs []*githubtest.PR) {
					if !done && r.Method == c.method && strings.HasSuffix(r.Path, c.path) {
						done = true
						c.do(prs[0])
					}
				}
			})
			if rep, code := f.json(job...); code != 0 || !done || !c.kept(f.gh.PRs()[0]) {
				t.Errorf("exit %d %s; the PR is %+v", code, rep.Reason, f.gh.PRs()[0])
			}
			f.gh.Set(func(s *githubtest.Server) { s.Meanwhile = nil })
			if rep, code := f.json(job...); code != 0 || !c.kept(f.gh.PRs()[0]) || rep.Publish.PR.Draft != f.gh.PRs()[0].Draft {
				t.Errorf("the next run: exit %d %s; the PR is %+v", code, rep.Reason, f.gh.PRs()[0])
			}
		})
	}
}
