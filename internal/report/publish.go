package report

import (
	"fmt"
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
	// Repo is the head repository the forge names, and BaseRepo the
	// repository the PR targets when the forge names it apart, as
	// GitHub does for a fork.
	Repo     string `json:"repo,omitempty"`
	BaseRepo string `json:"base_repo,omitempty"`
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
	// PRChecks are the CI results resume read on the PR head
	// PRChecksHead, other than the rebasebot check. They describe that
	// head only, so a later push makes them stale.
	PRChecks     []PRCheck `json:"pr_checks,omitempty"`
	PRChecksHead string    `json:"pr_checks_head,omitempty"`
	// PRChecksError says why resume could not read the PR's checks.
	PRChecksError string `json:"pr_checks_error,omitempty"`
}

// PRCheck is one CI result on the PR head.
type PRCheck struct {
	Name string `json:"name"`
	// Status is completed once the check finished, else queued,
	// in_progress or pending.
	Status string `json:"status"`
	// Conclusion is the finished check's result, such as success,
	// failure, error, cancelled, timed_out, neutral or skipped.
	Conclusion string `json:"conclusion,omitempty"`
	Summary    string `json:"summary,omitempty"`
	URL        string `json:"url,omitempty"`
}

// Pending reports whether the check has not finished.
func (c PRCheck) Pending() bool { return c.Status != "completed" }

// Failed reports whether the check finished without passing: any result
// but success, neutral and skipped.
func (c PRCheck) Failed() bool {
	switch c.Conclusion {
	case "success", "neutral", "skipped":
		return false
	}
	return !c.Pending()
}

// CurrentPRChecks returns the PR checks while they describe the head the
// next publish leases against, and nil once that head moved.
func (p *Publication) CurrentPRChecks() []PRCheck {
	if p == nil || p.PRChecksHead == "" || p.PRChecksHead != p.ExpectedHead {
		return nil
	}
	return p.PRChecks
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
	URL    string `json:"url,omitempty"`
	Number int    `json:"number,omitempty"`
	// Action is created, updated or unchanged, and failed when an error came
	// before the PR was brought up to date.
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
	// Action is pushed, unchanged, up-to-date, left-alone, paused or verified.
	Action   string      `json:"action"`
	Target   string      `json:"target"`
	Head     string      `json:"head,omitempty"`
	Shape    string      `json:"shape,omitempty"`
	Revision int         `json:"revision,omitempty"`
	Manifest string      `json:"manifest,omitempty"`
	Pushed   []RefUpdate `json:"pushed,omitempty"`
	PR       *PRState    `json:"pr,omitempty"`
	Check    *CheckState `json:"check,omitempty"`
	// Kept are the commits that people pushed to this branch and that neither
	// the published head nor its base branch has. It is set, and empty if
	// there are none, when Action is pushed or unchanged. Otherwise it is nil
	// and not written, because the run did not look for them.
	Kept []KeptCommits `json:"kept,omitzero"`
}

// KeptCommits are commits that people pushed to a branch and that the
// publication lacks. rebasebot left them on Ref at the remote when it replaced
// the branch.
type KeptCommits struct {
	Ref string `json:"ref"`
	// PR is the PR that the branch had then, with its number and state.
	PR     string `json:"pr,omitempty"`
	Number int    `json:"number,omitempty"`
	State  string `json:"state,omitempty"`
	// Commits are the first 20, oldest first, and Total counts all.
	Commits []KeptCommit `json:"commits"`
	Total   int          `json:"total"`
	// New is set by the command that replaced the branch.
	New bool `json:"new,omitempty"`
}

// KeptCommit is one of them.
type KeptCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// publish renders publish, push and resume. It says what happened, then
// the commands that work next.
func (p *printer) publish() {
	r := p.r
	for _, l := range r.Summary {
		p.line("%s", l)
	}
	if r.Command == "resume" {
		p.graph()
	}
	p.publishDetail()
	if r.Outcome != "" {
		p.gap()
		p.outcome()
	}
	p.next()
}

// publishDetail lists the refs and PR fields a publication changes.
func (p *printer) publishDetail() {
	pr := p.r.Publish
	if pr == nil {
		return
	}
	verb := "Pushed"
	if pr.DryRun {
		verb = "Would push"
	}
	// Branches matter to people; the session, revision and note refs
	// that keep a publication resumable are counted, and --json lists them.
	book := 0
	for _, u := range pr.Pushed {
		if !strings.HasPrefix(u.Ref, "refs/heads/") {
			book++
			continue
		}
		old := "new"
		if u.Old != "" {
			old = abbrev(u.Old)
		}
		p.line("  %s %s %s -> %s", verb, strings.TrimPrefix(u.Ref, "refs/heads/"), old, abbrev(u.New))
	}
	if book > 0 {
		p.line("  %s %s that keep the PR resumable (--json lists them)", verb, plural(book, "rebasebot ref", "rebasebot refs"))
	}
	if s := pr.PR; s != nil {
		line := fmt.Sprintf("  PR %s: %s", prName(s), s.Action)
		if len(s.Fields) > 0 {
			line += " (" + strings.Join(s.Fields, ", ") + ")"
		}
		if len(s.Kept) > 0 {
			line += "; kept a person's " + strings.Join(s.Kept, ", ")
		}
		p.line("%s", line)
	}
	if c := pr.Check; c != nil {
		state := "unchanged"
		switch {
		case c.Posted && pr.DryRun:
			state = "would post"
		case c.Posted:
			state = "posted"
		}
		p.line("  Check %s on %s: %s (%s)", c.Name, abbrev(c.HeadSHA), c.Conclusion, state)
	}
}

func prName(s *PRState) string {
	if s.Number > 0 {
		return fmt.Sprintf("#%d", s.Number)
	}
	return "(new)"
}
