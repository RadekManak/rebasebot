package engine

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// VerifyPROptions are the choices of verify --pr.
type VerifyPROptions struct {
	ForgeDir string
	// DryRun reruns the checks and posts nothing.
	DryRun bool
	// Regenerate also reruns regenerate and diffs its output.
	Regenerate bool
	// GitHub names a GitHub App; without one a token is used.
	GitHub github.Credentials
}

// VerifyPR reruns every check of an open PR from its published session,
// in any checkout, and posts the rebasebot check on the head its branch
// has now. It reads the session into a temporary ref namespace that it
// deletes before returning, and never saves or moves a local session. It
// fails closed when the PR has no record or any pinned input is missing.
// A branch someone moved since the last publication is needs-resolver,
// and the check names the commits no carry accounts for.
func VerifyPR(dir, url string, o VerifyPROptions) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	if main, err := mainWorktree(g); err == nil {
		g.Dir = main
	}
	unlock, err := lockSessions(g)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pr, ep, baseRepo, err := openPR(g, url, ResumeOptions{ForgeDir: o.ForgeDir, GitHub: o.GitHub})
	if err != nil {
		return nil, err
	}
	if pr.State != forge.Open {
		return nil, fmt.Errorf("PR #%d is %s; verify --pr checks only open PRs", pr.Number, pr.State)
	}
	rec, err := forge.ParseRecord(pr.Body)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("PR #%d has no rebasebot record, so rebasebot did not publish it; nothing to verify", pr.Number)
	}
	remote, branch, base := ep.remote, pr.HeadBranch, pr.BaseBranch
	refs, err := lsRemote(g, ep.env, remote, branchRef(branch), branchRef(base), recordRef(branch))
	if err != nil {
		return nil, err
	}
	if refs[branchRef(branch)] == "" {
		return nil, fmt.Errorf("the PR branch %s is gone from %s; nothing to verify", branch, remote)
	}
	recSHA := refs[recordRef(branch)]
	if recSHA == "" {
		return nil, fmt.Errorf("the session record %s is missing from %s, so the published session of PR #%d cannot be identified; nothing verified; run rebasebot publish from a checkout that still holds the session to restore it", recordRef(branch), remote, pr.Number)
	}
	m, err := readManifest(g, ep.env, remote, recordRef(branch), recSHA)
	if err != nil {
		return nil, err
	}
	if m.Branch != branch || m.Base != base {
		return nil, fmt.Errorf("the published session targets %s into %s, but PR #%d is %s into %s; nothing verified", m.Branch, m.Base, pr.Number, branch, base)
	}
	pinned, err := lsRemote(g, ep.env, remote, syncPrefix(m.SyncID)+"*")
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, ref := range report.SortedKeys(m.Inputs) {
		if pinned[ref] != m.Inputs[ref] {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		return nil, &AmbiguousError{
			Msg: fmt.Sprintf("the published session of PR #%d is incomplete: %s %s missing from %s; nothing verified and nothing passes on incomplete evidence",
				pr.Number, strings.Join(missing, ", "), map[bool]string{true: "is", false: "are"}[len(missing) == 1], remote),
			Choices: []report.Action{
				{Command: "rebasebot publish", Description: "restore the refs from a checkout that still holds session " + m.SyncID + ", then verify again"},
				{Command: "git push " + quote(remote) + " " + m.Inputs[missing[0]] + ":" + missing[0], Description: "or push the commit back by hand from a checkout that has it"},
			}}
	}

	// The session lands in a namespace of its own, so the refs of a
	// local session for the same sync stay as they are.
	tmp := fmt.Sprintf("%s%d-%d/", verifyPRRefs, os.Getpid(), time.Now().UnixNano())
	defer dropRefs(g, tmp)
	specs := []string{"+" + branchRef(branch) + ":" + tmp + "head"}
	if refs[branchRef(base)] != "" && refs[branchRef(branch)] != m.PublishedHead {
		specs = append(specs, "+"+branchRef(base)+":"+tmp+"base")
	}
	for _, ref := range report.SortedKeys(m.Inputs) {
		specs = append(specs, "+"+ref+":"+tmp+strings.TrimPrefix(ref, "refs/"))
	}
	if _, err := g.RunEnv(ep.env, nil, append([]string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", remote}, specs...)); err != nil {
		return nil, fmt.Errorf("cannot fetch the published session of PR #%d from %s: %w", pr.Number, remote, err)
	}
	observed, err := g.Commit(tmp + "head")
	if err != nil {
		return nil, err
	}
	for _, ref := range report.SortedKeys(m.Inputs) {
		if got, err := g.Commit(tmp + strings.TrimPrefix(ref, "refs/")); err != nil || got != m.Inputs[ref] {
			return nil, fmt.Errorf("%s on %s changed while it was read; nothing verified; rerun the same command", ref, remote)
		}
	}
	r := m.Session
	for _, sha := range sessionCommits(r, m) {
		if _, err := g.Run(nil, []string{"cat-file", "-e", sha + "^{commit}"}); err != nil {
			return nil, fmt.Errorf("the published session of PR #%d names commit %s, which the fetched inputs do not contain; nothing verified", pr.Number, short(sha))
		}
	}
	r.Command = "verify"
	r.Publication = &report.Publication{Remote: remote, Branch: branch, Base: base, Repo: ep.repo, BaseRepo: baseRepo, ForgeDir: o.ForgeDir, PR: pr.URL, Number: pr.Number,
		SyncID: m.SyncID, Revision: m.Revision, PublishedHead: m.PublishedHead, Manifest: recSHA, Content: contentOf(g, recSHA), ExpectedHead: observed, Shape: m.Shape}
	r.Published = true
	g.AttrSource = r.Inputs.DestTip
	if err := checkSavedPolicy(g, r); err != nil {
		return nil, err
	}
	if o.Regenerate && r.Inputs.Policy.Regenerate == nil {
		return nil, fmt.Errorf("the destination's %s sets no regenerate command, so verify --regenerate has nothing to rerun", policy.File)
	}
	if observed == m.PublishedHead {
		if err := recheck(g, r, observed, o.Regenerate); err != nil {
			return nil, err
		}
	} else {
		// A base branch that is gone has no commits to leave out.
		baseSHA, _ := g.Commit(tmp + "base")
		if err := moved(g, r, m.PublishedHead, observed, baseSHA); err != nil {
			return nil, err
		}
	}

	f, err := prForge(url, o)
	if err != nil {
		return nil, err
	}
	cr := checkRun(r, observed, pr.URL)
	posted, err := forge.Post(f, cr, o.DryRun)
	if err != nil {
		return nil, fmt.Errorf("the checks ran, but posting the %s check failed; rerun the same command: %w", forge.CheckName, err)
	}
	r.Publish = &report.PublishResult{DryRun: o.DryRun, Action: "verified", Target: remote + "/" + branch, Head: observed, Shape: m.Shape, Revision: m.Revision, Manifest: recSHA,
		PR:    &report.PRState{URL: pr.URL, Number: pr.Number, Action: "unchanged", State: string(pr.State), Draft: pr.Draft, Title: pr.Title},
		Check: &report.CheckState{Name: cr.Name, HeadSHA: cr.HeadSHA, Conclusion: string(cr.Conclusion), Posted: posted}}
	verifySummary(r, pr, cr, posted, o.DryRun)
	return r, nil
}

// verifyPRRefs holds the published session VerifyPR reads, while it runs.
const verifyPRRefs = "refs/rebasebot/verify-pr/"

// sessionCommits are the commits a published session names. Each must
// be present before anything is checked.
func sessionCommits(r *report.Report, m *manifest) []string {
	var need []string
	for _, c := range r.Plan.Carries {
		need = append(need, c.SHA)
	}
	need = append(need, r.Head, r.Inputs.DestTip, r.Inputs.Onto, m.PublishedHead)
	if r.Plan.SourceOld != "" {
		need = append(need, r.Plan.SourceOld)
	}
	for _, p := range r.Preparation {
		if p.Parent != "" {
			need = append(need, p.Parent)
		}
		if p.Commit != "" {
			need = append(need, p.Commit)
		}
	}
	for _, ref := range report.SortedKeys(m.Saved) {
		need = append(need, m.Saved[ref])
	}
	if r.StepsCommit != "" {
		need = append(need, r.StepsCommit)
	}
	return need
}

// recheck reruns every check of the published session on head, the
// branch head it published, and decides the outcome.
func recheck(g git.Repo, r *report.Report, head string, regenerate bool) (err error) {
	if r.Head == "" {
		return fmt.Errorf("the published session %s has no head; the record is damaged; nothing verified", r.Session.ID)
	}
	if r.FinalTree, err = g.Tree(r.Head); err != nil {
		return err
	}
	got, err := g.Tree(head)
	if err != nil {
		return err
	}
	if got != r.FinalTree {
		return fmt.Errorf("the published head %s does not hold the tree of session head %s; the published session is damaged; nothing verified", short(head), short(r.Head))
	}
	defer dropStaging(g, r)
	before := r.Head
	r.Outcome, r.Reason = "", ""
	if err := checkAll(g, r, nil); err != nil {
		return err
	}
	if r.Head != before {
		return fmt.Errorf("verifying PR session %s ran preparation commands its publication had not run, so the published head is not what the checks cover; nothing posted; run rebasebot resume and rebasebot publish to publish the prepared head", r.Session.ID)
	}
	if regenerate {
		c, err := reproduceRegen(g, r)
		if err != nil {
			return err
		}
		r.FinalChecks = append(r.FinalChecks, c)
		if err := applyAcceptances(g, r); err != nil {
			return err
		}
	}
	r.Decide()
	if r.Outcome != report.Ready {
		r.NextActions = []report.Action{{Command: "rebasebot resume " + quote(r.Publication.PR), Description: "rebuild the session here and work on what the checks found"}}
	}
	return nil
}

// moved records that the PR branch is no longer the head rebasebot
// published. Its checks no longer describe the branch, so the PR needs a
// resolver to fold each new commit into a carry and publish again. base is
// the tip of the PR's base branch, or "".
func moved(g git.Repo, r *report.Report, published, observed, base string) error {
	byHand, err := findHandPushed(g, r, published, observed, base, publishedCarries(r))
	if err != nil {
		return err
	}
	us := byHand.unmapped
	r.Publication.Unmapped = us
	r.Summary = append(r.Summary, byHand.lines...)
	r.Outcome = report.NeedsResolver
	switch {
	case len(us) > 0:
		r.Reason = fmt.Sprintf("%s on the PR branch %s not part of any carry", plural(len(us), "commit", "commits"), map[bool]string{true: "is", false: "are"}[len(us) == 1])
	case byHand.rewritten:
		r.Reason = fmt.Sprintf("the PR branch was rewritten: the published head %s is no longer on it", short(published))
	default:
		r.Reason = fmt.Sprintf("the PR branch moved from the published head %s to %s", short(published), short(observed))
	}
	r.NextActions = []report.Action{{Command: "rebasebot resume " + quote(r.Publication.PR), Description: "rebuild the session here with the commits on the branch"}}
	for _, u := range us {
		for _, c := range u.Candidates {
			r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot edit " + short(c) + " --fold-in " + short(u.SHA),
				Description: fmt.Sprintf("then fold %s · %s into %s, run rebasebot continue and rebasebot publish", short(u.SHA), u.Subject, short(c))})
		}
	}
	return nil
}

// prForge opens the forge that holds the PR at url.
func prForge(url string, o VerifyPROptions) (forge.Forge, error) {
	if base, _, ok := github.ParsePR(url); ok {
		return github.Open(base, o.GitHub)
	}
	repo, _, err := local.ParseURL(url)
	if err != nil {
		return nil, err
	}
	return local.Open(repo, o.ForgeDir)
}

// dropRefs deletes every ref under prefix.
func dropRefs(g git.Repo, prefix string) {
	refs, err := g.Lines("for-each-ref", "--format=%(refname)", prefix)
	if err != nil || len(refs) == 0 {
		return
	}
	var b strings.Builder
	for _, ref := range refs {
		fmt.Fprintf(&b, "delete %s\n", ref)
	}
	g.Run([]byte(b.String()), []string{"update-ref", "--no-deref", "--stdin"})
}

// verifySummary says what verify --pr found and posted.
func verifySummary(r *report.Report, pr *forge.PR, cr forge.CheckRun, posted, dryRun bool) {
	pub, byHand := r.Publication, r.Summary
	r.Summary = append([]string(nil), fmt.Sprintf("Verified PR #%d (%s), revision %d, from its published session. The branch %s/%s is at %s.", pr.Number, pr.URL, pub.Revision, pub.Remote, pub.Branch, short(pub.ExpectedHead)))
	if pub.ExpectedHead != pub.PublishedHead {
		r.Summary = append(r.Summary, fmt.Sprintf("Revision %d published %s; its checks do not cover the commits pushed since, so none were rerun.", pub.Revision, short(pub.PublishedHead)))
	}
	r.Summary = append(r.Summary, byHand...)
	for _, u := range pub.Unmapped {
		r.Summary = append(r.Summary, unmappedLine(u))
	}
	switch {
	case dryRun && posted:
		r.Summary = append(r.Summary, fmt.Sprintf("Would post the %s check (%s) on %s. Nothing posted.", cr.Name, cr.Conclusion, short(cr.HeadSHA)))
	case dryRun:
		r.Summary = append(r.Summary, fmt.Sprintf("The %s check on %s already says this. Nothing posted.", cr.Name, short(cr.HeadSHA)))
	case posted:
		r.Summary = append(r.Summary, fmt.Sprintf("Posted the %s check (%s) on %s.", cr.Name, cr.Conclusion, short(cr.HeadSHA)))
	default:
		r.Summary = append(r.Summary, fmt.Sprintf("The %s check on %s already says this.", cr.Name, short(cr.HeadSHA)))
	}
	r.Summary = append(r.Summary, "No local session or ref changed.")
}
