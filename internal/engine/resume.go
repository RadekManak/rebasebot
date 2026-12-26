package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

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
	GitHub   github.Credentials
}

// publishedSession reads the record commit rec of the session published on
// branch and refuses it unless it targets base and the remote still has
// every input it pins. The errors call the target name, the command verb
// and what it did not do done. The inputs are listed by the session's own
// prefix, since a remote keeps those of many syncs.
func publishedSession(g git.Repo, ep *endpoint, rec, branch, base, name, verb, done string) (*manifest, error) {
	remote := ep.remote
	if rec == "" {
		return nil, fmt.Errorf("the session record %s is missing from %s, so the published session of %s cannot be identified; nothing %s; run rebasebot publish from a checkout that still holds the session to restore it", recordRef(branch), remote, name, done)
	}
	m, err := readManifest(g, ep.env, remote, recordRef(branch), rec)
	if err != nil {
		return nil, err
	}
	if m.Branch != branch || m.Base != base {
		return nil, fmt.Errorf("the published session targets %s into %s, but %s is %s into %s; nothing %s", m.Branch, m.Base, name, branch, base, done)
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
	if len(missing) == 0 {
		return m, nil
	}
	return nil, &AmbiguousError{
		Msg: fmt.Sprintf("the published session of %s is incomplete: %s %s missing from %s; nothing %s and nothing passes on incomplete evidence",
			name, strings.Join(missing, ", "), map[bool]string{true: "is", false: "are"}[len(missing) == 1], remote, done),
		Choices: []report.Action{
			{Command: "rebasebot publish", Description: "restore the refs from a checkout that still holds session " + m.SyncID + ", then " + verb + " again"},
			{Command: "git push " + quote(remote) + " " + m.Inputs[missing[0]] + ":" + missing[0], Description: "or push the commit back by hand from a checkout that has it"},
		}}
}

// maxUnmappedDiff bounds the diff resume shows for each unmapped commit.
const maxUnmappedDiff = 8 << 10

// Resume rebuilds the local session of a published PR, in any checkout,
// including a fresh clone with no saved sessions. target is the PR's URL, or
// <remote>/<branch> for a branch that rebasebot published and that has no
// open PR. It fails closed when the published session or any input it pins
// is missing. The decisions of a local session for the same sync join the
// published ones. The remote head it reads is the lease for the next
// publish. The caller's worktree is bound to the resumed session, and older
// sessions for the same publish target are removed.
func Resume(dir, target string, o ResumeOptions) (*report.Report, error) {
	g := git.Repo{Dir: dir}
	if main, err := mainWorktree(g); err == nil {
		g.Dir = main
	}
	unlock, err := lockSessions(g)
	if err != nil {
		return nil, err
	}
	defer unlock()
	to, err := openTarget(g, target, o)
	if err != nil {
		return nil, err
	}
	pr, ep, remote, branch, base := to.pr, to.ep, to.ep.remote, to.branch, to.base
	name, url := remote+"/"+branch, ""
	if pr != nil {
		if name, url = fmt.Sprintf("PR #%d", pr.Number), pr.URL; pr.State != forge.Open {
			return nil, &AmbiguousError{Msg: fmt.Sprintf("PR #%d is %s; rebasebot resumes only open PRs and never reopens one", pr.Number, pr.State),
				Choices: []report.Action{{Command: "rebasebot resume " + quote(remote+"/"+branch), Description: "resume its branch, to publish it with a new PR"}}}
		}
		rec, err := forge.ParseRecord(pr.Body)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			return nil, fmt.Errorf("PR #%d has no rebasebot record, so rebasebot did not publish it; nothing to resume", pr.Number)
		}
	}
	refs, err := lsRemote(g, ep.env, remote, branchRef(branch), branchRef(base), recordRef(branch), notesRef(base))
	if err != nil {
		return nil, err
	}
	observed, recSHA, baseSHA := refs[branchRef(branch)], refs[recordRef(branch)], refs[branchRef(base)]
	if observed == "" {
		return nil, fmt.Errorf("the branch %s is gone from %s; nothing to resume", branch, remote)
	}
	m, err := publishedSession(g, ep, recSHA, branch, base, name, "resume", "resumed")
	if err != nil {
		return nil, err
	}
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	// The ID stands for the inputs, so only an edited record shares it with
	// another sync. Earlier builds made it in another way, so compare the ID
	// that this build gives them.
	own, err := savedSession(filepath.Join(root, m.SyncID))
	if err != nil {
		return nil, err
	}
	if in := m.Session.Inputs; own != nil && sessionID(own.Inputs, "") != sessionID(in, "") {
		return nil, fmt.Errorf("the session manifest %s has the ID of session %s, which is another sync saved here, so rebasebot does not use it; nothing changed", short(recSHA), m.SyncID)
	}
	pub := &report.Publication{Remote: remote, Branch: branch, Base: base, Repo: ep.repo, BaseRepo: to.baseRepo, ForgeDir: o.ForgeDir,
		SyncID: m.SyncID, Revision: m.Revision, PublishedHead: m.PublishedHead, Manifest: recSHA, ExpectedHead: observed, Shape: m.Shape}
	if pr != nil {
		pub.PR, pub.Number = pr.URL, pr.Number
	}
	specs := []string{"+" + branchRef(branch) + ":" + headRef(pub)}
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
		specs = append(specs, "+"+branchRef(base)+":"+baseRef(pub))
	}
	if _, err := g.RunEnv(ep.env, nil, append([]string{"fetch", "-q", "--no-tags", "--", remote}, specs...)); err != nil {
		return nil, fmt.Errorf("cannot fetch the published session of %s from %s: %w", name, remote, err)
	}
	r := m.Session
	carries := publishedCarries(r)
	for _, sha := range sessionCommits(r, m) {
		if _, err := g.Run(nil, []string{"cat-file", "-e", sha + "^{commit}"}); err != nil {
			return nil, fmt.Errorf("the published session of %s names commit %s, which the fetched inputs do not contain; nothing resumed", name, short(sha))
		}
	}
	if err := keepSaved(g, m.Saved); err != nil {
		return nil, err
	}
	r.Command = "resume"
	pub.Content = contentOf(g, recSHA)
	r.Publication = pub
	r.Published = true
	g.AttrSource = r.Inputs.DestTip
	if err := checkSavedPolicy(g, r); err != nil {
		return nil, err
	}
	if err := plannedTrees(g, r); err != nil {
		return nil, err
	}
	r.Session.Dir = filepath.Join(root, r.Session.ID)
	var summary []string
	seen := map[string]bool{}
	old, err := localWork(g, r, seen)
	if err != nil {
		return nil, err
	}
	if old != nil {
		joined := joinDecisions(r, r.Decisions, old, pub.Manifest)
		_, known := staleCount(r)
		if old.Repair != nil && exists(old.Repair.Worktree) && slices.ContainsFunc(r.Results, func(res report.Result) bool { return res.Carry.SHA == old.Repair.Carry }) {
			r.Repair = old.Repair
		}
		a, _ := json.Marshal(joined.decisions)
		b, _ := json.Marshal(r.Decisions)
		if string(a) != string(b) {
			r.Decisions = joined.decisions
			if r.SyncMerge != "" {
				err = replayAll(g, r, r.Results)
			} else {
				// A refresh on an up-to-date destination replays nothing, so
				// its head stays and no resolution applies.
				markResolutions(r, nil, &fixTrace{})
				if err = applyAcceptances(g, r); err == nil {
					r.Outcome, r.Reason = "", ""
					r.Decide()
				}
			}
			if err != nil {
				return nil, err
			}
		}
		summary = append(summary, joined.lines(r, name)...)
		n, settled := staleCount(r)
		if n > 0 {
			summary = append(summary, fmt.Sprintf("%s no longer %s on the new head; status lists %s.", capital(plural(n, "decision", "decisions")), map[bool]string{true: "applies", false: "apply"}[n == 1], map[bool]string{true: "it", false: "them"}[n == 1]))
		}
		summary = append(summary, settledLines(settled-known)...)
	}
	from, took, err := takeReplacement(g, r, m.PublishedHead, observed)
	if err != nil {
		return nil, err
	}
	if took != "" {
		summary = append(summary, took)
	}
	if !fetchBase {
		if _, err := g.Run(nil, []string{"update-ref", "-d", baseRef(pub)}); err != nil {
			return nil, err
		}
	}
	if o.Dest != "" || o.Onto != "" {
		before := r.Inputs
		stale, settled := staleCount(r)
		var joined []string
		if r, joined, err = moveSession(g, ep, r, o.Dest, o.Onto, name, seen); err != nil {
			return nil, err
		}
		n, gone := staleCount(r)
		summary = append(summary, movedLines(before, r, n-stale)...)
		summary = append(append(summary, settledLines(gone-settled)...), joined...)
	}
	again := url
	if again == "" {
		again = remote + "/" + branch
	}
	var moveDest *report.Action
	if baseSHA != "" && baseSHA != r.Inputs.DestTip {
		if line := destMovedWarning(g, r.Inputs.DestTip, baseSHA, remote+"/"+base, again); line != "" {
			summary = append(summary, line)
			moveDest = &report.Action{Command: "rebasebot resume " + quote(again) + " --dest " + baseSHA, Description: "move this session onto the new " + remote + "/" + base}
		}
	}
	byHand, err := findHandPushed(g, r, from, observed, baseSHA, carries)
	if err != nil {
		return nil, err
	}
	r.Publication.Unmapped = byHand.unmapped
	if pr != nil {
		r.Publication.PRChecksHead = observed
		if cs, err := prChecks(url, o, observed); err != nil {
			r.Publication.PRChecksError = err.Error()
		} else {
			r.Publication.PRChecks = cs
		}
	}
	// g runs in the main worktree; the caller's worktree is dir.
	if err := saveAndBind(g, dir, r); err != nil {
		return nil, err
	}
	summary = append(summary, pruneSuperseded(g, dir, r)...)
	resumeSummary(r, pr, summary, byHand)
	if moveDest != nil {
		r.NextActions = append(r.NextActions, *moveDest)
	}
	return r, nil
}

// headRef and baseRef keep what resume read of the published branch and of
// its base.
func headRef(pub *report.Publication) string { return resumedRefs(pub) + "head" }
func baseRef(pub *report.Publication) string { return resumedRefs(pub) + "base" }

func resumedRefs(pub *report.Publication) string {
	if pub.Number > 0 {
		return fmt.Sprintf("refs/rebasebot/pr/%d/", pub.Number)
	}
	sum := sha256.Sum256([]byte(pub.Repo + "\x00" + pub.Branch))
	return "refs/rebasebot/branch/" + hex.EncodeToString(sum[:6]) + "/"
}

// keepSaved points the refs of a published session's resolutions at their
// commits. Another checkout can have used the same name for a resolution of
// its own. A local one moves to a free name first, and the sessions that
// name it follow, so it is never lost.
func keepSaved(g git.Repo, saved map[string]string) error {
	moved := map[string]string{}
	for _, ref := range report.SortedKeys(saved) {
		old, err := g.Commit(ref)
		if err != nil || old == saved[ref] {
			continue
		}
		if moved[ref], err = freeRef(g, ref+"-local", old); err != nil {
			return err
		}
	}
	if len(moved) > 0 {
		root, err := sessionsDir(g)
		if err != nil {
			return err
		}
		dirs, err := sessionDirs(root)
		if err != nil {
			return err
		}
		for _, d := range dirs {
			r, err := read(d)
			if err != nil {
				// A damaged record is refused wherever it is read.
				continue
			}
			follows := false
			for k := range r.Decisions {
				if to := moved[r.Decisions[k].Saved]; to != "" {
					r.Decisions[k].Saved, follows = to, true
				}
			}
			if follows {
				if err := save(g, r); err != nil {
					return err
				}
			}
		}
	}
	for _, ref := range report.SortedKeys(saved) {
		if _, err := g.Run(nil, []string{"update-ref", ref, saved[ref]}); err != nil {
			return err
		}
	}
	return nil
}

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
	f, err := prForge(url, o.ForgeDir, o.GitHub)
	if err != nil {
		return nil, err
	}
	return f.Checks(head)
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
	for _, c := range pub.PRChecks {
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

// localWork gathers the decisions of the local sessions that belong with r, a
// published session that is being resumed: the one with its ID, those for the
// same branch, which r replaces, and those on the same commits that have no
// branch yet. Naming the upstream in another way gives another ID. From all
// but the first it takes only what was never published. A newer session comes
// after an older one, so that its decisions win. seen are the sessions
// gathered before; it adds to them. It returns nil when there are none.
func localWork(g git.Repo, r *report.Report, seen map[string]bool) (*report.Report, error) {
	own, err := savedSession(r.Session.Dir)
	if err != nil {
		return nil, err
	}
	dirs, err := sessionDirs(filepath.Dir(r.Session.Dir))
	if err != nil {
		return nil, err
	}
	saved := func(dir string) time.Time {
		fi, err := os.Stat(filepath.Join(dir, recordFile))
		if err != nil {
			return time.Time{}
		}
		return fi.ModTime()
	}
	slices.SortStableFunc(dirs, func(a, b string) int { return saved(a).Compare(saved(b)) })
	var work *report.Report
	for _, dir := range dirs {
		id := filepath.Base(dir)
		if seen[id] {
			continue
		}
		s := own
		if id != r.Session.ID {
			if s, err = read(dir); err != nil {
				// pruneSuperseded leaves a damaged session as well.
				continue
			}
			if !samePublishTarget(s.Publication, r.Publication) &&
				(s.Publication != nil || s.Inputs.DestTip != r.Inputs.DestTip || s.Inputs.Onto != r.Inputs.Onto) {
				continue
			}
			ds := unpublishedWork(g, s)
			if len(ds) == 0 {
				continue
			}
			s = &report.Report{Decisions: ds}
		}
		seen[id] = true
		if work != nil {
			s = &report.Report{Decisions: joinDecisions(nil, work.Decisions, s, "").decisions}
		}
		work = s
	}
	if own != nil && work != nil && own != work {
		work.Publication, work.Repair = own.Publication, own.Repair
	}
	return work, nil
}

// joined is a published session's decisions together with a local one's.
type joined struct {
	decisions []report.Decision
	// added are the IDs of the local decisions the published session lacks.
	added []string
	// here and there are the published decisions that the local session has
	// undone, and those active here that the published session has undone.
	here, there []report.Decision
	// published are the published decisions that were active.
	published []report.Decision
}

// joinDecisions combines the published decisions with those of mine, the
// local session. When mine started from the same published manifest and
// continues its list, the local list is the newer one. Otherwise each local
// decision the published session lacks is appended with a new ID. One that
// either side undid stays undone, since only a person undoes one. r is the
// session the decisions are for, whose plan fitPlan fits them to, or nil.
func joinDecisions(r *report.Report, pub []report.Decision, mine *report.Report, manifest string) joined {
	var j joined
	pair := pairDecisions(pub, mine.Decisions)
	j.decisions = slices.Clone(pub)
	matched := make([]bool, len(mine.Decisions))
	for i, k := range pair {
		if k < 0 {
			continue
		}
		matched[k] = true
		switch d := mine.Decisions[k]; {
		case d.Status == report.DecisionUndone && pub[i].Status != report.DecisionUndone:
			j.decisions[i].Status, j.decisions[i].Note = d.Status, d.Note
			j.here = append(j.here, pub[i])
		case d.Status == report.DecisionActive && pub[i].Status == report.DecisionUndone:
			j.there = append(j.there, pub[i])
		}
	}
	for _, d := range pub {
		if d.Status == report.DecisionActive {
			j.published = append(j.published, d)
		}
	}
	prefix := mine.Publication != nil && mine.Publication.Manifest == manifest && len(mine.Decisions) >= len(pub)
	for i := 0; prefix && i < len(pub); i++ {
		prefix = pair[i] == i && mine.Decisions[i].ID == pub[i].ID
	}
	if prefix {
		j.decisions, j.there = slices.Clone(mine.Decisions), nil
		for _, d := range mine.Decisions[len(pub):] {
			j.added = append(j.added, d.ID)
		}
		if r != nil {
			fitPlan(j.decisions, j.decisions[len(pub):], r.Plan.Carries)
		}
		return j
	}
	for k, d := range mine.Decisions {
		if matched[k] {
			continue
		}
		d.ID = fmt.Sprintf("d%d", len(j.decisions)+1)
		j.decisions = append(j.decisions, d)
		j.added = append(j.added, d.ID)
	}
	if r != nil {
		fitPlan(j.decisions, j.decisions[len(pub):], r.Plan.Carries)
	}
	// One arrangement applies, and one drop of a carry: a local one appended
	// after the published one replaces it.
	last := map[[2]string]int{}
	for i, d := range j.decisions {
		what := map[string]string{report.DecisionArrange: "arrangement", report.DecisionDrop: "drop"}[d.Kind]
		if what == "" || d.Status != report.DecisionActive {
			continue
		}
		if k, ok := last[[2]string{d.Kind, d.Carry}]; ok {
			j.decisions[k].Status, j.decisions[k].Note = report.DecisionSuperseded, "a newer "+what+" replaced it"
		}
		last[[2]string{d.Kind, d.Carry}] = i
	}
	return j
}

// fitPlan sets aside each drop and arrangement among added, decisions a
// resumed session takes over, that is about none of carries, the ones the
// session replays. added are the last ones of decisions. The latest one set
// aside earlier applies again when its carry is there, and replaces the ones
// before it, unless another already applies.
func fitPlan(decisions, added []report.Decision, carries []report.Carry) {
	fits := func(d report.Decision) bool {
		return slices.ContainsFunc(carries, func(c report.Carry) bool {
			if d.Kind == report.DecisionDrop {
				return c.SHA == d.Carry
			}
			return slices.ContainsFunc(d.Arrangement.Entries, func(e report.ArrangeEntry) bool { return e.Carry == c.SHA })
		})
	}
	note := map[string]string{report.DecisionDrop: "this session does not replay the carry", report.DecisionArrange: "this session replays none of its carries"}
	about := func(d report.Decision, status string) bool {
		return note[d.Kind] != "" && d.Status == status && (d.Kind != report.DecisionArrange || d.Arrangement != nil)
	}
	for k := range added {
		if d := &added[k]; about(*d, report.DecisionActive) && !byExclude(*d) && !fits(*d) {
			d.Status, d.Note = report.DecisionStale, note[d.Kind]
		}
	}
	for k := range slices.Backward(decisions) {
		d := &decisions[k]
		if !about(*d, report.DecisionStale) || !fits(*d) {
			continue
		}
		d.Status, d.Note = report.DecisionActive, ""
		// Left stale, it would apply once a person undoes the other.
		if k := slices.IndexFunc(decisions, func(o report.Decision) bool {
			return o.Kind == d.Kind && o.Carry == d.Carry && o.ID != d.ID && o.Status == report.DecisionActive
		}); k >= 0 {
			d.Status, d.Note = report.DecisionSuperseded, "decision "+decisions[k].ID+" applies instead"
		}
	}
}

// lines says what joining changed, once r has replayed the decisions. name
// is the PR or branch. Where both sides made the same choice differently,
// one applies, and the line says which and where the other is.
func (j joined) lines(r *report.Report, name string) []string {
	byID := map[string]report.Decision{}
	for _, d := range r.Decisions {
		byID[d.ID] = d
	}
	var out []string
	var added []report.Decision
	for _, id := range j.added {
		if byID[id].Status == report.DecisionActive {
			added = append(added, byID[id])
		}
	}
	if len(added) > 0 {
		out = append(out, fmt.Sprintf("Reapplied work made here that %s did not have yet: %s.", name, listDecisions(added)))
	}
	if len(j.here) > 0 {
		out = append(out, fmt.Sprintf("Undone in this session and still in %s until you publish: %s.", name, listDecisions(j.here)))
	}
	if len(j.there) > 0 {
		out = append(out, fmt.Sprintf("%s no longer has what this session applied: %s.", capital(name), listDecisions(j.there)))
	}
	for _, theirs := range j.published {
		if theirs.Kind != report.DecisionResolve && theirs.Kind != report.DecisionArrange {
			continue
		}
		for _, id := range j.added {
			ours := byID[id]
			if ours.Kind != theirs.Kind || ours.Carry != theirs.Carry || ours.Status == report.DecisionUndone {
				continue
			}
			their := byID[theirs.ID]
			if their.Status == report.DecisionUndone || their.Tree == ours.Tree && ours.Kind == report.DecisionResolve {
				continue
			}
			wins, loses, whose := ours, their, "the one of "+name
			if their.Status == report.DecisionActive {
				wins, loses, whose = their, ours, "the one made here"
			}
			line := fmt.Sprintf("This session and %s each have %s. ", name, map[string]string{report.DecisionResolve: "a resolution of " + short(ours.Carry) + " · " + ours.Subject, report.DecisionArrange: "an arrangement"}[ours.Kind])
			if wins.Status == report.DecisionActive {
				line += fmt.Sprintf("Decision %s by %s applies, and %s, %s by %s, is set aside.", wins.ID, wins.Actor.Name, whose, loses.ID, loses.Actor.Name)
			} else {
				line += fmt.Sprintf("Neither %s nor %s applies.", ours.ID, their.ID)
			}
			if loses.Saved != "" && wins.Saved != "" {
				line += fmt.Sprintf(" Compare them with git diff %s %s.", loses.Saved, wins.Saved)
			}
			out = append(out, line)
		}
	}
	return out
}

// staleCount counts the decisions that no longer apply, and apart from them
// the acceptances that nothing needs any more.
func staleCount(r *report.Report) (stale, settled int) {
	for _, d := range r.Decisions {
		switch {
		case d.Settled():
			settled++
		case d.Status == report.DecisionStale:
			stale++
		}
	}
	return stale, settled
}

func settledLines(n int) []string {
	switch {
	case n <= 0:
		return nil
	case n == 1:
		return []string{"1 acceptance is no longer needed, because its finding is no longer reported."}
	}
	return []string{fmt.Sprintf("%d acceptances are no longer needed, because their findings are no longer reported.", n)}
}

// moveSession replays the session onto a newer destination, a newer
// upstream, or both, as a new session that keeps its decisions and PR.
// An empty dest or onto keeps the session's own. Resolutions carry
// forward where Git merges them onto their new parent; those that
// overlap the changes, and acceptances whose evidence changed, go stale.
// It also says what a local session on those inputs added. name is the PR or
// branch, and seen are the local sessions old already took in.
func moveSession(g git.Repo, head *endpoint, old *report.Report, dest, onto, name string, seen map[string]bool) (*report.Report, []string, error) {
	if dest == "" {
		dest = old.Inputs.DestTip
	}
	if onto == "" {
		onto = old.Inputs.Onto
	}
	if err := fetchOnto(g, head, dest, onto); err != nil {
		return nil, nil, err
	}
	r, err := start(&g, "resume", dest, onto)
	if err != nil {
		return nil, nil, err
	}
	if r.Inputs.DestTip == old.Inputs.DestTip && r.Inputs.Onto == old.Inputs.Onto {
		return old, nil, nil
	}
	r.Inputs.ForceRebase = old.Inputs.ForceRebase
	r.Inputs.ExcludeCommits = old.Inputs.ExcludeCommits
	if r.Plan.Merge() {
		r.Inputs.DestBranch = old.Inputs.DestBranch
	}
	if err := buildPlan(g, r); err != nil {
		return nil, nil, err
	}
	if r.Session, err = sessionFor(g, r.Inputs, ""); err != nil {
		return nil, nil, err
	}
	r.Decisions = slices.Clone(old.Decisions)
	fitPlan(r.Decisions, r.Decisions, r.Plan.Carries)
	r.Publication, r.Published = old.Publication, true
	prev, err := localWork(g, r, seen)
	if err != nil {
		return nil, nil, err
	}
	var local joined
	if prev != nil {
		local = joinDecisions(r, r.Decisions, prev, old.Publication.Manifest)
		r.Decisions = local.decisions
		if prev.Repair != nil && exists(prev.Repair.Worktree) {
			r.Repair = prev.Repair
		}
	}
	// The session being left is not saved again.
	dropStaging(g, old)
	if r.Plan.Reproduction.Result == report.Fail {
		r.Decide()
		return r, nil, nil
	}
	if err := replayAll(g, r, nil); err != nil {
		return nil, nil, err
	}
	return r, local.lines(r, name), nil
}

// takeReplacement takes a merge a person pushed to the PR branch of a
// strategy: merge session in place of the published merge as the merge's
// resolution, and replays and verifies the session with it. Such a merge
// has the session's destination and onto as its parents, in that order.
// Any other merge beyond the published head is refused, since the result
// must stay one merge commit. It returns the commit the PR branch builds
// on from here, for findHandPushed, and a summary line when it took one.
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
	saved, err := keepResolution(g, r, id, m)
	if err != nil {
		return "", "", err
	}
	rules, _ := preservedRules(g, res.Rules, res.FinalTree, tree)
	r.Decisions = append(r.Decisions, report.Decision{ID: id, Kind: report.DecisionResolve, Carry: res.Carry.SHA, Subject: res.Carry.Subject,
		ParentTree: res.ParentTree, Tree: tree, Saved: saved, Actor: report.Actor{Name: name, Email: email, Kind: "person"}, Status: report.DecisionActive,
		Reason: "pushed merge " + short(m) + " to the PR branch", Rules: rules})
	if err := replayAll(g, r, slices.Clone(r.Results)); err != nil {
		return "", "", err
	}
	return m, fmt.Sprintf("Took merge %s, pushed to the PR branch, as the resolution of the merge (decision %s), and verified it: %s.", short(m), id, r.Outcome), nil
}

// resumeSummary says what resume rebuilt and what to run next.
func resumeSummary(r *report.Report, pr *forge.PR, extra []string, byHand handPushed) {
	pub := r.Publication
	what := fmt.Sprintf("%s/%s, which has no open PR", pub.Remote, pub.Branch)
	if pr != nil {
		what = fmt.Sprintf("PR #%d (%s)", pr.Number, pr.URL)
	}
	r.Summary = append(r.Summary, fmt.Sprintf("Resumed %s, revision %d. The publish target is %s/%s into %s.", what, pub.Revision, pub.Remote, pub.Branch, pub.Base))
	if len(r.Results) > 0 {
		r.Summary = append(r.Summary, fmt.Sprintf("%d commits: %s.", len(r.Results), report.CountLine(r.Counts())))
	} else if r.RefreshCommit != "" {
		r.Summary = append(r.Summary, fmt.Sprintf("Refresh commit %s on %s.", short(r.RefreshCommit), short(r.Inputs.DestTip)))
	}
	r.Summary = append(r.Summary, extra...)
	if byHand.rewritten {
		r.Summary = append(r.Summary, fmt.Sprintf("The PR branch was rewritten: the published head %s is no longer on it.", short(pub.PublishedHead)))
	}
	r.Summary = append(r.Summary, byHand.lines...)
	r.Summary = append(r.Summary, checksLines(pub, true)...)
	us := openUnmapped(r)
	for _, u := range us {
		r.Summary = append(r.Summary, unmappedLine(u))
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
