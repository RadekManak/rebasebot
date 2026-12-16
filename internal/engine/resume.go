package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// ResumeOptions are the choices of resume.
type ResumeOptions struct {
	// Onto moves the PR onto a newer upstream and rechecks its decisions.
	Onto string
	// Dest moves the PR onto a newer destination commit and rechecks its
	// decisions.
	Dest     string
	ForgeDir string
	// GitHub names a GitHub App; without one a token is used.
	GitHub github.Credentials
}

// maxUnmappedDiff bounds the diff resume shows for each unmapped commit.
const maxUnmappedDiff = 8 << 10

// Resume rebuilds the local session of a published PR, in any checkout,
// including a fresh clone with no saved sessions. It fails closed when
// the published session or any input it pins is missing. A local session
// for the same sync keeps only the decisions that still apply. The
// remote head it reads is the lease for the next publish. The caller's
// worktree is bound to the resumed session, and older sessions for the
// same publish target are removed.
func Resume(dir, url string, o ResumeOptions) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	if main, err := mainWorktree(g); err == nil {
		g.Dir = main
	}
	unlock, err := lockSessions(g)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pr, ep, baseRepo, err := openPR(g, url, o)
	if err != nil {
		return nil, err
	}
	if pr.State != forge.Open {
		return nil, fmt.Errorf("PR #%d is %s; rebasebot resumes only open PRs and never reopens one", pr.Number, pr.State)
	}
	rec, err := forge.ParseRecord(pr.Body)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("PR #%d has no rebasebot record, so rebasebot did not publish it; nothing to resume", pr.Number)
	}
	remote := ep.remote
	branch, base := pr.HeadBranch, pr.BaseBranch
	refs, err := lsRemote(g, ep.env, remote, branchRef(branch), branchRef(base), recordRef(branch), notesRef(base), "refs/rebasebot/sync/*")
	if err != nil {
		return nil, err
	}
	observed, recSHA, baseSHA := refs[branchRef(branch)], refs[recordRef(branch)], refs[branchRef(base)]
	if observed == "" {
		return nil, fmt.Errorf("the PR branch %s is gone from %s; nothing to resume", branch, remote)
	}
	if recSHA == "" {
		return nil, fmt.Errorf("the session record %s is missing from %s, so the published session of PR #%d cannot be identified; run rebasebot publish from a checkout that still holds the session to restore it", recordRef(branch), remote, pr.Number)
	}
	m, err := readManifest(g, ep.env, remote, recordRef(branch), recSHA)
	if err != nil {
		return nil, err
	}
	if m.Branch != branch || m.Base != base {
		return nil, fmt.Errorf("the published session targets %s into %s, but PR #%d is %s into %s; nothing resumed", m.Branch, m.Base, pr.Number, branch, base)
	}
	var missing []string
	for _, ref := range report.SortedKeys(m.Inputs) {
		if refs[ref] != m.Inputs[ref] {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		return nil, &AmbiguousError{
			Msg: fmt.Sprintf("the published session of PR #%d is incomplete: %s %s missing from %s; nothing resumed and nothing passes on incomplete evidence",
				pr.Number, strings.Join(missing, ", "), map[bool]string{true: "is", false: "are"}[len(missing) == 1], remote),
			Choices: []report.Action{
				{Command: "rebasebot publish", Description: "restore the refs from a checkout that still holds session " + m.SyncID + ", then resume again"},
				{Command: "git push " + quote(remote) + " " + m.Inputs[missing[0]] + ":" + missing[0], Description: "or push the commit back by hand from a checkout that has it"},
			}}
	}
	specs := []string{"+" + branchRef(branch) + ":" + prRef(pr.Number)}
	for _, ref := range report.SortedKeys(m.Inputs) {
		specs = append(specs, "+"+ref+":"+ref)
	}
	if refs[notesRef(base)] != "" {
		specs = append(specs, "+"+notesRef(base)+":"+notesRef(base))
	}
	// The base branch is fetched only when it moved or --dest may name
	// it, so status can tell offline that the destination moved.
	fetchBase := baseSHA != "" && (baseSHA != m.Session.Inputs.DestTip || o.Dest != "")
	if fetchBase {
		specs = append(specs, "+"+branchRef(base)+":"+baseRef(pr.Number))
	}
	if _, err := g.RunEnv(ep.env, nil, append([]string{"fetch", "-q", "--no-tags", "--", remote}, specs...)); err != nil {
		return nil, fmt.Errorf("cannot fetch the published session of PR #%d from %s: %w", pr.Number, remote, err)
	}
	r := m.Session
	var need []string
	for _, c := range r.Plan.Carries {
		need = append(need, c.SHA)
	}
	need = append(need, r.Head, r.Inputs.DestTip, r.Inputs.Onto)
	if r.Plan.SourceOld != "" {
		need = append(need, r.Plan.SourceOld)
	}
	for _, pr := range r.Preparation {
		if pr.Parent != "" {
			need = append(need, pr.Parent)
		}
		if pr.Commit != "" {
			need = append(need, pr.Commit)
		}
	}
	for _, c := range m.Saved {
		need = append(need, c)
	}
	if r.StepsCommit != "" {
		need = append(need, r.StepsCommit)
	}
	for _, sha := range need {
		if _, err := g.Run(nil, []string{"cat-file", "-e", sha + "^{commit}"}); err != nil {
			return nil, fmt.Errorf("the published session of PR #%d names commit %s, which the fetched inputs do not contain; nothing resumed", pr.Number, short(sha))
		}
	}
	for ref, c := range m.Saved {
		if _, err := g.Run(nil, []string{"update-ref", ref, c}); err != nil {
			return nil, err
		}
	}
	r.Command = "resume"
	r.Publication = &report.Publication{Remote: remote, Branch: branch, Base: base, Repo: ep.repo, BaseRepo: baseRepo, ForgeDir: o.ForgeDir, PR: pr.URL, Number: pr.Number,
		SyncID: m.SyncID, Revision: m.Revision, PublishedHead: m.PublishedHead, Manifest: recSHA, Content: contentOf(g, recSHA), ExpectedHead: observed, Shape: m.Shape}
	r.Published = true
	g.AttrSource = r.Inputs.DestTip
	if err := checkSavedPolicy(g, r); err != nil {
		return nil, err
	}
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	r.Session.Dir = filepath.Join(root, r.Session.ID)
	var summary []string
	if old, err := read(r.Session.Dir); err == nil {
		sameBase := old.Publication != nil && old.Publication.Manifest == r.Publication.Manifest
		merged, kept := mergeDecisions(r.Decisions, old.Decisions, sameBase)
		if old.Repair != nil && exists(old.Repair.Worktree) && slices.ContainsFunc(r.Results, func(res report.Result) bool { return res.Carry.SHA == old.Repair.Carry }) {
			r.Repair = old.Repair
		}
		a, _ := json.Marshal(merged)
		b, _ := json.Marshal(r.Decisions)
		if string(a) != string(b) {
			r.Decisions = merged
			if err := replayAll(g, r, r.Results); err != nil {
				return nil, err
			}
		} else if err := promote(g, r); err != nil {
			return nil, err
		}
		if kept > 0 {
			summary = append(summary, fmt.Sprintf("Reapplied %s from the local session that the PR did not have yet.", plural(kept, "decision", "decisions")))
		}
		if n := staleCount(r); n > 0 {
			summary = append(summary, fmt.Sprintf("%s no longer %s on the new head; status lists %s.", capital(plural(n, "decision", "decisions")), map[bool]string{true: "applies", false: "apply"}[n == 1], map[bool]string{true: "it", false: "them"}[n == 1]))
		}
	} else if _, serr := os.Stat(r.Session.Dir); serr == nil {
		return nil, fmt.Errorf("%w\nIt may hold decisions, so it was left as is. To resume again, move it aside first: mv %s %s.damaged", err, quote(r.Session.Dir), quote(r.Session.Dir))
	} else if err := promote(g, r); err != nil {
		return nil, err
	}
	from, took, err := takeReplacement(g, r, m.PublishedHead, observed)
	if err != nil {
		return nil, err
	}
	if took != "" {
		summary = append(summary, took)
	}
	if !fetchBase {
		if _, err := g.Run(nil, []string{"update-ref", "-d", baseRef(pr.Number)}); err != nil {
			return nil, err
		}
	}
	if o.Dest != "" || o.Onto != "" {
		before, stale := r.Inputs, staleCount(r)
		if r, err = moveSession(g, r, o.Dest, o.Onto); err != nil {
			return nil, err
		}
		summary = append(summary, movedLines(before, r, staleCount(r)-stale)...)
	}
	var moveDest *report.Action
	if baseSHA != "" && baseSHA != r.Inputs.DestTip {
		if line := destMovedWarning(g, r.Inputs.DestTip, baseSHA, remote+"/"+base, pr.URL); line != "" {
			summary = append(summary, line)
			moveDest = &report.Action{Command: "rebasebot resume " + quote(pr.URL) + " --dest " + baseSHA, Description: "move this session onto the new " + remote + "/" + base}
		}
	}
	us, rewritten, err := findUnmapped(g, r, from, observed)
	if err != nil {
		return nil, err
	}
	r.Publication.Unmapped = us
	r.Publication.PRChecks, r.Publication.PRChecksHead, r.Publication.PRChecksError = nil, observed, ""
	if cs, err := prChecks(url, o, observed); err != nil {
		r.Publication.PRChecksError = err.Error()
	} else {
		r.Publication.PRChecks = cs
	}
	// g runs in the main worktree; the caller's worktree is dir.
	if err := saveAndBind(g, dir, r); err != nil {
		return nil, err
	}
	summary = append(summary, prunedLine(pruneSuperseded(g, dir, r), r.Publication)...)
	resumeSummary(r, pr, summary, rewritten)
	if moveDest != nil {
		r.NextActions = append(r.NextActions, *moveDest)
	}
	return r, nil
}

func prRef(n int) string   { return fmt.Sprintf("refs/rebasebot/pr/%d/head", n) }
func baseRef(n int) string { return fmt.Sprintf("refs/rebasebot/pr/%d/base", n) }

// movedLines says what moveSession moved, from the inputs before, and how
// many decisions went stale on the moved inputs.
func movedLines(before report.Inputs, r *report.Report, stale int) []string {
	destMoved, ontoMoved := r.Inputs.DestTip != before.DestTip, r.Inputs.Onto != before.Onto
	var line, old string
	switch {
	case destMoved && ontoMoved:
		line = fmt.Sprintf("Moved the session from destination %s and upstream %s onto destination %s and upstream %s", short(before.DestTip), short(before.Onto), short(r.Inputs.DestTip), short(r.Inputs.Onto))
		old = "the old destination and upstream"
	case destMoved:
		line = fmt.Sprintf("Moved the session from destination %s onto %s", short(before.DestTip), short(r.Inputs.DestTip))
		old = "the old destination"
	case ontoMoved:
		line = fmt.Sprintf("Moved the session from upstream %s onto %s", short(before.Onto), short(r.Inputs.Onto))
		old = "the old upstream"
	default:
		return nil
	}
	out := []string{fmt.Sprintf("%s as session %s. Nothing pushed.", line, r.Session.ID)}
	if stale > 0 {
		out = append(out, fmt.Sprintf("%s made on %s no longer %s and need%s a new decision.", capital(plural(stale, "decision", "decisions")), old, map[bool]string{true: "applies", false: "apply"}[stale == 1], map[bool]string{true: "s", false: ""}[stale == 1]))
	}
	return out
}

// destMovedWarning says that the destination named label is at target
// past or apart from the session's destination destTip, and how to move
// the session onto it. It says nothing when target is behind destTip.
func destMovedWarning(g git.Repo, destTip, target, label, prURL string) string {
	if behind, err := g.IsAncestor(target, destTip); err != nil || behind {
		return ""
	}
	move := ""
	if prURL != "" {
		move = fmt.Sprintf(" Run rebasebot resume %s --dest %s to move this session onto it.", quote(prURL), target)
	}
	if ahead, err := g.IsAncestor(destTip, target); err != nil {
		return ""
	} else if !ahead {
		return fmt.Sprintf("Warning: destination %s is at %s, which diverged from this session's destination %s.%s", label, short(target), short(destTip), move)
	}
	n, err := g.Out("rev-list", "--count", destTip+".."+target)
	if err != nil {
		return ""
	}
	count, _ := strconv.Atoi(n)
	return fmt.Sprintf("Warning: destination %s moved %s past this session's destination %s (now at %s).%s", label, plural(count, "commit", "commits"), short(destTip), short(target), move)
}

// prChecks reads the CI results on the PR head from the forge, other
// than the rebasebot check. Stage 2 shows them; failing to read them
// never stops a resume.
func prChecks(url string, o ResumeOptions, head string) ([]report.PRCheck, error) {
	var f forge.Forge
	var err error
	if base, _, ok := github.ParsePR(url); ok {
		f, err = github.Open(base, o.GitHub)
	} else if repo, _, perr := local.ParseURL(url); perr != nil {
		return nil, perr
	} else {
		f, err = local.Open(repo, o.ForgeDir)
	}
	if err != nil {
		return nil, err
	}
	cr, ok := f.(forge.ChecksReader)
	if !ok {
		return nil, nil
	}
	cs, err := cr.Checks(head)
	if err != nil {
		return nil, err
	}
	var out []report.PRCheck
	for _, c := range cs {
		out = append(out, report.PRCheck{Name: c.Name, Status: c.Status, Conclusion: c.Conclusion, Summary: c.Summary, URL: c.URL})
	}
	return out, nil
}

// checksLines describes the CI results resume read on the PR head while
// they still describe it: failing checks one per line, then pending ones.
// all adds a line when every check passed or none ran.
func checksLines(pub *report.Publication, all bool) []string {
	if pub == nil || pub.PRChecksHead == "" || pub.PRChecksHead != pub.ExpectedHead {
		return nil
	}
	if pub.PRChecksError != "" {
		return []string{fmt.Sprintf("Could not read the CI checks on the PR head %s: %s. Resume again to retry.", short(pub.PRChecksHead), pub.PRChecksError)}
	}
	var failed, pending []report.PRCheck
	for _, c := range pub.CurrentPRChecks() {
		switch {
		case c.Pending():
			pending = append(pending, c)
		case c.Failed():
			failed = append(failed, c)
		}
	}
	var out []string
	for _, c := range failed {
		line := fmt.Sprintf("CI check %s failed (%s) on the PR head %s", c.Name, c.Conclusion, short(pub.PRChecksHead))
		if c.Summary != "" {
			line += ": " + strings.TrimSuffix(c.Summary, ".")
		}
		line += "."
		if c.URL != "" {
			line += " " + c.URL
		}
		out = append(out, line)
	}
	if len(pending) > 0 {
		names := make([]string, 0, len(pending))
		for _, c := range pending {
			names = append(names, c.Name)
		}
		out = append(out, fmt.Sprintf("%s still running on the PR head %s: %s. Resume again for their results.",
			capital(plural(len(pending), "CI check", "CI checks")), short(pub.PRChecksHead), strings.Join(limit(names, 8), ", ")))
	}
	if all && len(out) == 0 {
		if n := len(pub.PRChecks); n > 0 {
			out = append(out, fmt.Sprintf("%s on the PR head %s passed.", capital(plural(n, "CI check", "CI checks")), short(pub.PRChecksHead)))
		} else {
			out = append(out, fmt.Sprintf("No CI checks reported on the PR head %s.", short(pub.PRChecksHead)))
		}
	}
	return out
}

// remoteFor names the remote whose URL is repo, or repo itself.
func remoteFor(g git.Repo, repo string) (string, error) {
	names, err := g.Lines("remote")
	if err != nil {
		return "", err
	}
	top, err := g.Out("rev-parse", "--show-toplevel")
	if err != nil {
		top = g.Dir
	}
	for _, n := range names {
		u, err := g.Out("remote", "get-url", n)
		if err != nil {
			continue
		}
		if p, ok := local.RepoPath(u, top); ok && p == repo {
			return n, nil
		}
	}
	return repo, nil
}

// mergeDecisions combines the published decisions with a local
// session's. When the local session started from the same published
// manifest and continues its list, the local list wins, statuses
// included. When the PR has moved to a newer revision, published
// statuses win and each local decision the PR lacks is appended with a
// new ID. It returns how many local decisions it added beyond the
// published ones.
func mergeDecisions(pub, mine []report.Decision, sameBase bool) ([]report.Decision, int) {
	same := func(a, b report.Decision) bool {
		fa, fb := "", ""
		if a.Flag != nil {
			fa = a.Flag.ID
		}
		if b.Flag != nil {
			fb = b.Flag.ID
		}
		aa, _ := json.Marshal(a.Arrangement)
		ab, _ := json.Marshal(b.Arrangement)
		return a.Kind == b.Kind && a.Carry == b.Carry && a.ParentTree == b.ParentTree && a.Tree == b.Tree && fa == fb && a.Reason == b.Reason && string(aa) == string(ab)
	}
	prefix := sameBase && len(mine) >= len(pub)
	for i := 0; prefix && i < len(pub); i++ {
		prefix = mine[i].ID == pub[i].ID && same(mine[i], pub[i])
	}
	if prefix {
		return slices.Clone(mine), len(mine) - len(pub)
	}
	out := slices.Clone(pub)
	added := 0
	for _, d := range mine {
		if slices.ContainsFunc(out, func(x report.Decision) bool { return same(x, d) }) {
			continue
		}
		d.ID = fmt.Sprintf("d%d", len(out)+1)
		out = append(out, d)
		added++
	}
	// One arrangement applies: a local one appended after the published
	// one replaces it.
	last := -1
	for k, d := range out {
		if d.Kind == report.DecisionArrange && d.Status == report.DecisionActive {
			if last >= 0 {
				out[last].Status, out[last].Note = report.DecisionSuperseded, "a newer arrangement replaced it"
			}
			last = k
		}
	}
	return out, added
}

func staleCount(r *report.Report) int {
	n := 0
	for _, d := range r.Decisions {
		if d.Status == report.DecisionStale {
			n++
		}
	}
	return n
}

// moveSession replays the session onto a newer destination, a newer
// upstream, or both, as a new session that keeps its decisions and PR.
// An empty dest or onto keeps the session's own. Resolutions carry
// forward where Git merges them onto their new parent; those that
// overlap the changes, and acceptances whose evidence changed, go stale.
func moveSession(g git.Repo, old *report.Report, dest, onto string) (*report.Report, error) {
	if dest == "" {
		dest = old.Inputs.DestTip
	}
	if onto == "" {
		onto = old.Inputs.Onto
	}
	r, err := start(&g, "resume", dest, onto)
	if err != nil {
		return nil, err
	}
	if r.Inputs.DestTip == old.Inputs.DestTip && r.Inputs.Onto == old.Inputs.Onto {
		return old, nil
	}
	r.Inputs.ForceRebase = old.Inputs.ForceRebase
	r.Inputs.ExcludeCommits = old.Inputs.ExcludeCommits
	if r.Plan.Merge() {
		r.Inputs.DestBranch = old.Inputs.DestBranch
	}
	if err := buildPlan(g, r); err != nil {
		return nil, err
	}
	r.Session = sessionFor(r, "")
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	r.Session.Dir = filepath.Join(root, r.Session.ID)
	r.Decisions = slices.Clone(old.Decisions)
	if prev, err := read(r.Session.Dir); err == nil {
		sameBase := prev.Publication != nil && old.Publication != nil && prev.Publication.Manifest == old.Publication.Manifest
		r.Decisions, _ = mergeDecisions(r.Decisions, prev.Decisions, sameBase)
		if prev.Repair != nil && exists(prev.Repair.Worktree) {
			r.Repair = prev.Repair
		}
	} else if _, serr := os.Stat(r.Session.Dir); serr == nil {
		return nil, fmt.Errorf("%w\nIt may hold decisions, so it was left as is. To resume again, move it aside first: mv %s %s.damaged", err, quote(r.Session.Dir), quote(r.Session.Dir))
	}
	pub := *old.Publication
	r.Publication, r.Published = &pub, true
	if r.Plan.Reproduction.Result == report.Fail {
		r.Decide()
		return r, nil
	}
	if err := replayAll(g, r, nil); err != nil {
		return nil, err
	}
	return r, nil
}

// findUnmapped lists the commits on the PR branch that the published
// session does not account for, oldest first, with the carries that
// touch the same paths. rewritten is set when the published head is no
// longer on the branch.
func findUnmapped(g git.Repo, r *report.Report, published, observed string) ([]report.Unmapped, bool, error) {
	if observed == published {
		return nil, false, nil
	}
	onBranch, err := g.IsAncestor(published, observed)
	if err != nil {
		return nil, false, err
	}
	shas, err := g.Lines("rev-list", "--reverse", "--topo-order", observed, "^"+published, "^"+r.Inputs.DestTip, "^"+r.Inputs.Onto)
	if err != nil {
		return nil, false, err
	}
	var out []report.Unmapped
	for _, sha := range shas {
		subject, err := g.Out("show", "-s", "--format=%s", sha)
		if err != nil {
			return nil, false, err
		}
		paths, err := diffPaths(g, sha+"^", sha)
		if err != nil {
			return nil, false, err
		}
		diff, err := g.Run(nil, []string{"show", "--format=", "--no-color", "--no-ext-diff", "--first-parent", sha})
		if err != nil {
			return nil, false, err
		}
		if len(diff) > maxUnmappedDiff {
			diff = append(diff[:maxUnmappedDiff], []byte(fmt.Sprintf("\n... cut; run git show %s\n", short(sha)))...)
		}
		u := report.Unmapped{SHA: sha, Subject: subject, Paths: paths, Diff: string(diff), Candidates: []string{}}
		if r.Plan.Merge() {
			// Every change on a merge's PR branch folds into the merge.
			u.Candidates = append(u.Candidates, r.Plan.Carries[0].SHA)
			out = append(out, u)
			continue
		}
		for i, res := range r.Results {
			if res.Outcome == report.Dropped {
				continue
			}
			c := carryOf(r, i)
			touched, err := diffPaths(g, c.BaseTree, c.Tree)
			if err != nil {
				return nil, false, err
			}
			if slices.ContainsFunc(touched, func(p string) bool { return slices.Contains(paths, p) }) {
				u.Candidates = append(u.Candidates, c.SHA)
			}
		}
		out = append(out, u)
	}
	return out, !onBranch, nil
}

// takeReplacement takes a merge a person pushed to the PR branch of a
// strategy: merge session in place of the published merge as the merge's
// resolution, and replays and verifies the session with it. Such a merge
// has the session's destination and onto as its parents, in that order.
// Any other merge beyond the published head is refused, since the result
// must stay one merge commit. It returns the commit the PR branch builds
// on from here, for findUnmapped, and a summary line when it took one.
func takeReplacement(g git.Repo, r *report.Report, published, observed string) (string, string, error) {
	if !r.Plan.Merge() || observed == published {
		return published, "", nil
	}
	dest, onto := r.Inputs.DestTip, r.Inputs.Onto
	merges, err := g.Lines("rev-list", "--merges", "--reverse", "--topo-order", "--parents", observed, "^"+published, "^"+dest, "^"+onto)
	if err != nil || len(merges) == 0 {
		return published, "", err
	}
	for k, line := range merges {
		f := strings.Fields(line)
		if k == 0 && slices.Equal(f[1:], []string{dest, onto}) {
			continue
		}
		return "", "", &AmbiguousError{
			Msg: fmt.Sprintf("the PR branch holds merge %s of %s; rebasebot takes a merge pushed in place of the published one only when its parents are destination %s and upstream %s, in that order, and the branch holds no other merge; nothing resumed",
				short(f[0]), shorts(f[1:]), short(dest), short(onto)),
			Choices: []report.Action{{Command: fmt.Sprintf("git checkout --detach %s && git merge %s", short(dest), short(onto)),
				Description: "merge them again, resolve the conflicts, and push that merge to the PR branch in place of " + short(f[0]) + ", then resume"}}}
	}
	m := strings.Fields(merges[0])[0]
	tree, err := g.Tree(m)
	if err != nil {
		return "", "", err
	}
	res := r.Results[0]
	if slices.ContainsFunc(r.Decisions, func(d report.Decision) bool {
		return d.Kind == report.DecisionResolve && d.Status != report.DecisionUndone && d.Carry == res.Carry.SHA && d.ParentTree == res.ParentTree && d.Tree == tree
	}) {
		return m, "", nil
	}
	ident, err := g.Out("show", "-s", "--format=%an%x00%ae", m)
	if err != nil {
		return "", "", err
	}
	name, email, _ := strings.Cut(ident, "\x00")
	id := nextDecisionID(r)
	saved := "refs/rebasebot/saved/" + r.Session.ID + "/" + id
	if _, err := g.Run(nil, []string{"update-ref", saved, m}); err != nil {
		return "", "", err
	}
	r.Decisions = append(r.Decisions, report.Decision{ID: id, Kind: report.DecisionResolve, Carry: res.Carry.SHA, Subject: res.Carry.Subject,
		ParentTree: res.ParentTree, Tree: tree, Saved: saved, Actor: report.Actor{Name: name, Email: email, Kind: "person"}, Status: report.DecisionActive,
		Reason: "pushed merge " + short(m) + " to the PR branch", Rules: preservedRules(g, res, tree)})
	if err := replayAll(g, r, slices.Clone(r.Results)); err != nil {
		return "", "", err
	}
	return m, fmt.Sprintf("Took merge %s, pushed to the PR branch, as the resolution of the merge (decision %s), and verified it: %s.", short(m), id, r.Outcome), nil
}

// resumeSummary says what resume rebuilt and what to run next.
func resumeSummary(r *report.Report, pr *forge.PR, extra []string, rewritten bool) {
	pub := r.Publication
	r.Summary = append(r.Summary, fmt.Sprintf("Resumed PR #%d (%s), revision %d. The publish target is %s/%s into %s.", pr.Number, pr.URL, pub.Revision, pub.Remote, pub.Branch, pub.Base))
	if len(r.Results) > 0 {
		r.Summary = append(r.Summary, fmt.Sprintf("%d commits: %s.", len(r.Results), countLine(r)))
	} else if r.RefreshCommit != "" {
		r.Summary = append(r.Summary, fmt.Sprintf("Refresh commit %s on %s.", short(r.RefreshCommit), short(r.Inputs.DestTip)))
	}
	r.Summary = append(r.Summary, extra...)
	if rewritten {
		r.Summary = append(r.Summary, fmt.Sprintf("The PR branch was rewritten: the published head %s is no longer on it.", short(pub.PublishedHead)))
	}
	r.Summary = append(r.Summary, checksLines(pub, true)...)
	us := openUnmapped(r)
	for _, u := range us {
		line := fmt.Sprintf("Someone pushed %s · %s to the PR branch. No carry accounts for it. It changes %s.", short(u.SHA), u.Subject, strings.Join(limit(u.Paths, 5), ", "))
		if len(u.Candidates) > 0 {
			line += " Carries touching the same paths: " + shorts(u.Candidates) + "."
		}
		r.Summary = append(r.Summary, line)
	}
	if len(us) > 0 {
		into := "a carry"
		if r.Plan.Merge() {
			into = "the merge"
		}
		r.Summary = append(r.Summary, "The PR head stays as it is until you publish. Publishing waits until each of these is folded into "+into+".")
		r.NextActions = publishActions(r)
		r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot status", Description: "see saved progress"})
		return
	}
	if k := firstWork(r); k >= 0 {
		n := 0
		for _, res := range r.Results {
			if needsWork(res) {
				n++
			}
		}
		r.Summary = append(r.Summary, fmt.Sprintf("%s still %s work before the PR is ready.", capital(plural(n, "carry", "carries")), needVerb(n)))
		r.NextActions = []report.Action{
			{Command: "rebasebot next", Description: "open " + short(r.Results[k].Carry.SHA) + " · " + r.Results[k].Carry.Subject + " in a repair worktree"},
			{Command: "rebasebot status", Description: "see saved progress"},
		}
		return
	}
	r.NextActions = append(publishActions(r), report.Action{Command: "rebasebot status", Description: "see saved progress"})
}
