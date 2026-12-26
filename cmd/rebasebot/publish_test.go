package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// publishFork is the repair fork with a bare remote that holds main and
// upstream, as a CI job and a resolver would both see it.
type publishFork struct {
	*repairFork
	remote string
	url    string
}

func newPublishFork(t *testing.T) *publishFork {
	rf := newRepairFork(t)
	f := attachBareRemote(t, rf.repo)
	f.repairFork = rf
	return f
}

// clone is a fresh checkout of the remote with no saved sessions.
func (f *publishFork) clone() *repo {
	f.t.Helper()
	c := &repo{t: f.t, dir: f.t.TempDir(), home: f.t.TempDir(), tick: 100}
	c.git("clone", "-q", f.remote, ".")
	return c
}

// advanceUpstream adds an upstream commit that conflicts with nothing,
// on the remote and on the local upstream branch. A second call needs more,
// or it changes nothing.
func (f *publishFork) advanceUpstream(more ...string) string {
	f.t.Helper()
	c := f.clone()
	c.git("checkout", "-q", "-b", "up", "origin/upstream")
	sha := c.commit("Document the service", map[string]string{"README": lines(append([]string{"service"}, more...)...)})
	c.git("push", "-q", "origin", "up:upstream")
	f.git("fetch", "-q", "origin", "upstream:upstream")
	return sha
}

// bare runs git in the remote.
func (f *publishFork) bare(args ...string) string {
	f.t.Helper()
	return f.git(append([]string{"--git-dir", f.remote}, args...)...)
}

// remoteState is every ref on the remote and every file of its forge.
func (f *publishFork) remoteState() string {
	f.t.Helper()
	return f.bare("for-each-ref", "--format=%(objectname) %(refname)") + "\n" + tree(f.t, filepath.Join(f.remote, local.DirName))
}

func (f *publishFork) pr(n int) forge.PR {
	f.t.Helper()
	lf, err := local.Open(f.remote, "")
	if err != nil {
		f.t.Fatal(err)
	}
	pr, err := lf.Get(local.URL(f.remote, n))
	if err != nil {
		f.t.Fatal(err)
	}
	return *pr
}

func (f *publishFork) check(head string) *forge.CheckRun {
	f.t.Helper()
	lf, _ := local.Open(f.remote, "")
	c, err := lf.Check(head, forge.CheckName)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func record(t *testing.T, pr forge.PR) forge.Record {
	t.Helper()
	rec, err := forge.ParseRecord(pr.Body)
	if err != nil || rec == nil {
		t.Fatalf("PR #%d has no record: %v\n%s", pr.Number, err, pr.Body)
	}
	return *rec
}

// failure decodes the one JSON object an operational error prints.
func failure(t *testing.T, res result) (string, []report.Action) {
	t.Helper()
	var out struct {
		Outcome     report.Outcome  `json:"outcome"`
		Reason      string          `json:"reason"`
		NextActions []report.Action `json:"next_actions"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || res.code != 1 || out.Outcome != report.Error {
		t.Fatalf("want an error report, got exit %d: %v\n%s\n%s", res.code, err, res.stdout, res.stderr)
	}
	return out.Reason, out.NextActions
}

// prFork is a fork with the given lines in its policy's pr: section. Its
// sync is ready, because a rule settles the conflict.
func prFork(t *testing.T, pr ...string) *publishFork {
	f := newPublishFork(t)
	text := lines(append([]string{"pr:", "  pause-labels: [hold]"}, pr...)...)
	text += "rules:\n  - {paths: [\"service settings.ini\"], as: owned}\n"
	c := f.clone()
	c.commit("Set the policy", map[string]string{".rebasebot.yaml": text})
	c.git("push", "-q", "origin", "main")
	return f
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

// settle runs continue and accepts every flag it leaves open.
func settle(r *repo, reason string) (report.Report, int) {
	r.t.Helper()
	rep, code := r.json("continue")
	if code == 3 {
		for _, a := range rep.NextActions {
			if strings.HasPrefix(a.Command, "rebasebot accept") {
				args := strings.Fields(strings.TrimSuffix(a.Command, ` --reason "explain why"`))[1:]
				rep, code = r.json(append(args, "--reason", reason)...)
			}
		}
	}
	return rep, code
}

// Stage 1 publishes a conflicted sync as a draft PR with a failing
// check. A fresh clone resumes it with no saved session, repairs it,
// previews and publishes, and the PR becomes ready with a passing check.
// Repeating either stage changes nothing. A reviewer's push makes the
// next publish refuse its stale lease; resume then shows the fix-up and
// publication waits until it is folded into a carry.
func TestPublishResumeRepublishAcrossCheckouts(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)

	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || a.Outcome != report.NeedsResolver || a.Publish == nil || a.Publish.Action != "pushed" || a.Publish.PR == nil ||
		a.Publish.PR.Number != 1 || a.Publish.PR.Action != "created" || !a.Publish.PR.Draft || a.Publish.Check.Conclusion != "fail" {
		t.Fatalf("stage 1: exit %d outcome %s publish %+v", code, a.Outcome, a.Publish)
	}
	if got := f.bare("rev-parse", "refs/heads/rebase-main"); got != a.Head {
		t.Fatalf("remote branch %s, want %s", got, a.Head)
	}
	id := a.Session.ID
	for _, ref := range []string{"refs/rebasebot/heads/rebase-main", "refs/notes/rebasebot/main", "refs/rebasebot/sync/" + id + "/rev-1",
		"refs/rebasebot/sync/" + id + "/inputs/dest", "refs/rebasebot/sync/" + id + "/inputs/onto"} {
		f.bare("rev-parse", "--verify", ref)
	}
	if note := f.bare("notes", "--ref", "rebasebot/main", "show", a.Results[0].ReplayedSHA); !strings.Contains(note, "conflict: "+settings) {
		t.Fatalf("review note lacks the conflict:\n%s", note)
	}
	pr := f.pr(1)
	if !pr.Draft || pr.HeadSHA != a.Head || !strings.Contains(pr.Body, "rebasebot resume "+f.url) || record(t, pr).HasResolverWork {
		t.Fatalf("PR after stage 1: %+v", pr)
	}
	if c := f.check(a.Head); c == nil || c.Conclusion != forge.Fail || len(c.Annotations) == 0 {
		t.Fatalf("check after stage 1: %+v", c)
	}

	before := f.remoteState()
	again, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || again.Publish.Action != "unchanged" || again.Publish.PR.Action != "unchanged" || f.remoteState() != before {
		t.Fatalf("stage 1 again: exit %d publish %+v", code, again.Publish)
	}

	b := f.clone()
	if _, err := os.Stat(filepath.Join(b.dir, ".git", "rebasebot")); !os.IsNotExist(err) {
		t.Fatal("the fresh clone already has sessions")
	}
	res, code := b.json("resume", f.url)
	if code != 0 || res.Outcome != report.NeedsResolver || res.Publication == nil || res.Publication.PR != f.url ||
		res.Publication.ExpectedHead != a.Head || res.Session.ID != id || res.NextActions[0].Command != "rebasebot next" {
		t.Fatalf("resume: exit %d (%s) publication %+v actions %v", code, res.Reason, res.Publication, res.NextActions)
	}
	if res.Head != a.Head || b.git("rev-parse", res.Session.Ref) != a.Head {
		t.Fatal("resume did not restore the published head")
	}
	if st := b.cli("status").stdout; !strings.Contains(st, "PR #1 ("+f.url+"), revision 1") || !strings.Contains(st, "Every local decision is published") {
		t.Fatalf("status after resume:\n%s", st)
	}

	opened, _ := b.json("next")
	wt := opened.Repair.Worktree
	b.write(filepath.Join(wt, settings), settingsCorrect)
	done, code := b.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	if !hasAction(done.NextActions, "rebasebot publish --dry-run") {
		t.Fatalf("continue does not offer to publish: %v", done.NextActions)
	}
	if _, code := b.json("drop", f.third[:10], "--reason", "Trying without it"); code != 0 {
		t.Fatalf("drop exit %d", code)
	}
	if back, code := b.json("drop", "--undo", f.third[:10]); code != 0 || back.Outcome != report.Ready {
		t.Fatalf("undo exit %d (%s)", code, back.Reason)
	}
	st, _ := b.json("status")
	if !strings.Contains(strings.Join(st.Summary, " "), "Unpublished: local work differs from revision 1 on PR #1") ||
		!hasAction(st.NextActions, "rebasebot publish --dry-run") {
		t.Fatalf("status does not show unpublished work: %q %v", st.Summary, st.NextActions)
	}

	saved := b.savedRecord(st)
	preview, code := b.json("publish", "--dry-run")
	if code != 0 || !preview.Publish.DryRun || preview.Publish.PR.Action != "updated" || preview.Publish.PR.Draft ||
		preview.Publish.Check.Conclusion != "pass" || len(preview.Publish.Pushed) == 0 {
		t.Fatalf("publish --dry-run: exit %d publish %+v", code, preview.Publish)
	}
	if f.remoteState() != before || b.savedRecord(st) != saved {
		t.Fatal("the dry run changed the remote, the forge or the session")
	}

	pub, code := b.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" || pub.Publish.Revision != 2 || pub.Publish.PR.Action != "updated" || pub.Publish.PR.Draft {
		t.Fatalf("publish: exit %d publish %+v", code, pub.Publish)
	}
	pr = f.pr(1)
	if pr.Draft || pr.HeadSHA != done.Head || f.bare("rev-parse", "refs/heads/rebase-main") != done.Head || !record(t, pr).HasResolverWork {
		t.Fatalf("PR after publish: %+v", pr)
	}
	if c := f.check(done.Head); c == nil || c.Conclusion != forge.Pass {
		t.Fatalf("check after publish: %+v", c)
	}
	if pub.Publication.ExpectedHead != done.Head || pub.Publication.Revision != 2 || !pub.Published {
		t.Fatalf("saved publication %+v", pub.Publication)
	}

	published := f.remoteState()
	same, code := b.json("publish")
	if code != 0 || same.Publish.Action != "unchanged" || f.remoteState() != published || !strings.Contains(strings.Join(same.Summary, " "), "Up to date") {
		t.Fatalf("publish again: exit %d publish %+v summary %q", code, same.Publish, same.Summary)
	}
	stage1, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || stage1.Publish.Action != "left-alone" || f.remoteState() != published ||
		!strings.Contains(strings.Join(stage1.Summary, " "), "holds resolver work") {
		t.Fatalf("stage 1 over resolver work: exit %d publish %+v summary %q", code, stage1.Publish, stage1.Summary)
	}

	// A reviewer pushes a fix-up to the PR branch.
	c := f.clone()
	c.git("checkout", "-q", "-b", "fix", "origin/rebase-main")
	fixed := strings.Replace(settingsCorrect, "port=80", "port=8080", 1) + "debug=on\n"
	fix := c.commit("Turn on debugging", map[string]string{settings: fixed})
	c.git("push", "-q", "origin", "fix:rebase-main")

	local1, _ := b.json("drop", f.third[:10], "--reason", "Ship it separately")
	hold := b.savedRecord(local1)
	remote := f.remoteState()
	reason, actions := failure(t, b.cli("publish", "--json"))
	if !strings.Contains(reason, "PR #1 changed since this session last read it") || !strings.Contains(reason, "Local edits are saved") ||
		len(actions) != 1 || actions[0].Command != "rebasebot resume "+f.url {
		t.Fatalf("stale publish: %s %v", reason, actions)
	}
	if text := b.cli("publish"); !strings.Contains(text.stderr, "rebasebot resume "+f.url) {
		t.Fatalf("stale publish text lacks the resume command:\n%s", text.stderr)
	}
	if f.remoteState() != remote || f.bare("rev-parse", "refs/heads/rebase-main") != fix || b.savedRecord(local1) != hold {
		t.Fatal("the refused publish changed the remote or the local session")
	}

	re, code := b.json("resume", f.url)
	if code != 0 || re.Publication.ExpectedHead != fix || len(re.Publication.Unmapped) != 1 || re.Publication.Unmapped[0].SHA != fix ||
		!slices.Contains(re.Publication.Unmapped[0].Candidates, f.second) || !strings.Contains(re.Publication.Unmapped[0].Diff, "+debug=on") {
		t.Fatalf("resume after the push: exit %d (%s) publication %+v", code, re.Reason, re.Publication)
	}
	if d := decisionFor(re, report.DecisionDrop, f.third); d == nil || d.Status != report.DecisionActive {
		t.Fatalf("resume lost the local drop: %+v", re.Decisions)
	}
	foldCmd := "rebasebot edit " + f.second[:12] + " --fold-in " + fix[:12]
	if !hasAction(re.NextActions, foldCmd) {
		t.Fatalf("resume does not offer %q: %v", foldCmd, re.NextActions)
	}
	reason, actions = failure(t, b.cli("publish", "--json"))
	if !strings.Contains(reason, "not part of any carry") || !hasAction(actions, foldCmd) || f.remoteState() != remote {
		t.Fatalf("publish with an unmapped commit: %s %v", reason, actions)
	}

	b.json(strings.Fields(foldCmd)[1:]...)
	folded, code := settle(b, "The reviewer asked for debugging")
	if code != 0 || folded.Outcome != report.Ready {
		t.Fatalf("fold-in: exit %d (%s)", code, folded.Reason)
	}
	// Editing the carry again starts from the folded resolution, so the
	// fold still counts.
	tweak, _ := b.json("edit", f.second[:12])
	b.stage(tweak.Repair.Worktree, "extra", lines("tweak"))
	if folded, code = settle(b, "A follow-up tweak"); code != 0 || folded.Outcome != report.Ready {
		t.Fatalf("second edit: exit %d (%s)", code, folded.Reason)
	}
	if d := decisionFor(folded, report.DecisionResolve, f.second); d == nil || !slices.Contains(d.FoldedIn, fix) {
		t.Fatalf("the second resolution lost the fold: %+v", d)
	}
	final, code := b.json("publish")
	if code != 0 || final.Publish.Action != "pushed" || final.Publish.Revision != 3 || final.Publish.PR.Draft {
		t.Fatalf("publish after the fold: exit %d publish %+v", code, final.Publish)
	}
	head := f.bare("rev-parse", "refs/heads/rebase-main")
	if head != folded.Head || !strings.Contains(f.bare("show", head+":"+settings), "debug=on") ||
		f.check(head) == nil || f.check(head).Conclusion != forge.Pass {
		t.Fatalf("remote after the fold: head %s, want %s", head, folded.Head)
	}
	if _, err := os.Stat(filepath.Join(f.remote, local.DirName, "pulls", "2.json")); !os.IsNotExist(err) {
		t.Fatal("a second PR was opened")
	}
}

// Removing a pinned input makes a fresh resume fail closed, naming the
// missing ref, with nothing saved.
func TestResumeFailsClosedOnAMissingInput(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 {
		t.Fatalf("sync exit %d (%s)", code, a.Reason)
	}
	ref := "refs/rebasebot/sync/" + a.Session.ID + "/inputs/onto"
	f.bare("update-ref", "-d", ref)
	d := f.clone()
	reason, actions := failure(t, d.cli("resume", f.url, "--json"))
	if !strings.Contains(reason, ref) || !strings.Contains(reason, "nothing passes on incomplete evidence") || !hasAction(actions, "rebasebot publish") {
		t.Fatalf("resume with a missing input: %s %v", reason, actions)
	}
	if entries, _ := os.ReadDir(filepath.Join(d.dir, ".git", "rebasebot")); slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.IsDir() }) {
		t.Fatal("the failed resume saved a session")
	}
}

// alterRecord changes the session record of rebase-main as somebody who can
// push to the head repository could.
func (f *publishFork) alterRecord(edit func(manifest, session map[string]any)) {
	f.t.Helper()
	const ref = "refs/rebasebot/heads/rebase-main"
	c := f.clone()
	c.git("fetch", "-q", "origin", ref)
	c.git("checkout", "-q", "--detach", "FETCH_HEAD")
	dec := json.NewDecoder(strings.NewReader(c.read(filepath.Join(c.dir, "manifest.json"))))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		f.t.Fatal(err)
	}
	edit(m, m["session"].(map[string]any))
	b, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	c.commit("altered", map[string]string{"manifest.json": string(b)})
	c.git("push", "-q", "-f", "origin", "HEAD:"+ref)
}

// A published record decides which refs resume writes, and anybody who can
// push to the head repository can change it. One that names a ref outside
// its own session is refused before anything here changes.
func TestResumeRefusesARecordThatNamesOtherRefs(t *testing.T) {
	t.Parallel()
	// inject adds commands for git fast-import, which reads the committer. They
	// move victim.
	inject := func(s map[string]any, field, onto string) {
		c := s["inputs"].(map[string]any)["committer"].(map[string]any)
		c[field] = c[field].(string) + "\ncommitter a <b> 1 +0000\ndata 0\n\nreset refs/heads/victim\nfrom " + onto + "\n\ncheckpoint\n\n"
	}
	for name, edit := range map[string]func(m, s map[string]any, onto string){
		"session ref": func(_, s map[string]any, _ string) { s["session"].(map[string]any)["ref"] = "refs/heads/victim" },
		"no session ref": func(_, s map[string]any, _ string) {
			delete(s["session"].(map[string]any), "ref")
		},
		"session ID": func(m, s map[string]any, _ string) {
			m["sync_id"], s["session"] = "../victim", map[string]any{"id": "../victim", "dir": "", "ref": "refs/rebasebot/sessions/../victim"}
		},
		"input": func(m, _ map[string]any, onto string) {
			m["inputs"].(map[string]any)["refs/heads/upstream"] = onto
		},
		"saved resolution": func(m, _ map[string]any, onto string) { m["saved"] = map[string]any{"refs/heads/victim": onto} },
		"resolution of a decision": func(_, s map[string]any, onto string) {
			s["decisions"] = []any{map[string]any{"id": "d1", "kind": "resolve", "status": "stale", "carry": onto, "saved": "refs/heads/victim"}}
		},
		"head":            func(_, s map[string]any, _ string) { s["head"] = "refs/heads/victim" },
		"committer name":  func(_, s map[string]any, onto string) { inject(s, "name", onto) },
		"committer email": func(_, s map[string]any, onto string) { inject(s, "email", onto) },
		"committer date":  func(_, s map[string]any, onto string) { inject(s, "date", onto) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPublishFork(t)
			f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
			f.alterRecord(func(m, s map[string]any) { edit(m, s, f.git("rev-parse", "upstream")) })

			p := f.clone()
			p.git("branch", "upstream", "main")
			p.git("checkout", "-q", "-b", "victim")
			p.commit("my unpushed work", map[string]string{"work.txt": lines("mine")})
			p.git("checkout", "-q", "main")
			state := func() string {
				return localState(p) + p.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/")
			}
			before := state()
			for _, args := range [][]string{{"resume", f.url, "--json"}, {"verify", "--pr", f.url, "--json"}} {
				if reason, _ := failure(t, p.cli(args...)); !strings.Contains(reason, "the session manifest") || !strings.Contains(reason, "nothing changed") {
					t.Errorf("%s: %s", args[0], reason)
				}
			}
			if after := state(); after != before {
				t.Errorf("a refused command changed the checkout:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// Git reads an argument that starts with a dash as an option, such as one
// that writes a file. No object ID of a record gets that far.
func TestARecordNamesObjectsOnlyByID(t *testing.T) {
	t.Parallel()
	f, _, _ := resolvedPR(t)
	isID := regexp.MustCompile("^[0-9a-f]{40}$").MatchString
	// visit calls do for each object ID below v, with the names of the
	// fields that lead to it and how to replace it.
	var visit func(v any, field string, do func(field string, set func(string)))
	visit = func(v any, field string, do func(string, func(string))) {
		each := func(k string, x any, set func(string)) {
			if s, ok := x.(string); ok && isID(s) {
				do(field+k, set)
			}
			visit(x, field+k, do)
		}
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				each("."+k, x, func(s string) { v[k] = s })
			}
		case []any:
			for i, x := range v {
				each("[]", x, func(s string) { v[i] = s })
			}
		}
	}
	var original string
	var fields []string
	f.alterRecord(func(m, s map[string]any) {
		b, _ := json.Marshal(m)
		original = string(b)
		visit(s, "", func(field string, _ func(string)) {
			if field != ".inputs.onto_arg" && !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		})
	})
	for _, want := range []string{".plan.carries[].base_tree", ".results[].conflicts[].stages[].oid", ".decisions[].tree"} {
		if !slices.Contains(fields, want) {
			t.Fatalf("the record has no %s: %q", want, fields)
		}
	}
	p := f.clone()
	before := localState(p)
	for _, field := range fields {
		f.alterRecord(func(m, _ map[string]any) {
			clear(m)
			json.Unmarshal([]byte(original), &m)
			visit(m["session"], "", func(at string, set func(string)) {
				if at == field {
					set("--output=victim")
				}
			})
		})
		if reason, _ := failure(t, p.cli("verify", "--pr", f.url, "--dry-run", "--json")); !strings.Contains(reason, `names "--output=victim", which is not`) {
			t.Errorf("%s: %s", field, reason)
		}
	}
	if after := localState(p); after != before {
		t.Errorf("a refused command changed the checkout:\n%s\nwas\n%s", after, before)
	}
}

// A session ID stands for the inputs of its sync. A record with the ID of
// another sync that is saved here does not replace that one.
func TestResumeKeepsASessionWhoseIDARecordTakes(t *testing.T) {
	t.Parallel()
	for name, other := range map[string]func(f *publishFork) []string{
		"another upstream": func(f *publishFork) []string { f.advanceUpstream(); return nil },
		"other exclusions": func(f *publishFork) []string {
			return []string{"--exclude-commits", f.third, "--reason", "nobody uses it"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := prFork(t)
			f.sync()
			args := append([]string{"sync", "--onto", "origin/upstream", "--no-publish"}, other(f)...)
			p := f.clone()
			mine, code := p.json(args...)
			if code != 0 {
				t.Fatalf("sync: exit %d %s", code, mine.Reason)
			}
			f.alterRecord(func(m, s map[string]any) {
				id := mine.Session.ID
				was := m["sync_id"].(string)
				m["sync_id"], s["session"] = id, map[string]any{"id": id, "dir": "", "ref": "refs/rebasebot/sessions/" + id}
				pins := map[string]any{}
				for ref, sha := range m["inputs"].(map[string]any) {
					ref = strings.Replace(ref, was, id, 1)
					pins[ref] = sha
					f.bare("update-ref", ref, sha.(string))
				}
				m["inputs"] = pins
			})
			before := localState(p)
			if reason, _ := failure(t, p.cli("resume", f.url, "--json")); !strings.Contains(reason, "another sync saved here") {
				t.Error(reason)
			}
			if after := localState(p); after != before {
				t.Errorf("a refused resume changed the checkout:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// A repair worktree belongs to one checkout. A record that names one does
// not make a worktree here part of the session.
func TestResumeTakesNoWorktreeFromARecord(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	pub, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	p := f.clone()
	mine := filepath.Join(t.TempDir(), "mine")
	p.git("worktree", "add", "-q", "--detach", mine, "main")
	f.alterRecord(func(_, s map[string]any) {
		s["repair"] = map[string]any{"carry": pub.Results[0].Carry.SHA, "worktree": mine, "start": p.git("rev-parse", "main")}
	})
	if rep, code := p.json("resume", f.url); code != 0 || rep.Repair != nil {
		t.Errorf("resume: exit %d, repair %+v", code, rep.Repair)
	}
	if p.json("next", "--reset"); !exists(mine) {
		t.Error("next --reset removed a worktree that the session did not open")
	}
}

// A closed PR stays closed. An unchanged sync is up to date; new
// upstream commits open a new PR that links the closed one.
func TestSyncNeverReopensAClosedPR(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Publish.PR.Number != 1 {
		t.Fatalf("sync exit %d (%s)", code, a.Reason)
	}
	lf, _ := local.Open(f.remote, "")
	if err := lf.SetState(1, forge.Closed); err != nil {
		t.Fatal(err)
	}
	before := f.remoteState()
	up, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || up.Outcome != report.UpToDate || up.Publish.Action != "up-to-date" || f.remoteState() != before || f.pr(1).State != forge.Closed {
		t.Fatalf("sync over a closed PR: exit %d outcome %s publish %+v", code, up.Outcome, up.Publish)
	}

	f.advanceUpstream()
	next, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || next.Publish.PR == nil || next.Publish.PR.Number != 2 || next.Publish.PR.Replaces != f.url {
		t.Fatalf("sync with new upstream: exit %d publish %+v", code, next.Publish)
	}
	if pr := f.pr(2); !strings.Contains(pr.Body, "This replaces "+f.url+", ") || pr.HeadSHA != next.Head || f.pr(1).State != forge.Closed {
		t.Fatalf("new PR %+v", pr)
	}
}

// A dry run of sync --to saves no session and touches no ref, remote or
// forge.
func TestSyncToDryRunTouchesNothing(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	refs := f.git("for-each-ref", "--format=%(objectname) %(refname)")
	before := f.remoteState()
	rep, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--dry-run")
	if code != 0 || rep.Publish == nil || !rep.Publish.DryRun || rep.Publish.PR.Action != "created" {
		t.Fatalf("dry run: exit %d publish %+v", code, rep.Publish)
	}
	if f.remoteState() != before || f.git("for-each-ref", "--format=%(objectname) %(refname)") != refs {
		t.Fatal("the dry run changed a ref, the remote or the forge")
	}
	if _, err := os.Stat(rep.Session.Dir); !os.IsNotExist(err) {
		t.Fatal("the dry run saved a session")
	}
}

// Without --base the PR goes into the branch that the destination is on, by
// the name it has on the remote, also when a tag has the same name.
func TestPRBaseBesideATagOfItsName(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{"on the branch": nil, "detached": {"checkout", "-q", "--detach"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPublishFork(t)
			f.git("tag", "main", "refs/heads/main")
			if args != nil {
				f.git(args...)
			}
			if rep, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 {
				t.Fatalf("sync: exit %d (%s)", code, rep.Reason)
			}
			if pr := f.pr(1); pr.BaseBranch != "main" || !strings.HasSuffix(pr.Title, " into main") {
				t.Errorf("the PR (%q) goes into %q, want main", pr.Title, pr.BaseBranch)
			}
			f.bare("rev-parse", "--verify", "refs/notes/rebasebot/main")
		})
	}
}

// push --shape linear puts the carries straight on upstream, with the
// same trees, and opens no PR.
func TestPushLinearOmitsTheSyntheticMerge(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	s, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	rep, code := f.json("push", "--to", "origin/rebase-linear", "--shape", "linear")
	if code != 0 || rep.Publish.Action != "pushed" || rep.Publish.PR != nil || rep.Publish.Shape != "linear" {
		t.Fatalf("push: exit %d publish %+v", code, rep.Publish)
	}
	head := f.bare("rev-parse", "refs/heads/rebase-linear")
	onto := f.git("rev-parse", "upstream")
	if merges := f.bare("rev-list", "--merges", onto+".."+head); merges != "" {
		t.Fatalf("linear push has merges: %s", merges)
	}
	for _, c := range strings.Fields(f.bare("rev-list", onto+".."+head)) {
		if note := f.bare("notes", "--ref", "rebasebot/main", "show", c); !strings.Contains(note, "rebasebot: ") {
			t.Fatalf("linear commit %s has no review note:\n%s", c, note)
		}
	}
	if n := f.bare("rev-list", "--count", onto+".."+head); n != "3" || f.bare("rev-parse", head+"^{tree}") != f.git("rev-parse", s.Head+"^{tree}") {
		t.Fatalf("linear push has %s commits or another tree", n)
	}
	if _, err := os.Stat(filepath.Join(f.remote, local.DirName)); !os.IsNotExist(err) {
		t.Fatal("push opened a PR")
	}
	if again, _ := f.json("push"); again.Publish.Action != "unchanged" {
		t.Fatalf("push again: %+v", again.Publish)
	}
}

// A linear push keeps the author line of each carry as a plain push does,
// also one that Git writes but would not take from a person.
func TestPushLinearKeepsUnusualAuthors(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"f": lines("base")})
	r.git("branch", "upstream")
	authors := []string{
		"Dev <dev@example.com> 1700000000 +0100",
		"Dev <dev@example.com> 0 +0000",
		"Dev <dev@example.com> 94694400 +0000",
		" <dev@example.com> 1700000000 +0000",
		"<dev@example.com> 1700000000 +0000",
		`"Q" Name. <dev@example.com> 1700000000 +0000`,
	}
	for i, author := range authors {
		name := fmt.Sprint("fork", i)
		r.commit("carry: "+name, map[string]string{name: lines("fork")})
		r.write("raw", "tree "+r.git("rev-parse", "HEAD^{tree}")+"\nparent "+r.git("rev-parse", "HEAD~1")+
			"\nauthor "+author+"\ncommitter Bot <bot@example.com> 1700000000 +0000\n\ncarry: "+name+"\n")
		r.git("reset", "-q", "--hard", r.git("hash-object", "--literally", "-t", "commit", "-w", "raw"))
	}
	r.upstreamHas("upstream: u", map[string]string{"u": lines("u")})
	f := attachBareRemote(t, r)
	if rep, code := f.json("sync", "--onto", "upstream", "--no-publish", "--exit-code"); code != 0 {
		t.Fatalf("sync: exit %d (%s)", code, rep.Reason)
	}
	pushed := func(args ...string) []string {
		t.Helper()
		if rep, code := f.json(append([]string{"push"}, args...)...); code != 0 {
			t.Fatalf("push %v: exit %d (%s)", args, code, rep.Reason)
		}
		var got []string
		for _, sha := range strings.Fields(f.bare("rev-list", "--reverse", "--no-merges", "upstream.."+strings.TrimPrefix(args[1], "origin/"), "^main")) {
			for _, l := range strings.Split(f.bare("cat-file", "commit", sha), "\n") {
				if author, ok := strings.CutPrefix(l, "author "); ok {
					got = append(got, author)
				}
			}
		}
		return got
	}
	plain, linear := pushed("--to", "origin/plain"), pushed("--to", "origin/linear", "--shape", "linear")
	if len(plain) != len(authors) || !slices.Equal(linear, plain) {
		t.Errorf("the linear push has the authors\n%q\nwant\n%q", linear, plain)
	}
}

// resume --onto moves a published PR onto newer upstream in a fresh
// clone. Upstream's new commit is disjoint from the resolution, so the
// resolution carries forward from the published inputs alone, and a
// second fresh clone resumes the same result.
func TestResumeOntoNewerUpstream(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	_, published := resolved(t, f, settingsCorrect)

	newer := f.advanceUpstream()

	d := f.clone()
	moved, code := d.json("resume", f.url, "--onto", "origin/upstream")
	if code != 0 || moved.Inputs.Onto != newer || moved.Session.ID == published.Session.ID || moved.Outcome != report.Ready {
		t.Fatalf("resume --onto: exit %d outcome %s (%s) onto %s", code, moved.Outcome, moved.Reason, moved.Inputs.Onto)
	}
	dec := decisionFor(moved, report.DecisionResolve, f.first)
	if dec == nil || dec.Status != report.DecisionActive || !strings.Contains(dec.Note, "carried forward from parent "+dec.ParentTree[:7]) {
		t.Fatalf("the old resolution is not carried forward: %+v", dec)
	}
	if res := resultFor(t, moved, f.first); res.Outcome != report.Proposed {
		t.Fatalf("first carry is %s, want proposed", res.Outcome)
	}
	if !strings.Contains(strings.Join(moved.Summary, " "), "Moved the session from upstream") {
		t.Fatalf("summary %q", moved.Summary)
	}
	pub, code := d.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Number != 1 || record(t, f.pr(1)).Onto != newer {
		t.Fatalf("publish on the new upstream: exit %d publish %+v", code, pub.Publish)
	}
	if !strings.Contains(f.bare("show", "refs/heads/rebase-main:README"), "service") {
		t.Fatal("the PR does not carry the newer upstream")
	}
	if got := f.bare("show", "refs/heads/rebase-main:"+settings); got != strings.TrimSpace(strings.Replace(settingsCorrect, "port=80", "port=8080", 1)) {
		t.Fatalf("published settings:\n%s", got)
	}

	e := f.clone()
	again, code := e.json("resume", f.url)
	if code != 0 || again.Head != pub.Head || again.Outcome != report.Ready {
		t.Fatalf("resume in a fresh clone: exit %d head %s want %s outcome %s (%s)", code, again.Head, pub.Head, again.Outcome, again.Reason)
	}
	if dec := decisionFor(again, report.DecisionResolve, f.first); dec == nil || dec.Status != report.DecisionActive ||
		e.git("rev-parse", dec.Saved+"^{tree}") != dec.Tree || e.git("rev-parse", dec.Saved+"^1^{tree}") != dec.ParentTree {
		t.Fatalf("the fresh clone lacks the carried resolution or its parent: %+v", dec)
	}
	if v, code := e.json("verify"); code != 0 || v.FinalTree != pub.FinalTree {
		t.Fatalf("verify in a fresh clone: exit %d tree %s, want %s", code, v.FinalTree, pub.FinalTree)
	}
}

// Publication never overwrites a branch rebasebot did not publish, never
// opens a PR into its own branch, and never overwrites commits pushed by
// hand after a push, even from a session that never read the branch.
func TestPublishRefusesBranchesItDoesNotOwn(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	before := f.remoteState()
	reason, actions := failure(t, f.cli("sync", "--onto", "upstream", "--to", "origin/upstream", "--json"))
	if !strings.Contains(reason, "rebasebot did not publish it") || !hasAction(actions, "git push origin --delete upstream") || f.remoteState() != before {
		t.Fatalf("sync --to a foreign branch: %s %v", reason, actions)
	}
	reason, actions = failure(t, f.cli("sync", "--onto", "upstream", "--to", "origin/main", "--json"))
	if !strings.Contains(reason, "merge main into itself") || !hasAction(actions, "rebasebot publish --to origin/rebase-main") || f.remoteState() != before {
		t.Fatalf("sync --to the base branch: %s %v", reason, actions)
	}

	f.json("sync", "--onto", "upstream", "--no-publish")
	if rep, code := f.json("push", "--to", "origin/pushed"); code != 0 || rep.Publish.Action != "pushed" {
		t.Fatalf("push: exit %d", code)
	}
	c := f.clone()
	c.git("checkout", "-q", "-b", "hand", "origin/pushed")
	hand := c.commit("Fix by hand", map[string]string{"hand": lines("fix")})
	c.git("push", "-q", "origin", "hand:pushed")
	pushed := f.remoteState()

	b := f.clone()
	if rep, code := b.json("sync", "--onto", "origin/upstream", "--no-publish"); rep.Session == nil {
		t.Fatalf("sync in a fresh clone: exit %d (%s)", code, rep.Reason)
	}
	left, code := b.json("publish", "--to", "origin/pushed")
	if code != 0 || left.Publish.Action != "left-alone" || !strings.Contains(strings.Join(left.Summary, " "), "someone pushed to its branch") ||
		!hasAction(left.NextActions, "rebasebot resume origin/pushed") || f.remoteState() != pushed {
		t.Fatalf("publish over a hand push from a fresh session: exit %d publish %+v summary %q", code, left.Publish, left.Summary)
	}
	reason, _ = failure(t, f.cli("push", "--json"))
	if !strings.Contains(reason, "changed since this session last read it") || f.bare("rev-parse", "refs/heads/pushed") != hand {
		t.Fatalf("push over a hand push: %s", reason)
	}
}

// A publish refusal on a session other than the one this worktree is
// bound to names that session in its choices; on the bound session it
// needs no --state-dir.
func TestPublishRefusalNamesItsSession(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	s1, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	f.advanceUpstream()
	s2, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	reason, actions := failure(t, f.cli("publish", "--state-dir", s1.Session.Dir, "--json"))
	if !strings.Contains(reason, "no publish target") || len(actions) != 1 || !strings.HasSuffix(actions[0].Command, "--state-dir "+s1.Session.Dir) {
		t.Fatalf("publish without a target on the other session: %s %v", reason, actions)
	}
	reason, actions = failure(t, f.cli("publish", "--json"))
	if !strings.Contains(reason, "no publish target") || len(actions) != 1 || strings.Contains(actions[0].Command, "--state-dir") {
		t.Fatalf("publish without a target on the bound session %s: %s %v", s2.Session.ID, reason, actions)
	}
}

// sessionGone reports whether a session's directory and its session ref
// are both gone.
func sessionGone(r *repo, rep report.Report) bool {
	r.t.Helper()
	_, err := os.Stat(rep.Session.Dir)
	return os.IsNotExist(err) && r.git("for-each-ref", "--format=%(refname)", rep.Session.Ref) == ""
}

// Publishing a newer session to a target removes the older session that
// published there, but never on a dry run.
func TestPublishPrunesTheSupersededSession(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	old, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || old.Publication == nil || old.Publication.Number != 1 {
		t.Fatalf("stage 1: exit %d publication %+v", code, old.Publication)
	}
	f.advanceUpstream()
	if _, code := f.json("sync", "--onto", "upstream", "--no-publish"); code > 3 {
		t.Fatalf("sync onto the newer upstream: exit %d", code)
	}
	preview, code := f.json("publish", "--to", "origin/rebase-main", "--dry-run")
	if code != 0 || !preview.Publish.DryRun || sessionGone(f.repo, old) || strings.Contains(strings.Join(preview.Summary, " "), "superseded") {
		t.Fatalf("publish --dry-run: exit %d summary %q; it must keep session %s", code, preview.Summary, old.Session.ID)
	}
	pub, code := f.json("publish", "--to", "origin/rebase-main")
	if code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Number != 1 || !sessionGone(f.repo, old) ||
		!strings.Contains(strings.Join(pub.Summary, " "), "Removed superseded session "+old.Session.ID+" (PR #1) for origin/rebase-main") {
		t.Fatalf("publish: exit %d publish %+v summary %q", code, pub.Publish, pub.Summary)
	}
	if rep, code := f.json("report"); code != 0 || rep.Session.ID != pub.Session.ID {
		t.Fatalf("report after the prune: exit %d (%s)", code, rep.Reason)
	}
}

// resume --onto removes the older sessions of the same PR, except one
// whose repair worktree is still open. The removed session's saved
// resolutions stay, so the decisions carried from it still publish and
// verify.
func TestResumeOntoPrunesSupersededSessions(t *testing.T) {
	t.Parallel()
	f := newPublishFork(t)
	a, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if opened, _ := f.json("next"); opened.Repair == nil {
		t.Fatal("next opened no repair")
	}

	f.advanceUpstream()
	b, code := f.json("resume", f.url, "--onto", "upstream")
	if code != 0 || b.Session.ID == a.Session.ID || sessionGone(f.repo, a) || strings.Contains(strings.Join(b.Summary, " "), "superseded") {
		t.Fatalf("resume --onto with an open repair: exit %d (%s) summary %q", code, b.Reason, b.Summary)
	}
	opened, _ := f.json("next")
	if opened.Session.ID != b.Session.ID || opened.Repair == nil {
		t.Fatalf("next in the bound worktree opened %s %+v, want %s", opened.Session.ID, opened.Repair, b.Session.ID)
	}
	f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	if done, code := f.json("continue"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	if pub, code := f.json("publish"); code != 0 || pub.Publish.Action != "pushed" || sessionGone(f.repo, a) {
		t.Fatalf("publish of %s: exit %d publish %+v", b.Session.ID, code, pub.Publish)
	}
	saved := f.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/saved/"+b.Session.ID+"/")
	if saved == "" {
		t.Fatal("the resolution saved no ref")
	}

	newer := f.advanceUpstream()
	c, code := f.json("resume", f.url, "--onto", "upstream")
	if code != 0 || c.Inputs.Onto != newer || c.Outcome != report.Ready {
		t.Fatalf("resume --onto again: exit %d outcome %s (%s)", code, c.Outcome, c.Reason)
	}
	if !sessionGone(f.repo, b) || sessionGone(f.repo, a) ||
		!strings.Contains(strings.Join(c.Summary, " "), "Removed superseded session "+b.Session.ID+" (PR #1) for origin/rebase-main") {
		t.Fatalf("resume --onto pruned b %v, a %v; summary %q", sessionGone(f.repo, b), sessionGone(f.repo, a), c.Summary)
	}
	if got := f.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/rebasebot/saved/"+b.Session.ID+"/"); got != saved {
		t.Fatalf("saved refs of the pruned session changed:\n%s\nwant:\n%s", got, saved)
	}
	dec := decisionFor(c, report.DecisionResolve, f.first)
	if dec == nil || dec.Status != report.DecisionActive || !strings.Contains(dec.Saved, b.Session.ID) {
		t.Fatalf("the resolution from %s is not carried forward: %+v", b.Session.ID, dec)
	}
	if pub, code := f.json("publish"); code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Number != 1 {
		t.Fatalf("publish after the prune: exit %d publish %+v", code, pub.Publish)
	}
	if v, code := f.json("verify"); code != 0 || v.Session.ID != c.Session.ID {
		t.Fatalf("verify after the prune: exit %d (%s)", code, v.Reason)
	}
}

// Pruning a superseded session cleans its leftover repair worktrees
// first: clean saved leftovers are removed directly, dirty leftovers are
// backed up under refs/rebasebot/backup/<id>/ before removal, and a
// worktree that cannot be removed safely keeps the session alive so no
// worktree is ever orphaned.
func TestPruneSupersededCleansLeftoverWorktrees(t *testing.T) {
	t.Parallel()

	// setup builds a published session whose repair closed from inside its
	// worktree, leaving a finished leftover on disk with Repair == nil.
	setup := func(t *testing.T) (*publishFork, report.Report, string) {
		t.Helper()
		f := newPublishFork(t)
		old, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		if code != 0 || old.Publication == nil {
			t.Fatalf("stage 1: exit %d pub %+v", code, old.Publication)
		}
		opened, _ := f.json("next")
		if opened.Repair == nil {
			t.Fatal("next opened no repair")
		}
		wt := opened.Repair.Worktree
		f.write(filepath.Join(wt, settings), settingsCorrect)
		if res, code := f.jsonIn(wt, "continue"); code != 0 {
			t.Fatalf("continue inside wt: exit %d (%s)", code, res.Reason)
		}
		if _, err := os.Stat(wt); err != nil {
			t.Fatalf("expected leftover worktree at %s: %v", wt, err)
		}
		if pub, code := f.json("publish"); code != 0 || pub.Publish.Action != "pushed" {
			t.Fatalf("publish: exit %d pub %+v", code, pub.Publish)
		}
		return f, old, wt
	}

	t.Run("clean", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		f.advanceUpstream()
		moved, code := f.json("resume", f.url, "--onto", "upstream")
		if code != 0 || !sessionGone(f.repo, old) {
			t.Fatalf("resume --onto: exit %d sessionGone=%v summary=%q", code, sessionGone(f.repo, old), moved.Summary)
		}
		if _, err := os.Stat(wt); !os.IsNotExist(err) {
			t.Fatalf("clean leftover worktree still exists at %s: %v", wt, err)
		}
		if _, err := os.Stat(filepath.Dir(wt)); !os.IsNotExist(err) {
			t.Fatalf("empty wt session dir still exists at %s: %v", filepath.Dir(wt), err)
		}
		if strings.Contains(f.git("worktree", "list"), wt) {
			t.Fatalf("worktree still registered:\n%s", f.git("worktree", "list"))
		}
		if refs := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"+old.Session.ID+"/"); refs != "" {
			t.Fatalf("clean leftover should not create a backup ref, got %q", refs)
		}
	})

	t.Run("dirty", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		f.write(filepath.Join(wt, "scratch-note.txt"), "keep me\n")
		f.advanceUpstream()
		moved, code := f.json("resume", f.url, "--onto", "upstream")
		if code != 0 || !sessionGone(f.repo, old) {
			t.Fatalf("resume --onto: exit %d sessionGone=%v summary=%q", code, sessionGone(f.repo, old), moved.Summary)
		}
		if _, err := os.Stat(wt); !os.IsNotExist(err) {
			t.Fatalf("dirty leftover worktree still exists at %s: %v", wt, err)
		}
		ref := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"+old.Session.ID+"/")
		if ref == "" {
			t.Fatalf("dirty leftover was removed without a backup ref")
		}
		if got := f.git("show", ref+":scratch-note.txt"); got != "keep me" {
			t.Fatalf("backup ref %s scratch-note.txt = %q, want %q", ref, got, "keep me")
		}
	})

	// backup is the one backup of the old session once resume --onto has
	// removed that session and its worktree.
	backup := func(t *testing.T, f *publishFork, old report.Report, wt string) string {
		t.Helper()
		f.advanceUpstream()
		moved, code := f.json("resume", f.url, "--onto", "upstream")
		if code != 0 || !sessionGone(f.repo, old) || exists(wt) {
			t.Fatalf("resume --onto: exit %d sessionGone=%v worktree=%v summary=%q", code, sessionGone(f.repo, old), exists(wt), moved.Summary)
		}
		ref := f.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/backup/"+old.Session.ID+"/")
		if ref == "" || strings.Contains(ref, "\n") {
			t.Fatalf("want one backup of %s, got %q", wt, ref)
		}
		return ref
	}

	t.Run("staged only", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		blob := f.stage(wt, settings, lines("precious staged version"))
		f.write(filepath.Join(wt, settings), settingsCorrect)
		if got := f.git("rev-parse", backup(t, f, old, wt)+"^2:"+settings); got != blob {
			t.Fatalf("the backup holds %s, want the staged version %s", got, blob)
		}
	})

	t.Run("emptied", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		f.git("-C", wt, "rm", "-q", "-r", "-f", ".")
		ref := backup(t, f, old, wt)
		if files := f.git("ls-tree", "-r", "--name-only", ref); files != "" {
			t.Fatalf("the backup of an emptied worktree holds %s", files)
		}
	})

	t.Run("matches no carry", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		other := filepath.Join(filepath.Dir(wt), "renamed")
		f.git("worktree", "move", wt, other)
		f.write(filepath.Join(other, "scratch-note.txt"), "keep me\n")
		if got := f.git("show", backup(t, f, old, other)+":scratch-note.txt"); got != "keep me" {
			t.Fatalf("the backup holds %q", got)
		}
	})

	// Nothing tells which carry a commit made there would belong to, so it
	// is backed up even with nothing left to save.
	t.Run("matches no carry and is clean", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		other := filepath.Join(filepath.Dir(wt), "renamed")
		f.git("worktree", "move", wt, other)
		f.git("-C", other, "commit", "-q", "-a", "--allow-empty", "-m", "made by hand")
		head := f.git("-C", other, "rev-parse", "HEAD")
		if got := f.git("rev-parse", backup(t, f, old, other)+"^1"); got != head {
			t.Fatalf("the backup is on %s, want the commit made there, %s", got, head)
		}
	})

	t.Run("caller inside", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		f.advanceUpstream()
		for _, args := range [][]string{{"resume", f.url, "--onto", "upstream"}, {"publish"}} {
			res, code := f.jsonIn(wt, args...)
			if code != 0 || !exists(wt) || sessionGone(f.repo, old) {
				t.Fatalf("%s inside the worktree: exit %d worktree=%v sessionGone=%v (%s)", args[0], code, exists(wt), sessionGone(f.repo, old), res.Reason)
			}
		}
		if res, code := f.json("resume", f.url); code != 0 || exists(wt) || !sessionGone(f.repo, old) {
			t.Fatalf("resume outside it: exit %d worktree=%v sessionGone=%v (%s)", code, exists(wt), sessionGone(f.repo, old), res.Reason)
		}
	})

	t.Run("unremovable", func(t *testing.T) {
		t.Parallel()
		f, old, wt := setup(t)
		// Putting the leftover on a named branch makes rebasebot refuse to remove it.
		f.git("-C", wt, "add", "-A")
		f.git("-C", wt, "checkout", "-q", "-b", "user-wip")
		f.advanceUpstream()
		moved, code := f.json("resume", f.url, "--onto", "upstream")
		if code != 0 {
			t.Fatalf("resume --onto: exit %d (%s)", code, moved.Reason)
		}
		if sessionGone(f.repo, old) {
			t.Fatalf("superseded session %s was pruned even though %s could not be removed", old.Session.ID, wt)
		}
		if _, err := os.Stat(wt); err != nil {
			t.Fatalf("named-branch worktree was removed: %v", err)
		}
	})
}
