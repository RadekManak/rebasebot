package engine_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// publishingSeeds is how many stories the ordinary test run covers.
const publishingSeeds = 10

// TestPublishing lets two people and a scheduled job work on one branch in
// a random order, while the PR is closed, reopened and merged, people push to
// its branch before and after that, the branch is deleted, upstream moves, and
// pushes and the forge fail. People also make the PR a draft, pause it, move it
// to another base branch and open a second one from its branch, between two
// commands and in the middle of one. After every command it checks that
//
//   - no decision that applied on the remote is gone, unless the PR ended,
//     or the person whose command removed it had it in their session and was
//     told;
//   - every commit a person pushed by hand, or merged into the branch, is on
//     some ref of the remote. It is on the branch or folded in, or its PR was
//     over;
//   - the report, the output and the PR of every publication name exactly the
//     commits of those whose change neither the PR nor main ever had. A fold
//     ends that, and it is back when a person takes the fold back;
//   - no commit they removed is back while that PR is open, unless the person
//     who published it was told;
//   - no decision anybody made is lost from their checkout;
//   - what people did to a PR stays;
//   - the job replaces its own untouched output and the branch of a PR that is
//     over, and changes nothing else. When it leaves work alone that no open PR
//     into main shows, it says that a person is needed. A PR from the branch
//     into another base changes none of this.
//
// At the end, each person gets their work published by following the
// commands that refusals print. The ordinary run covers seeds 1 to
// publishingSeeds. REBASEBOT_SEED=<n> runs one seed, and
// REBASEBOT_PUBLISHING=<time> runs new seeds for that long, starting there.
func TestPublishing(t *testing.T) {
	first, last := uint64(1), uint64(publishingSeeds)
	seed := os.Getenv("REBASEBOT_SEED")
	if seed != "" {
		n, err := strconv.ParseUint(seed, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		first, last = n, n
	}
	var seen counts
	defer func() { t.Log(seen.String()) }()
	if long := os.Getenv("REBASEBOT_PUBLISHING"); long != "" {
		d, err := time.ParseDuration(long)
		if err != nil {
			t.Fatal(err)
		}
		if seed == "" {
			first = publishingSeeds + 1
		}
		end, next := time.Now().Add(d), make(chan uint64)
		go func() {
			defer close(next)
			for n := first; time.Now().Before(end); n++ {
				next <- n
			}
		}()
		t.Run("new", func(t *testing.T) {
			for i := range 4 {
				t.Run(fmt.Sprint("worker", i), func(t *testing.T) {
					t.Parallel()
					for n := range next {
						t.Run(fmt.Sprint(n), func(t *testing.T) { tell(t, n, &seen) })
					}
				})
			}
		})
		return
	}
	t.Run("seeds", func(t *testing.T) {
		for n := first; n <= last; n++ {
			t.Run(fmt.Sprint(n), func(t *testing.T) {
				t.Parallel()
				tell(t, n, &seen)
			})
		}
	})
}

// counts says how often each event happened.
type counts struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *counts) add(event string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[event]++
}

func (c *counts) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, k := range report.SortedKeys(c.n) {
		fmt.Fprintf(&b, "\n%6d  %s", c.n[k], k)
	}
	return b.String()
}

// receive runs in the remote before it takes a push. It refuses the push
// that fail-push counts down to, and holds one while pause exists, so that
// another command can run between a command's read and its last push.
const receive = `#!/bin/sh
if [ -e fail-push ]; then
	n=$(cat fail-push)
	if [ "$n" -le 1 ]; then rm fail-push; echo "the test refuses this push" >&2; exit 1; fi
	echo $((n-1)) > fail-push
fi
if [ -e pause ]; then
	mv pause paused
	while [ ! -e go ]; do sleep 0.01; done
	rm go
fi
`

// upload serves a fetch or a listing of the refs, and holds one after it while
// pause-list exists. The command that asked has the old refs by then.
const upload = `#!/bin/sh
git upload-pack "$@"
rc=$?
for repo; do :; done
cd "$repo" || exit 1
if [ -e pause-list ]; then
	mv pause-list paused-list
	while [ ! -e go-list ]; do sleep 0.01; done
	rm go-list
fi
exit $rc
`

// received breaks the forge right after a push reached the branch.
const received = `#!/bin/sh
if [ -e break-pulls ] && grep -q refs/heads/sync; then mv rebasebot-forge/pulls broken 2>/dev/null; mkdir -p rebasebot-forge; : > rebasebot-forge/pulls; fi
exit 0
`

// person is somebody with a checkout.
type person struct {
	name, dir string
	// read is everything their commands said, one summary line each.
	read []string
	// resolved are the carries they resolved themselves.
	resolved map[string]bool
	// made are the decisions ever seen in their sessions, by identity, and
	// undone those they took back.
	made   map[string]string
	undone map[string]bool
}

// story is one random interleaving.
type story struct {
	t      *testing.T
	rnd    *rand.Rand
	seen   *counts
	remote string
	forge  *local.Forge
	people []*person
	favor  [4]int
	ci     string
	log    []string
	n      int
	// hand are the commits with a change that people pushed to the branch
	// themselves, and removed those they took off it. held are the added ones
	// whose change a carry had already.
	hand, removed, held []string
	// file is what each commit in hand adds, which nothing else does.
	file map[string]string
	// pushed are the commits in hand, the empty ones and the merges.
	pushed []string
	// mains are the commits that main was at.
	mains []string
	// closed is the session record the branch had when its PR was closed or
	// merged.
	closed string
	// marks are what people did to a PR and have not undone, by its number.
	marks map[int]*mark
	// amid is what a person did in the middle of the last command, or nil.
	amid *amid
	// over is set at the end, where nobody acts in the middle of a job.
	over bool
}

type mark struct{ draft, paused, moved bool }

// amid is an act in the middle of a command: right after the command listed
// the refs, or at its first push. since is the state after the act, and pushed
// is set when the act was a push to the branch.
type amid struct {
	listed, pushed bool
	since          remoteState
}

// remoteState is what the remote shows of the branch.
type remoteState struct {
	head, record string
	sync         string
	revision     int
	published    string
	inputs       report.Inputs
	outcome      report.Outcome
	decisions    []report.Decision
	// pr is the newest open PR into main, or else the newest into main, and prs
	// are all of the branch.
	pr    *forge.PR
	prs   []forge.PR
	pulls string
	// policy is set while main has the policy, which people can drop.
	policy bool
	// onRef are the commits in story.pushed that a ref reaches.
	onRef map[string]bool
}

func identity(d report.Decision) string {
	flag := ""
	if d.Flag != nil {
		flag = d.Flag.ID
	}
	return strings.Join([]string{d.Kind, d.Carry, d.ParentTree, d.Tree, flag, d.Reason}, " ")
}

func (s *story) git(args ...string) string {
	out, _ := try(s.remote, nil, args...)
	return strings.TrimSpace(out)
}

func (s *story) state() remoteState {
	s.t.Helper()
	st := remoteState{head: s.git("rev-parse", "-q", "--verify", "refs/heads/sync"), record: s.git("rev-parse", "-q", "--verify", "refs/rebasebot/heads/sync")}
	if st.record != "" {
		var m struct {
			SyncID        string         `json:"sync_id"`
			Revision      int            `json:"revision"`
			PublishedHead string         `json:"published_head"`
			Session       *report.Report `json:"session"`
		}
		if err := json.Unmarshal([]byte(s.git("cat-file", "blob", st.record+":manifest.json")), &m); err != nil {
			s.t.Fatal(err)
		}
		st.sync, st.revision, st.published = m.SyncID, m.Revision, m.PublishedHead
		st.inputs, st.outcome, st.decisions = m.Session.Inputs, m.Session.Outcome, m.Session.Decisions
	}
	prs, err := s.forge.PRs(s.forge.Repo, "sync")
	if err != nil {
		s.t.Fatal(err)
	}
	for i := range prs {
		if prs[i].BaseBranch != "main" {
			continue
		}
		// Two commands at the same time can each open one. While one is open,
		// people wait for the branch.
		if st.pr == nil || st.pr.State != forge.Open || prs[i].State == forge.Open {
			st.pr = &prs[i]
		}
	}
	b, _ := json.Marshal(prs)
	st.prs, st.pulls = prs, string(b)
	st.policy = s.git("ls-tree", "refs/heads/main", ".rebasebot.yaml") != ""
	st.onRef = map[string]bool{}
	for _, sha := range s.pushed {
		st.onRef[sha] = s.git("for-each-ref", "--count=1", "--contains", sha) != ""
	}
	return st
}

func (st remoteState) applied() []report.Decision {
	return slices.DeleteFunc(slices.Clone(st.decisions), func(d report.Decision) bool { return d.Status != report.DecisionActive })
}

// ended reports whether nobody waits for what was last published on the
// branch: it is gone or landed, or its PR was closed or merged while it
// showed that.
func (s *story) ended(st remoteState) bool {
	if st.head == "" || s.landed(st.head) {
		return true
	}
	return st.prOver() && (s.landed(st.published) || st.record == s.closed)
}

func (s *story) landed(sha string) bool {
	return s.git("merge-base", sha, "refs/heads/main") == sha
}

// about is the PR that r is about, and the PR of the state without one.
func (st remoteState) about(r *report.Report) *forge.PR {
	if r != nil && r.Publish != nil && r.Publish.PR != nil {
		for i := range st.prs {
			if st.prs[i].Number == r.Publish.PR.Number {
				return &st.prs[i]
			}
		}
	}
	return st.pr
}

// foreign reports whether the open PR is none of rebasebot's.
func (st remoteState) foreign() bool {
	if st.pr == nil || st.pr.State != forge.Open {
		return false
	}
	rec, _ := forge.ParseRecord(st.pr.Body)
	return rec == nil
}

// waits reports whether the open PR keeps a job off: it is paused, or none of
// rebasebot's.
func (st remoteState) waits() bool {
	return st.foreign() || st.pr != nil && st.pr.State == forge.Open && st.paused(st.pr)
}

func (st remoteState) paused(pr *forge.PR) bool {
	return st.policy && slices.Contains(pr.Labels, "hold")
}

// prOver reports whether the branch had a PR and none is open.
func (st remoteState) prOver() bool { return st.pr != nil && st.pr.State != forge.Open }

// untouched reports whether the branch is as rebasebot built it.
func untouched(st remoteState) bool {
	return st.head != "" && st.head == st.published && len(st.applied()) == 0
}

func (s *story) say(format string, args ...any) {
	s.log = append(s.log, fmt.Sprintf(format, args...))
}

func (s *story) errorf(format string, args ...any) {
	s.t.Helper()
	s.t.Errorf(format, args...)
	s.t.Logf("the story:\n%s", strings.Join(s.log, "\n"))
	s.t.FailNow()
}

func (s *story) chance(percent int) bool { return s.rnd.IntN(100) < percent }

// tell runs the story of one seed.
func tell(t *testing.T, seed uint64, seen *counts) {
	s := &story{t: t, rnd: rand.New(rand.NewPCG(seed, 1)), seen: seen, file: map[string]string{}, marks: map[int]*mark{}}
	dir := crashFork(t)
	pol := "pr:\n  pause-labels: [hold]\n"
	switch k := s.rnd.IntN(100); {
	case k < 35:
		// The rule settles the conflict and leaves a finding, so the job's
		// own output has something to accept.
		pol += "rules:\n- {paths: [a.txt], as: prefer-fork}\n"
	case k < 70:
		// It leaves none, so the job's PRs are ready.
		pol += "rules:\n- {paths: [a.txt], as: owned}\n"
	}
	run(t, dir, nil, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(dir, ".rebasebot.yaml"), []byte(pol), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, nil, "add", ".rebasebot.yaml")
	run(t, dir, nil, "commit", "-qm", "Add a policy")
	withRemote(t, dir)
	s.remote = filepath.Join(filepath.Dir(dir), "origin.git")
	for name, hook := range map[string]string{"pre-receive": receive, "post-receive": received} {
		program(t, filepath.Join(s.remote, "hooks", name), hook)
	}
	program(t, filepath.Join(s.remote, "upload"), upload)
	var err error
	if s.forge, err = local.Open(s.remote, ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ann", "bob"} {
		s.people = append(s.people, &person{name: name, dir: s.checkout(dir, name), resolved: map[string]bool{}, made: map[string]string{}, undone: map[string]bool{}})
	}
	s.ci = s.checkout(dir, "ci")
	s.mains = []string{s.git("rev-parse", "refs/heads/main")}
	for i := range s.favor {
		s.favor[i] = 1 + s.rnd.IntN(3)
	}
	s.favor[s.rnd.IntN(len(s.favor))] = 12
	if s.chance(80) {
		s.job()
		for _, p := range s.people {
			if s.chance(60) {
				s.resume(p)
			}
		}
	}
	if s.chance(40) {
		// Most stories end before one has a kept commit and an open PR.
		s.pushByHand(s.people[0])
		if s.chance(30) {
			s.mergePR()
		}
		s.closePR()
		s.pushByHand(s.people[1])
		s.moveUpstream()
		s.job()
	}
	for range 7 {
		if s.chance(30) {
			s.unmark()
		}
		s.step()
	}
	s.unmark()
	s.finish()
}

func (s *story) checkout(dir, name string) string {
	c := checkout(s.t, dir, name)
	run(s.t, c, nil, "config", "remote.origin.uploadpack", filepath.Join(s.remote, "upload"))
	return c
}

// step is a run of the job, a change outside rebasebot, or a person's turn:
// they may look at the branch again, decide something and publish it. The
// others can act in between, so people often work from an old view.
func (s *story) step() {
	p := s.people[s.rnd.IntN(len(s.people))]
	if s.chance(50) && s.bringBack(p) {
		return
	}
	switch k := s.rnd.IntN(100); {
	case k < 15:
		s.job()
		return
	case k < 26:
		s.world()
		return
	case k < 42:
		s.endPR()
		return
	case k < 50:
		s.pushByHand(p)
		return
	case k < 62:
		s.markPR()
		if s.chance(70) {
			s.job()
		}
		return
	}
	_, err := engine.Status(p.dir, "")
	switch k := s.rnd.IntN(100); {
	case k < 15, err != nil && k < 75:
		s.resume(p)
	case k < 25, err != nil:
		s.sync(p)
	}
	if s.chance(15) {
		s.job()
	}
	if s.chance(80) {
		s.decide(p)
	}
	if s.chance(35) {
		s.foldKept(p)
	}
	if s.chance(35) {
		s.takeBack(p)
	}
	if s.chance(15) {
		s.publish(s.people[s.rnd.IntN(len(s.people))])
	}
	if s.chance(65) {
		s.publish(p)
	}
}

// decide lets p decide something. Each story has its own favorites, which
// leads to places that an even mix rarely reaches.
func (s *story) decide(p *person) {
	total := 0
	for _, w := range s.favor {
		total += w
	}
	k, i := s.rnd.IntN(total), 0
	for ; k >= s.favor[i]; i++ {
		k -= s.favor[i]
	}
	switch i {
	case 0:
		s.resolve(p)
	case 1:
		if !s.accept(p) {
			s.drop(p)
		}
	case 2:
		s.drop(p)
	case 3:
		if !s.undo(p) {
			s.drop(p)
		}
	}
}

// world is what happens outside rebasebot.
func (s *story) world() {
	switch s.rnd.IntN(6) {
	case 0, 1:
		s.moveUpstream()
	case 2:
		s.closePR()
	case 3, 5:
		s.mergePR()
	case 4:
		if st := s.state(); st.head != "" && s.chance(40) {
			s.git("update-ref", "-d", "refs/heads/sync")
			for _, pr := range st.prs {
				if pr.State != forge.Open {
					continue
				}
				if err := s.forge.SetState(pr.Number, forge.Closed); err != nil {
					s.t.Fatal(err)
				}
			}
			s.say("the branch is deleted")
			s.seen.add("branch deleted")
		}
	}
}

// endPR closes or merges the PR while people still push to its branch. It
// may be reopened. Then upstream moves, so that the next sync wants the
// branch.
func (s *story) endPR() {
	push := func(percent int) {
		if s.chance(percent) {
			s.pushByHand(s.people[s.rnd.IntN(len(s.people))])
		}
	}
	push(30)
	if s.chance(40) {
		s.mergePR()
	}
	s.closePR()
	push(60)
	if s.chance(25) {
		s.reopenPR()
		push(40)
		if s.chance(50) {
			s.closePR()
		}
	}
	push(20)
	if s.chance(80) {
		s.moveUpstream()
	}
	if s.chance(60) {
		s.job()
	}
}

// change writes PR n as a person changes it on the forge.
func (s *story) change(n int, do func(pr *forge.PR)) {
	s.t.Helper()
	path := filepath.Join(s.remote, local.DirName, "pulls", fmt.Sprint(n, ".json"))
	b, err := os.ReadFile(path)
	var pr forge.PR
	if err == nil {
		err = json.Unmarshal(b, &pr)
	}
	if err == nil {
		do(&pr)
		b, err = json.Marshal(pr)
	}
	if err == nil {
		err = os.WriteFile(path, b, 0o644)
	}
	if err != nil {
		s.t.Fatal(err)
	}
}

// markPR lets a person make the open PR a draft, pause it or move it to
// another base, or undo that. Or they open a second PR from its branch, into
// main or the other base. One into the other base may also end there.
func (s *story) markPR() {
	st := s.state()
	if i := slices.IndexFunc(st.prs, func(pr forge.PR) bool { return pr.State == forge.Open && pr.BaseBranch != "main" }); i >= 0 && s.chance(50) {
		s.endMove(st.prs[i].Number)
		return
	}
	if st.pr == nil || st.pr.State != forge.Open {
		return
	}
	n := st.pr.Number
	m := s.marks[n]
	if m == nil {
		m = &mark{}
		s.marks[n] = m
	}
	did := ""
	k := s.rnd.IntN(4)
	if st.outcome == report.Ready && s.chance(30) {
		k = 0
	}
	switch k {
	case 0:
		if st.pr.Draft && !m.draft {
			// It is rebasebot's.
			return
		}
		m.draft = !m.draft
		s.change(n, func(pr *forge.PR) { pr.Draft = m.draft })
		did = map[bool]string{true: "made a draft", false: "marked ready"}[m.draft]
	case 1:
		m.paused = !m.paused
		s.change(n, func(pr *forge.PR) {
			pr.Labels = slices.DeleteFunc(pr.Labels, func(l string) bool { return l == "hold" })
			if m.paused {
				pr.Labels = append(pr.Labels, "hold")
			}
		})
		did = map[bool]string{true: "paused", false: "no longer paused"}[m.paused]
	case 2:
		m.moved = true
		s.change(n, func(pr *forge.PR) { pr.BaseBranch = "other" })
		did = "moved to another base"
	case 3:
		pr := forge.PR{HeadRepo: st.pr.HeadRepo, HeadBranch: "sync", BaseBranch: "main", Title: "Mine"}
		if s.chance(50) {
			// As when two jobs ran at the same time.
			pr.Title, pr.Body, pr.Draft = st.pr.Title, st.pr.Body, st.pr.Draft
			s.marks[len(st.prs)+1] = &mark{draft: m.draft}
		}
		did = "joined by another PR from the branch"
		if s.chance(50) {
			pr.BaseBranch = "other"
			s.marks[len(st.prs)+1] = &mark{draft: pr.Draft, moved: true}
			did += " into another base"
		}
		if _, err := s.forge.Create(pr); err != nil {
			s.t.Fatal(err)
		}
	}
	s.say("PR #%d is %s", n, did)
	s.seen.add("PR " + did)
}

// endMove moves PR n back to main, or closes or merges it where it is, which
// says nothing about main.
func (s *story) endMove(n int) {
	did := "moved back to main"
	switch s.rnd.IntN(3) {
	case 0:
		s.marks[n].moved = false
		s.change(n, func(pr *forge.PR) { pr.BaseBranch = "main" })
	case 1:
		did = "closed in another base"
		s.change(n, func(pr *forge.PR) { pr.State = forge.Closed })
	case 2:
		did = "merged into another base"
		s.change(n, func(pr *forge.PR) { pr.State = forge.Merged })
	}
	s.say("PR #%d is %s", n, did)
	s.seen.add("PR " + did)
}

// unmark undoes what people did to PRs into main, and closes all open ones but
// the first.
func (s *story) unmark() {
	open := 0
	for _, pr := range s.state().prs {
		if pr.BaseBranch != "main" {
			continue
		}
		if m := s.marks[pr.Number]; m != nil && *m != (mark{}) {
			s.change(pr.Number, func(pr *forge.PR) {
				pr.Labels = slices.DeleteFunc(pr.Labels, func(l string) bool { return l == "hold" })
				if m.draft {
					pr.Draft = false
				}
			})
			delete(s.marks, pr.Number)
			s.say("PR #%d is as before", pr.Number)
		}
		if pr.State != forge.Open {
			continue
		}
		if open++; open > 1 {
			s.setOver(s.state(), forge.Closed)
			s.say("PR #%d is closed", s.state().prs[len(s.state().prs)-1].Number)
		}
	}
}

// keepsMarks checks that what people did to a PR is still so.
func (s *story) keepsMarks(st remoteState, who string) {
	s.t.Helper()
	for _, pr := range st.prs {
		if m := s.marks[pr.Number]; m != nil && (m.draft && !pr.Draft || m.paused != slices.Contains(pr.Labels, "hold") || m.moved != (pr.BaseBranch != "main")) {
			s.errorf("%s changed what people did to PR #%d (%+v): draft is %v, the labels are %q, and the base is %s", who, pr.Number, *m, pr.Draft, pr.Labels, pr.BaseBranch)
		}
	}
}

func (s *story) moveUpstream() {
	c := s.git("commit-tree", "upstream^{tree}", "-p", "upstream", "-m", fmt.Sprint("upstream ", s.next()))
	s.git("update-ref", "refs/heads/upstream", c)
	s.say("upstream moves")
}

func (s *story) closePR() {
	st := s.state()
	if st.pr == nil || st.pr.State != forge.Open {
		return
	}
	s.setOver(st, forge.Closed)
	s.say("PR #%d is closed", st.pr.Number)
	s.seen.add("PR closed")
}

// setOver closes or merges the PR of st. A person ends what the PR shows. A
// revision it does not describe yet is work that nobody decided to end.
func (s *story) setOver(st remoteState, how forge.State) {
	if rec, err := forge.ParseRecord(st.pr.Body); err == nil && rec != nil && rec.Revision == st.revision {
		s.closed = st.record
	}
	if err := s.forge.SetState(st.pr.Number, how); err != nil {
		s.t.Fatal(err)
	}
}

// mergePR merges a PR as rebasebot published it, or with what people pushed.
// A person can merge one whose findings are open.
func (s *story) mergePR() {
	st := s.state()
	if st.pr == nil || st.pr.State != forge.Open || st.outcome == report.NeedsResolver {
		return
	}
	s.git("update-ref", "refs/heads/main", st.head)
	s.mains = append(s.mains, st.head)
	s.setOver(st, forge.Merged)
	for _, pr := range st.prs {
		if pr.State == forge.Open && pr.Number != st.pr.Number && pr.BaseBranch == "main" {
			// The forge sees that its commits are in main.
			if err := s.forge.SetState(pr.Number, forge.Merged); err != nil {
				s.t.Fatal(err)
			}
		}
	}
	s.say("PR #%d is merged", st.pr.Number)
	s.seen.add("PR merged")
}

// reopenPR reopens the PR, which no forge does once its branch was replaced.
func (s *story) reopenPR() {
	st := s.state()
	if !st.prOver() || st.pr.State != forge.Closed || st.head == "" || s.git("merge-base", st.pr.HeadSHA, st.head) != st.pr.HeadSHA {
		return
	}
	if err := s.forge.SetState(st.pr.Number, forge.Open); err != nil {
		s.t.Fatal(err)
	}
	s.closed = ""
	s.say("PR #%d is reopened", st.pr.Number)
	s.seen.add("PR reopened")
}

func (s *story) next() int { s.n++; return s.n }

// pull brings a checkout's main and remote branches up to date.
func (s *story) pull(dir string) {
	run(s.t, dir, nil, "fetch", "-q", "--prune", "origin")
	run(s.t, dir, nil, "checkout", "-q", "-f", "-B", "main", "origin/main")
}

// trouble makes something fail in the next publication, and returns what
// undoes it and whether it chose anything.
func (s *story) trouble() (func(), bool) {
	if !s.chance(25) {
		return func() {}, false
	}
	at := func(name string) string { return filepath.Join(s.remote, name) }
	if s.chance(40) {
		s.say("  (the forge fails after the push)")
		if err := os.WriteFile(at("break-pulls"), nil, 0o644); err != nil {
			s.t.Fatal(err)
		}
		return func() {
			os.Remove(at("break-pulls"))
			pulls := filepath.Join(s.remote, local.DirName, "pulls")
			if fi, err := os.Stat(pulls); err == nil && !fi.IsDir() {
				os.Remove(pulls)
				s.seen.add("forge failed after the push")
			}
			if exists(at("broken")) {
				if err := os.Rename(at("broken"), pulls); err != nil {
					s.t.Fatal(err)
				}
			}
		}, true
	}
	n := 1 + s.rnd.IntN(3)
	s.say("  (push %d is refused)", n)
	if err := os.WriteFile(at("fail-push"), []byte(fmt.Sprintln(n)), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return func() {
		if !exists(at("fail-push")) {
			s.seen.add("push refused")
		}
		os.Remove(at("fail-push"))
	}, true
}

// race runs a publication by somebody. One time in seven another one runs
// between its read and its push, and as often a person acts in the middle.
func (s *story) race(by string, cmd func() (*report.Report, error)) (*report.Report, error) {
	s.amid = nil
	switch k := s.rnd.IntN(100); {
	case k < 15:
		return s.during("", cmd, func() {
			s.say("  (while %s publishes:)", by)
			s.seen.add("race")
			if other := s.people[s.rnd.IntN(len(s.people))]; other.name != by {
				before := s.state()
				r, err := engine.Publish(other.dir, "", engine.PublishOptions{To: "origin/sync", Base: "main"})
				s.command(other, "  publish", before, r, err)
			} else {
				s.jobOnce(func() {}, false)
			}
			s.amid = nil
		})
	case k < 35:
		return s.interrupt(by, cmd)
	}
	return cmd()
}

// interrupt lets a person act in the middle of cmd.
func (s *story) interrupt(by string, cmd func() (*report.Report, error)) (*report.Report, error) {
	a := &amid{listed: s.chance(50)}
	at := map[bool]string{true: "-list", false: ""}[a.listed]
	return s.during(at, cmd, func() {
		s.say("  (in the middle of what %s does, list %v:)", by, a.listed)
		was := s.state()
		if a.listed && s.chance(40) {
			s.pushByHand(s.people[s.rnd.IntN(len(s.people))])
		} else {
			s.markPR()
		}
		a.since = s.state()
		if a.pushed = a.since.head != was.head; a.pushed || a.since.pulls != was.pulls {
			s.amid = a
			s.seen.add(fmt.Sprintf("(in the middle of a command: listed %v, pushed %v)", a.listed, a.pushed))
		}
	})
}

// during runs cmd, holds it at its first push, or right after its first
// listing of the refs, and runs act there. at is the end of the file names
// that the remote's programs go by.
func (s *story) during(at string, cmd func() (*report.Report, error), act func()) (*report.Report, error) {
	pause, paused := filepath.Join(s.remote, "pause"+at), filepath.Join(s.remote, "paused"+at)
	if err := os.WriteFile(pause, nil, 0o644); err != nil {
		s.t.Fatal(err)
	}
	type result struct {
		r   *report.Report
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := cmd()
		done <- result{r, err}
	}()
	for {
		select {
		case d := <-done:
			os.Remove(pause)
			return d.r, d.err
		case <-time.After(5 * time.Millisecond):
		}
		if !exists(paused) {
			continue
		}
		os.Remove(paused)
		act()
		if err := os.WriteFile(filepath.Join(s.remote, "go"+at), nil, 0o644); err != nil {
			s.t.Fatal(err)
		}
		d := <-done
		return d.r, d.err
	}
}

// job is the scheduled sync, in one command or in two.
func (s *story) job() {
	s.jobOnce(s.trouble())
}

func (s *story) jobOnce(mend func(), failing bool) {
	dir := s.ci
	if s.chance(50) {
		dir = s.checkout(s.ci, fmt.Sprint("ci", s.next()))
	}
	s.pull(dir)
	before := s.state()
	if !s.ended(before) && !untouched(before) {
		rec := (*forge.Record)(nil)
		if before.pr != nil && before.pr.State == forge.Open {
			rec, _ = forge.ParseRecord(before.pr.Body)
		}
		if rec == nil || !rec.HasResolverWork {
			s.seen.add("(job meets work that no PR shows)")
		}
	}
	to := &engine.PublishOptions{To: "origin/sync", Base: "main"}
	var r *report.Report
	var err error
	var next []report.Action
	s.amid = nil
	run := func(cmd func() (*report.Report, error)) (*report.Report, error) {
		if !failing && !s.over && s.chance(20) {
			return s.interrupt("the job", cmd)
		}
		return cmd()
	}
	two := s.chance(30)
	if two {
		if s.chance(20) {
			s.failsFirst(dir, *to)
		}
		r, err = engine.Sync(dir, "origin/upstream", "sync", engine.SyncOptions{})
		if err == nil && (r.Head != "" || r.Outcome == report.UpToDate) {
			next = r.NextActions
			r, err = run(func() (*report.Report, error) { return engine.Publish(dir, "", *to) })
		}
	} else {
		r, err = run(func() (*report.Report, error) {
			return engine.Sync(dir, "origin/upstream", "sync", engine.SyncOptions{Publish: to})
		})
	}
	mend()
	after := s.state()
	s.told("the job", r, err)
	// read is the state that the job went by.
	read, pushedAmid := before, false
	if a := s.amid; a != nil {
		before, pushedAmid = a.since, a.pushed
		if a.listed {
			read = a.since
		}
	}
	said := r
	if err != nil {
		// What it says does not reach anybody. The next command says it again.
		said = nil
	}
	s.keepsPublished(before, after, nil, said)
	s.keepsPushed(before, after, "the job", said)
	s.keepsMarks(after, "the job")
	if pushedAmid {
		// It fails, or leaves the branch alone for another reason.
		return
	}
	if err != nil {
		var pushed *engine.PushedError
		if errors.As(err, &pushed) {
			s.seen.add("job failed after its push")
		}
		if after.head != before.head && (pushed == nil || pushed.Publish.Head != after.head || (pushed.Publish.PR != nil) != (before.pr != nil && before.pr.State == forge.Open)) {
			s.errorf("the job failed after it pushed %s, which its error does not say: %+v", after.head, pushed)
		}
		// A publish of its own refuses a PR that rebasebot did not open.
		if !failing && !(two && read.foreign()) {
			s.errorf("the job failed: %v", err)
		}
		return
	}
	if r.Publish == nil {
		// Nothing to sync.
		return
	}
	s.seen.add("job " + r.Publish.Action)
	switch free := !read.waits() && (read.head == "" || s.ended(read) || untouched(read) || read.prOver() && len(read.applied()) == 0); {
	case !free:
		if !slices.Contains([]string{"left-alone", "up-to-date", "paused"}, r.Publish.Action) || after.head != before.head || after.record != before.record || after.pulls != before.pulls {
			s.errorf("the job did not leave work alone: %s", r.Publish.Action)
		}
		if len(r.NextActions)+len(next) == 0 {
			s.errorf("the job left work alone without a next step: %q", r.Summary)
		}
		// Somebody hears of it when no PR shows it.
		hidden, says := read.pr == nil || read.pr.State != forge.Open, strings.Contains(r.Reason, "but no PR into main is open; run rebasebot resume origin/sync")
		if hidden != says || hidden && (r.Publish.Action != "left-alone" || r.Outcome != report.NeedsResolver) {
			s.errorf("the job left work alone, which an open PR shows: %v; it says %s, %s (%s)", !hidden, r.Publish.Action, r.Outcome, r.Reason)
		}
		if hidden {
			s.seen.add("job needs a person for work without a PR")
		}
	case r.Publish.Action == "up-to-date":
	case after.head != r.Head || after.pr == nil || after.pr.State != forge.Open:
		s.errorf("the job did not publish over its own output: %s, head %s", r.Publish.Action, after.head)
	default:
		if rec, err := forge.ParseRecord(after.about(r).Body); err != nil || rec.Revision != after.revision || rec.PublishedHead != after.head {
			s.errorf("the PR describes %+v, not revision %d at %s (%v)", rec, after.revision, after.head, err)
		}
	}
}

// failsFirst runs a job in dir that publishes although its sync failed. No
// session from before may stand in for the one that is missing.
func (s *story) failsFirst(dir string, to engine.PublishOptions) {
	before := s.state()
	if _, err := engine.Sync(dir, "origin/gone", "sync", engine.SyncOptions{}); err == nil {
		s.errorf("a sync onto a branch that is gone went well")
	}
	r, err := engine.Publish(dir, "", to)
	s.told("the job, whose sync failed,", r, err)
	if after := s.state(); err == nil || after.head != before.head || after.record != before.record || after.pulls != before.pulls {
		s.errorf("the job published after its sync had failed")
	}
	s.seen.add("(job publishes after a failed sync)")
}

// told records what a command printed.
func (s *story) told(who string, r *report.Report, err error) {
	line := who
	if r != nil {
		line = fmt.Sprintf("%s: %s", who, r.Outcome)
		if r.Publish != nil {
			line += ", " + r.Publish.Action
		}
		line += "\n    " + strings.Join(r.Summary, "\n    ")
	}
	if err != nil {
		line += "\n    error: " + err.Error()
	}
	s.say("%s", line)
}

// command judges a command of p that ran from before.
func (s *story) command(p *person, name string, before remoteState, r *report.Report, err error) {
	s.t.Helper()
	s.told(p.name+" "+name, r, err)
	if r != nil {
		p.read = append(p.read, r.Summary...)
	}
	after := s.state()
	if err != nil {
		// What it says does not reach anybody. The next command says it again.
		r = nil
	}
	s.keepsPublished(before, after, p, r)
	s.keepsPushed(before, after, p.name, r)
	s.keepsMarks(after, p.name)
	s.keepsLocal(p)
}

// keepsPushed checks that a command by who left every commit that people
// pushed on a ref, and that a publication names exactly those that are missing.
func (s *story) keepsPushed(before, after remoteState, who string, r *report.Report) {
	s.t.Helper()
	for sha, was := range before.onRef {
		if was && !after.onRef[sha] {
			s.errorf("%s took %s, pushed by hand, off its last ref", who, sha)
		}
	}
	if r == nil || r.Publish == nil || r.Publish.Action != "pushed" && r.Publish.Action != "unchanged" {
		return
	}
	if s.amid != nil && s.amid.pushed {
		// It may have listed the refs before that push.
		return
	}
	want, got := s.missing(after, r.Head), []string(nil)
	said, body := strings.Join(r.Summary, "\n"), ""
	if r.Publish.PR != nil {
		body = after.about(r).Body
	}
	for _, k := range r.Publish.Kept {
		if k.Total != len(k.Commits) {
			s.errorf("%s counts %d commits at %s and names %d", who, k.Total, k.Ref, len(k.Commits))
		}
		if !strings.Contains(said, k.Ref) || body != "" && !strings.Contains(body, k.Ref) {
			s.errorf("%s does not say in its output and its PR that %s keeps commits", who, k.Ref)
		}
		for _, c := range k.Commits {
			got = append(got, c.SHA)
			if s.git("merge-base", c.SHA, k.Ref) != c.SHA {
				s.errorf("%s says that %s keeps %s", who, k.Ref, c.SHA)
			}
			if body != "" && !strings.Contains(body, "- "+c.SHA[:12]) {
				s.errorf("the PR that %s wrote does not name %s", who, c.SHA)
			}
		}
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		s.errorf("%s names %q as missing, not %q", who, got, want)
	}
	if len(got) == 0 && strings.Contains(body, "Not in this PR") {
		s.errorf("the PR that %s wrote misses commits that its report does not name", who)
	}
	for _, sha := range s.hand {
		switch {
		case slices.Contains(got, sha):
			s.seen.add("named a missing commit")
			if slices.ContainsFunc(r.Decisions, func(d report.Decision) bool {
				return d.Status == report.DecisionActive && slices.Contains(d.FoldedIn, sha)
			}) {
				s.seen.add("named a commit whose fold a person took back")
			}
		case s.git("for-each-ref", "--count=1", "--contains", sha, "refs/rebasebot/kept/sync") != "":
			s.seen.add("found a kept commit in the PR or in main")
		}
	}
}

// missing lists the commits with a change that people pushed, that a ref still
// has, and that neither head nor main ever had. Removing a change later does
// not make it missing.
func (s *story) missing(st remoteState, head string) []string {
	had := map[string]bool{}
	for _, f := range strings.Fields(s.git(append([]string{"log", "--full-history", "--format=", "--name-only", "--diff-filter=A", head}, s.mains...)...)) {
		had[f] = true
	}
	var out []string
	for _, sha := range s.hand {
		if st.onRef[sha] && !had[s.file[sha]] {
			out = append(out, sha)
		}
	}
	slices.Sort(out)
	return out
}

// keepsPublished checks that what applied on the remote before a command of
// p, or of the job without one, still does, or that p was told.
func (s *story) keepsPublished(before, after remoteState, p *person, r *report.Report) {
	s.t.Helper()
	for _, sha := range s.hand {
		if before.head == "" || after.head == before.head || s.git("merge-base", sha, before.head) != sha || s.landed(sha) ||
			after.head != "" && s.git("merge-base", sha, after.head) == sha || slices.Contains(s.held, sha[:12]) {
			continue
		}
		if slices.ContainsFunc(after.decisions, func(d report.Decision) bool { return slices.Contains(d.FoldedIn, sha) }) {
			continue
		}
		if !before.prOver() {
			s.errorf("commit %s, pushed by hand, is gone from the branch", sha)
		}
		s.seen.add("kept a commit pushed to a PR that was over")
	}
	if after.head != before.head && (s.ended(before) || before.prOver()) {
		// What people took off the branch of one PR says nothing about the
		// next, which may be built from the same inputs again.
		s.removed = nil
	}
	if s.ended(before) {
		return
	}
	status := map[string]string{}
	for _, d := range after.decisions {
		if id := identity(d); status[id] != report.DecisionActive {
			status[id] = d.Status
		}
	}
	for _, d := range before.applied() {
		now := status[identity(d)]
		if now == report.DecisionActive {
			continue
		}
		if p == nil {
			s.errorf("an unattended command removed %s %s %q", d.ID, d.Kind, d.Reason)
		}
		if now == "" {
			// Hearing of it afterwards is too late.
			s.errorf("%s removed %s %s %q, which their session never held", p.name, d.ID, d.Kind, d.Reason)
		}
		carry := d.Carry
		if len(carry) > 12 {
			carry = carry[:12]
		}
		kind := map[string]string{report.DecisionResolve: "resolution", report.DecisionDrop: "drop", report.DecisionAccept: "acceptance"}[d.Kind]
		if now == report.DecisionSuperseded && (p.resolved[d.Carry] || slices.ContainsFunc(p.read, func(l string) bool {
			return strings.Contains(l, "is set aside") && strings.Contains(l, carry)
		})) {
			continue
		}
		if r != nil && slices.ContainsFunc(r.Summary, func(l string) bool {
			return strings.Contains(l, "applied what this one does not") && strings.Contains(l, kind) &&
				(strings.Contains(l, carry) || regexp.MustCompile(`\d+ `+kind).MatchString(l))
		}) {
			s.seen.add("told what a publication removes")
			continue
		}
		s.errorf("%s removed %s %s of %s (now %q) without a word", p.name, d.ID, d.Kind, carry, now)
	}
	if before.prOver() {
		return
	}
	s.removed = slices.DeleteFunc(s.removed, func(sha string) bool {
		if before.head == "" || after.head == "" || after.head == before.head || s.git("merge-base", sha, before.head) == sha {
			return false
		}
		back := s.git("merge-base", sha, after.head) == sha
		if back && p == nil {
			s.errorf("an unattended command put back %s, which a person removed", sha)
		}
		told := p != nil && slices.ContainsFunc(p.read, func(l string) bool { return strings.HasPrefix(l, "Someone removed "+sha[:12]) })
		if back && !told {
			s.errorf("%s put back %s, which was removed by hand, without a word", p.name, sha)
		}
		if back {
			s.seen.add("told that a removed commit is back")
		}
		// Whoever publishes knowing of it settles it. The same commit can
		// come back later, when a drop before it is undone.
		return told
	})
}

// keepsLocal checks that every decision p ever made is in one of their
// sessions or in a published revision, with its resolution, unless they took
// it back before anybody published it.
func (s *story) keepsLocal(p *person) {
	s.t.Helper()
	have := map[string]bool{}
	add := func(d report.Decision) { have[identity(d)] = true }
	records, _ := filepath.Glob(filepath.Join(p.dir, ".git/rebasebot/*/report.json"))
	for _, path := range records {
		b, err := os.ReadFile(path)
		if err != nil {
			s.t.Fatal(err)
		}
		var r report.Report
		if err := json.Unmarshal(b, &r); err != nil {
			s.t.Fatal(err)
		}
		for _, d := range r.Decisions {
			add(d)
			p.made[identity(d)] = d.ID + " in session " + r.Session.ID
			p.undone[identity(d)] = d.Status == report.DecisionUndone
			if d.Kind == report.DecisionResolve {
				if got, err := try(p.dir, nil, "rev-parse", d.Saved+"^{tree}"); err != nil || strings.TrimSpace(got) != d.Tree {
					s.errorf("%s's session %s: %s holds %.12s, not the resolution %s with tree %.12s", p.name, r.Session.ID, d.Saved, got, d.ID, d.Tree)
				}
			}
		}
	}
	missing := func() []string {
		return slices.DeleteFunc(report.SortedKeys(p.made), func(id string) bool { return have[id] })
	}
	if len(missing()) == 0 {
		return
	}
	for _, ref := range strings.Fields(s.git("for-each-ref", "--format=%(refname)", "refs/rebasebot/sync/*/rev-*")) {
		var m struct{ Session *report.Report }
		if json.Unmarshal([]byte(s.git("cat-file", "blob", ref+":manifest.json")), &m) == nil {
			for _, d := range m.Session.Decisions {
				add(d)
			}
		}
	}
	for _, id := range missing() {
		if p.undone[id] {
			// Made and taken back without a publication: nothing is left of it.
			continue
		}
		s.errorf("%s lost %s: %s", p.name, p.made[id], id)
	}
}

func (s *story) sync(p *person) {
	if s.chance(60) {
		s.pull(p.dir)
	}
	before := s.state()
	r, err := engine.Sync(p.dir, "origin/upstream", "sync", engine.SyncOptions{})
	s.command(p, "syncs", before, r, err)
}

func (s *story) resume(p *person) {
	before := s.state()
	if before.record == "" {
		return
	}
	to, o := "origin/sync", engine.ResumeOptions{}
	if before.pr != nil && before.pr.State == forge.Open && s.chance(70) {
		to = before.pr.URL
	}
	if s.chance(25) {
		run(s.t, p.dir, nil, "fetch", "-q", "origin")
		o.Onto = "origin/upstream"
	}
	r, err := engine.Resume(p.dir, to, o)
	s.command(p, "resumes "+to+" "+o.Onto, before, r, err)
}

// resolve edits a carry in a repair worktree, with or without the fork's
// change.
func (s *story) resolve(p *person) {
	before, carry, name := s.state(), "", "next"
	st, err := engine.Status(p.dir, "")
	if err != nil {
		return
	}
	if s.chance(40) && len(st.Results) > 0 {
		carry, name = st.Results[s.rnd.IntN(len(st.Results))].Carry.SHA, "edit"
	}
	r, err := engine.Next(p.dir, "", carry, false, name)
	s.command(p, name+" "+carry, before, r, err)
	if err != nil || r.Repair == nil {
		return
	}
	edits := map[int]string{5: "upstream five\nfork five", 30: "fork thirty"}
	if s.chance(40) {
		edits[5] = "upstream five"
	}
	if s.chance(50) {
		edits[20] = fmt.Sprintf("%s %d", p.name, s.next())
	}
	if err := os.WriteFile(filepath.Join(r.Repair.Worktree, "a.txt"), []byte(text("a", 40, edits).data), 0o644); err != nil {
		return
	}
	p.resolved[r.Repair.Carry] = true
	r, err = engine.Continue(p.dir, "", true)
	s.command(p, "continues", before, r, err)
}

// bringBack lets p fold a commit that rebasebot kept into the open PR and
// publish it. They may take it out again, or the PR ends with it. It returns
// false without such a commit.
func (s *story) bringBack(p *person) bool {
	if st := s.state(); st.pr == nil || st.pr.State != forge.Open || len(s.kept()) == 0 {
		return false
	}
	s.resume(p)
	if st, err := engine.Status(p.dir, ""); err == nil && st.Outcome == report.NeedsResolver {
		// A fold needs every carry replayed.
		s.resolve(p)
	}
	s.foldKept(p)
	s.publish(p)
	if s.chance(70) {
		s.takeBack(p)
		s.publish(p)
	}
	if s.chance(40) {
		s.mergePR()
	}
	if s.chance(50) {
		s.moveUpstream()
		s.job()
	}
	return true
}

// kept lists the commits that people pushed and that are on a kept ref, each
// after its ref.
func (s *story) kept() []string {
	var out []string
	for _, sha := range s.hand {
		if ref := s.git("for-each-ref", "--count=1", "--format=%(refname)", "--contains", sha, "refs/rebasebot/kept/sync"); ref != "" {
			out = append(out, ref+" "+sha)
		}
	}
	return out
}

// foldKept folds a commit that rebasebot kept into a carry.
func (s *story) foldKept(p *person) {
	st, err := engine.Status(p.dir, "")
	if err != nil || st.Repair != nil {
		return
	}
	kept := slices.DeleteFunc(s.kept(), func(k string) bool {
		_, sha, _ := strings.Cut(k, " ")
		return slices.ContainsFunc(st.Results, func(res report.Result) bool {
			_, err := try(p.dir, nil, "cat-file", "-e", res.FinalTree+":"+s.file[sha])
			return err == nil
		})
	})
	if len(kept) == 0 {
		return
	}
	ref, sha, _ := strings.Cut(kept[s.rnd.IntN(len(kept))], " ")
	run(s.t, p.dir, nil, "fetch", "-q", "origin", ref)
	if s.follow(p, []report.Action{{Command: "git show " + sha}}) {
		s.seen.add("folded in a kept commit")
	}
}

// takeBack edits a carry that a commit was folded into, and takes the whole
// change of that commit out again.
func (s *story) takeBack(p *person) {
	before := s.state()
	st, err := engine.Status(p.dir, "")
	if err != nil || st.Repair != nil {
		return
	}
	for _, d := range st.Decisions {
		// Where a commit changed a line too, part of it would stay.
		whole := slices.DeleteFunc(slices.Clone(d.FoldedIn), func(sha string) bool {
			return s.git("diff", "--name-only", sha+"^", sha) != s.file[sha]
		})
		if d.Status != report.DecisionActive || len(whole) == 0 {
			continue
		}
		r, err := engine.Next(p.dir, "", d.Carry, false, "edit")
		s.command(p, "edits "+d.Carry, before, r, err)
		if err != nil || r.Repair == nil {
			return
		}
		sha := whole[s.rnd.IntN(len(whole))]
		if err := os.Remove(filepath.Join(r.Repair.Worktree, s.file[sha])); err == nil {
			s.say("%s takes %.12s out again", p.name, sha)
			s.seen.add("took a fold back")
		}
		p.resolved[r.Repair.Carry] = true
		r, err = engine.Continue(p.dir, "", true)
		s.command(p, "continues", before, r, err)
		return
	}
}

func (s *story) accept(p *person) bool {
	before := s.state()
	st, err := engine.Status(p.dir, "")
	if err != nil {
		return false
	}
	flags := map[string][]string{}
	add := func(carry string, cs []report.Check) {
		for _, c := range cs {
			if c.Result == report.Flag && c.Accepted == nil {
				flags[carry] = append(flags[carry], c.ID)
			}
		}
	}
	for _, res := range st.Results {
		add(res.Carry.SHA, res.Checks)
	}
	add("final", st.FinalChecks)
	if len(flags) == 0 {
		return false
	}
	carries := report.SortedKeys(flags)
	carry := carries[s.rnd.IntN(len(carries))]
	r, err := engine.Accept(p.dir, "", carry, "", flags[carry], fmt.Sprintf("%s checked it, %d", p.name, s.next()), false)
	s.command(p, "accepts "+carry, before, r, err)
	return true
}

func (s *story) drop(p *person) {
	before := s.state()
	st, err := engine.Status(p.dir, "")
	if err != nil || len(st.Results) == 0 {
		return
	}
	carry := st.Results[s.rnd.IntN(len(st.Results))].Carry.SHA
	r, err := engine.Drop(p.dir, "", carry, fmt.Sprintf("%s does not want it, %d", p.name, s.next()), false, false)
	s.command(p, "drops "+carry, before, r, err)
}

func (s *story) undo(p *person) bool {
	before := s.state()
	st, err := engine.Status(p.dir, "")
	if err != nil {
		return false
	}
	for _, d := range st.Decisions {
		if d.Kind == report.DecisionDrop && d.Status == report.DecisionActive {
			r, err := engine.Drop(p.dir, "", d.Carry, "", true, false)
			s.command(p, "undoes the drop of "+d.Carry, before, r, err)
			return true
		}
	}
	return false
}

func (s *story) publish(p *person) {
	mend, failing := s.trouble()
	before := s.state()
	if st, err := engine.Status(p.dir, ""); err == nil && !s.ended(before) {
		has := map[string]bool{}
		for _, d := range st.Decisions {
			has[identity(d)] = d.Status != report.DecisionUndone
		}
		if slices.ContainsFunc(before.applied(), func(d report.Decision) bool { return !has[identity(d)] }) {
			s.seen.add("(publishing without something published)")
			if st.Publication != nil && st.Publication.ExpectedHead == before.head {
				s.seen.add("(publishing over the same head with another record)")
			}
		}
	}
	o, name := engine.PublishOptions{To: "origin/sync", Base: "main"}, "publishes"
	if s.chance(25) {
		o.PushOnly, name = true, "pushes"
	}
	cmd := func() (*report.Report, error) { return engine.Publish(p.dir, "", o) }
	r, err := (*report.Report)(nil), error(nil)
	s.amid = nil
	if failing {
		r, err = cmd()
	} else {
		r, err = s.race(p.name, cmd)
	}
	mend()
	if s.amid != nil {
		before = s.amid.since
	}
	if err == nil {
		s.seen.add(name + " " + r.Publish.Action)
		if r.Publish.Action == "left-alone" {
			before = s.state()
		}
	} else {
		s.seen.add(name + " refused")
		// Another publication may have finished during this one.
		before = s.state()
	}
	s.command(p, name, before, r, err)
	var ae *engine.AmbiguousError
	if errors.As(err, &ae) && s.chance(60) && s.follow(p, ae.Choices) {
		before, s.amid = s.state(), nil
		r, err = cmd()
		s.command(p, name, before, r, err)
		if err == nil {
			s.seen.add(name + " " + r.Publish.Action + " after a refusal")
		}
	}
}

// pushByHand changes the branch with plain Git: it adds a fix or an empty
// commit, merges a side branch, main or upstream, or removes the last commit.
func (s *story) pushByHand(p *person) {
	st := s.state()
	if st.head == "" || len(st.prs) == 0 {
		return
	}
	if st.pr == nil {
		defer s.seen.add("(pushed while the only PR goes into another base)")
	}
	if st.prOver() {
		defer s.seen.add("(pushed to a PR that is " + string(st.pr.State) + ")")
	}
	run(s.t, p.dir, nil, "fetch", "-q", "origin")
	git := func(stdin string, args ...string) string {
		return strings.TrimSpace(run(s.t, p.dir, []byte(stdin), args...))
	}
	push := func(c string) {
		git("", "push", "-q", "origin", c+":refs/heads/sync")
		s.pushed = append(s.pushed, c)
	}
	// fix adds a file on top of on, and may change a line that others do too.
	fix := func(on string, line bool) string {
		n := s.next()
		name, ls := fmt.Sprint("hand-", n), run(s.t, p.dir, nil, "ls-tree", on)
		blob := func(content string) string { return git(content, "hash-object", "-w", "--stdin") }
		if line {
			ls = regexp.MustCompile(`(?m)^100644 blob [0-9a-f]+\tb\.txt$`).ReplaceAllString(ls, "100644 blob "+blob(text("b", 20, map[int]string{15: fmt.Sprint(p.name, " by hand ", n)}).data)+"\tb.txt")
		}
		ls += "100644 blob " + blob(fmt.Sprintln(p.name, "by hand", n)) + "\t" + name + "\n"
		c := git("", "commit-tree", git(ls, "mktree"), "-p", on, "-m", p.name+" fixes it by hand")
		s.hand, s.file[c] = append(s.hand, c), name
		s.pushed = append(s.pushed, c)
		return c
	}
	merge := func(with string) string {
		tree, err := try(p.dir, nil, "merge-tree", "--write-tree", st.head, with)
		if err != nil {
			tree = st.head + "^{tree}"
		}
		return git("", "commit-tree", strings.TrimSpace(tree), "-p", st.head, "-p", with, "-m", "Merge it")
	}
	switch k := s.rnd.IntN(100); {
	case k < 15:
		push(git("", "commit-tree", st.head+"^{tree}", "-p", st.head, "-m", "Run CI again"))
		s.say("%s pushes an empty commit", p.name)
		s.seen.add("pushed an empty commit")
	case k < 35 && strings.Count(git("", "rev-list", "-n1", "--parents", st.head), " ") == 1:
		git("", "push", "-q", "-f", "origin", st.head+"^:refs/heads/sync")
		s.removed = append(s.removed, st.head)
		s.say("%s removes %.12s from the branch", p.name, st.head)
		s.seen.add("removed the last commit by hand")
	case k < 60:
		side := []string{"origin/main", st.head, st.head + "^"}[s.rnd.IntN(3)]
		var cs []string
		for range 1 + s.rnd.IntN(2) {
			side = fix(side, false)
			cs = append(cs, side[:12])
		}
		push(merge(side))
		s.say("%s merges a side branch with %q", p.name, cs)
		s.seen.add("merged a side branch by hand")
	case k < 75:
		with := []string{"origin/main", "origin/upstream"}[s.rnd.IntN(2)]
		if git("", "merge-base", with, st.head) == git("", "rev-parse", with) {
			with = "origin/upstream"
			s.moveUpstream()
			run(s.t, p.dir, nil, "fetch", "-q", "origin")
		}
		push(merge(with))
		s.say("%s merges %s", p.name, with)
		s.seen.add("merged main or upstream by hand")
	default:
		c := fix(st.head, s.chance(30))
		push(c)
		s.say("%s pushes %.12s by hand", p.name, c)
		s.seen.add("pushed by hand")
	}
}

// finish lets each person publish what they have, by the commands that
// rebasebot suggests, and then runs the job twice.
func (s *story) finish() {
	s.over, s.amid = true, nil
	s.say("the end:")
	for _, p := range s.people {
		s.pull(p.dir)
		before := s.state()
		r, err := engine.Publish(p.dir, "", engine.PublishOptions{To: "origin/sync", Base: "main"})
		s.command(p, "publishes", before, r, err)
		for tries := 0; ; tries++ {
			as := []report.Action(nil)
			var ae *engine.AmbiguousError
			switch {
			case errors.As(err, &ae):
				as = ae.Choices
			case err != nil:
				if strings.Contains(err.Error(), "replayed nothing") || strings.Contains(err.Error(), "no saved session") {
					break
				}
				s.errorf("%s has no way on: %v", p.name, err)
			case r.Publish != nil && r.Publish.Action == "left-alone":
				as = r.NextActions
			}
			if len(as) == 0 {
				break
			}
			if tries == 8 {
				s.errorf("%s followed 8 suggestions and is still told %v", p.name, as)
			}
			if !s.follow(p, as) {
				break
			}
			before = s.state()
			r, err = engine.Publish(p.dir, "", engine.PublishOptions{To: "origin/sync", Base: "main"})
			s.command(p, "publishes", before, r, err)
		}
	}
	s.jobOnce(func() {}, false)
	before := s.state()
	s.jobOnce(func() {}, false)
	if after := s.state(); untouched(before) && (after.head != before.head || after.record != before.record || after.pulls != before.pulls) {
		s.errorf("a second run of the job changed the remote")
	}
}

var (
	resumes = regexp.MustCompile(`^rebasebot resume (\S+)(?: --dest (\S+))?(?: --onto (\S+))?$`)
	folds   = regexp.MustCompile(`^rebasebot edit (\S+) --fold-in (\S+)$`)
	shows   = regexp.MustCompile(`^git show (\S+)$`)
	undoes  = regexp.MustCompile(`^rebasebot drop --undo (\S+)$`)
	// markers are conflict markers, with the base between the sides.
	markers = regexp.MustCompile(`(?ms)^\|{7}.*?^={7}\n|^[<=>]{7}[^\n]*\n`)
)

// follow runs the first command of as. It returns false where a person has
// to start a new sync, or decides to leave things as they are.
func (s *story) follow(p *person, as []report.Action) bool {
	before, cmd := s.state(), as[0].Command
	switch {
	case resumes.MatchString(cmd):
		m := resumes.FindStringSubmatch(cmd)
		r, err := engine.Resume(p.dir, m[1], engine.ResumeOptions{Dest: m[2], Onto: m[3]})
		s.command(p, "follows "+cmd, before, r, err)
		if err != nil && before.foreign() && strings.Contains(err.Error(), "has no rebasebot record") {
			s.seen.add("(resume refused a PR that a person opened)")
			return false
		}
		if err != nil {
			s.errorf("%s was told to run %s, which fails: %v", p.name, cmd, err)
		}
	case folds.MatchString(cmd), shows.MatchString(cmd):
		m := folds.FindStringSubmatch(cmd)
		if m == nil {
			st, err := engine.Status(p.dir, "")
			if err != nil {
				s.t.Fatal(err)
			}
			// No carry touches those files. Any that is replayed will do.
			k := slices.IndexFunc(st.Results, func(r report.Result) bool { return r.Outcome != report.Pending && r.Outcome != report.Dropped })
			if k < 0 {
				return false
			}
			m = []string{"", st.Results[k].Carry.SHA, shows.FindStringSubmatch(cmd)[1]}
		}
		r, err := engine.FoldIn(p.dir, "", m[1], m[2], false, false)
		s.command(p, "follows "+cmd, before, r, err)
		if err != nil && (strings.Contains(err.Error(), "is not an open repair") || strings.Contains(err.Error(), "has edits that are not the carry as saved")) {
			// The session was here before, and its worktree still is.
			r, err = engine.FoldIn(p.dir, "", m[1], m[2], true, false)
			s.command(p, "follows "+cmd+" with --reset", before, r, err)
			s.seen.add("folded in after a reset")
		}
		if ae := (*engine.AmbiguousError)(nil); errors.As(err, &ae) && undoes.MatchString(ae.Choices[0].Command) {
			return s.follow(p, ae.Choices)
		}
		if err != nil {
			s.errorf("%s was told to run %s, which fails: %v", p.name, cmd, err)
		}
		if slices.ContainsFunc(r.Summary, func(l string) bool { return strings.Contains(l, "nothing to fold in") }) {
			s.held = append(s.held, m[2])
			s.seen.add("folded what the carry had")
			return true
		}
		for _, path := range r.Repair.Conflicted {
			// Two people changed the same line. This one keeps both.
			path = filepath.Join(r.Repair.Worktree, path)
			b, err := os.ReadFile(path)
			if err != nil {
				s.t.Fatal(err)
			}
			if err := os.WriteFile(path, markers.ReplaceAll(b, nil), 0o644); err != nil {
				s.t.Fatal(err)
			}
			s.seen.add("folded in a conflict")
		}
		p.resolved[r.Repair.Carry] = true
		r, err = engine.Continue(p.dir, "", true)
		s.command(p, "continues", before, r, err)
		if err != nil {
			s.errorf("%s cannot continue after %s: %v", p.name, cmd, err)
		}
	case undoes.MatchString(cmd):
		r, err := engine.Drop(p.dir, "", undoes.FindStringSubmatch(cmd)[1], "", true, false)
		s.command(p, "follows "+cmd, before, r, err)
		if err != nil {
			s.errorf("%s was told to run %s, which fails: %v", p.name, cmd, err)
		}
	default:
		s.say("%s stops at %s", p.name, cmd)
		return false
	}
	return true
}
