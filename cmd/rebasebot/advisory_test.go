package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// advisor stands in for a repository's analyze and triage commands. Both
// log what they read and print a file the test writes, with @HEAD@ and
// @REGEN@ replaced by commits of the candidate, which a test cannot know
// before the sync.
type advisor struct {
	t   *testing.T
	dir string
}

func newAdvisor(t *testing.T) advisor {
	t.Helper()
	a := advisor{t: t, dir: t.TempDir()}
	a.reply()
	a.explain("Safe to ignore.")
	return a
}

func (a advisor) path(name string) string { return filepath.Join(a.dir, name) }

func (a advisor) write(name, text string) {
	a.t.Helper()
	if err := os.WriteFile(a.path(name), []byte(text), 0o644); err != nil {
		a.t.Fatal(err)
	}
}

// analyze is the policy line for an analyzer that prints reply's notes.
func (a advisor) analyze() string {
	return "analyze: 'echo ran >> " + a.path("analyze.runs") + "; cat > " + a.path("analyze.in") +
		"; sed -e s/@HEAD@/$(git rev-parse HEAD)/g -e s/@REGEN@/$(git rev-parse HEAD~1)/g " + a.path("reply") + "'"
}

// triage is the policy line for a triage command that keeps each group's
// request and prints explain's text.
func (a advisor) triage() string {
	return "triage: 'echo ran >> " + a.path("triage.runs") + "; cat > " + a.path("triage.$(wc -l < "+a.path("triage.runs")+").in") + "; cat " + a.path("text") + "'"
}

func (a advisor) policy(more ...string) string {
	return lines(append([]string{a.analyze(), a.triage()}, more...)...)
}

type note struct {
	Target   string `json:"target"`
	Check    string `json:"check"`
	Message  string `json:"message"`
	Evidence []loc  `json:"evidence"`
}

type loc struct {
	Commit  string `json:"commit"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line,omitempty"`
}

func (a advisor) reply(notes ...note) {
	a.t.Helper()
	for i := range notes {
		if notes[i].Evidence == nil {
			notes[i].Evidence = []loc{}
		}
	}
	if notes == nil {
		notes = []note{}
	}
	b, err := json.Marshal(map[string]any{"version": 1, "notes": notes})
	if err != nil {
		a.t.Fatal(err)
	}
	a.write("reply", string(b))
}

func (a advisor) explain(text string) { a.write("text", text) }

func (a advisor) runs() int    { return runCount(a.t, a.path("analyze.runs")) }
func (a advisor) triages() int { return runCount(a.t, a.path("triage.runs")) }

// request decodes the JSON object a command read.
func (a advisor) request(name string) map[string]any {
	a.t.Helper()
	b, err := os.ReadFile(a.path(name))
	if err != nil {
		a.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		a.t.Fatalf("%s: %v\n%s", name, err, b)
	}
	return m
}

// advisoryFork has two carries that replay cleanly. Upstream adds two
// lines at the top of app.txt, so every line below moves, and the second
// carry adds a line above the first one's edit.
func advisoryFork(t *testing.T, policy string) (r *repo, first, second string) {
	t.Helper()
	r = newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": policy, "app.txt": numbered(30, nil), "other.txt": lines("other")})
	r.git("branch", "upstream")
	first = r.commit("carry: slots", map[string]string{"app.txt": numbered(30, map[int]string{20: "fork slots"})})
	second = r.commit("carry: header", map[string]string{"app.txt": numbered(30, map[int]string{10: "line 10\nfork header", 20: "fork slots"})})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: layout", map[string]string{"app.txt": "new outline\nnew layout\n" + numbered(30, nil)})
	r.git("checkout", "-q", "main")
	return r, first, second
}

func analysisNotes(cs []report.Check) []report.Check { return checksNamed(cs, report.CheckAnalysis) }

// allNotes is every analyzer note in the report, wherever it is.
func allNotes(rep report.Report) []report.Check {
	out := analysisNotes(rep.FinalChecks)
	for _, res := range rep.Results {
		out = append(out, analysisNotes(res.Checks)...)
	}
	return out
}

// resolveWith opens a carry with a command, writes its file in the repair
// worktree and continues.
func resolveWith(t *testing.T, r *repo, open []string, path, text string) {
	t.Helper()
	rep, _ := r.json(open...)
	if rep.Focus == nil || rep.Focus.Worktree == "" {
		t.Fatalf("%v opened nothing: %+v", open, rep)
	}
	if err := os.WriteFile(filepath.Join(rep.Focus.Worktree, path), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := r.cli("continue"); res.code == 1 {
		t.Fatalf("continue: %s", res.stderr)
	}
}

// Two notes on a clean carry are shown under it everywhere and change
// nothing: the sync is ready, exits 0 and has no repair to open. The
// analyzer runs once, on the final head, with every input the contract
// names, and triage runs once for the one group that has findings.
func TestAnalyzeNotesAreAdvisory(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	a := newAdvisor(t)
	r, first, second := advisoryFork(t, a.policy())
	onto := r.git("rev-parse", "upstream")
	a.reply(
		note{first, "sibling-set", "Do the slots survive the new layout?", []loc{{onto, "app.txt", 2, 0}, {"@HEAD@", "app.txt", 23, 0}}},
		note{first, "reach", "A second look.", nil},
	)
	a.explain("The layout keeps both slots.\nCheck the outline by hand.\n")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Outcome != report.Ready || len(failing(rep)) != 0 || len(allNotes(rep)) != 2 || rep.OpenChecks() != 0 {
		t.Fatalf("exit %d %s %s: %+v", code, rep.Outcome, rep.Reason, allNotes(rep))
	}
	if rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryComplete || a.runs() != 1 || a.triages() != 1 {
		t.Fatalf("analysis %+v, ran %d, triage ran %d", rep.Analysis, a.runs(), a.triages())
	}
	assertEmptyDir(t, tmp)

	one, two := resultFor(t, rep, first), resultFor(t, rep, second)
	want := map[string]any{
		"version": 1.0, "strategy": "replay", "source_old": rep.Plan.SourceOld, "source_new": onto, "dest_tip": rep.Inputs.DestTip,
		"head": rep.Head, "final_tree": rep.FinalTree, "regen_commit": nil, "refresh_commit": nil,
		"carries": []any{
			map[string]any{"original_sha": first, "replayed_sha": one.ReplayedSHA},
			map[string]any{"original_sha": second, "replayed_sha": two.ReplayedSHA},
		},
	}
	if got := a.request("analyze.in"); !reflect.DeepEqual(got, want) {
		t.Fatalf("analyzer read\n%v\nwant\n%v", got, want)
	}

	notes := analysisNotes(one.Checks)
	if len(notes) != 2 || len(analysisNotes(two.Checks)) != 0 {
		t.Fatalf("first %+v second %+v", one.Checks, two.Checks)
	}
	n := notes[0]
	if n.Result != report.Note || n.Kind != "sibling-set" || n.Evidence != "Do the slots survive the new layout?" || !strings.HasPrefix(n.ID, "n") || n.ID == notes[1].ID || len(n.Cites) != 2 {
		t.Fatalf("note %+v", n)
	}
	// The cited upstream line came in this range, and the head line from
	// the original carry.
	up, fork := n.Cites[0], n.Cites[1]
	if want := []report.Span{{Line: 2, EndLine: 2, Origin: report.OriginUpstream, Commit: onto}}; !reflect.DeepEqual(up.Origins, want) || up.EndLine != 2 || up.Head == nil || up.Head.Line != 2 {
		t.Fatalf("upstream cite %+v", up)
	}
	if want := []report.Span{{Line: 23, EndLine: 23, Origin: report.OriginCarry, Commit: one.ReplayedSHA, Carries: []string{first}}}; !reflect.DeepEqual(fork.Origins, want) || fork.Commit != rep.Head {
		t.Fatalf("carry cite %+v", fork)
	}

	tri := rep.TriageOf(first)
	if tri == nil || len(rep.Triage) != 1 || tri.Status != report.AdvisoryComplete || tri.Text != "The layout keeps both slots.\nCheck the outline by hand." {
		t.Fatalf("triage %+v", rep.Triage)
	}
	asked := a.request("triage.1.in")
	if fs, _ := asked["findings"].([]any); asked["group"] != first || asked["subject"] != "carry: slots" || asked["version"] != 1.0 || len(fs) != 2 ||
		fs[0].(map[string]any)["message"] != "Do the slots survive the new layout?" || fs[0].(map[string]any)["id"] != n.ID {
		t.Fatalf("triage read %+v", asked)
	}

	for _, cmd := range [][]string{{"report"}, {"show", first}} {
		out := r.cli(cmd...).stdout
		for _, w := range []string{"Do the slots survive the new layout?", "A second look.", "The layout keeps both slots.", "Check the outline by hand."} {
			if !strings.Contains(out, w) {
				t.Errorf("%v does not show %q:\n%s", cmd, w, out)
			}
		}
	}
	show := r.cli("show", first).stdout
	for _, w := range []string{"app.txt:2 at " + onto[:7], "upstream in this range", "from carry " + first[:7]} {
		if !strings.Contains(show, w) {
			t.Errorf("show has no %q:\n%s", w, show)
		}
	}
	if out := r.cli("show", second).stdout; strings.Contains(out, "sibling-set") {
		t.Errorf("show names another carry's note:\n%s", out)
	}
	text := r.cli("report").stdout
	if !strings.Contains(text, "2 optional review notes") || strings.Index(text, "rebasebot publish --to") > strings.Index(text, "Do the slots survive") {
		t.Errorf("the next action does not come before the notes:\n%s", text)
	}
	if c, code := r.compactJSON("report"); code != 0 || c.ReviewNotes != 2 || c.Analysis == nil || c.Analysis.Status != report.AdvisoryComplete || c.OpenChecks != 0 {
		t.Errorf("compact report %+v", c)
	}

	// A note opens no repair and cannot be accepted. Reading it runs
	// nothing.
	if next, _ := r.json("next"); next.Repair != nil || next.Focus != nil {
		t.Fatalf("next opened a repair for a note: %+v %+v", next.Repair, next.Focus)
	}
	if res := r.cli("accept", "--flag", n.ID, "--reason", "fine"); res.code == 0 || !strings.Contains(res.stderr, "note") {
		t.Fatalf("accept took a note: %d %s", res.code, res.stderr)
	}
	if a.runs() != 1 || a.triages() != 1 {
		t.Fatalf("inspection ran analyze %d and triage %d times", a.runs(), a.triages())
	}
}

// next on a carry with both a flag and a note shows the two apart, with
// the cited ranges in its JSON, and the notes stay out of the queue.
func TestNextShowsNotesBesideWork(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, first, second := advisoryFork(t, a.policy("verify: ['exit 1']"))
	a.reply(note{second, "reach", "Is the header still used?", []loc{{"@HEAD@", "app.txt", 13, 0}}})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 3 || rep.Outcome != report.VerificationFailed || a.runs() != 1 || len(analysisNotes(resultFor(t, rep, second).Checks)) != 1 {
		t.Fatalf("a failing verify command stopped the analysis: exit %d %s %+v ran %d", code, rep.Outcome, rep.Analysis, a.runs())
	}
	if len(analysisNotes(resultFor(t, rep, first).Checks)) != 0 {
		t.Fatalf("note on the wrong carry")
	}
	// The failure is on the final tree, and triage explains that group
	// apart from the carry's.
	if rep.TriageOf(report.GroupFinal) == nil || rep.TriageOf(second) == nil || a.triages() != 2 {
		t.Fatalf("triage %+v after %d calls", rep.Triage, a.triages())
	}
	next, _ := r.json("next", second)
	if next.Focus == nil || len(analysisNotes(next.Focus.Checks)) != 1 || len(analysisNotes(next.Focus.Checks)[0].Cites) != 1 || next.Focus.Triage == nil {
		t.Fatalf("next --json: %+v", next.Focus)
	}
	if out := r.cli("show", second).stdout; !strings.Contains(out, "Advisory notes on "+second[:7]) || !strings.Contains(out, "Is the header still used?") {
		t.Fatalf("show:\n%s", out)
	}
}

// Under strategy: merge the one target is the merge, the request says
// which commit stands for it, and a downstream line names the commit
// that wrote it.
func TestAnalyzeUnderMergeStrategy(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, dest, onto, _ := mergeFork(t, a.policy("regenerate: {run: 'cat app.txt > gen.txt', outputs: [gen.txt]}"),
		map[string]string{"app.txt": numbered(30, nil), "gen.txt": lines("old")},
		map[string]string{"app.txt": numbered(30, map[int]string{20: "fork slots"})},
		map[string]string{"app.txt": "new outline\n" + numbered(30, nil)})
	a.reply(note{"merge", "sibling-set", "Do the slots survive?", []loc{
		{"@HEAD@", "app.txt", 1, 0}, {"@HEAD@", "app.txt", 20, 21}, {dest, "app.txt", 20, 0}, {"@HEAD@", "gen.txt", 3, 0}}})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := mergeResult(t, r, rep, dest, onto)
	notes := analysisNotes(res.Checks)
	if code != 0 || rep.Outcome != report.Ready || len(notes) != 1 || len(notes[0].Cites) != 4 {
		t.Fatalf("exit %d %s analysis %+v notes %+v", code, rep.Outcome, rep.Analysis, notes)
	}
	req := a.request("analyze.in")
	if want := []any{map[string]any{"original_sha": dest, "replayed_sha": rep.SyncMerge}}; req["strategy"] != "merge" || !reflect.DeepEqual(req["carries"], want) || req["regen_commit"] != rep.RegenCommit {
		t.Fatalf("request %v", req)
	}
	base := r.git("merge-base", dest, onto)
	fork := report.Span{Line: 21, EndLine: 21, Origin: report.OriginCarry, Commit: dest, Carries: []string{dest}}
	for i, want := range [][]report.Span{
		{{Line: 1, EndLine: 1, Origin: report.OriginUpstream, Commit: onto}},
		{{Line: 20, EndLine: 20, Origin: report.OriginHistory, Commit: base}, fork},
		{{Line: 20, EndLine: 20, Origin: report.OriginCarry, Commit: dest, Carries: []string{dest}}},
		{{Line: 3, EndLine: 3, Origin: report.OriginRegenerate, Commit: rep.RegenCommit}},
	} {
		if got := notes[0].Cites[i].Origins; !reflect.DeepEqual(got, want) {
			t.Errorf("cite %d origins %+v, want %+v", i, got, want)
		}
	}
	// The destination's line 20 is line 21 of the merged file.
	if h := notes[0].Cites[2].Head; h == nil || h.Line != 21 || h.EndLine != 21 {
		t.Errorf("destination line maps to %+v", h)
	}
	if tri := rep.TriageOf(report.GroupMerge); tri == nil || a.request("triage.1.in")["group"] != "merge" {
		t.Errorf("triage %+v", rep.Triage)
	}
	if out := r.cli("show", dest).stdout; !strings.Contains(out, "Do the slots survive?") {
		t.Errorf("show:\n%s", out)
	}
}

// Each cited line names its origin at the commit it is cited in, and the
// place it has in the head after later carries and preparation move it.
func TestProvenanceFollowsMovedLines(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	policy := a.policy(
		"regenerate: {run: '(echo generated; cat app.txt) > gen.txt', outputs: [gen.txt]}",
		"refresh: {run: 'echo refreshed >> pins.txt', outputs: [pins.txt]}")
	r := newRepo(t)
	base := r.commit("base", map[string]string{".rebasebot.yaml": policy, "app.txt": numbered(30, nil), "gen.txt": lines("old"), "pins.txt": lines("pin")})
	r.git("branch", "upstream")
	first := r.commit("carry: slots", map[string]string{"app.txt": numbered(30, map[int]string{20: "fork slots", 25: "fork gone"})})
	second := r.commit("carry: header", map[string]string{"app.txt": numbered(30, map[int]string{10: "line 10\nfork header", 20: "fork slots"})})
	r.git("checkout", "-q", "upstream")
	up := r.commit("upstream: layout", map[string]string{"app.txt": "new outline\n" + numbered(30, nil)})
	r.git("checkout", "-q", "main")
	// First without notes, to learn the replayed commits the pinned dates
	// make again in the next sync.
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	one, two := resultFor(t, rep, first).ReplayedSHA, resultFor(t, rep, second).ReplayedSHA
	if one == "" || two == "" || rep.RegenCommit == "" || rep.RefreshCommit == "" {
		t.Fatalf("sync %s %s: %+v", rep.Outcome, rep.Reason, rep.Results)
	}
	os.RemoveAll(rep.Session.Dir)
	r.git("update-ref", "-d", rep.Session.Ref)

	carry := func(sha, original string, line int) []report.Span {
		return []report.Span{{Line: line, EndLine: line, Origin: report.OriginCarry, Commit: sha, Carries: []string{original}}}
	}
	cases := []struct {
		at      loc
		origins []report.Span
		head    int
	}{
		// The first carry's line at its own replayed commit moves down
		// when the second carry adds one above it.
		{loc{one, "app.txt", 21, 0}, carry(one, first, 21), 22},
		// The same line on the original branch.
		{loc{first, "app.txt", 20, 0}, carry(first, first, 20), 22},
		{loc{two, "app.txt", 12, 0}, carry(two, second, 12), 12},
		// A line the second carry changed back is nowhere in the head.
		{loc{one, "app.txt", 26, 0}, carry(one, first, 26), 0},
		{loc{up, "app.txt", 1, 0}, []report.Span{{Line: 1, EndLine: 1, Origin: report.OriginUpstream, Commit: up}}, 1},
		{loc{up, "app.txt", 15, 0}, []report.Span{{Line: 15, EndLine: 15, Origin: report.OriginHistory, Commit: base}}, 16},
		{loc{base, "app.txt", 30, 0}, []report.Span{{Line: 30, EndLine: 30, Origin: report.OriginHistory, Commit: base}}, 32},
		{loc{rep.SyncMerge, "app.txt", 1, 0}, []report.Span{{Line: 1, EndLine: 1, Origin: report.OriginUpstream, Commit: up}}, 1},
		{loc{"@HEAD@", "gen.txt", 1, 0}, []report.Span{{Line: 1, EndLine: 1, Origin: report.OriginRegenerate, Commit: rep.RegenCommit}}, 1},
		{loc{"@REGEN@", "gen.txt", 1, 0}, []report.Span{{Line: 1, EndLine: 1, Origin: report.OriginRegenerate, Commit: rep.RegenCommit}}, 1},
		{loc{"@HEAD@", "pins.txt", 1, 2}, []report.Span{{Line: 1, EndLine: 1, Origin: report.OriginHistory, Commit: base}, {Line: 2, EndLine: 2, Origin: report.OriginRefresh, Commit: rep.RefreshCommit}}, 1},
		// A range the second carry split has no single place.
		{loc{up, "app.txt", 11, 12}, []report.Span{{Line: 11, EndLine: 12, Origin: report.OriginHistory, Commit: base}}, 0},
	}
	var cites []loc
	for _, c := range cases {
		cites = append(cites, c.at)
	}
	a.reply(note{first, "where", "one", cites[:6]}, note{second, "where", "two", cites[6:]})
	rep, _ = r.json("sync", "--onto", "upstream", "--no-publish")
	if rep.Analysis.Status != report.AdvisoryComplete {
		t.Fatalf("analysis %+v", rep.Analysis)
	}
	var got []report.Cite
	for _, n := range allNotes(rep) {
		got = append(got, n.Cites...)
	}
	if len(got) != len(cases) {
		t.Fatalf("%d cites, want %d", len(got), len(cases))
	}
	for i, c := range cases {
		if !reflect.DeepEqual(got[i].Origins, c.origins) {
			t.Errorf("%v origins %+v, want %+v", c.at, got[i].Origins, c.origins)
		}
		h := got[i].Head
		if c.head == 0 && h != nil || c.head != 0 && (h == nil || h.Line != c.head || h.Path != c.at.Path) {
			t.Errorf("%v is at %+v in the head, want line %d", c.at, h, c.head)
			continue
		}
		if h == nil {
			continue
		}
		// The lines are byte for byte the cited ones.
		cited := strings.Split(r.git("show", got[i].Commit+":"+got[i].Path), "\n")[got[i].Line-1 : got[i].EndLine]
		if there := strings.Split(r.git("show", rep.Head+":"+h.Path), "\n")[h.Line-1 : h.EndLine]; !slices.Equal(cited, there) {
			t.Errorf("%v reads %q, but the head has %q", c.at, cited, there)
		}
	}
}

// A response is used whole or not at all. Whatever an analyzer does
// wrong, the sync stays ready with no notes, and the report says why.
func TestMisbehavingAnalyzerIsDiscarded(t *testing.T) {
	t.Parallel()
	good := func(sha string) string {
		return `{"target":"` + sha + `","check":"ok","message":"a valid note","evidence":[]}`
	}
	at := func(sha, evidence string) string {
		return `{"version":1,"notes":[` + good(sha) + `,{"target":"` + sha + `","check":"ok","message":"m","evidence":[` + evidence + `]}]}`
	}
	with := func(sha, n string) string { return `{"version":1,"notes":[` + good(sha) + `,` + n + `]}` }
	type fork struct {
		r                                 *repo
		first, second, dropped, onto, tag string
	}
	cases := []struct {
		name string
		// command replaces the analyzer; otherwise it prints reply.
		command string
		reply   func(f fork) string
		env     [2]string
		want    string
	}{
		{name: "exits nonzero after a valid response", command: `printf '{"version":1,"notes":[]}'; echo no go toolchain >&2; exit 7`, want: "exited 7"},
		{name: "runs past the limit", command: "sleep 60", env: [2]string{"REBASEBOT_VERIFY_TIMEOUT", "1s"}, want: "ran past the 1s limit"},
		{name: "is killed", command: "kill -9 $$", want: "stopped by"},
		{name: "does not exist", command: "./hack/no-such-analyzer", want: "exited 127"},
		{name: "prints too much", command: `printf '{"version":1,"notes":[],"x":"'; head -c 3000000 /dev/zero | tr '\0' a; printf '"}'`, want: "more than"},
		{name: "never stops printing", command: "yes", want: "more than"},
		{name: "fails and leaves a process holding its output", command: `printf '{"version":1,"notes":[]}'; setsid sleep 60 & exit 3`, want: "exited 3"},
		{name: "leaves a process holding its output", command: `printf '{"version":1,"notes":[]}'; setsid sleep 30 & exit 0`, want: "kept its stdout"},
		{name: "prints nothing", command: "true", want: "not one JSON object"},
		{name: "prints text", reply: func(fork) string { return "no problems found" }, want: "not one JSON object"},
		{name: "prints a second value", reply: func(fork) string { return `{"version":1,"notes":[]} {}` }, want: "not one JSON object"},
		{name: "prints an array", reply: func(fork) string { return `[]` }, want: "not one JSON object"},
		{name: "adds a field", reply: func(fork) string { return `{"version":1,"notes":[],"outcome":"ready"}` }, want: "not one JSON object"},
		{name: "asks for a level", reply: func(f fork) string {
			return with(f.first, `{"target":"`+f.first+`","check":"ok","message":"m","evidence":[],"result":"fail"}`)
		}, want: "not one JSON object"},
		{name: "uses another version", reply: func(fork) string { return `{"version":2,"notes":[]}` }, want: "version 2"},
		{name: "omits the version", reply: func(fork) string { return `{"notes":[]}` }, want: "version"},
		{name: "omits the notes", reply: func(fork) string { return `{"version":1}` }, want: "notes"},
		{name: "names an unknown carry", reply: func(f fork) string { return with(f.first, good(strings.Repeat("0", 40))) }, want: "note 2 names target"},
		{name: "names a dropped carry", reply: func(f fork) string { return with(f.first, good(f.dropped)) }, want: "note 2 names target"},
		{name: "names a short carry", reply: func(f fork) string { return with(f.first, good(f.first[:12])) }, want: "note 2 names target"},
		{name: "names the merge of a replay", reply: func(f fork) string { return with(f.first, good("merge")) }, want: "note 2 names target"},
		{name: "names a core check", reply: func(f fork) string {
			return with(f.first, `{"target":"`+f.first+`","check":"no new\nmarkers","message":"m","evidence":[]}`)
		}, want: "check name"},
		{name: "has an empty message", reply: func(f fork) string {
			return with(f.first, `{"target":"`+f.first+`","check":"ok","message":" \u200b\n","evidence":[]}`)
		}, want: "message"},
		{name: "has a huge message", reply: func(f fork) string {
			return with(f.first, `{"target":"`+f.first+`","check":"ok","message":"`+strings.Repeat("m", 5000)+`","evidence":[]}`)
		}, want: "message"},
		{name: "has too many notes", reply: func(f fork) string {
			return `{"version":1,"notes":[` + strings.TrimSuffix(strings.Repeat(good(f.first)+",", 101), ",") + `]}`
		}, want: "101 notes"},
		{name: "cites too much", reply: func(f fork) string {
			one := `{"commit":"` + f.onto + `","path":"app.txt","line":1}`
			return at(f.first, strings.TrimSuffix(strings.Repeat(one+",", 11), ","))
		}, want: "11 locations"},
		{name: "cites a commit outside the sync", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.r.git("rev-parse", "elsewhere")+`","path":"app.txt","line":1}`)
		}, want: "is not a commit of this candidate"},
		{name: "cites a commit nobody has", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+strings.Repeat("ab", 20)+`","path":"app.txt","line":1}`)
		}, want: "is not a commit of this candidate"},
		{name: "cites a tree", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.r.git("rev-parse", "upstream^{tree}")+`","path":"app.txt","line":1}`)
		}, want: "is not a commit of this candidate"},
		{name: "cites a tag", reply: func(f fork) string { return at(f.first, `{"commit":"`+f.tag+`","path":"app.txt","line":1}`) }, want: "is not a commit of this candidate"},
		{name: "cites a revision", reply: func(f fork) string { return at(f.first, `{"commit":"HEAD","path":"app.txt","line":1}`) }, want: "is not a commit of this candidate"},
		{name: "cites an option", reply: func(f fork) string { return at(f.first, `{"commit":"--all","path":"app.txt","line":1}`) }, want: "is not a commit of this candidate"},
		{name: "cites a missing file", reply: func(f fork) string { return at(f.first, `{"commit":"`+f.onto+`","path":"gone.txt","line":1}`) }, want: "no file gone.txt"},
		{name: "cites a file above the repository", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"../app.txt","line":1}`)
		}, want: "no file"},
		{name: "cites an absolute path", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"/etc/passwd","line":1}`)
		}, want: "no file"},
		{name: "cites a directory", reply: func(f fork) string { return at(f.first, `{"commit":"`+f.onto+`","path":"docs","line":1}`) }, want: "no file docs"},
		{name: "cites a binary file", reply: func(f fork) string { return at(f.first, `{"commit":"`+f.onto+`","path":"logo.bin","line":1}`) }, want: "binary"},
		{name: "cites line zero", reply: func(f fork) string { return at(f.first, `{"commit":"`+f.onto+`","path":"app.txt","line":0}`) }, want: "line 0"},
		{name: "cites a negative line", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"app.txt","line":-3}`)
		}, want: "line -3"},
		{name: "cites past the end", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"app.txt","line":32,"end_line":33}`)
		}, want: "32 lines"},
		{name: "cites a range backwards", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"app.txt","line":5,"end_line":4}`)
		}, want: "ends before it starts"},
		{name: "cites too long a range", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"app.txt","line":1,"end_line":101}`)
		}, want: "101 lines"},
		{name: "cites a symlink", reply: func(f fork) string { return at(f.first, `{"commit":"`+f.onto+`","path":"link","line":1}`) }, want: "no file link"},
		{name: "cites a fraction", reply: func(f fork) string {
			return at(f.first, `{"commit":"`+f.onto+`","path":"app.txt","line":1.5}`)
		}, want: "not one JSON object"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tmp := isolate(t)
			a := newAdvisor(t)
			policy := lines(a.analyze(), a.triage(), "classify:", "  - {subject: '^drop:', as: drop}")
			if c.command != "" {
				policy = lines("analyze: '"+strings.ReplaceAll(c.command, "'", "''")+"'", a.triage(), "classify:", "  - {subject: '^drop:', as: drop}")
			}
			r := newRepo(t)
			if err := os.Symlink("app.txt", filepath.Join(r.dir, "link")); err != nil {
				t.Fatal(err)
			}
			r.commit("base", map[string]string{".rebasebot.yaml": policy, "app.txt": numbered(30, nil), "docs/a": lines("a"), "logo.bin": "a\x00b\n"})
			r.git("branch", "upstream")
			r.git("branch", "elsewhere")
			f := fork{r: r}
			f.first = r.commit("carry: slots", map[string]string{"app.txt": numbered(30, map[int]string{20: "fork slots"})})
			f.dropped = r.commit("drop: tooling", map[string]string{"tool.txt": lines("tool")})
			r.git("checkout", "-q", "elsewhere")
			r.commit("elsewhere", map[string]string{"app.txt": lines("elsewhere")})
			r.git("checkout", "-q", "upstream")
			f.onto = r.commit("upstream: layout", map[string]string{"app.txt": "new outline\nnew layout\n" + numbered(30, nil)})
			r.git("tag", "-a", "-m", "tag", "v1")
			f.tag = r.git("rev-parse", "v1")
			r.git("checkout", "-q", "main")
			if c.reply != nil {
				a.write("reply", c.reply(f))
			}
			if c.env[0] != "" {
				setenv(t, c.env[0], c.env[1])
			}

			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			if code != 0 || rep.Outcome != report.Ready || len(failing(rep)) != 0 {
				t.Fatalf("exit %d %s %s %+v", code, rep.Outcome, rep.Reason, failing(rep))
			}
			if len(allNotes(rep)) != 0 || rep.ReviewNotes() != 0 || a.triages() != 0 {
				t.Fatalf("notes %+v, triage ran %d", allNotes(rep), a.triages())
			}
			if rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryUnavailable || !strings.Contains(rep.Analysis.Reason, c.want) {
				t.Fatalf("analysis %+v, want a reason with %q", rep.Analysis, c.want)
			}
			if out := r.cli("report").stdout; !strings.Contains(out, "Analysis unavailable: ") || !strings.Contains(out, "Outcome: ready.") {
				t.Fatalf("report:\n%s", out)
			}
			assertEmptyDir(t, tmp)
		})
	}
}

// The analyzer gets what verify commands get: a fresh checkout of the
// final head that is thrown away, the pinned commits and no credentials.
// The destination governs it, so a candidate that changes its script is
// not analyzed with either version.
func TestAnalyzeIsIsolatedAndPinned(t *testing.T) {
	t.Parallel()
	tmp := isolate(t)
	setenv(t, "GITHUB_TOKEN", "hunter2")
	log := filepath.Join(t.TempDir(), "env")
	policy := lines("analyze: 'env > " + log + "; pwd >> " + log + "; git rev-parse HEAD >> " + log + "; echo gone > app.txt; git update-ref -d HEAD; echo \"{\\\"version\\\":1,\\\"notes\\\":[]}\"'")
	r, _, _ := advisoryFork(t, policy)
	before := r.git("for-each-ref")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryComplete {
		t.Fatalf("exit %d analysis %+v", code, rep.Analysis)
	}
	b, _ := os.ReadFile(log)
	got := string(b)
	for _, w := range []string{"REBASEBOT_ONTO=" + rep.Inputs.Onto, "REBASEBOT_DEST=" + rep.Inputs.DestTip, "REBASEBOT_BASE=" + rep.Plan.SourceOld, "\n" + rep.Head + "\n", tmp} {
		if !strings.Contains(got, w) {
			t.Errorf("no %q in\n%s", w, got)
		}
	}
	if strings.Contains(got, "hunter2") || strings.Contains(got, r.dir) {
		t.Errorf("the analyzer sees the caller:\n%s", got)
	}
	if after := strings.ReplaceAll(r.git("for-each-ref"), rep.Head+" commit\t"+rep.Session.Ref, ""); strings.TrimSpace(after) != strings.TrimSpace(before) {
		t.Errorf("refs changed:\n%s\nwant\n%s", after, before)
	}
	assertEmptyDir(t, tmp)

	for _, name := range []string{"analyze", "triage"} {
		t.Run(name+" script changed by a carry", func(t *testing.T) {
			ran := filepath.Join(t.TempDir(), "ran")
			script := "echo ran >> " + ran + "\ncat >/dev/null\necho '{\"version\":1,\"notes\":[]}'\n"
			r := newRepo(t)
			r.commit("base", map[string]string{".rebasebot.yaml": lines(name + ": sh hack/advise"), "hack/advise": script, "app.txt": numbered(9, nil)})
			r.git("branch", "upstream")
			r.commit("carry", map[string]string{"app.txt": numbered(9, map[int]string{5: "fork"})})
			r.git("checkout", "-q", "upstream")
			r.commit("upstream: rewrite the script", map[string]string{"hack/advise": script + "# changed\n", "app.txt": numbered(9, map[int]string{5: "upstream"})})
			r.git("checkout", "-q", "main")
			r.json("sync", "--onto", "upstream", "--no-publish")
			if name == "analyze" {
				// The conflict comes first; settle it so the candidate is complete.
				resolveWith(t, r, []string{"next"}, "app.txt", numbered(9, map[int]string{5: "both"}))
			} else {
				resolveWith(t, r, []string{"next"}, "app.txt", numbered(9, map[int]string{5: "fork"}))
			}
			rep, _ := r.json("report")
			reason := ""
			if name == "analyze" && rep.Analysis != nil {
				reason = rep.Analysis.Reason
			} else if len(rep.Triage) > 0 {
				reason = rep.Triage[0].Reason
			}
			if exists(ran) || !strings.Contains(reason, "the candidate changes hack/advise") {
				t.Fatalf("ran %v, analysis %+v triage %+v checks %+v", exists(ran), rep.Analysis, rep.Triage, failing(rep))
			}
		})
	}
}

// analyze waits while a conflict is open, runs once the candidate is
// complete, runs again when it changes, and is not repeated by verify or
// by an accepted flag. Notes about an earlier candidate do not survive.
func TestAnalyzeFollowsTheCandidate(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, first := prepFork(t, a.policy(), map[string]string{"app.txt": numbered(9, nil)},
		map[string]string{"app.txt": numbered(9, map[int]string{5: "fork"})}, map[string]string{"app.txt": numbered(9, map[int]string{5: "upstream"})})
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if rep.Outcome != report.NeedsResolver || a.runs() != 0 || a.triages() != 0 || rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryDeferred || !strings.Contains(rep.Analysis.Reason, "unresolved") {
		t.Fatalf("%s analysis %+v ran %d triage %d", rep.Outcome, rep.Analysis, a.runs(), a.triages())
	}
	if out := r.cli("report").stdout; !strings.Contains(out, "Analysis deferred: ") {
		t.Fatalf("report:\n%s", out)
	}

	a.reply(note{first, "ok", "about the first resolution", nil})
	resolveWith(t, r, []string{"next"}, "app.txt", numbered(9, map[int]string{5: "both"}))
	rep, _ = r.json("report")
	flags := failing(rep)
	if a.runs() != 1 || len(allNotes(rep)) != 1 || len(flags) == 0 {
		t.Fatalf("ran %d notes %+v flags %+v", a.runs(), allNotes(rep), flags)
	}
	id, triaged := allNotes(rep)[0].ID, a.triages()

	if rep, _ = r.json("verify"); a.runs() != 1 || a.triages() != triaged || len(allNotes(rep)) != 1 || allNotes(rep)[0].ID != id || rep.TriageOf(first) == nil {
		t.Fatalf("verify ran analyze %d and triage %d times: %+v", a.runs(), a.triages(), allNotes(rep))
	}
	var args []string
	for _, f := range flags {
		args = append(args, "--flag", f.ID)
	}
	if rep, _ = r.json(append([]string{"accept", "--reason", "meant"}, args...)...); rep.Outcome != report.Ready || a.runs() != 1 || a.triages() != triaged || len(allNotes(rep)) != 1 {
		t.Fatalf("accept: %s ran analyze %d and triage %d times", rep.Outcome, a.runs(), a.triages())
	}

	// A new resolution is a new candidate.
	a.reply(note{first, "ok", "about the second resolution", nil})
	resolveWith(t, r, []string{"edit", first}, "app.txt", numbered(9, map[int]string{5: "both again"}))
	rep, _ = r.json("report")
	if n := allNotes(rep); a.runs() != 2 || len(n) != 1 || n[0].Evidence != "about the second resolution" {
		t.Fatalf("ran %d notes %+v", a.runs(), n)
	}

	// An unavailable analysis is tried again, and a finding it had is not
	// kept from the run before.
	a.write("reply", "broken")
	resolveWith(t, r, []string{"edit", first}, "app.txt", numbered(9, map[int]string{5: "third"}))
	if rep, _ = r.json("report"); rep.Analysis.Status != report.AdvisoryUnavailable || len(allNotes(rep)) != 0 {
		t.Fatalf("analysis %+v notes %+v", rep.Analysis, allNotes(rep))
	}
	a.reply(note{first, "ok", "back", nil})
	if rep, _ = r.json("verify"); rep.Analysis.Status != report.AdvisoryComplete || len(allNotes(rep)) != 1 || a.runs() != 4 {
		t.Fatalf("analysis %+v ran %d", rep.Analysis, a.runs())
	}
}

// A changed command or a moved upstream is a new question, so the same
// carry is analyzed again.
func TestAnalyzeRunsAgainForNewInputs(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r, first, _ := advisoryFork(t, a.policy())
	a.reply(note{first, "ok", "old", nil})
	r.json("sync", "--onto", "upstream", "--no-publish")
	if r.json("sync", "--onto", "upstream", "--no-publish"); a.runs() != 1 {
		t.Fatalf("the same sync ran analyze %d times", a.runs())
	}
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: more", map[string]string{"other.txt": lines("other", "more")})
	r.git("checkout", "-q", "main")
	a.reply(note{first, "ok", "new", nil})
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if n := allNotes(rep); a.runs() != 2 || len(n) != 1 || n[0].Evidence != "new" {
		t.Fatalf("ran %d notes %+v", a.runs(), n)
	}
	r.commit("carry: policy", map[string]string{".rebasebot.yaml": a.policy("verify: ['true']")})
	if r.json("sync", "--onto", "upstream", "--no-publish"); a.runs() != 3 {
		t.Fatalf("a changed policy ran analyze %d times", a.runs())
	}
}

// Commands that only look at history, or that replay without checking,
// run neither command.
func TestAdvisoryCommandsNeverRunFromHistory(t *testing.T) {
	t.Parallel()
	isolate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	policy := lines("analyze: 'touch "+marker+"'", "triage: 'touch "+marker+"'")
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": numbered(10, nil), "fork.txt": lines("base")})
	r.git("branch", "upstream")
	carry := map[string]string{".rebasebot.yaml": policy, "up.txt": numbered(10, map[int]string{2: "fork"})}
	r.commit("carry: policy", carry)
	r.git("checkout", "-q", "upstream")
	u1 := r.commit("upstream u1", map[string]string{"up.txt": numbered(10, map[int]string{8: "u1"})})
	r.git("checkout", "-q", "main")
	prev := r.syncMerge("main", u1)
	r.git("checkout", "-q", "-b", "sync1", prev)
	r.commit("carry: policy", map[string]string{".rebasebot.yaml": policy, "up.txt": numbered(10, map[int]string{2: "fork", 8: "u1"})})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync1", "Merge pull request #1 from bot/sync1")
	for _, args := range [][]string{{"audit", "--sync", prev}, {"replay", "--sync", prev}} {
		rep, _ := r.json(args...)
		if exists(marker) || len(allNotes(rep)) != 0 || len(rep.Triage) != 0 {
			t.Fatalf("%v ran an advisory command: %+v", args, rep.Analysis)
		}
		if args[0] != "replay" {
			continue
		}
		if rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryDisabled {
			t.Fatalf("%v: %+v", args, rep.Analysis)
		}
		if v, _ := r.json("verify", "--state-dir", rep.Session.Dir); exists(marker) || v.Analysis.Status != report.AdvisoryDisabled {
			t.Fatalf("verify ran an advisory command of a past sync: %+v", v.Analysis)
		}
	}

	t.Run("replay --onto", func(t *testing.T) {
		a := newAdvisor(t)
		r, first, _ := advisoryFork(t, a.policy())
		a.reply(note{first, "ok", "later", nil})
		rep, _ := r.json("replay", "--onto", "upstream")
		if a.runs() != 0 || rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryDeferred {
			t.Fatalf("ran %d: %+v", a.runs(), rep.Analysis)
		}
		if rep, _ = r.json("verify"); a.runs() != 1 || len(allNotes(rep)) != 1 {
			t.Fatalf("verify ran %d: %+v", a.runs(), rep.Analysis)
		}
	})
	t.Run("replay --stop-at", func(t *testing.T) {
		a := newAdvisor(t)
		r, _, _ := advisoryFork(t, a.policy())
		rep, _ := r.json("replay", "--onto", "upstream", "--stop-at", "all")
		if rep, _ = r.json("verify"); a.runs() != 0 || rep.Analysis.Status != report.AdvisoryDeferred {
			t.Fatalf("ran %d: %+v", a.runs(), rep.Analysis)
		}
	})
}

// With nothing to replay there is no carry a note could be about.
func TestAnalyzeIsDisabledWithoutCarries(t *testing.T) {
	t.Parallel()
	isolate(t)
	a := newAdvisor(t)
	r := upToDateFork(t, a.policy("refresh: {run: 'date +%s%N > pins.txt', outputs: [pins.txt]}"))
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 0 || a.runs() != 0 || a.triages() != 0 || rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryDisabled || rep.Analysis.Reason == "" {
		t.Fatalf("exit %d %s ran %d: %+v", code, rep.Outcome, a.runs(), rep.Analysis)
	}
}

// triage is asked once per group that has findings, never about an empty
// one or its own answers, and when it fails the findings stay.
func TestTriagePerGroup(t *testing.T) {
	t.Parallel()
	t.Run("no findings", func(t *testing.T) {
		t.Parallel()
		isolate(t)
		a := newAdvisor(t)
		r, _, _ := advisoryFork(t, a.policy())
		rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
		if a.runs() != 1 || a.triages() != 0 || len(rep.Triage) != 0 {
			t.Fatalf("analyze %d triage %d: %+v", a.runs(), a.triages(), rep.Triage)
		}
		if out := r.cli("report").stdout; strings.Contains(out, "optional review note") || strings.Contains(out, "Analysis") {
			t.Fatalf("report mentions an analysis with no notes:\n%s", out)
		}
	})
	t.Run("one call per group", func(t *testing.T) {
		t.Parallel()
		isolate(t)
		a := newAdvisor(t)
		r, first, second := advisoryFork(t, a.policy())
		a.reply(note{second, "ok", "b1", nil}, note{first, "ok", "a1", nil}, note{second, "ok", "b2", nil})
		// Even an answer that looks like an analysis is text.
		a.explain(`{"version":1,"notes":[{"target":"` + first + `","check":"ok","message":"more","evidence":[]}]}`)
		rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
		if a.runs() != 1 || a.triages() != 2 || len(rep.Triage) != 2 || len(allNotes(rep)) != 3 {
			t.Fatalf("analyze %d triage %d: %+v", a.runs(), a.triages(), rep.Triage)
		}
		one, two := a.request("triage.1.in"), a.request("triage.2.in")
		if one["group"] != first || len(one["findings"].([]any)) != 1 || two["group"] != second || len(two["findings"].([]any)) != 2 {
			t.Fatalf("asked %v then %v", one, two)
		}
	})
	t.Run("nothing to add", func(t *testing.T) {
		t.Parallel()
		isolate(t)
		a := newAdvisor(t)
		r, first, _ := advisoryFork(t, a.policy())
		a.reply(note{first, "ok", "a note", nil})
		a.explain(" \n")
		rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
		if tri := rep.TriageOf(first); tri == nil || tri.Status != report.AdvisoryComplete || tri.Text != "" {
			t.Fatalf("triage %+v", rep.Triage)
		}
		if out := r.cli("show", first).stdout; strings.Contains(out, "Triage") {
			t.Fatalf("show:\n%s", out)
		}
	})
	for name, c := range map[string]struct{ command, want string }{
		"fails":           {"cat > /dev/null; echo looks fine; exit 4", "exited 4"},
		"is slow":         {"echo looks fine; sleep 60", "ran past the"},
		"prints too much": {"yes looks fine", "more than"},
		"reads nothing":   {"exit 5", "exited 5"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			isolate(t)
			if name == "is slow" {
				setenv(t, "REBASEBOT_VERIFY_TIMEOUT", "2s")
			}
			a := newAdvisor(t)
			r, first, _ := advisoryFork(t, lines(a.analyze(), "triage: '"+c.command+"'"))
			a.reply(note{first, "ok", "still visible", nil})
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			tri := rep.TriageOf(first)
			if code != 0 || rep.Outcome != report.Ready || len(allNotes(rep)) != 1 || tri == nil || tri.Status != report.AdvisoryUnavailable || tri.Text != "" || !strings.Contains(tri.Reason, c.want) {
				t.Fatalf("exit %d %s triage %+v", code, rep.Outcome, rep.Triage)
			}
			for _, cmd := range [][]string{{"report"}, {"show", first}} {
				if out := r.cli(cmd...).stdout; !strings.Contains(out, "still visible") || !strings.Contains(out, "Triage unavailable: ") {
					t.Fatalf("%v:\n%s", cmd, out)
				}
			}
		})
	}
}
