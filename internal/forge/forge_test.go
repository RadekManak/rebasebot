package forge

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// memory is a forge held in a map, for the reconciliation rules.
type memory struct {
	prs    []PR
	checks map[string]CheckRun
	writes int
}

func (m *memory) PRs(repo, branch string) ([]PR, error) {
	var out []PR
	for _, p := range m.prs {
		if p.HeadRepo == repo && p.HeadBranch == branch {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *memory) Get(url string) (*PR, error) {
	for _, p := range m.prs {
		if p.URL == url {
			return &p, nil
		}
	}
	return nil, fmt.Errorf("no %s", url)
}

func (m *memory) Create(pr PR) (*PR, error) {
	m.writes++
	pr.Number = len(m.prs) + 1
	pr.URL = fmt.Sprintf("mem://pull/%d", pr.Number)
	m.prs = append(m.prs, pr)
	return &pr, nil
}

func (m *memory) Update(_, pr PR) (*PR, error) {
	m.writes++
	if m.prs[pr.Number-1].State != Open {
		return nil, fmt.Errorf("closed")
	}
	m.prs[pr.Number-1] = pr
	return &pr, nil
}

func (m *memory) Check(head, name string) (*CheckRun, error) {
	if c, ok := m.checks[head+name]; ok {
		return &c, nil
	}
	return nil, nil
}

func (m *memory) PostCheck(c CheckRun) error {
	m.writes++
	if m.checks == nil {
		m.checks = map[string]CheckRun{}
	}
	m.checks[c.HeadSHA+c.Name] = c
	return nil
}

func (m *memory) Checks(string) ([]report.PRCheck, error) { return nil, nil }

func desired(hash string, draft bool, labels ...string) Desired {
	return Desired{HeadRepo: "repo", HeadBranch: "rebase", BaseBranch: "main", Title: "Sync " + hash,
		Text:  func(url string) string { return "Resume with rebasebot resume " + url },
		Draft: draft, Labels: labels, Record: Record{SyncID: hash, InputsHash: hash, Revision: 1}}
}

func TestBodyKeepsTextOutsideTheSection(t *testing.T) {
	b := Body("", "managed one", Record{SyncID: "a"})
	b = "Jira: ABC-1\n\n" + b + "\nnotes from a person\n"
	b2 := Body(b, "managed two", Record{SyncID: "b"})
	if !strings.HasPrefix(b2, "Jira: ABC-1\n\n") || !strings.HasSuffix(b2, "\nnotes from a person\n") || strings.Contains(b2, "managed one") {
		t.Fatalf("body:\n%s", b2)
	}
	rec, err := ParseRecord(b2)
	if err != nil || rec == nil || rec.SyncID != "b" {
		t.Fatalf("record %+v %v", rec, err)
	}
	if rec, err := ParseRecord("no record here"); rec != nil || err != nil {
		t.Fatalf("record from plain body: %+v %v", rec, err)
	}
}

// The tool reconciles only what it owns: its own title and labels. A
// person's title and hold label stay. An unchanged PR is not written.
func TestApplyReconcilesOnlyToolFields(t *testing.T) {
	m := &memory{}
	l, _ := Find(m, "repo", "rebase", "main")
	ch, err := Apply(m, l, desired("h1", true, "needs-resolver"), false)
	if err != nil || ch.Action != "created" || ch.PR.Number != 1 || !strings.Contains(ch.PR.Body, "rebasebot resume mem://pull/1") {
		t.Fatalf("create: %+v %v", ch, err)
	}
	l, _ = Find(m, "repo", "rebase", "main")
	if ch, _ := Apply(m, l, desired("h1", true, "needs-resolver"), false); ch.Action != "unchanged" {
		t.Fatalf("second apply: %+v", ch)
	}
	m.prs[0].Title = "ABC-1: Sync h1"
	m.prs[0].Labels = append(m.prs[0].Labels, "do-not-merge/hold")
	writes := m.writes
	l, _ = Find(m, "repo", "rebase", "main")
	ch, err = Apply(m, l, desired("h2", false), false)
	if err != nil || ch.Action != "updated" || m.writes != writes+1 {
		t.Fatalf("update: %+v %v", ch, err)
	}
	pr := m.prs[0]
	if pr.Title != "ABC-1: Sync h1" || pr.Draft || !slices.Equal(pr.Labels, []string{"do-not-merge/hold"}) {
		t.Fatalf("after update: %+v", pr)
	}
	if !slices.Contains(ch.Kept, "title") || !slices.Contains(ch.Kept, "label do-not-merge/hold") {
		t.Fatalf("kept %v", ch.Kept)
	}
	// The person's title survives the next run too.
	l, _ = Find(m, "repo", "rebase", "main")
	if ch, _ := Apply(m, l, desired("h3", false), false); m.prs[0].Title != "ABC-1: Sync h1" || ch.Action != "updated" {
		t.Fatalf("third: %+v %+v", ch, m.prs[0])
	}
}

// The policy can want a label that a person already put on the PR. The tool
// adds and removes its own labels around it, and the person's stays.
func TestApplyKeepsAPersonsLabelThatItWantsToo(t *testing.T) {
	m := &memory{}
	apply := func(d Desired) *Record {
		t.Helper()
		l, _ := Find(m, "repo", "rebase", "main")
		if _, err := Apply(m, l, d, false); err != nil {
			t.Fatal(err)
		}
		rec, err := ParseRecord(m.prs[0].Body)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	apply(desired("h1", false))
	m.prs[0].Labels = []string{"hold"}
	for _, hash := range []string{"h2", "h3"} {
		rec := apply(desired(hash, true, "hold", "needs-resolver"))
		if got := m.prs[0].Labels; !slices.Equal(got, []string{"hold", "needs-resolver"}) || !slices.Equal(rec.Labels, []string{"needs-resolver"}) {
			t.Fatalf("%s: labels %q, recorded as the tool's %q", hash, got, rec.Labels)
		}
	}
	rec := apply(desired("h4", false))
	if got := m.prs[0].Labels; !slices.Equal(got, []string{"hold"}) || len(rec.Labels) != 0 {
		t.Fatalf("ready: labels %q, recorded as the tool's %q", got, rec.Labels)
	}
}

// A closed PR is never reopened. With the same inputs the run is up to
// date; new inputs open a new PR that links the closed one.
func TestApplyNeverReopens(t *testing.T) {
	m := &memory{}
	l, _ := Find(m, "repo", "rebase", "main")
	Apply(m, l, desired("h1", true), false)
	m.prs[0].State = Closed
	l, _ = Find(m, "repo", "rebase", "main")
	if pr, same := l.ClosedUnchanged("h1"); !same || pr.Number != 1 {
		t.Fatalf("closed unchanged: %v %v", pr, same)
	}
	if _, same := l.ClosedUnchanged("h2"); same {
		t.Fatal("new inputs count as unchanged")
	}
	link := "\n\nThis replaces " + m.prs[0].URL + ", which was closed with other inputs.\n\n"
	ch, err := Apply(m, l, desired("h2", true), false)
	if err != nil || ch.Action != "created" || ch.PR.Number != 2 || ch.Replaces.Number != 1 || !strings.Contains(ch.PR.Body, link) || strings.Contains(ch.PR.Body, "#1") {
		t.Fatalf("replacement: %+v %v", ch, err)
	}
	l, _ = Find(m, "repo", "rebase", "main")
	if ch, err := Apply(m, l, desired("h2", true), false); err != nil || ch.Action != "unchanged" {
		t.Fatalf("rerun: %+v %v", ch, err)
	}
	if ch, err := Apply(m, l, desired("h3", true), false); err != nil || strings.Count(ch.PR.Body, link) != 1 {
		t.Fatalf("update: %+v %v", ch, err)
	}
	// An older rebasebot wrote the number too.
	m.prs[1].Body = strings.Replace(m.prs[1].Body, link, "\n\nThis replaces #1 ("+m.prs[0].URL+"), which was closed with other inputs.\n\n", 1)
	l, _ = Find(m, "repo", "rebase", "main")
	if ch, err := Apply(m, l, desired("h4", true), false); err != nil || strings.Count(ch.PR.Body, link) != 1 || strings.Contains(ch.PR.Body, "#1") {
		t.Fatalf("update of an older body: %+v %v", ch, err)
	}
	// An edit in a browser leaves CRLF line ends.
	m.prs[1].Body = strings.ReplaceAll("A note.\n\n"+m.prs[1].Body, "\n", "\r\n")
	l, _ = Find(m, "repo", "rebase", "main")
	if ch, err := Apply(m, l, desired("h5", true), false); err != nil || strings.Count(ch.PR.Body, link) != 1 || !strings.HasPrefix(ch.PR.Body, "A note.") {
		t.Fatalf("update of a body with CRLF: %+v %v", ch, err)
	}
	if m.prs[0].State != Closed {
		t.Fatal("reopened")
	}
}

// DetailsURL links where a check came from, not what it says: a new CI
// run with an unchanged check neither changes the digest nor posts.
func TestDetailsURLIsNotCheckContent(t *testing.T) {
	c := CheckRun{Name: CheckName, HeadSHA: "abc", Conclusion: Pass, Summary: "ready", Annotations: []Annotation{}, DetailsURL: "https://ci/runs/1"}
	moved := c
	moved.DetailsURL = "https://ci/runs/2"
	if Digest(c) != Digest(moved) {
		t.Fatal("the digest changed with the details URL")
	}
	m := &memory{}
	if wrote, err := Post(m, c, false); !wrote || err != nil {
		t.Fatal(wrote, err)
	}
	if wrote, _ := Post(m, moved, false); wrote || m.writes != 1 {
		t.Fatal("a new details URL alone posted the check again")
	}
}
