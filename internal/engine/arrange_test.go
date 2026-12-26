package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

func todoReport() *report.Report {
	return &report.Report{Plan: report.Plan{Carries: []report.Carry{
		{SHA: "aaaa111111111111111111111111111111111111", Subject: "first"},
		{SHA: "aaaa222222222222222222222222222222222222", Subject: "second"},
		{SHA: "bbbb333333333333333333333333333333333333", Subject: "third"},
		{SHA: "cccc444444444444444444444444444444444444", Subject: "omitted", Tag: policy.TagDrop, Classified: "matches drop"},
	}}}
}

// A todo reads into one entry per carry, with reword bodies kept as
// written less the bar and one space, and trailing blank lines trimmed.
func TestParseTodoReadsEveryAction(t *testing.T) {
	r := todoReport()
	got, err := parseTodo(r, strings.Join([]string{
		"# comment",
		"r aaaa2222 New subject  ",
		"|  indented",
		"|",
		"| second paragraph",
		"|",
		"",
		"f aaaa1111 ignored",
		"pick bbbb3333",
	}, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []report.ArrangeEntry{
		{Op: report.ArrangeReword, Carry: r.Plan.Carries[1].SHA, Message: "New subject\n\n indented\n\nsecond paragraph\n"},
		{Op: report.ArrangeFixup, Carry: r.Plan.Carries[0].SHA},
		{Op: report.ArrangePick, Carry: r.Plan.Carries[2].SHA},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	r.Decisions = append(r.Decisions, report.Decision{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionActive, Arrangement: &report.Arrangement{Entries: got}})
	text := todoText(r)
	if again, err := parseTodo(r, text); err != nil || !slices.Equal(again, want) {
		t.Fatalf("the printed todo reads back as %+v, %v:\n%s", again, err, text)
	}
	if !strings.Contains(text, "# classified drop cccc44444444 omitted (matches drop)") {
		t.Fatalf("the todo does not list the omitted carry:\n%s", text)
	}
}

// Anything the todo does not say exactly fails closed and names its line.
func TestParseTodoFailsClosed(t *testing.T) {
	all := "pick aaaa1111\npick aaaa2222\npick bbbb3333\n"
	for _, tc := range []struct{ todo, want string }{
		{"pick aaaa1111\npick bbbb3333\n", "leaves out 1 carry (aaaa22222222 · second)"},
		{all + "pick aaaa1111\n", "todo line 4: aaaa11111111 · first is already on line 1"},
		{"squash aaaa1111\npick aaaa2222\npick bbbb3333\n", "todo line 1: squash folds aaaa11111111 into the commit above it, and there is none"},
		{"# c\nfixup aaaa1111\npick aaaa2222\npick bbbb3333\n", "todo line 2: fixup folds"},
		{all + "drop aaaa1111\n", "todo line 4: arrange never drops a carry"},
		{all + "edit aaaa1111\n", `todo line 4: unknown action "edit"`},
		{"pick aaaa\n", "todo line 1: 2 carries match \"aaaa\""},
		{"pick ffff1234\n", "todo line 1: no carry in this sync matches \"ffff1234\""},
		{"pick aaa\n", "todo line 1: carry \"aaa\" is too short"},
		{"pick\n", "todo line 1: pick needs a carry SHA"},
		{"| body\n" + all, "todo line 1: a | body line must follow a reword line"},
		{"pick aaaa1111\n| body\npick aaaa2222\npick bbbb3333\n", "todo line 2: a | body line must follow"},
		{"reword aaaa1111\npick aaaa2222\npick bbbb3333\n", "todo line 1: reword aaaa11111111 needs the new subject"},
		{all + "pick cccc4444\n", "todo line 4: cccc44444444 · omitted is omitted from this sync by .rebasebot.yaml"},
	} {
		_, err := parseTodo(todoReport(), tc.todo)
		var amb *AmbiguousError
		if !errors.As(err, &amb) || !strings.Contains(amb.Msg, tc.want) || !strings.HasSuffix(amb.Msg, "nothing changed") {
			t.Errorf("todo %q: got %v, want %q", tc.todo, err, tc.want)
		}
	}
}

// A drop line gets the drop command for its carry, or a placeholder.
func TestParseTodoPointsADropAtDrop(t *testing.T) {
	for todo, want := range map[string]string{
		"drop aaaa1111\n":       `rebasebot drop aaaa1111 --reason "explain why"`,
		"d 'aaaa1111 x'\n":      `rebasebot drop ''\''aaaa1111' --reason "explain why"`,
		"pick aaaa1111\ndrop\n": `rebasebot drop <sha> --reason "explain why"`,
	} {
		_, err := parseTodo(todoReport(), todo)
		var amb *AmbiguousError
		if !errors.As(err, &amb) || amb.Choices[0].Command != want {
			t.Errorf("todo %q: got %v, want %s", todo, err, want)
		}
	}
}

// A carry dropped in the session is left out of the todo and refused in
// it, with the command that restores it.
func TestParseTodoRefusesADroppedCarry(t *testing.T) {
	r := todoReport()
	r.Decisions = []report.Decision{{ID: "d1", Kind: report.DecisionDrop, Carry: r.Plan.Carries[1].SHA, Reason: "obsolete", Status: report.DecisionActive}}
	if _, err := parseTodo(r, "pick aaaa1111\npick bbbb3333\n"); err != nil {
		t.Fatalf("a todo without the dropped carry: %v", err)
	}
	_, err := parseTodo(r, "pick aaaa1111\npick aaaa2222\npick bbbb3333\n")
	var amb *AmbiguousError
	if !errors.As(err, &amb) || !strings.Contains(amb.Msg, "todo line 2: aaaa22222222 is dropped in this session (decision d1)") || amb.Choices[0].Command != "rebasebot drop --undo aaaa22222222" {
		t.Fatalf("got %v", err)
	}
	if text := todoText(r); !strings.Contains(text, "# dropped aaaa22222222 second (decision d1: obsolete)") || strings.Contains(text, "pick aaaa2222") {
		t.Fatalf("todo:\n%s", text)
	}
}

// The replay order follows the active arrangement and keeps every
// planned carry, so each still gets a result; the plan never changes.
func TestOrderedCarriesKeepsEveryCarry(t *testing.T) {
	r := todoReport()
	plan := slices.Clone(r.Plan.Carries)
	if got := orderedCarries(r); !slices.Equal(shas(got), shas(plan)) {
		t.Fatalf("without an arrangement: %v", got)
	}
	r.Decisions = []report.Decision{{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionActive, Arrangement: &report.Arrangement{Entries: []report.ArrangeEntry{
		{Op: report.ArrangePick, Carry: plan[2].SHA},
		{Op: report.ArrangeSquash, Carry: plan[0].SHA},
	}}}}
	got := orderedCarries(r)
	if want := []report.Carry{plan[2], plan[0], plan[1], plan[3]}; !slices.Equal(shas(got), shas(want)) {
		t.Fatalf("got %v", got)
	}
	if !slices.Equal(shas(r.Plan.Carries), shas(plan)) {
		t.Fatal("the plan changed")
	}
	if !planOrder(r, []report.ArrangeEntry{{Op: report.ArrangePick, Carry: plan[0].SHA}, {Op: report.ArrangePick, Carry: plan[1].SHA}, {Op: report.ArrangePick, Carry: plan[2].SHA}}) {
		t.Fatal("picks in plan order are not plan order")
	}
}

func shas(cs []report.Carry) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.SHA)
	}
	return out
}

// Folded carries must chain: each replays onto the result of the one
// before it in the commit.
func TestFoldGap(t *testing.T) {
	r := &report.Report{Results: []report.Result{
		{Carry: report.CarryRef{SHA: "aaaa111111111111"}, ParentTree: "t0", FinalTree: "t1"},
		{Carry: report.CarryRef{SHA: "aaaa222222222222"}, ParentTree: "t1", FinalTree: "t2"},
		{Carry: report.CarryRef{SHA: "bbbb333333333333"}, ParentTree: "t9", FinalTree: "t3"},
	}}
	if gap := foldGap(r, []int{0, 1}); gap != "" {
		t.Fatalf("a chain has a gap: %s", gap)
	}
	if gap := foldGap(r, []int{0, 1, 2}); gap != "bbbb33333333, which replayed onto t9, after aaaa22222222, which replayed to t2" {
		t.Fatalf("gap %q", gap)
	}
}

// Joining a local session with a published revision keeps what either side
// undid undone, and adds the local decisions the PR does not have.
func TestJoinDecisions(t *testing.T) {
	arr := &report.Arrangement{Entries: []report.ArrangeEntry{
		{Op: report.ArrangePick, Carry: "aaaa111111111111"},
		{Op: report.ArrangeFixup, Carry: "bbbb222222222222"},
	}}
	arranged := report.Decision{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionActive, Arrangement: arr}
	undone := arranged
	undone.Status = report.DecisionUndone
	resolved := report.Decision{ID: "d2", Kind: report.DecisionResolve, Status: report.DecisionActive, Carry: "bbbb222222222222", ParentTree: "t1", Tree: "t2"}
	other := resolved
	other.Tree = "t3"
	again := arranged
	again.ID = "d2"
	drop := report.Decision{ID: "d2", Kind: report.DecisionDrop, Status: report.DecisionActive, Carry: "aaaa111111111111", Reason: "landed"}
	for _, c := range []struct {
		name      string
		pub, mine []report.Decision
		same      bool
		want      string
		added     string
	}{
		{"the PR undid it", []report.Decision{undone}, []report.Decision{arranged, resolved}, false, "d1 arrange undone, d2 resolve active t2", "d2"},
		{"undone here, same revision", []report.Decision{arranged}, []report.Decision{undone}, true, "d1 arrange undone", ""},
		{"undone here, newer revision", []report.Decision{arranged, drop}, []report.Decision{undone}, false, "d1 arrange undone, d2 drop active", ""},
		{"undone and made again here", []report.Decision{arranged}, []report.Decision{undone, again}, true, "d1 arrange undone, d2 arrange active", "d2"},
		{"undone and made again in the PR", []report.Decision{undone, again}, []report.Decision{arranged}, false, "d1 arrange undone, d2 arrange active", ""},
		{"one ID for two decisions", []report.Decision{arranged, resolved}, []report.Decision{arranged, other}, false, "d1 arrange active, d2 resolve active t2, d3 resolve active t3", "d3"},
	} {
		mine := &report.Report{Decisions: c.mine, Publication: &report.Publication{Manifest: "older"}}
		if c.same {
			mine.Publication.Manifest = "this"
		}
		j := joinDecisions(nil, c.pub, mine, "this")
		var got []string
		for _, d := range j.decisions {
			got = append(got, strings.TrimSpace(strings.Join([]string{d.ID, d.Kind, d.Status, d.Tree}, " ")))
		}
		if s, a := strings.Join(got, ", "), strings.Join(j.added, " "); s != c.want || a != c.added {
			t.Errorf("%s: %s, added %q; want %s, added %q", c.name, s, a, c.want, c.added)
		}
	}
}

// An arrangement made here for carries that the session does not replay
// leaves the published arrangement in force.
func TestJoinKeepsThePublishedArrangement(t *testing.T) {
	t.Parallel()
	arrange := func(carry string) report.Decision {
		return report.Decision{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionActive, Arrangement: &report.Arrangement{Entries: []report.ArrangeEntry{{Op: report.ArrangePick, Carry: carry}}}}
	}
	r := &report.Report{Decisions: []report.Decision{arrange("aaaa111111111111")}}
	r.Plan.Carries = []report.Carry{{SHA: "aaaa111111111111"}}
	r.Decisions = joinDecisions(r, r.Decisions, &report.Report{Decisions: []report.Decision{arrange("bbbb222222222222")}}, "this").decisions
	if d := activeArrangement(r); d == nil || d.ID != "d1" || len(r.Decisions) != 2 || r.Decisions[1].Status != report.DecisionStale {
		t.Errorf("want d1 active and d2 stale, got %+v", r.Decisions)
	}
}

// A PR and a session made here can each drop the same carry for a reason of
// their own. One of the drops applies, so undoing it brings the carry back.
func TestJoinKeepsOneDropPerCarry(t *testing.T) {
	t.Parallel()
	drop := func(reason string) report.Decision {
		return report.Decision{ID: "d1", Kind: report.DecisionDrop, Status: report.DecisionActive, Carry: "aaaa111111111111", Reason: reason}
	}
	r := &report.Report{Decisions: []report.Decision{drop("upstream has it")}}
	r.Plan.Carries = []report.Carry{{SHA: "aaaa111111111111"}}
	r.Decisions = joinDecisions(r, r.Decisions, &report.Report{Decisions: []report.Decision{drop("nobody uses it")}}, "this").decisions
	d := activeDrop(r, "aaaa111111111111")
	if d == nil || d.Reason != "nobody uses it" {
		t.Fatalf("want the drop made here, got %+v", r.Decisions)
	}
	d.Status = report.DecisionUndone
	if d := activeDrop(r, "aaaa111111111111"); d != nil {
		t.Errorf("the carry is still dropped by %+v", d)
	}
}

// Two sessions can each drop a carry that the PR then no longer replays. Once
// the carry is back, one drop applies, and undoing it does not bring the
// other one back.
func TestAnUndoneDropLeavesNoOlderOne(t *testing.T) {
	t.Parallel()
	drop := func(id string) report.Decision {
		return report.Decision{ID: id, Kind: report.DecisionDrop, Status: report.DecisionStale, Carry: "aaaa111111111111"}
	}
	ds := []report.Decision{drop("d1"), drop("d2")}
	carries := []report.Carry{{SHA: "aaaa111111111111"}}
	fitPlan(ds, nil, carries)
	if ds[0].Status != report.DecisionSuperseded || ds[1].Status != report.DecisionActive {
		t.Fatalf("want d1 superseded and d2 active, got %+v", ds)
	}
	ds[1].Status = report.DecisionUndone
	fitPlan(ds, nil, carries)
	if ds[0].Status == report.DecisionActive {
		t.Errorf("d1 applies again: %+v", ds)
	}
}
