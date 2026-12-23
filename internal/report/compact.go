package report

import "slices"

// CompactInputs are the inputs a reader needs to identify a run. The
// policy, committer, merge options and Git version stay in the full
// report.
type CompactInputs struct {
	DestTip        string   `json:"dest_tip"`
	Onto           string   `json:"onto"`
	OntoArg        string   `json:"onto_arg,omitempty"`
	ForceRebase    bool     `json:"force_rebase,omitempty"`
	ExcludeCommits []string `json:"exclude_commits,omitempty"`
}

// CompactReport is what --json prints by default: the verdict, where the
// session stands and what to run next. It leaves out the per-carry
// results, the final checks, the decisions and the policy, which --full
// prints. Counts and OpenChecks summarize what it leaves out.
type CompactReport struct {
	Version int           `json:"version"`
	Command string        `json:"command"`
	Outcome Outcome       `json:"outcome"`
	Reason  string        `json:"reason"`
	Inputs  CompactInputs `json:"inputs"`
	// Plan is set only for the plan command, whose result is the plan.
	Plan *Plan `json:"plan,omitempty"`
	// Counts tallies the carries by replay outcome.
	Counts map[CarryOutcome]int `json:"counts,omitempty"`
	// OpenChecks counts the failed checks and unaccepted flags.
	OpenChecks int `json:"open_checks,omitempty"`
	// Leaving names the first commits that leave the fork because only the
	// previous upstream had them, which needs no action.
	Leaving string `json:"leaving,omitempty"`
	// ReviewNotes counts the advisory notes, which need no action.
	ReviewNotes   int            `json:"review_notes,omitempty"`
	Analysis      *Analysis      `json:"analysis,omitempty"`
	SyncMerge     string         `json:"sync_merge,omitempty"`
	Head          string         `json:"head"`
	FinalTree     string         `json:"final_tree,omitempty"`
	StepsCommit   string         `json:"steps_commit,omitempty"`
	RegenCommit   string         `json:"regen_commit,omitempty"`
	RefreshCommit string         `json:"refresh_commit,omitempty"`
	Preparation   []Prep         `json:"preparation,omitempty"`
	Comparison    *Comparison    `json:"comparison,omitempty"`
	Landing       *Landing       `json:"landing,omitempty"`
	Session       *Session       `json:"session,omitempty"`
	Published     bool           `json:"published"`
	Repair        *Repair        `json:"repair,omitempty"`
	Stop          *Stop          `json:"stop,omitempty"`
	Publication   *Publication   `json:"publication,omitempty"`
	Publish       *PublishResult `json:"publish,omitempty"`
	Summary       []string       `json:"summary,omitempty"`
	Focus         *Focus         `json:"focus,omitempty"`
	NextActions   []Action       `json:"next_actions"`
}

// Compact derives the compact report from r without changing it.
func Compact(r *Report) CompactReport {
	c := CompactReport{
		Version: r.Version,
		Command: r.Command,
		Outcome: r.Outcome,
		Reason:  r.Reason,
		Inputs: CompactInputs{
			DestTip:        r.Inputs.DestTip,
			Onto:           r.Inputs.Onto,
			OntoArg:        r.Inputs.OntoArg,
			ForceRebase:    r.Inputs.ForceRebase,
			ExcludeCommits: slices.Clone(r.Inputs.ExcludeCommits),
		},
		OpenChecks:    r.OpenChecks(),
		Leaving:       r.leaves(),
		ReviewNotes:   r.ReviewNotes(),
		Analysis:      r.Analysis,
		SyncMerge:     r.SyncMerge,
		Head:          r.Head,
		FinalTree:     r.FinalTree,
		StepsCommit:   r.StepsCommit,
		RegenCommit:   r.RegenCommit,
		RefreshCommit: r.RefreshCommit,
		Preparation:   r.Preparation,
		Comparison:    r.Comparison,
		Landing:       r.Landing,
		Session:       r.Session,
		Published:     r.Published,
		Repair:        r.Repair,
		Stop:          r.Stop,
		Publication:   r.Publication,
		Publish:       r.Publish,
		Summary:       r.Summary,
		Focus:         r.Focus,
		NextActions:   r.NextActions,
	}
	if r.Command == "plan" {
		p := r.Plan
		c.Plan = &p
	}
	if len(r.Results) > 0 {
		c.Counts = r.Counts()
	}
	return c
}

// OpenChecks counts the failed checks and unaccepted flags on the
// carries, the final tree, the merges that landed a past sync and the
// plan's reproduction.
func (r *Report) OpenChecks() int {
	n := 0
	count := func(cs []Check) {
		for _, c := range cs {
			if c.Open() {
				n++
			}
		}
	}
	for _, res := range r.Results {
		count(res.Checks)
	}
	count(r.FinalChecks)
	for _, m := range r.LandedBy {
		count(m.Checks)
	}
	count([]Check{r.Plan.Reproduction})
	return n
}
