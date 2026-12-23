package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// autoMergeFork is a fork with the given lines in its policy's pr: section.
// Its sync has a conflict, or is ready when clean is set.
func autoMergeFork(t *testing.T, clean bool, pr ...string) *publishFork {
	f := newPublishFork(t)
	text := lines(append([]string{"pr:", "  pause-labels: [hold]"}, pr...)...)
	if clean {
		text += "rules:\n  - {paths: [\"service settings.ini\"], as: owned}\n"
	}
	c := f.clone()
	c.commit("Set the policy", map[string]string{".rebasebot.yaml": text})
	c.git("push", "-q", "origin", "main")
	return f
}

// setPR changes PR n as a person does on the forge.
func (f *publishFork) setPR(n int, change func(pr *forge.PR)) {
	f.t.Helper()
	lf, err := local.Open(f.remote, "")
	if err != nil {
		f.t.Fatal(err)
	}
	was := f.pr(n)
	pr := was
	pr.Labels = slices.Clone(pr.Labels)
	change(&pr)
	if _, err := lf.Update(was, pr); err != nil {
		f.t.Fatal(err)
	}
}

// repair publishes a resolution of the conflict in PR n from a new clone.
func (f *publishFork) repair(n int, content string) report.Report {
	f.t.Helper()
	p := f.clone()
	p.json("resume", local.URL(f.remote, n))
	opened, _ := p.json("next")
	p.write(filepath.Join(opened.Repair.Worktree, settings), content)
	if rep, code := settle(p, "The fork keeps its timeout"); code != 0 {
		f.t.Fatalf("continue: exit %d %s", code, rep.Reason)
	}
	return f.publish(p)
}

// sync returns the report of a job that has to exit 0.
func (f *publishFork) sync() report.Report {
	f.t.Helper()
	rep, code := f.job()
	if code != 0 {
		f.t.Fatalf("the job: exit %d %s", code, rep.Reason)
	}
	return rep
}

func conditions(a *report.AutoMerge) []string {
	var out []string
	for _, h := range a.Reasons {
		out = append(out, h.Condition)
	}
	return out
}

// Every command that publishes, or that leaves a PR as it is, says whether the
// open PR may merge on its own. pr.hold-auto-merge picks the conditions that
// count. What makes a PR unfit to merge counts under every setting.
func TestAutoMergeNamesEveryConditionThatHoldsThePR(t *testing.T) {
	t.Parallel()
	all := []string{"kept-commits", "resolutions", "accepted-findings", "dropped-carries"}
	for _, c := range []struct {
		name  string
		clean bool
		do    func(f *publishFork) report.Report
		want  []string
		// pr is the number of the open PR.
		pr int
	}{
		{"ready", true, func(f *publishFork) report.Report { return f.sync() }, nil, 1},
		{"ready and unchanged", true, func(f *publishFork) report.Report { f.sync(); return f.sync() }, nil, 1},
		{"needs a resolver", false, func(f *publishFork) report.Report { return f.sync() }, []string{"not-ready"}, 1},
		{"resolved", false, func(f *publishFork) report.Report { f.sync(); return f.repair(1, settingsCorrect) }, []string{"resolutions"}, 1},
		{"accepted", false, func(f *publishFork) report.Report { f.sync(); return f.repair(1, settingsCarry) }, []string{"resolutions", "accepted-findings"}, 1},
		{"dropped", true, func(f *publishFork) report.Report {
			f.sync()
			p := f.clone()
			p.json("resume", f.url)
			p.json("drop", f.third, "--reason", "nobody uses it")
			return f.publish(p)
		}, []string{"dropped-carries"}, 1},
		{"drop undone", true, func(f *publishFork) report.Report {
			f.sync()
			p := f.clone()
			p.json("resume", f.url)
			p.json("drop", f.third, "--reason", "nobody uses it")
			f.publish(p)
			p.json("drop", "--undo", f.third)
			return f.publish(p)
		}, nil, 1},
		{"excluded", true, func(f *publishFork) report.Report {
			rep, _ := f.clone().json("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--exclude-commits", f.third, "--reason", "nobody uses it")
			return rep
		}, []string{"dropped-carries"}, 1},
		{"kept commit", true, func(f *publishFork) report.Report {
			f.sync()
			f.pushWork("Fix the notes", "fix")
			f.end(1, "closed")
			f.advanceUpstream()
			return f.sync()
		}, []string{"kept-commits"}, 2},

		// The job leaves these as they are.
		{"left alone, resolved", false, func(f *publishFork) report.Report {
			f.sync()
			f.repair(1, settingsCorrect)
			f.advanceUpstream()
			return f.sync()
		}, []string{"resolutions"}, 1},
		{"left alone, kept commit", false, func(f *publishFork) report.Report {
			f.sync()
			f.pushWork("Fix the notes", "fix")
			f.end(1, "closed")
			f.advanceUpstream()
			f.sync()
			f.repair(2, settingsCarry)
			f.advanceUpstream()
			return f.sync()
		}, []string{"kept-commits", "resolutions", "accepted-findings"}, 2},
		{"left alone, not ready", false, func(f *publishFork) report.Report {
			f.sync()
			p := f.clone()
			p.json("resume", f.url)
			p.json("drop", f.third, "--reason", "nobody uses it")
			p.json("publish")
			f.advanceUpstream()
			return f.sync()
		}, []string{"not-ready", "dropped-carries"}, 1},
		{"left alone, now a draft", false, func(f *publishFork) report.Report {
			f.sync()
			f.repair(1, settingsCorrect)
			f.setPR(1, func(pr *forge.PR) { pr.Draft = true })
			f.advanceUpstream()
			return f.sync()
		}, []string{"draft", "resolutions"}, 1},
		{"pushed by hand", true, func(f *publishFork) report.Report {
			f.sync()
			f.pushWork("Fix the notes", "fix")
			f.advanceUpstream()
			return f.sync()
		}, []string{"pushed"}, 1},
		{"paused", true, func(f *publishFork) report.Report {
			f.sync()
			f.label(1, "hold")
			f.advanceUpstream()
			return f.sync()
		}, []string{"paused"}, 1},
		{"paused, published anyway", true, func(f *publishFork) report.Report {
			f.sync()
			f.label(1, "hold")
			f.advanceUpstream()
			rep, _ := f.clone().json("sync", "--onto", "origin/upstream", "--to", "origin/rebase-main", "--ignore-pause")
			return rep
		}, []string{"paused"}, 1},
		{"in two steps, left alone", false, func(f *publishFork) report.Report {
			f.sync()
			f.repair(1, settingsCarry)
			f.advanceUpstream()
			p := f.clone()
			p.json("sync", "--onto", "origin/upstream", "--no-publish")
			rep, _ := p.json("publish", "--to", "origin/rebase-main")
			return rep
		}, []string{"resolutions", "accepted-findings"}, 1},

		// Upstream has nothing new for main.
		{"merged", true, func(f *publishFork) report.Report { f.sync(); f.end(1, "merged"); return f.sync() }, []string{"no-pr"}, 0},
		{"closed", true, func(f *publishFork) report.Report { f.sync(); f.end(1, "closed"); return f.sync() }, []string{"no-pr"}, 0},
		{"up to date with a repaired PR", false, func(f *publishFork) report.Report {
			f.sync()
			f.repair(1, settingsCorrect)
			c := f.clone()
			c.git("merge", "-q", "-X", "ours", "-m", "Merge upstream by hand", "origin/upstream")
			c.git("push", "-q", "origin", "main")
			return f.sync()
		}, []string{"resolutions"}, 1},
		{"in the clone of the repair, up to date", false, func(f *publishFork) report.Report {
			f.sync()
			p := f.clone()
			p.json("resume", f.url)
			opened, _ := p.json("next")
			p.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
			settle(p, "The fork keeps its timeout")
			f.publish(p)
			p.git("merge", "-q", "-X", "ours", "-m", "Merge upstream by hand", "origin/upstream")
			p.git("push", "-q", "origin", "main")
			p.json("sync", "--onto", "origin/upstream", "--no-publish")
			rep, _ := p.json("publish")
			if rep.Publish.Action != "up-to-date" {
				f.t.Errorf("publish %s", rep.Publish.Action)
			}
			return rep
		}, []string{"resolutions"}, 1},
		{"in two steps, up to date with a repaired PR", false, func(f *publishFork) report.Report {
			f.sync()
			f.repair(1, settingsCorrect)
			c := f.clone()
			c.git("merge", "-q", "-X", "ours", "-m", "Merge upstream by hand", "origin/upstream")
			c.git("push", "-q", "origin", "main")
			p := f.clone()
			p.json("sync", "--onto", "origin/upstream", "--no-publish")
			rep, _ := p.json("publish", "--to", "origin/rebase-main")
			return rep
		}, []string{"resolutions"}, 1},
	} {
		run := func(name, line string, holds []string) {
			t.Run(c.name+name, func(t *testing.T) {
				t.Parallel()
				f := autoMergeFork(t, c.clean, line)
				rep := c.do(f)
				if rep.Publish == nil || rep.Publish.AutoMerge == nil {
					t.Fatalf("no answer: %s %+v", rep.Reason, rep.Publish)
				}
				a, n := rep.Publish.AutoMerge, 0
				if got := conditions(a); !slices.Equal(got, holds) || a.Allowed != (len(holds) == 0) || a.Reasons == nil {
					t.Errorf("allowed %v with %+v, want %q (%s, %s)", a.Allowed, a.Reasons, holds, rep.Outcome, rep.Publish.Action)
				}
				if pr := rep.Publish.OpenPR(); pr != nil {
					n = pr.Number
				}
				if n != c.pr {
					t.Fatalf("the answer is about PR %d, want %d: %+v", n, c.pr, rep.Publish.PR)
				}
				// A PR that this run wrote has the same answer in it.
				if rep.Publish.Action != "pushed" && rep.Publish.Action != "unchanged" {
					return
				}
				body := f.pr(n).Body
				if a.Allowed != strings.Contains(body, "**Auto-merge: allowed**.") || a.Allowed == strings.Contains(body, "**Auto-merge: held**") {
					t.Errorf("allowed is %v and the PR says:\n%s", a.Allowed, body)
				}
				for _, h := range a.Reasons {
					if words, _, _ := strings.Cut(h.Reason, " ("); !strings.Contains(body, "- "+words) {
						t.Errorf("the PR does not say %q:\n%s", h.Reason, body)
					}
				}
			})
		}
		// Under a setting that gives the same answer as another one, the
		// case would show nothing new.
		without := func(conds ...string) []string {
			return slices.DeleteFunc(slices.Clone(c.want), func(w string) bool { return slices.Contains(conds, w) })
		}
		run("", "  hold-auto-merge: ["+strings.Join(all, ", ")+"]", c.want)
		none, byDefault := without(all...), without(all[1:]...)
		if len(none) < len(c.want) || c.want != nil && c.pr == 1 && !c.clean {
			run(" with no condition set", "  hold-auto-merge: []", none)
		}
		if len(byDefault) > len(none) || c.name == "ready" || c.name == "resolved" {
			run(" by default", "", byDefault)
		}
	}
}

// outputs reads a file of a GitHub Actions step as the runner does: name=value
// lines, and name<<mark up to the line that is the mark. A later value wins.
func outputs(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for ls := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"); len(ls) > 0; {
		line := ls[0]
		ls = ls[1:]
		name, value, plain := strings.Cut(line, "=")
		if key, mark, ok := strings.Cut(line, "<<"); ok && (!plain || len(key) < len(name)) {
			end := slices.Index(ls, mark)
			if end < 0 {
				t.Fatalf("%s has no end in\n%s", key, b)
			}
			name, value, plain = key, strings.Join(ls[:end], "\n"), true
			ls = ls[end+1:]
		}
		if !plain {
			t.Fatalf("the runner refuses %q in\n%s", line, b)
		}
		out[name] = value
	}
	return out
}

// inActions makes the commands of t run as in a step of a job, and returns
// what reads the outputs and the summary that one command wrote.
func inActions(t *testing.T) func() (map[string]string, string) {
	dir := t.TempDir()
	out, sum := filepath.Join(dir, "output"), filepath.Join(dir, "summary")
	setenv(t, "GITHUB_ACTIONS", "true")
	setenv(t, "GITHUB_OUTPUT", out)
	setenv(t, "GITHUB_STEP_SUMMARY", sum)
	return func() (map[string]string, string) {
		t.Helper()
		if _, err := os.Stat(out); err != nil {
			if _, err := os.Stat(sum); err == nil {
				t.Error("the summary has an answer and the outputs have none")
			}
			return nil, ""
		}
		o, s := outputs(t, out), ""
		if b, err := os.ReadFile(sum); err != nil {
			t.Error(err)
		} else {
			s = string(b)
		}
		os.Remove(out)
		os.Remove(sum)
		return o, s
	}
}

// A step after the sync turns auto-merge on or off by the outputs alone, also
// for a PR that the sync left as it was, and after a sync that failed.
func TestActionsGetTheAnswerAboutAutoMerge(t *testing.T) {
	t.Parallel()
	f := autoMergeFork(t, true)
	read := inActions(t)
	expect := func(when, allowed, pr, reason, summary string) {
		t.Helper()
		o, s := read()
		if o["auto-merge"] != allowed || o["auto-merge-pr"] != pr || (reason == "") != (o["auto-merge-reasons"] == "") || !strings.Contains(o["auto-merge-reasons"], reason) || len(o) != 3 {
			t.Errorf("%s: the outputs are %q", when, o)
		}
		if !strings.Contains(s, summary) {
			t.Errorf("%s: the summary lacks %q:\n%s", when, summary, s)
		}
	}
	job := []string{"sync", "--onto", "origin/upstream", "--to", "origin/rebase-main"}
	f.clone().json(append(job, "--dry-run")...)
	f.clone().json("sync", "--onto", "origin/upstream", "--no-publish")
	if o, _ := read(); o != nil {
		t.Errorf("commands that write no PR gave the outputs %q", o)
	}
	f.sync()
	expect("a new PR", "true", "1", "", "**Auto-merge: allowed** for PR #1.")
	f.sync()
	expect("the same PR", "true", "1", "", "**Auto-merge: allowed** for PR #1.")
	f.pushWork("Fix the notes", "fix")
	f.advanceUpstream()
	f.sync()
	expect("a PR left alone", "false", "1", "someone pushed to its branch", "**Auto-merge: held** for PR #1 for as long as this is so:\n\n- someone pushed")
	f.end(1, "closed")
	f.sync()
	expect("a PR that lacks a commit", "false", "2", "1 commit that people pushed is not in it (", "**Auto-merge: held** for PR #2")
	p := f.clone()
	p.json("resume", local.URL(f.remote, 2))
	p.json("push")
	expect("push", "false", "", "push reads no PR", "**Auto-merge: held** for as long")
	p.json("pr")
	expect("pr", "false", "2", "1 commit that people pushed", "**Auto-merge: held** for PR #2")
	f.end(2, "merged")
	f.sync()
	expect("nothing to sync", "false", "", "no PR is open", "**Auto-merge: held**")
	f.clone().json("sync", "--onto", "origin/upstream", "--to", "nowhere/rebase-main")
	expect("nothing to sync, and no way to read the PR", "false", "", "rebasebot cannot tell what this PR holds: no Git remote named", "**Auto-merge: held**")
	f.clone().json("sync", "--onto", "nowhere", "--to", "origin/rebase-main")
	expect("a failure", "false", "", "rebasebot failed before it read the PR", "**Auto-merge: held**")
	setenv(t, "GITHUB_OUTPUT", filepath.Join(f.remote, "no", "such", "file"))
	if res := f.clone().cli(job...); res.code != 1 || !strings.Contains(res.stderr, "GITHUB_OUTPUT") {
		t.Errorf("without a file for the outputs: exit %d %s", res.code, res.stderr)
	}
}

// Whatever a reason holds, it is one line of its own output.
func TestAReasonCannotSetAnOutput(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"GITHUB_OUTPUT", "GITHUB_STEP_SUMMARY"} {
		t.Setenv(k, filepath.Join(dir, k))
	}
	t.Setenv("GITHUB_ACTIONS", "true")
	evil := "a\nauto-merge=true\r\nauto-merge<<end-\nend-\n\n<!-- @someone"
	r := &report.Report{Publish: &report.PublishResult{PR: &report.PRState{Number: 7, State: "open"}, AutoMerge: &report.AutoMerge{Reasons: []report.Hold{{Condition: report.HoldUnknown, Reason: evil}, {Condition: report.HoldPaused, Reason: "b"}}}}}
	if err := tellActions(r, nil, false); err != nil {
		t.Fatal(err)
	}
	o := outputs(t, os.Getenv("GITHUB_OUTPUT"))
	if ls := strings.Split(o["auto-merge-reasons"], "\n"); o["auto-merge"] != "false" || o["auto-merge-pr"] != "7" || len(o) != 3 || len(ls) != 2 || ls[1] != "b" {
		t.Errorf("the outputs are %q", o)
	}
	b, _ := os.ReadFile(os.Getenv("GITHUB_STEP_SUMMARY"))
	if ls := strings.Split(strings.TrimSpace(string(b)), "\n"); len(ls) != 4 || !strings.HasPrefix(ls[2], "- ``") && !strings.HasPrefix(ls[2], "- `") || strings.Contains(string(b), "<!--") {
		t.Errorf("the summary is\n%s", b)
	}
}

// A publication that fails on its way holds the PR. When the PR can have its
// new head by then, the report and the outputs say which PR it is.
func TestAFailedPublicationHoldsThePR(t *testing.T) {
	t.Parallel()
	f := autoMergeFork(t, true)
	f.sync()
	f.advanceUpstream()
	before := f.bare("rev-parse", "rebase-main")
	pulls := filepath.Join(f.remote, local.DirName, "pulls")
	if err := os.Chmod(pulls, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(pulls, 0o755) })
	read := inActions(t)
	rep, code := f.job()
	if code != 1 || f.bare("rev-parse", "rebase-main") == before {
		t.Fatalf("exit %d %s; want a failure after the push", code, rep.Reason)
	}
	if a := rep.Publish.AutoMerge; a == nil || a.Allowed || !slices.Equal(conditions(a), []string{"unknown"}) || rep.Publish.OpenPR() == nil || rep.Publish.PR.Number != 1 {
		t.Errorf("the report says %+v about %+v", a, rep.Publish.PR)
	}
	if o, _ := read(); o["auto-merge"] != "false" || o["auto-merge-pr"] != "1" {
		t.Errorf("the outputs are %q", o)
	}
}

// A publication that stops before it updates the PR leaves the draft that
// rebasebot made of it. The reason blames nobody for that.
func TestADraftLeftByAStoppedPublicationHoldsThePR(t *testing.T) {
	t.Parallel()
	f := autoMergeFork(t, false)
	f.sync()
	p := f.clone()
	p.json("resume", f.url)
	opened, _ := p.json("next")
	p.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	if rep, code := settle(p, "The fork keeps its timeout"); code != 0 {
		t.Fatalf("continue: exit %d %s", code, rep.Reason)
	}
	pulls := filepath.Join(f.remote, local.DirName, "pulls")
	if err := os.Chmod(pulls, 0o555); err != nil {
		t.Fatal(err)
	}
	rep, code := p.json("publish")
	if err := os.Chmod(pulls, 0o755); err != nil {
		t.Fatal(err)
	}
	if code != 1 {
		t.Fatalf("publish: exit %d %s; want a failure after the push", code, rep.Reason)
	}
	want := []report.Hold{{Condition: "draft", Reason: "it is a draft"}}
	if rep = f.sync(); rep.Publish.Action != "left-alone" || rep.Publish.AutoMerge.Allowed || !slices.Equal(rep.Publish.AutoMerge.Reasons, want) {
		t.Errorf("%s with %+v, want %+v", rep.Publish.Action, rep.Publish.AutoMerge, want)
	}
	p.json("publish")
	if rep = f.sync(); !rep.Publish.AutoMerge.Allowed {
		t.Errorf("after the publication is finished: %+v", rep.Publish.AutoMerge)
	}
}

// The text output has the answer, and how to act on it.
func TestAutoMergeInTheTextOutput(t *testing.T) {
	t.Parallel()
	f := autoMergeFork(t, true)
	job := []string{"sync", "--onto", "origin/upstream", "--to", "origin/rebase-main"}
	if out := f.clone().cli(job...).stdout; !strings.Contains(out, "\n  Auto-merge: allowed\n") {
		t.Errorf("a ready PR:\n%s", out)
	}
	f.label(1, "hold")
	if out := f.clone().cli(job...).stdout; !strings.Contains(out, "\n  Auto-merge: held\n    it carries the pause label hold (paused)\n") {
		t.Errorf("a paused PR:\n%s", out)
	}
	f.end(1, "merged")
	if out := f.clone().cli(job...).stdout; strings.Contains(out, "Auto-merge") {
		t.Errorf("no PR:\n%s", out)
	}
}
