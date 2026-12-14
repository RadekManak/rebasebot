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

// Re-resuming a newer published revision keeps the PR's undone status
// instead of resurrecting an old local active decision, while keeping
// local decisions the PR does not have. On the same manifest, a local
// undo still wins.
func TestMergeDecisionsRespectsNewerPublishedReset(t *testing.T) {
	arr := &report.Arrangement{Entries: []report.ArrangeEntry{
		{Op: report.ArrangePick, Carry: "aaaa111111111111"},
		{Op: report.ArrangeFixup, Carry: "bbbb222222222222"},
	}}
	pubReset := []report.Decision{{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionUndone, Arrangement: arr}}
	mine := []report.Decision{
		{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionActive, Arrangement: arr},
		{ID: "d2", Kind: report.DecisionResolve, Status: report.DecisionActive, Carry: "bbbb222222222222", ParentTree: "t1", Tree: "t2"},
	}
	got, added := mergeDecisions(pubReset, mine, false)
	if added != 1 || len(got) != 2 || got[0].Status != report.DecisionUndone || got[1].Kind != report.DecisionResolve {
		t.Fatalf("newer revision: added=%d got=%+v", added, got)
	}
	// On the same published manifest, a local undo of d1 stays undone.
	pubActive := []report.Decision{{ID: "d1", Kind: report.DecisionArrange, Status: report.DecisionActive, Arrangement: arr}}
	gotSame, addedSame := mergeDecisions(pubActive, pubReset, true)
	if addedSame != 0 || len(gotSame) != 1 || gotSame[0].Status != report.DecisionUndone {
		t.Fatalf("same manifest: added=%d got=%+v", addedSame, gotSame)
	}
}
