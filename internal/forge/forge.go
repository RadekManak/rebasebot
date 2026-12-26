// Package forge is the forge-neutral side of publication: pull requests,
// the hidden record the tool keeps in a PR body, and the rebasebot check.
// A forge implementation stores and returns these values. The rules that
// decide what to change live here, so every forge follows them.
package forge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// State is a pull request's state.
type State string

const (
	Open   State = "open"
	Closed State = "closed"
	Merged State = "merged"
)

// PR is a pull request as any forge describes it.
type PR struct {
	URL        string `json:"url"`
	Number     int    `json:"number"`
	HeadRepo   string `json:"head_repo"`
	HeadBranch string `json:"head_branch"`
	BaseBranch string `json:"base_branch"`
	// HeadSHA is the commit the head branch points to now.
	HeadSHA string   `json:"head_sha"`
	State   State    `json:"state"`
	Draft   bool     `json:"draft"`
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	Labels  []string `json:"labels"`
}

// Record is the hidden state the tool keeps in the managed section of a
// PR body. It names only what the tool owns.
type Record struct {
	SyncID        string `json:"sync_id"`
	Revision      int    `json:"revision"`
	PublishedHead string `json:"published_head"`
	DestTip       string `json:"dest_tip"`
	Onto          string `json:"onto"`
	// InputsHash identifies the pinned inputs; equal hashes mean an
	// unchanged sync.
	InputsHash string `json:"inputs_hash"`
	// HasResolverWork is set once a person or agent recorded a decision
	// in the published session. Stage 1 never overwrites such a PR.
	HasResolverWork bool `json:"has_resolver_work"`
	// Labels are the labels the tool added, and Title the title it set.
	Labels []string `json:"labels,omitempty"`
	Title  string   `json:"title"`
	// DraftByHand is set while a person keeps the PR a draft. The publisher
	// decides that. A build that does not know the field drops it.
	DraftByHand bool `json:"draft_by_hand,omitempty"`
}

// Conclusion is the result of the rebasebot check.
type Conclusion string

const (
	Pass Conclusion = "pass"
	Fail Conclusion = "fail"
)

// MaxAnnotations is how many annotations one check request carries.
const MaxAnnotations = 50

// CheckName is the name of the check the publisher posts.
const CheckName = "rebasebot"

// Completed is the Status of a finished check.
const Completed = "completed"

// Annotation is one forge-neutral finding on a line.
type Annotation struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// CheckRun is the rebasebot check for one exact head.
type CheckRun struct {
	Name        string       `json:"name"`
	HeadSHA     string       `json:"head_sha"`
	Conclusion  Conclusion   `json:"conclusion"`
	Summary     string       `json:"summary"`
	Annotations []Annotation `json:"annotations"`
	// Omitted counts annotations beyond MaxAnnotations.
	Omitted int `json:"omitted,omitempty"`
	// Digest is set by a forge that cannot return a whole check. It is
	// the Digest of the check that was posted.
	Digest string `json:"digest,omitempty"`
	// DetailsURL links the page behind the check, such as the CI run
	// that posted it. It is not content: Digest ignores it, so a new run
	// of the same check does not post it again.
	DetailsURL string `json:"details_url,omitempty"`
}

// Digest identifies a check's content, for a forge that stores only
// part of it.
func Digest(c CheckRun) string {
	c.Digest, c.DetailsURL = "", ""
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// MergeCommits is a forge that can tell whether the base repository
// lets a PR land as a merge commit, which keeps the carries' SHAs.
type MergeCommits interface {
	AllowsMergeCommits() (bool, error)
}

// Forge stores pull requests and checks.
type Forge interface {
	// PRs lists the pull requests whose head is branch in repo, oldest
	// first.
	PRs(repo, branch string) ([]PR, error)
	// Get returns the pull request a URL names.
	Get(url string) (*PR, error)
	// Create opens a pull request and returns it with its URL and number.
	Create(pr PR) (*PR, error)
	// Update changes an open pull request from was to want: its title, body,
	// draft flag and labels. What was and want have in common stays as it is
	// by now, also when someone changed it since was was read. It refuses a
	// closed one.
	Update(was, want PR) (*PR, error)
	// Check returns the named check on a head, or nil.
	Check(head, name string) (*CheckRun, error)
	// PostCheck stores a check on its head, replacing an older one.
	PostCheck(c CheckRun) error
	// Checks lists every check on head except CheckName.
	Checks(head string) ([]report.PRCheck, error)
}

const (
	sectionBegin = "<!-- rebasebot:begin -->"
	sectionEnd   = "<!-- rebasebot:end -->"
	recordPrefix = "<!-- rebasebot:record "
	recordSuffix = " -->"
)

// ParseRecord reads the record from a PR body. A body without one
// returns nil.
func ParseRecord(body string) (*Record, error) {
	_, sec, ok := section(body)
	if !ok {
		return nil, nil
	}
	for _, l := range strings.Split(sec, "\n") {
		if js, ok := strings.CutPrefix(strings.TrimSpace(l), recordPrefix); ok {
			js = strings.TrimSuffix(js, recordSuffix)
			var r Record
			if err := json.Unmarshal([]byte(js), &r); err != nil {
				return nil, fmt.Errorf("the PR's rebasebot record is damaged: %w", err)
			}
			return &r, nil
		}
	}
	return nil, nil
}

// section splits body around the managed section. outside holds the text
// around it with a marker where it was.
func section(body string) (outside, sec string, ok bool) {
	i := strings.Index(body, sectionBegin)
	if i < 0 {
		return body, "", false
	}
	j := strings.Index(body[i:], sectionEnd)
	if j < 0 {
		return body, "", false
	}
	j += i
	return body[:i] + "\x00" + body[j+len(sectionEnd):], body[i+len(sectionBegin) : j], true
}

// Body replaces the managed section of body with text and rec, keeping
// everything a person wrote outside it. A body without a section gets
// one at the top.
func Body(body, text string, rec Record) string {
	js, _ := json.Marshal(rec)
	managed := sectionBegin + "\n" + strings.TrimRight(text, "\n") + "\n\n" + recordPrefix + string(js) + recordSuffix + "\n" + sectionEnd
	outside, _, ok := section(body)
	if !ok {
		if strings.TrimSpace(body) == "" {
			return managed + "\n"
		}
		return managed + "\n\n" + body
	}
	return strings.Replace(outside, "\x00", managed, 1)
}

// replacesText links the closed PR that a new one replaces. It ends the
// text, right before the record, where a later update finds it again. It
// has no "#1", which some repositories refuse in the text of a PR.
func replacesText(url, state string) string {
	return fmt.Sprintf("\n\nThis replaces %s, which was %s with other inputs.", url, state)
}

// replacesRE also finds the "#1 (url)" of an older rebasebot, and the line
// ends of a body that someone edited in a browser.
var replacesRE = regexp.MustCompile(`\n\r?\nThis replaces (?:#\d+ \()?(\S+?)\)?, which was ([a-z]+) with other inputs\.\r?\n\r?\n` + regexp.QuoteMeta(recordPrefix))

// Desired is what the publisher wants the PR to show.
type Desired struct {
	HeadRepo, HeadBranch, BaseBranch string
	// Title is the template title.
	Title string
	// Text renders the managed section for the PR's URL.
	Text  func(url string) string
	Draft bool
	// Labels are the labels the tool wants now.
	Labels []string
	Record Record
}

// Lookup is what a forge holds for one head branch and the base it goes into.
type Lookup struct {
	// Open is the open PR of the branch into the base, if any.
	Open *PR
	// Last is the newest PR of the branch into the base, open or not.
	Last *PR
	// All are the PRs of the branch into any base, oldest first.
	All []PR
}

// Added are the labels that are in b and not in a.
func Added(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(b), func(l string) bool { return slices.Contains(a, l) })
}

// Find looks up the PRs of a head branch. People can open one from it into
// another branch than base, or move one there. That one says nothing about the
// PR into base.
func Find(f Forge, repo, branch, base string) (Lookup, error) {
	prs, err := f.PRs(repo, branch)
	if err != nil {
		return Lookup{}, err
	}
	l := Lookup{All: prs}
	for i := range prs {
		pr := prs[i]
		if pr.BaseBranch != base {
			continue
		}
		l.Last = &pr
		if pr.State == Open {
			l.Open = &pr
		}
	}
	return l, nil
}

// ClosedUnchanged reports whether the branch's newest PR was closed or
// merged with these inputs. Publishing again would reopen the work a
// person closed, so the run is up to date instead.
func (l Lookup) ClosedUnchanged(inputsHash string) (*PR, bool) {
	if l.Open != nil || l.Last == nil {
		return nil, false
	}
	rec, err := ParseRecord(l.Last.Body)
	if err != nil || rec == nil {
		return l.Last, false
	}
	return l.Last, rec.InputsHash == inputsHash
}

// Change is what Apply did or would do.
type Change struct {
	// Action is created, updated or unchanged.
	Action string
	PR     *PR
	// Replaces is the closed PR a new one links.
	Replaces *PR
	// Fields lists what changed, and Kept what a person changed that the
	// tool left alone.
	Fields []string
	Kept   []string
}

// Apply creates the PR or reconciles the open one. It never reopens a
// closed PR: a closed newest PR gets a new PR that links it. With dryRun
// nothing is written.
func Apply(f Forge, l Lookup, d Desired, dryRun bool) (Change, error) {
	if l.Open == nil {
		pr := PR{HeadRepo: d.HeadRepo, HeadBranch: d.HeadBranch, BaseBranch: d.BaseBranch, State: Open,
			Draft: d.Draft, Title: d.Title, Labels: slices.Clone(d.Labels)}
		rec := d.Record
		rec.Title, rec.Labels = d.Title, slices.Clone(d.Labels)
		link := ""
		if l.Last != nil {
			link = replacesText(l.Last.URL, string(l.Last.State))
		}
		pr.Body = Body("", d.Text("")+link, rec)
		ch := Change{Action: "created", PR: &pr, Replaces: l.Last}
		if dryRun {
			return ch, nil
		}
		made, err := f.Create(pr)
		if err != nil {
			return ch, err
		}
		ch.PR = made
		// The section names the PR's own URL, known only now.
		named := *made
		named.Body = Body(made.Body, d.Text(made.URL)+link, rec)
		if made, err = f.Update(*made, named); err != nil {
			return ch, err
		}
		ch.PR = made
		return ch, nil
	}
	cur := *l.Open
	want := cur
	var ch Change
	old, err := ParseRecord(cur.Body)
	if err != nil {
		return ch, err
	}
	rec := d.Record
	// The title belongs to the tool only while it is the title the tool
	// set. Without a record the PR came from elsewhere, so a person's
	// title stays.
	// Once a person changed it, rec keeps the tool's last title, which
	// no longer matches, so their title stays theirs on every later run.
	switch {
	case old != nil && cur.Title == old.Title, cur.Title == d.Title:
		want.Title, rec.Title = d.Title, d.Title
	case old != nil:
		rec.Title = old.Title
		ch.Kept = append(ch.Kept, "title")
	default:
		rec.Title = ""
		ch.Kept = append(ch.Kept, "title")
	}
	var added []string
	if old != nil {
		added = old.Labels
	}
	var labels []string
	for _, x := range cur.Labels {
		if slices.Contains(added, x) && !slices.Contains(d.Labels, x) {
			continue
		}
		labels = append(labels, x)
		if !slices.Contains(added, x) && !slices.Contains(d.Labels, x) {
			ch.Kept = append(ch.Kept, "label "+x)
		}
	}
	for _, x := range d.Labels {
		if !slices.Contains(labels, x) {
			labels = append(labels, x)
		}
	}
	want.Labels = labels
	// A wanted label that the PR already had is the tool's only if the tool
	// put it there. A person's stays theirs.
	rec.Labels = nil
	for _, x := range d.Labels {
		if slices.Contains(added, x) || !slices.Contains(cur.Labels, x) {
			rec.Labels = append(rec.Labels, x)
		}
	}
	if want.Draft = d.Draft; d.Record.DraftByHand {
		ch.Kept = append(ch.Kept, "draft")
	}
	text := d.Text(cur.URL)
	if m := replacesRE.FindStringSubmatch(cur.Body); m != nil {
		text += replacesText(m[1], m[2])
	}
	want.Body = Body(cur.Body, text, rec)
	if want.Title != cur.Title {
		ch.Fields = append(ch.Fields, "title")
	}
	if want.Draft != cur.Draft {
		ch.Fields = append(ch.Fields, "draft")
	}
	if !slices.Equal(want.Labels, cur.Labels) {
		ch.Fields = append(ch.Fields, "labels")
	}
	if want.Body != cur.Body {
		ch.Fields = append(ch.Fields, "body")
	}
	ch.PR = &want
	if len(ch.Fields) == 0 {
		ch.Action = "unchanged"
		return ch, nil
	}
	ch.Action = "updated"
	if dryRun {
		return ch, nil
	}
	got, err := f.Update(cur, want)
	if err != nil {
		return ch, err
	}
	ch.PR = got
	return ch, nil
}

// Post stores the check unless the forge already holds the same one. It
// caps annotations at MaxAnnotations and counts the rest. It reports
// whether it wrote.
func Post(f Forge, c CheckRun, dryRun bool) (bool, error) {
	if n := len(c.Annotations); n > MaxAnnotations {
		c.Omitted += n - MaxAnnotations
		c.Annotations = c.Annotations[:MaxAnnotations]
	}
	old, err := f.Check(c.HeadSHA, c.Name)
	if err != nil {
		return false, err
	}
	if old != nil {
		have := old.Digest
		if have == "" {
			have = Digest(*old)
		}
		if have == Digest(c) {
			return false, nil
		}
	}
	if dryRun {
		return true, nil
	}
	return true, f.PostCheck(c)
}
