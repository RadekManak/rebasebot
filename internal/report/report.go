// Package report holds the one typed result every command returns. The
// CLI text, the JSON output and the saved session all render this value.
package report

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// Version is the JSON schema version. A report whose plan has a folded
// carry has VersionFolded, since a build that does not know such a carry
// would take it for a commit. That build refuses the saved session and the
// published one by this number.
const (
	Version       = 1
	VersionFolded = 2
)

// VersionOf is the schema version of a report with plan p.
func VersionOf(p Plan) int {
	if slices.ContainsFunc(p.Carries, func(c Carry) bool { return c.Kind == KindFolded }) {
		return VersionFolded
	}
	return Version
}

// Reads reports whether this build reads a report of version v.
func Reads(v int) bool { return v == Version || v == VersionFolded }

// Outcome is the overall verdict of a command.
type Outcome string

const (
	Ready              Outcome = "ready"
	UpToDate           Outcome = "up-to-date"
	NeedsResolver      Outcome = "needs-resolver"
	VerificationFailed Outcome = "verification-failed"
	Error              Outcome = "error"
	// Paused is sync meeting an open PR with a pause label: nothing
	// was published.
	Paused Outcome = "paused"
)

// ExitCode maps an outcome to the CLI exit code when exit codes are on.
func (o Outcome) ExitCode() int {
	switch o {
	case NeedsResolver:
		return 2
	case VerificationFailed:
		return 3
	case Error:
		return 1
	}
	return 0
}

// CarryOutcome is what replay did with one carry.
type CarryOutcome string

const (
	Clean    CarryOutcome = "Clean"
	Pending  CarryOutcome = "Pending"
	Empty    CarryOutcome = "Empty"
	Dropped  CarryOutcome = "Dropped"
	Rule     CarryOutcome = "Rule"
	Proposed CarryOutcome = "Proposed"
)

// Open reports whether a check still needs a fix or a decision.
func (c Check) Open() bool { return c.Result == Fail || c.Result == Flag && c.Accepted == nil }

// Level is a check verdict. Only pass and note allow a ready result.
type Level string

const (
	Pass Level = "pass"
	Note Level = "note"
	Flag Level = "flag"
	Fail Level = "fail"
)

// Check is one verification finding.
type Check struct {
	Name     string   `json:"name"`
	Result   Level    `json:"result"`
	Evidence string   `json:"evidence"`
	Path     string   `json:"path,omitempty"`
	Line     int      `json:"line,omitempty"`
	Lines    []string `json:"lines,omitempty"`
	// Paths lists every path of a finding about several, which has no Path.
	Paths []string `json:"paths,omitempty"`
	// Kind refines the name, such as lost or resurrected for upstream-preserved.
	Kind string `json:"kind,omitempty"`
	// Command names the repository check that ran or was skipped.
	Command string `json:"command,omitempty"`
	// Commit is the landed commit after a past merge sync that brought
	// this finding in, when the merge itself did not have it. On an
	// inventory check it is the landed commit that holds the original, and
	// on a ForkChangePartlyMerged one the carry that the sync drops. The
	// other kinds of commits that upstream merged name the fork's.
	Commit string `json:"commit,omitempty"`
	// ID names a flag or failure by its exact evidence, carry, parent
	// tree and result tree, so any change gives it a new ID.
	ID string `json:"id,omitempty"`
	// Accepted is set when a recorded decision accepts this flag.
	Accepted *Acceptance `json:"accepted,omitempty"`
	// Cites are the locations an analyzer's note names, each in its own
	// commit's file.
	Cites []Cite `json:"cites,omitempty"`
}

// CheckOldUpstream names the note on the commits that only the old upstream
// had. The sync takes them out of the fork.
const CheckOldUpstream = "old-upstream"

// OldUpstream is the CheckOldUpstream note, or nil.
func (r *Report) OldUpstream() *Check {
	for i, c := range r.FinalChecks {
		if c.Name == CheckOldUpstream {
			return &r.FinalChecks[i]
		}
	}
	return nil
}

// CheckCarryOrigin names the flag on a carry that holds upstream's changes
// and not only the fork's.
const CheckCarryOrigin = "carry-origin"

// CheckForkChange names the finding on a change of the fork that the sync
// takes out although no carry shows it.
const CheckForkChange = "fork-change"

// ForkChangePartlyMerged is the CheckForkChange kind of a carry that the
// sync drops because upstream merged its pull request, when the result does
// not contain all of it. Commit is that carry.
const ForkChangePartlyMerged = "merged-differs"

// ForkChangeMergedItself is the kind of the same finding on a commit of the
// fork that upstream merged itself, so that the plan has no carry for it.
const ForkChangeMergedItself = "merged-itself-differs"

// ForkChangeTakenBack is the kind of the finding on such a commit that
// upstream took back later. Commit is the fork's.
const ForkChangeTakenBack = "merged-itself-reverted"

// ForkChangePartTakenBack is the kind of the finding on a part of a change
// of the fork that upstream had and took back later. Commit is the fork's.
const ForkChangePartTakenBack = "merged-part-reverted"

// CheckFolded names what is said about a KindFolded carry.
const CheckFolded = "folded-merge"

// CheckRecovered names the question that a KindRecovered carry asks.
const CheckRecovered = "recovered-merge"

// CheckInventory accounts for a commit an audit could not pair: an
// original carry with no landed commit of its own, or a landed commit
// that replays no single original.
const CheckInventory = "inventory"

// Kinds of an inventory check on an original carry. All but unexplained
// are notes, since nothing of the original is missing.
const (
	// InventoryDrop says the destination's own policy omits it.
	InventoryDrop = "classified-drop"
	// InventoryUpstream says the new upstream already has its change.
	InventoryUpstream = "already-upstream"
	// InventoryFolded says another landed commit holds its change.
	InventoryFolded = "folded"
	// InventoryUndone says a later commit undid it before the sync.
	InventoryUndone = "undone"
	// InventorySuperseded says later commits replaced all of it before
	// the sync.
	InventorySuperseded = "superseded"
	// InventoryUnexplained says part of it is missing, and names where.
	InventoryUnexplained = "unexplained"
)

// Kinds of an inventory check on a landed commit. It is a flag when no
// original vouches for the commit, and InventoryUnexplained when it says
// none of these.
const (
	// InventorySquash holds the whole change of originals that did not
	// land on their own. It is a note on a commit paired with another
	// original, whose checks cover the rest.
	InventorySquash = "squash"
	// InventoryPick has a subject that names an upstream pull request.
	InventoryPick = "upstream-pick"
	// InventoryModules changes only Go module files and vendored modules.
	InventoryModules = "modules"
	// InventoryNew was written after the destination tip.
	InventoryNew = "new"
)

// Acceptance says which decision accepted a flag, by whom and why.
type Acceptance struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Actor    Actor  `json:"actor"`
}

// Actor is who recorded a decision. Kind is person or agent.
type Actor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Kind  string `json:"kind"`
}

// Decision kinds.
const (
	DecisionDrop    = "drop"
	DecisionResolve = "resolve"
	DecisionAccept  = "accept"
	// DecisionArrange reorders, squashes and rewords the carries' commits.
	DecisionArrange = "arrange"
)

// Arrangement operations, as a todo line names them.
const (
	ArrangePick   = "pick"
	ArrangeReword = "reword"
	ArrangeSquash = "squash"
	ArrangeFixup  = "fixup"
)

// ArrangeEntry places one carry in an arrangement. Pick keeps it as its
// own commit and reword gives that commit Message. Squash folds it into
// the commit before it and appends its message; fixup folds it in and
// discards its message.
type ArrangeEntry struct {
	Op      string `json:"op"`
	Carry   string `json:"carry"`
	Message string `json:"message,omitempty"`
}

// Arrangement is the order and shape of the written commits. Every carry
// replays, and is verified, on its own; only the commits differ.
type Arrangement struct {
	Entries []ArrangeEntry `json:"entries"`
}

// Decision statuses. Only an active decision affects the result.
const (
	DecisionActive     = "active"
	DecisionStale      = "stale"
	DecisionSuperseded = "superseded"
	DecisionUndone     = "undone"
)

// Decision is one recorded choice about an original carry. A resolution
// applies only on the parent tree it was made on, and an acceptance only
// to the flag ID it names. Both go stale when that input changes.
type Decision struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Carry   string `json:"carry"`
	Subject string `json:"subject"`
	// ParentTree is the replayed parent the decision was made on.
	ParentTree string `json:"parent_tree,omitempty"`
	// Tree is the saved resolution, or the result tree an acceptance saw.
	Tree string `json:"tree,omitempty"`
	// Saved is the ref that keeps Tree from garbage collection.
	Saved  string `json:"saved,omitempty"`
	Flag   *Check `json:"flag,omitempty"`
	Reason string `json:"reason,omitempty"`
	Actor  Actor  `json:"actor"`
	// Diff is the change a drop omits, cut at a size limit. A resolution
	// keeps its change in Saved instead.
	Diff   string `json:"diff,omitempty"`
	Status string `json:"status"`
	// Note says why a decision is stale or superseded.
	Note string `json:"note,omitempty"`
	// FoldedIn are commits edit --fold-in applied before this resolution.
	FoldedIn []string `json:"folded_in,omitempty"`
	// Rules are the applied path rules from the carry whose settled paths
	// this resolution kept unchanged.
	Rules []PathRule `json:"rules,omitempty"`
	// Arrangement is an arrange decision's order, squashes and messages.
	Arrangement *Arrangement `json:"arrangement,omitempty"`
}

// NotReported is the note of an acceptance whose finding is gone.
const NotReported = "the finding is no longer reported, so nothing is needed"

// Settled reports whether d is an acceptance that went stale because its
// finding is gone. It asks for nothing.
func (d Decision) Settled() bool {
	return d.Kind == DecisionAccept && d.Status == DecisionStale && d.Note == NotReported
}

// Repair is the carry open in a repair worktree.
type Repair struct {
	Carry   string `json:"carry"`
	Subject string `json:"subject"`
	// Worktree is the absolute path of the registered Git worktree.
	Worktree string `json:"worktree"`
	// Start is the commit its HEAD started at, the replayed parent.
	Start      string `json:"start"`
	ParentTree string `json:"parent_tree"`
	// InitialTree is what next wrote there, conflict markers included.
	InitialTree string `json:"initial_tree"`
	// Conflicted are the paths next or edit --fold-in left as unmerged
	// index entries.
	Conflicted []string `json:"conflicted,omitempty"`
	// FoldedIn are commits edit --fold-in applied to the worktree, and
	// FoldTree is the tree it wrote there.
	FoldedIn []string `json:"folded_in,omitempty"`
	FoldTree string   `json:"fold_tree,omitempty"`
}

// Stop modes for replay --stop-at.
const (
	StopConflicts = "conflicts"
	StopAll       = "all"
	StopCarry     = "carry"
)

// Stop is where replay --stop-at paused so a maintainer can step through
// carries. Mode is conflicts, all or carry. Target is the carry that
// carry mode stops at. At is the carry the replay is stopped at; the
// carries after it are replayed provisionally and are replayed again
// after each step.
type Stop struct {
	Mode   string `json:"mode"`
	Target string `json:"target,omitempty"`
	At     string `json:"at,omitempty"`
}

// Arg is the --stop-at value that asked for this stop.
func (s *Stop) Arg() string {
	if s.Mode == StopCarry {
		return short(s.Target)
	}
	return s.Mode
}

// Focus is the evidence about one carry that next, show, drop and
// status print. It is not saved.
type Focus struct {
	Carry        string       `json:"carry"`
	Subject      string       `json:"subject"`
	Body         string       `json:"body,omitempty"`
	Position     int          `json:"position"`
	Outcome      CarryOutcome `json:"outcome"`
	Worktree     string       `json:"worktree,omitempty"`
	Paths        []string     `json:"paths,omitempty"`
	OriginalDiff string       `json:"original_diff"`
	Upstream     []string     `json:"upstream_commits,omitempty"`
	Dependents   []string     `json:"dependents,omitempty"`
	Checks       []Check      `json:"checks"`
	Triage       *Triage      `json:"triage,omitempty"`
	Rules        []PathRule   `json:"rules,omitempty"`
	Decisions    []Decision   `json:"decisions,omitempty"`
	// Unsaved lists worktree changes the session has not saved yet, since
	// next or the last continue, as git status shows them.
	Unsaved []string `json:"unsaved,omitempty"`
	// Untracked lists files continue leaves out until they are staged.
	Untracked []string `json:"untracked,omitempty"`
}

// Kind of a planned carry.
const (
	KindCommit    = "commit"
	KindRecovered = "recovered-merge"
	// KindFolded is a merge as one carry, with those commits before it that
	// cannot be picked one after the other. SHA is the merge, and BaseTree
	// is what the carries before it give.
	KindFolded = "folded-merge"
	// KindMerge is the one carry of a strategy: merge plan: downstream's
	// whole delta since the merge base, from BaseTree to the destination
	// tip's Tree. Replaying it onto upstream is Git's 3-way merge.
	KindMerge = "merge"
)

// Carry is one downstream change in replay order.
type Carry struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	Kind    string `json:"kind"`
	// Phase is 1 for the previous sync PR's carries and 2 for the rest.
	Phase            int    `json:"phase"`
	FirstParentIndex int    `json:"first_parent_index"`
	TopoIndex        int    `json:"topo_index"`
	BaseTree         string `json:"base_tree"`
	Tree             string `json:"tree"`
	Reason           string `json:"reason"`
	// Tag is classify's verdict: carry, drop, upstream-pr or untagged.
	// A drop replays in the reproduction check and is omitted after it.
	Tag string `json:"tag,omitempty"`
	// PRs are an upstream-pr carry's pull request numbers.
	PRs []int `json:"prs,omitempty"`
	// Classified says which classify entry decided Tag.
	Classified string `json:"classified,omitempty"`
	// AbsorbedPR is the first of an upstream-pr carry's PRs that onto
	// merged, and AbsorbedBy the commit in onto that merged it.
	AbsorbedPR int    `json:"absorbed_pr,omitempty"`
	AbsorbedBy string `json:"absorbed_by,omitempty"`
	// Reverted says which of an upstream-pr carry's PRs onto merged and
	// then reverted, so that the carry stays.
	Reverted string `json:"reverted,omitempty"`
	// Folds are the changes a KindFolded carry stands for, each classified
	// on its own: commits, and what merges among them changed themselves.
	Folds []Carry `json:"folds,omitempty"`
}

// FoldedCommits are the commits a KindFolded carry stands for, without what
// merges among them changed themselves.
func (c Carry) FoldedCommits() []Carry {
	var cs []Carry
	for _, x := range c.Folds {
		if x.Kind == KindCommit {
			cs = append(cs, x)
		}
	}
	return cs
}

// Omitted reports whether the policy leaves this carry out of the sync.
func (c Carry) Omitted() bool { return c.Tag == policy.TagDrop || c.Absorbed() }

// Absorbed reports whether upstream merged a PR this upstream-pr carry
// adapts, so the sync omits it after the reproduction check.
func (c Carry) Absorbed() bool { return c.Tag == policy.TagUpstreamPR && c.AbsorbedBy != "" }

// Label renders a carry's tag for people, as in upstream-pr(#12, #34).
func (c Carry) Label() string {
	if c.Tag != policy.TagUpstreamPR || len(c.PRs) == 0 {
		return c.Tag
	}
	ns := make([]string, len(c.PRs))
	for i, n := range c.PRs {
		ns[i] = "#" + strconv.Itoa(n)
	}
	return c.Tag + "(" + strings.Join(ns, ", ") + ")"
}

// Plan is the pinned replay plan. Under strategy: merge, SourceOld is the
// merge base and Carries holds the one KindMerge carry.
type Plan struct {
	Strategy     string   `json:"strategy"`
	SourceOld    string   `json:"source_old"`
	SourceNew    string   `json:"source_new"`
	DestTip      string   `json:"dest_tip"`
	PreviousSync string   `json:"previous_sync,omitempty"`
	LandingMerge string   `json:"landing_merge,omitempty"`
	Bridge       string   `json:"bridge,omitempty"`
	Carries      []Carry  `json:"carries"`
	Reproduction Check    `json:"reproduction"`
	Explain      []string `json:"explain,omitempty"`
	// Absorbed maps each PR an upstream-pr carry names to the commit in
	// SourceNew that merged it, for the PRs onto merged.
	Absorbed map[int]string `json:"absorbed,omitempty"`
}

// Merge reports whether the plan merges upstream as one change.
func (p Plan) Merge() bool { return p.Strategy == policy.StrategyMerge }

// Conflict is one conflicted path from Git's replay.
type Conflict struct {
	Path   string   `json:"path"`
	Types  []string `json:"types"`
	Stages []Stage  `json:"stages"`
}

// Stage is one index stage of a conflicted path.
type Stage struct {
	Stage int    `json:"stage"`
	Mode  string `json:"mode"`
	OID   string `json:"oid"`
}

// CarryRef names a carry in a result.
type CarryRef struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// Landed pairs a result with the commit that landed in history.
type Landed struct {
	SHA            string   `json:"sha"`
	TreeEqual      bool     `json:"tree_equal"`
	DifferingPaths []string `json:"differing_paths,omitempty"`
}

// Result is the replay outcome of one carry.
type Result struct {
	Carry       CarryRef     `json:"carry"`
	Outcome     CarryOutcome `json:"outcome"`
	ReplayedSHA string       `json:"replayed_sha,omitempty"`
	ParentTree  string       `json:"parent_tree"`
	FinalTree   string       `json:"final_tree"`
	GitTree     string       `json:"git_tree,omitempty"`
	Conflicts   []Conflict   `json:"conflicts"`
	BlockedBy   []string     `json:"blocked_by"`
	Checks      []Check      `json:"checks"`
	Evidence    string       `json:"evidence,omitempty"`
	// Rules lists the policy rules matched on conflicted paths.
	Rules []PathRule `json:"rules,omitempty"`
	// Diff is the omitted change of a carry classify dropped, cut at a
	// size limit.
	Diff   string  `json:"diff,omitempty"`
	Landed *Landed `json:"landed,omitempty"`
	// SquashedInto is the original carry whose commit this carry folds
	// into under an arrangement, by squash or fixup.
	SquashedInto string `json:"squashed_into,omitempty"`
	// ArrangeOp is reword, squash or fixup when an arrangement shapes
	// this carry's commit.
	ArrangeOp string `json:"arrange_op,omitempty"`
	// RewordedSubject is the first line of a reworded commit's message:
	// one an arrangement wrote, or one an audited commit landed under.
	RewordedSubject string `json:"reworded_subject,omitempty"`
}

// PathRule is one policy rule applied, or found inapplicable, on one
// conflicted path.
type PathRule struct {
	Path string `json:"path"`
	Rule string `json:"rule"`
	// Line is the rule's line in the policy file.
	Line int `json:"line"`
	// Applied is false when the rule matched but could not settle the
	// path, which stays a conflict.
	Applied  bool   `json:"applied"`
	Evidence string `json:"evidence"`
	// UpstreamDelta is what upstream and earlier carries changed on an
	// owned path, which the fork's version replaces, cut at a size limit.
	UpstreamDelta string `json:"upstream_delta,omitempty"`
}

// Committer is the pinned identity for commits the tool writes.
type Committer struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

// Inputs are everything that determines the result.
type Inputs struct {
	DestTip string `json:"dest_tip"`
	Onto    string `json:"onto"`
	OntoArg string `json:"onto_arg,omitempty"`
	// DestBranch is the branch the sync ran on, which names the
	// destination in a strategy: merge commit. Replay leaves it empty.
	DestBranch   string        `json:"dest_branch,omitempty"`
	Committer    Committer     `json:"committer"`
	MergeOptions []string      `json:"merge_options"`
	GitVersion   string        `json:"git_version"`
	Policy       policy.Policy `json:"policy"`
	ForceRebase  bool          `json:"force_rebase,omitempty"`
	// ExcludeCommits are carries the sync command omitted before replay.
	ExcludeCommits []string `json:"exclude_commits,omitempty"`
}

// Preparation statuses beyond a command's own, such as failed or
// timed-out: committed wrote a trailing commit, empty changed nothing,
// and not-run says why the command was held back.
const (
	PrepCommitted = "committed"
	PrepEmpty     = "empty"
	PrepNotRun    = "not-run"
)

// Prep is one preparation command's run on the candidate: regenerate,
// then refresh, each in a fresh checkout of the commit before it.
type Prep struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	Status  string `json:"status"`
	// Parent is the commit the command ran on; for regenerate it is the
	// pre-generation tree verify --regenerate starts from.
	Parent string `json:"parent,omitempty"`
	// Commit is the trailing commit it wrote, when it changed anything.
	Commit   string   `json:"commit,omitempty"`
	Subject  string   `json:"subject,omitempty"`
	Evidence string   `json:"evidence"`
	Output   []string `json:"output,omitempty"`
}

// IgnoredMark comes before each sentence about ignored files in the
// evidence of a command that ran. How the command ended comes first and
// does not contain it.
const IgnoredMark = ". "

// Ignored says which files matched by .gitignore the command's commit has,
// and which it left out, or nothing.
func (p Prep) Ignored() string {
	if !p.Ran() {
		return ""
	}
	_, files, _ := strings.Cut(p.Evidence, IgnoredMark)
	return files
}

// Ran reports whether the command ran to completion.
func (p Prep) Ran() bool { return p.Status == PrepCommitted || p.Status == PrepEmpty }

// Comparison summarizes replay --sync against what landed.
type Comparison struct {
	SyncMerge         string   `json:"sync_merge"`
	LandedTip         string   `json:"landed_tip"`
	Matched           int      `json:"matched"`
	SameTree          int      `json:"same_tree"`
	UnmatchedOriginal []string `json:"unmatched_original"`
	UnmatchedLanded   []Result `json:"unmatched_landed"`
}

// Kinds of SyncCommit.
const (
	// SyncRegenerate and SyncRefresh are commits rebasebot wrote from the
	// policy's commands.
	SyncRegenerate = "regenerate"
	SyncRefresh    = "refresh"
	// SyncFollowUp is a commit someone pushed to the sync's PR.
	SyncFollowUp = "follow-up"
	// SyncUpdate is a merge made in the sync's PR, such as one that
	// brings the PR up to date with its branch.
	SyncUpdate = "merge"
)

// SyncCommit is a commit after a past sync merge that belongs to the sync.
type SyncCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	Kind    string `json:"kind"`
}

// Landing says how a past merge sync reached its branch, which parent of
// its merge is the destination, and which later commits belong to it.
type Landing struct {
	// Branch is the branch whose history shows the landing. It is empty
	// when no branch holds the merge and --landed named its tip.
	Branch string `json:"branch,omitempty"`
	// Merge is the merge that brought the sync's PR into the branch. It
	// is empty when the sync merge sits on the branch's own line.
	Merge string `json:"merge,omitempty"`
	// Via is the merge on Branch's own line that brought in the line
	// Merge is on, as when a release branch merged main.
	Via string `json:"via,omitempty"`
	// Tip is the last commit of the sync, or the sync merge itself.
	Tip string `json:"tip"`
	// Destination says what in the history tells the destination parent
	// from the upstream one.
	Destination string `json:"destination"`
	// Base is the destination commit the sync's tip was last brought up
	// to date with, when that is newer than the merge's own parent.
	Base string `json:"base,omitempty"`
	// Commits are the sync's commits after its merge, oldest first.
	Commits []SyncCommit `json:"commits"`
	// NextSync is a later merge of upstream in the same PR. It is a sync
	// of its own, so this one ends before it.
	NextSync string `json:"next_sync,omitempty"`
	// Later counts the commits after the sync on the line it landed on.
	// They are ordinary later work, which the audit leaves out.
	Later int `json:"later"`
}

// LandingMerge is a merge through which a past sync reached its branch.
type LandingMerge struct {
	SHA string `json:"sha"`
	// Before is the branch before the merge, and Tip what the merge
	// brought in: the sync, or the branch it had landed on.
	Before string `json:"before"`
	Tip    string `json:"tip"`
	// Own says that the merge is the one Git itself makes of its parents.
	// Any other is checked as a sync's merge is, with Tip in the place of
	// upstream and what Before had gained in the place of the carry.
	Own      bool    `json:"own"`
	Evidence string  `json:"evidence"`
	Checks   []Check `json:"checks,omitempty"`
}

// Session locates saved local state.
type Session struct {
	ID  string `json:"id"`
	Dir string `json:"dir"`
	Ref string `json:"ref,omitempty"`
}

// Action is a next step the user can run now.
type Action struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Report is the single result of every command.
type Report struct {
	Version   int      `json:"version"`
	Command   string   `json:"command"`
	Outcome   Outcome  `json:"outcome"`
	Reason    string   `json:"reason"`
	Inputs    Inputs   `json:"inputs"`
	Plan      Plan     `json:"plan"`
	Results   []Result `json:"results"`
	SyncMerge string   `json:"sync_merge,omitempty"`
	Head      string   `json:"head"`
	FinalTree string   `json:"final_tree"`
	// StepsCommit holds the trees between carries that an arrangement
	// folds into one commit, which no commit on the branch holds.
	StepsCommit string `json:"steps_commit,omitempty"`
	// RegenCommit and RefreshCommit are the trailing preparation commits,
	// and Preparation records how each command ran or why it did not.
	RegenCommit   string  `json:"regen_commit,omitempty"`
	RefreshCommit string  `json:"refresh_commit,omitempty"`
	Preparation   []Prep  `json:"preparation,omitempty"`
	FinalChecks   []Check `json:"final_checks"`
	// Analysis and Triage are the policy's optional advisory commands.
	// Nothing they say changes the outcome.
	Analysis   *Analysis   `json:"analysis,omitempty"`
	Triage     []Triage    `json:"triage,omitempty"`
	Comparison *Comparison `json:"comparison,omitempty"`
	// Landing is set for audit and replay --sync of a past merge sync.
	Landing *Landing `json:"landing,omitempty"`
	// LandedBy is set for audit --sync: the merges through which the sync
	// reached its branch, the one that landed its PR last.
	LandedBy  []LandingMerge `json:"landed_by,omitempty"`
	Session   *Session       `json:"session,omitempty"`
	Published bool           `json:"published"`
	Decisions []Decision     `json:"decisions,omitempty"`
	Repair    *Repair        `json:"repair,omitempty"`
	Stop      *Stop          `json:"stop,omitempty"`
	// Publication is the session's publish target and last publication.
	Publication *Publication `json:"publication,omitempty"`
	// Publish says what this publish, push or sync --to did. It is not
	// saved.
	Publish *PublishResult `json:"publish,omitempty"`
	// Summary and Focus describe what this command did. They are not saved.
	Summary     []string `json:"summary,omitempty"`
	Focus       *Focus   `json:"focus,omitempty"`
	NextActions []Action `json:"next_actions"`
}

// Worst returns the most severe level in checks.
func Worst(checks []Check) Level {
	w := Pass
	rank := map[Level]int{Pass: 0, Note: 1, Flag: 2, Fail: 3}
	for _, c := range checks {
		if rank[c.Result] > rank[w] {
			w = c.Result
		}
	}
	return w
}

// Decide derives the outcome from the plan, results and checks. It is the
// only place that turns findings into a verdict, so no caller can report
// ready while work is pending or a check is not clear.
func (r *Report) Decide() {
	if r.Outcome == Error {
		return
	}
	// Up to date means nothing was planned. Once a plan or a replay ran,
	// only its findings decide.
	if r.Outcome == UpToDate && r.Plan.Reproduction.Name == "" && len(r.Results) == 0 {
		return
	}
	var pending []string
	flagged, commits := 0, 0
	tally := func(cs []Check) bool {
		n := 0
		for _, c := range cs {
			if c.Open() {
				n++
			}
		}
		flagged += n
		return n > 0
	}
	tally([]Check{r.Plan.Reproduction})
	results := r.Results
	if r.Comparison != nil {
		results = append(slices.Clip(results), r.Comparison.UnmatchedLanded...)
	}
	for _, res := range results {
		if res.Outcome == Pending {
			pending = append(pending, res.Carry.SHA)
		}
		if tally(res.Checks) {
			commits++
		}
	}
	var where []string
	if commits > 0 {
		where = append(where, plural(commits, "commit", "commits"))
	}
	if tally(r.FinalChecks) {
		where = append(where, "the final tree")
	}
	landings := 0
	for _, m := range r.LandedBy {
		if tally(m.Checks) {
			landings++
		}
	}
	if landings > 0 {
		where = append(where, plural(landings, "landing merge", "landing merges"))
	}
	switch {
	case r.Plan.Reproduction.Result == Fail:
		r.Outcome = NeedsResolver
		r.Reason = "the plan does not reproduce the destination branch"
	case len(pending) > 0 && r.Plan.Merge():
		r.Outcome = NeedsResolver
		r.Reason = "the merge has " + plural(len(r.Results[0].Conflicts), "unresolved conflicted path", "unresolved conflicted paths")
	case len(pending) > 0:
		r.Outcome = NeedsResolver
		r.Reason = plural(len(pending), "carry has", "carries have") + " unresolved conflicts"
	case r.Stop != nil && r.Stop.At != "":
		r.Outcome = NeedsResolver
		r.Reason = "the replay stopped at " + short(r.Stop.At) + " for review (--stop-at " + r.Stop.Arg() + ")"
	case flagged > 0:
		r.Outcome = VerificationFailed
		r.Reason = "review " + plural(flagged, "finding", "findings")
		if len(where) > 0 {
			r.Reason += " on " + strings.Join(where, " and ")
		}
	case len(r.Results) == 0 && r.RefreshCommit != "" && r.SyncMerge == "":
		r.Outcome = Ready
		r.Reason = "the destination already contains onto, and the refresh commit passed every check"
	case len(r.Results) == 0 && r.Command != "audit":
		r.Outcome = Ready
		r.Reason = "no carries to replay"
	default:
		r.Outcome = Ready
		r.Reason = "all checks passed"
	}
}

// Counts tallies results by outcome.
func (r *Report) Counts() map[CarryOutcome]int {
	m := map[CarryOutcome]int{}
	for _, res := range r.Results {
		m[res.Outcome]++
	}
	return m
}

// SortedKeys returns map keys in order.
func SortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
