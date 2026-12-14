package report

import (
	"fmt"
	"io"
	"strings"
)

// Shapes of a published branch. Synthetic puts the carries on a merge
// of dest and upstream; linear puts them straight on upstream.
const (
	ShapeSynthetic = "synthetic"
	ShapeLinear    = "linear"
)

// Publication is where a session publishes and what it last published.
// It is saved with the session.
type Publication struct {
	// Remote is the Git remote name, or a URL or path, to push to.
	Remote string `json:"remote"`
	// Branch is the PR's head branch, and Base the branch it targets.
	Branch string `json:"branch"`
	Base   string `json:"base"`
	// Repo is the head repository the forge names.
	Repo     string `json:"repo,omitempty"`
	ForgeDir string `json:"forge_dir,omitempty"`
	PR       string `json:"pr,omitempty"`
	Number   int    `json:"number,omitempty"`
	// SyncID and Revision name the last publication, kept under
	// refs/rebasebot/sync/<sync-id>/rev-<revision>.
	SyncID   string `json:"sync_id,omitempty"`
	Revision int    `json:"revision,omitempty"`
	// PublishedHead is the branch head the last publication pushed, and
	// Manifest its manifest commit.
	PublishedHead string `json:"published_head,omitempty"`
	Manifest      string `json:"manifest,omitempty"`
	// Content identifies what was published, so status can tell local
	// work from published work.
	Content string `json:"content,omitempty"`
	// ExpectedHead is the remote head the next push leases against: the
	// head resume read or the last publication pushed.
	ExpectedHead string `json:"expected_head,omitempty"`
	Shape        string `json:"shape,omitempty"`
	// Unmapped are commits on the PR branch that no carry accounts for.
	// Publication waits until each is folded into a carry.
	Unmapped []Unmapped `json:"unmapped,omitempty"`
}

// Unmapped is a commit someone pushed to the PR branch by hand.
type Unmapped struct {
	SHA     string   `json:"sha"`
	Subject string   `json:"subject"`
	Paths   []string `json:"paths"`
	Diff    string   `json:"diff,omitempty"`
	// Candidates are carries that touch the same paths.
	Candidates []string `json:"candidates"`
}

// RefUpdate is one ref a publication pushes.
type RefUpdate struct {
	Ref string `json:"ref"`
	Old string `json:"old,omitempty"`
	New string `json:"new"`
}

// PRState is what publication did or would do to the PR.
type PRState struct {
	URL    string   `json:"url,omitempty"`
	Number int      `json:"number,omitempty"`
	Action string   `json:"action"`
	State  string   `json:"state,omitempty"`
	Draft  bool     `json:"draft"`
	Title  string   `json:"title,omitempty"`
	Fields []string `json:"fields,omitempty"`
	Kept   []string `json:"kept,omitempty"`
	// Replaces is the closed PR a new one links.
	Replaces string `json:"replaces,omitempty"`
}

// CheckState is the rebasebot check publication posted or would post.
type CheckState struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Conclusion string `json:"conclusion"`
	Posted     bool   `json:"posted"`
}

// PublishResult says what one publish, push or sync --to did. It is
// not saved.
type PublishResult struct {
	DryRun bool `json:"dry_run"`
	// Action is pushed, unchanged, up-to-date or left-alone.
	Action   string      `json:"action"`
	Target   string      `json:"target"`
	Head     string      `json:"head,omitempty"`
	Shape    string      `json:"shape,omitempty"`
	Revision int         `json:"revision,omitempty"`
	Manifest string      `json:"manifest,omitempty"`
	Pushed   []RefUpdate `json:"pushed,omitempty"`
	PR       *PRState    `json:"pr,omitempty"`
	Check    *CheckState `json:"check,omitempty"`
}

// writePublish renders publish, push and resume. It says what happened,
// then the commands that work next.
func writePublish(w io.Writer, r *Report) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	for _, l := range r.Summary {
		p("%s", l)
	}
	writePublishDetail(w, r)
	if r.Outcome != "" {
		p("")
		p("Outcome: %s. %s.", r.Outcome, capitalize(r.Reason))
	}
	if len(r.NextActions) > 0 {
		a := r.NextActions[0]
		p("")
		p("Next, to %s, run", a.Description)
		p("  %s", a.Command)
		for _, a := range r.NextActions[1:] {
			p("To %s, run %s", a.Description, a.Command)
		}
	}
}

// writePublishDetail lists the refs and PR fields a publication changes.
func writePublishDetail(w io.Writer, r *Report) {
	pr := r.Publish
	if pr == nil {
		return
	}
	verb := "Pushed"
	if pr.DryRun {
		verb = "Would push"
	}
	for _, u := range pr.Pushed {
		old := "new"
		if u.Old != "" {
			old = short(u.Old)
		}
		fmt.Fprintf(w, "  %s %s %s -> %s\n", verb, u.Ref, old, short(u.New))
	}
	if s := pr.PR; s != nil {
		line := fmt.Sprintf("  PR %s: %s", prName(s), s.Action)
		if len(s.Fields) > 0 {
			line += " (" + strings.Join(s.Fields, ", ") + ")"
		}
		if len(s.Kept) > 0 {
			line += "; kept a person's " + strings.Join(s.Kept, ", ")
		}
		fmt.Fprintln(w, line)
	}
	if c := pr.Check; c != nil {
		state := "unchanged"
		switch {
		case c.Posted && pr.DryRun:
			state = "would post"
		case c.Posted:
			state = "posted"
		}
		fmt.Fprintf(w, "  Check %s on %s: %s (%s)\n", c.Name, short(c.HeadSHA), c.Conclusion, state)
	}
}

func prName(s *PRState) string {
	if s.Number > 0 {
		return fmt.Sprintf("#%d", s.Number)
	}
	return "(new)"
}
