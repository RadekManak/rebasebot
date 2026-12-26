package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// PublishOptions are the choices of publish, push and sync --to.
type PublishOptions struct {
	// To is <remote>/<branch>. Empty reuses the session's target.
	To string
	// Base is the branch the PR targets. Empty reuses the session's, or
	// the local branch whose tip is the destination.
	Base string
	// Shape is synthetic or linear. Empty reuses the session's.
	Shape    string
	ForgeDir string
	DryRun   bool
	// PushOnly pushes the branch, session refs and notes and leaves the
	// PR alone.
	PushOnly bool
	// PROnly opens or updates the PR and posts its check for a session
	// already pushed, and pushes nothing.
	PROnly bool
	// IgnorePause lets sync --to update a PR that carries a pause label.
	IgnorePause bool
	GitHub      github.Credentials
}

// manifest is the published session: what a fresh checkout needs to
// resume the PR. It lives in manifest.json in a commit under
// refs/rebasebot/sync/<sync-id>/rev-<n>.
type manifest struct {
	Version  int    `json:"version"`
	SyncID   string `json:"sync_id"`
	Revision int    `json:"revision"`
	// Repo, Branch and Base name the target.
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
	Shape  string `json:"shape"`
	// PublishedHead is the branch head this revision pushed.
	PublishedHead string `json:"published_head"`
	// Inputs maps each pinned ref to its commit. Every one must exist
	// before the session can be resumed.
	Inputs map[string]string `json:"inputs"`
	// Saved maps each local resolution ref to its pinned commit.
	Saved   map[string]string `json:"saved,omitempty"`
	Mapping []mapping         `json:"mapping"`
	Session *report.Report    `json:"session"`
}

// mapping pairs an original carry with the commit it replayed to.
type mapping struct {
	Original string              `json:"original"`
	Replayed string              `json:"replayed,omitempty"`
	Outcome  report.CarryOutcome `json:"outcome"`
}

// Publish pushes the saved session and updates its PR. With PushOnly it
// is the push plumbing and leaves the PR alone; with PROnly it is the pr
// plumbing and pushes nothing. It goes by the last sync: when that one found
// nothing to do it reports so, and when it left no session for another
// reason, it refuses. A session from before that sync is published only when
// stateDir names it.
func Publish(dir, stateDir string, o PublishOptions) (_ *report.Report, err error) {
	cmd := "publish"
	switch {
	case o.PushOnly:
		cmd = "push"
	case o.PROnly:
		cmd = "pr"
	}
	s, err := open(dir, stateDir, cmd, !o.DryRun)
	if errors.Is(err, errNoSession) {
		if r := nothingToPublish(git.Repo{Dir: dir}, cmd, o); r != nil {
			return r, nil
		}
	}
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	if stateDir == "" {
		if r, err := s.passedOver(cmd, o); r != nil || err != nil {
			return r, err
		}
	}
	defer func() { err = s.scopeErr(err) }()
	if err := publish(s.g, s.here, s.r, o, false); err != nil {
		return nil, err
	}
	return s.r, nil
}

// target resolves where r publishes, from the options and the session.
func target(g git.Repo, r *report.Report, o PublishOptions) (*report.Publication, error) {
	pub := &report.Publication{}
	if r.Publication != nil {
		c := *r.Publication
		pub = &c
	}
	if o.To != "" {
		remote, branch, ok := strings.Cut(o.To, "/")
		if !ok || remote == "" || branch == "" {
			return nil, fmt.Errorf("--to %q needs the form <remote>/<branch>, as in --to origin/rebase-main", o.To)
		}
		if _, err := g.Out("check-ref-format", "refs/heads/"+branch); err != nil {
			return nil, fmt.Errorf("--to %q names an invalid branch %q", o.To, branch)
		}
		if pub.Branch != "" && (pub.Branch != branch || pub.Remote != remote) {
			// A new target is a new PR; nothing about the old one applies.
			pub = &report.Publication{}
		}
		pub.Remote, pub.Branch = remote, branch
	}
	if pub.Branch == "" {
		return nil, &AmbiguousError{Msg: "this session has no publish target; nothing pushed",
			Choices: []report.Action{{Command: "rebasebot publish --to <remote>/<branch>", Description: "name the remote and the PR's head branch"}}}
	}
	if o.Base != "" {
		pub.Base = o.Base
	}
	if pub.Base == "" {
		base, err := destBranch(g, r.Inputs.DestTip)
		if err != nil {
			return nil, err
		}
		pub.Base = base
	}
	if o.ForgeDir != "" {
		pub.ForgeDir = o.ForgeDir
	}
	switch o.Shape {
	case "":
		if pub.Shape == "" {
			pub.Shape = report.ShapeSynthetic
		}
	case report.ShapeLinear:
		if r.Plan.Merge() {
			return nil, errors.New("--shape linear does not apply under strategy: merge, whose published shape is the one merge commit")
		}
		pub.Shape = o.Shape
	case report.ShapeSynthetic:
		pub.Shape = o.Shape
	default:
		return nil, fmt.Errorf("--shape %q is not synthetic or linear", o.Shape)
	}
	return pub, nil
}

// destBranch names the branch the PR targets: the current branch when
// its tip is dest, else the only local branch whose tip is dest.
func destBranch(g git.Repo, dest string) (string, error) {
	if b := g.Branch(); b != "" {
		if tip, err := g.Commit("refs/heads/" + b); err == nil && tip == dest {
			return b, nil
		}
	}
	bs, err := g.Lines("for-each-ref", "--points-at", dest, "--format=%(refname:lstrip=2)", "refs/heads/")
	if err != nil {
		return "", err
	}
	if len(bs) == 1 {
		return bs[0], nil
	}
	return "", fmt.Errorf("cannot tell which branch the PR targets: %d local branches point at the destination %s; pass --base <branch>", len(bs), short(dest))
}

// lsRemote lists the remote's refs that publication reads.
func lsRemote(g git.Repo, env []string, remote string, patterns ...string) (map[string]string, error) {
	out, err := g.RunEnv(env, nil, append([]string{"ls-remote", "--", remote}, patterns...))
	if err != nil {
		return nil, fmt.Errorf("cannot read the refs of %s: %w", remote, err)
	}
	refs := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		sha, ref, ok := strings.Cut(l, "\t")
		// A tag object is listed once more, as <ref>^{}, with its commit.
		if ok && !strings.HasSuffix(ref, "^{}") {
			refs[ref] = sha
		}
	}
	return refs, nil
}

func branchRef(b string) string   { return "refs/heads/" + b }
func recordRef(b string) string   { return "refs/rebasebot/heads/" + b }
func notesRef(base string) string { return "refs/notes/rebasebot/" + base }
func syncPrefix(id string) string { return "refs/rebasebot/sync/" + id + "/" }

// readManifest fetches the manifest commit sha that ref names on remote,
// when it is not here yet, and decodes it.
func readManifest(g git.Repo, env []string, remote, ref, sha string) (*manifest, error) {
	if _, err := g.Run(nil, []string{"cat-file", "-e", sha + "^{commit}"}); err != nil {
		if _, err := g.RunEnv(env, nil, []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", remote, ref}); err != nil {
			return nil, fmt.Errorf("cannot fetch the session manifest %s from %s: %w", short(sha), remote, err)
		}
	}
	b, err := g.Run(nil, []string{"cat-file", "blob", sha + ":manifest.json"})
	if err != nil {
		return nil, fmt.Errorf("commit %s holds no rebasebot manifest: %w", short(sha), err)
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("the session manifest %s is damaged: %w", short(sha), err)
	}
	if !report.Reads(m.Version) {
		return nil, fmt.Errorf("the session manifest %s has version %d; this build reads versions %d and %d", short(sha), m.Version, report.Version, report.VersionFolded)
	}
	if m.Session == nil || m.Session.Session == nil || m.Session.Session.ID != m.SyncID {
		return nil, fmt.Errorf("the session manifest %s does not name its own session", short(sha))
	}
	if err := m.checkNames(); err != nil {
		return nil, fmt.Errorf("the session manifest %s %w, so rebasebot does not use it; nothing changed", short(sha), err)
	}
	// An edited manifest can hold what belongs to one checkout, such as the
	// path of a repair worktree.
	m.Session = published(m.Session)
	return &m, nil
}

// checkNames refuses a manifest that names a ref outside the namespaces
// of its own session, an object by anything but its ID, or a committer that no
// commit can have. Whoever can push to the remote can edit a manifest. resume
// moves the refs it names, Git would read an ID that starts with a dash as an
// option, and what follows a line break in the committer as a command.
func (m *manifest) checkNames() error {
	sess := m.Session.Session
	if !validSessionID(sess.ID) || sess.Ref != sessionRefs+sess.ID {
		return fmt.Errorf("has an invalid session ID %q or ref %q", sess.ID, sess.Ref)
	}
	for _, ref := range report.SortedKeys(m.Inputs) {
		if !strings.HasPrefix(ref, syncPrefix(sess.ID)) {
			return fmt.Errorf("names the input %q, which is not under %s", ref, syncPrefix(sess.ID))
		}
		if !git.IsObjectID(m.Inputs[ref]) {
			return fmt.Errorf("names %q for %s, which is not a commit ID", m.Inputs[ref], ref)
		}
	}
	saved := report.SortedKeys(m.Saved)
	for _, d := range m.Session.Decisions {
		if d.Saved != "" {
			saved = append(saved, d.Saved)
		}
	}
	for _, ref := range saved {
		if !strings.HasPrefix(ref, savedRefs) {
			return fmt.Errorf("names the resolution %q, which is not under %s", ref, savedRefs)
		}
	}
	for _, id := range append(sessionCommits(m.Session, m), objectIDs(m.Session)...) {
		if !git.IsObjectID(id) {
			return fmt.Errorf("names %q, which is not an object ID", id)
		}
	}
	if c := m.Session.Inputs.Committer; strings.ContainsAny(c.Name+c.Email, "<>\n\x00") || !commitDate.MatchString(c.Date) {
		return fmt.Errorf("names the committer %q, which no commit can have", identLine(c))
	}
	return nil
}

// commitDate is a date as a commit holds it.
var commitDate = regexp.MustCompile(`^[0-9]+ [+-][0-9]{4}$`)

// published is the session as a manifest stores it: nothing local to
// one checkout, nothing that changes with the command that ran and nothing
// about a sync that landed, which has fewer checks.
func published(r *report.Report) *report.Report {
	c := *r
	sess := *r.Session
	sess.Dir = ""
	c.Session = &sess
	c.Command, c.Summary, c.Focus, c.Repair, c.Publish, c.Publication = "", nil, nil, nil, nil, nil
	c.Published, c.Comparison, c.Landing = false, nil, nil
	c.NextActions = []report.Action{}
	c.LocalProvenance = nil
	return &c
}

// buildManifest describes what publishing r at head would record. Its
// content hash leaves out the revision, so an unchanged session
// publishes nothing new.
func buildManifest(g git.Repo, r *report.Report, pub *report.Publication, repo, head string, pushed map[string]string) (*manifest, string, error) {
	id := r.Session.ID
	m := &manifest{Version: report.VersionOf(r.Plan), SyncID: id, Repo: repo, Branch: pub.Branch, Base: pub.Base, Shape: pub.Shape,
		PublishedHead: head, Inputs: map[string]string{}, Mapping: []mapping{}, Session: published(r)}
	pre := syncPrefix(id)
	m.Inputs[pre+"inputs/dest"] = r.Inputs.DestTip
	m.Inputs[pre+"inputs/onto"] = r.Inputs.Onto
	m.Inputs[pre+"heads/"+r.Head] = r.Head
	m.Inputs[pre+"heads/"+head] = head
	if r.StepsCommit != "" {
		if _, err := g.Commit(r.StepsCommit); err != nil {
			return nil, "", fmt.Errorf("the session keeps the trees between its folded carries in %s, which is gone; rerun rebasebot arrange or verify from a checkout that has it: %w", short(r.StepsCommit), err)
		}
		m.Inputs[pre+"inputs/steps"] = r.StepsCommit
	}
	for _, d := range r.Decisions {
		if d.Saved == "" {
			continue
		}
		c, err := g.Commit(d.Saved)
		if err != nil {
			return nil, "", fmt.Errorf("decision %s keeps its resolution in %s, which is gone; rerun the sync from a checkout that has it: %w", d.ID, d.Saved, err)
		}
		if m.Saved == nil {
			m.Saved = map[string]string{}
		}
		m.Saved[d.Saved] = c
		m.Inputs[pre+"inputs/saved/"+c] = c
	}
	for _, res := range r.Results {
		m.Mapping = append(m.Mapping, mapping{Original: res.Carry.SHA, Replayed: pushedSHA(pushed, res.ReplayedSHA), Outcome: res.Outcome})
	}
	return m, contentHash(r, pub, repo), nil
}

// contentHash identifies what publishing r to pub records. Everything
// else in a manifest derives from these, so equal hashes mean nothing
// new to publish.
func contentHash(r *report.Report, pub *report.Publication, repo string) string {
	b, _ := json.Marshal(struct {
		Session                   *report.Report
		Repo, Branch, Base, Shape string
	}{published(r), repo, pub.Branch, pub.Base, pub.Shape})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeManifest writes m as a commit with no parents. The pinned
// identity and date make the same manifest the same commit, so a retry
// after a partial push matches what it already pushed.
func writeManifest(g git.Repo, r *report.Report, m *manifest, content string) (string, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	blob, err := g.Run(append(b, '\n'), []string{"hash-object", "-w", "--stdin"})
	if err != nil {
		return "", err
	}
	tree, err := g.Run([]byte("100644 blob "+strings.TrimSpace(string(blob))+"\tmanifest.json\n"), []string{"mktree"})
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("rebasebot session %s revision %d\n\nBranch: %s\nBase: %s\nHead: %s\nContent: %s\n", m.SyncID, m.Revision, m.Branch, m.Base, m.PublishedHead, content)
	return sessionCommit(g, r, strings.TrimSpace(string(tree)), msg)
}

// contentOf reads the content hash a manifest commit records.
func contentOf(g git.Repo, sha string) string {
	msg, err := g.Out("log", "-1", "--format=%B", sha)
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(l, "Content: "); ok {
			return v
		}
	}
	return ""
}

// linear rewrites the replayed carries and trailing preparation commits
// straight onto upstream, without the synthetic merge. The trees are the
// written commits' own, so a commit that folds several carries keeps all
// of them. It returns the new head and each rewritten commit's linear
// counterpart. A refresh-only session has no synthetic merge and keeps
// its head as is.
func linear(g git.Repo, r *report.Report) (string, map[string]string, error) {
	if r.SyncMerge == "" {
		return r.Head, map[string]string{}, nil
	}
	var err error
	prev := r.Inputs.Onto
	pushed := map[string]string{}
	c := r.Inputs.Committer
	for _, res := range r.Results {
		if res.ReplayedSHA == "" {
			continue
		}
		if prev, err = reparentCommit(g, res.ReplayedSHA, prev, c); err != nil {
			return "", nil, err
		}
		pushed[res.ReplayedSHA] = prev
	}
	for _, pr := range r.Preparation {
		if pr.Status != report.PrepCommitted || pr.Commit == "" {
			continue
		}
		if prev, err = reparentCommit(g, pr.Commit, prev, c); err != nil {
			return "", nil, err
		}
		pushed[pr.Commit] = prev
	}
	return prev, pushed, nil
}

// reparentCommit writes a commit with sha's tree, author and message on
// parent, using c as committer. It copies the author line as it is, since
// Git takes no early date and no empty name from the environment.
func reparentCommit(g git.Repo, sha, parent string, c report.Committer) (string, error) {
	raw, err := g.Run(nil, []string{"cat-file", "commit", sha})
	if err != nil {
		return "", err
	}
	tree, err := g.Tree(sha)
	if err != nil {
		return "", err
	}
	head, msg, _ := strings.Cut(string(raw), "\n\n")
	_, author, _ := strings.Cut(head, "\nauthor ")
	author, _, _ = strings.Cut(author, "\n")
	return writeCommit(g, tree, parent, author, c, msg)
}

// writeCommit writes tree on parent as a commit with author, a raw author
// line, and the committer c.
func writeCommit(g git.Repo, tree, parent, author string, c report.Committer, msg string) (string, error) {
	raw := fmt.Sprintf("tree %s\nparent %s\nauthor %s\ncommitter %s\n\n%s", tree, parent, author, identLine(c), msg)
	out, err := g.Run([]byte(raw), []string{"hash-object", "-t", "commit", "-w", "--stdin"})
	return strings.TrimSpace(string(out)), err
}

// identLine is c as a commit names it.
func identLine(c report.Committer) string { return fmt.Sprintf("%s <%s> %s", c.Name, c.Email, c.Date) }

// pushedSHA is the commit the branch carries for a replayed commit: the
// replayed commit itself, or its linear counterpart.
func pushedSHA(pushed map[string]string, replayed string) string {
	if sha, ok := pushed[replayed]; ok {
		return sha
	}
	return replayed
}

// writeNotes adds a review note to each replayed commit, and to the
// original of each dropped carry, on top of the remote's notes. It
// returns the new notes commit.
func writeNotes(g git.Repo, r *report.Report, pushed map[string]string, from string, rev int) (string, error) {
	tmp := "refs/notes/rebasebot-publish/" + r.Session.ID
	defer g.Run(nil, []string{"update-ref", "-d", tmp})
	var s bytes.Buffer
	c := r.Inputs.Committer
	msg := fmt.Sprintf("rebasebot review notes for session %s revision %d\n", r.Session.ID, rev)
	fmt.Fprintf(&s, "commit %s\ncommitter %s <%s> %s\ndata %d\n%s", tmp, c.Name, c.Email, c.Date, len(msg), msg)
	if from != "" {
		fmt.Fprintf(&s, "from %s\n", from)
	}
	n := 0
	var old map[string]string
	for _, res := range r.Results {
		obj := pushedSHA(pushed, res.ReplayedSHA)
		if res.Outcome == report.Dropped || obj == "" {
			obj = res.Carry.SHA
		}
		note := noteText(r, res)
		if res.ReplayedSHA != "" {
			note += foldedText(r, res)
		}
		if obj == res.Carry.SHA {
			// This replaces the note from when that commit landed, which may
			// be all that says what it folded in.
			if old == nil {
				var err error
				if old, err = notePaths(g, from); err != nil {
					return "", err
				}
			}
			if path := old[obj]; path != "" {
				was, err := g.Run(nil, []string{"cat-file", "blob", from + ":" + path})
				if err != nil {
					return "", err
				}
				if holds := noteFolds(obj, string(was)); len(holds) > 0 {
					note += alreadyFolds + strings.Join(holds, ", ") + "\n"
				}
			}
		}
		fmt.Fprintf(&s, "N inline %s\ndata %d\n%s\n", obj, len(note), note)
		n++
	}
	for _, pr := range r.Preparation {
		if pr.Status != report.PrepCommitted || pr.Commit == "" {
			continue
		}
		obj := pushedSHA(pushed, pr.Commit)
		note := prepNoteText(r, pr)
		fmt.Fprintf(&s, "N inline %s\ndata %d\n%s\n", obj, len(note), note)
		n++
	}
	s.WriteString("\ndone\n")
	if n == 0 && from != "" {
		return from, nil
	}
	if _, err := g.Run(s.Bytes(), []string{"fast-import", "--quiet", "--done", "--force"}); err != nil {
		return "", err
	}
	return g.Commit(tmp)
}

// notePaths returns the path of each note in the tree of notes, by the commit
// it is on.
func notePaths(g git.Repo, notes string) (map[string]string, error) {
	paths := map[string]string{}
	if notes == "" {
		return paths, nil
	}
	out, err := g.Run(nil, []string{"ls-tree", "-r", "-z", "--name-only", "--full-tree", notes})
	for _, path := range strings.Split(string(out), "\x00") {
		paths[strings.ReplaceAll(path, "/", "")] = path
	}
	return paths, err
}

// alreadyFolds starts the line that says what a commit folded in when it
// landed, in a note about it as a carry of a later session.
const alreadyFolds = "landed with "

var foldLine = regexp.MustCompile(`(?m)^(?: *decision \S+: resolve, active by .*; folds in |` + alreadyFolds + `)((?:[0-9a-f]{40,64}(?:, )?)+)$`)

// noteFolds returns the commits that sha folds in, by note, its review note.
// A note about sha as a carry tells of decisions that replace sha, and not of
// what sha holds.
func noteFolds(sha, note string) []string {
	first, _, _ := strings.Cut(note, "\n")
	carry := strings.Contains(first, " "+short(sha)+" ")
	var out []string
	for _, m := range foldLine.FindAllStringSubmatch(note, -1) {
		if carry == strings.HasPrefix(m[0], alreadyFolds) {
			out = append(out, strings.Split(m[1], ", ")...)
		}
	}
	return out
}

// noteSession returns the session that wrote note.
func noteSession(note string) string {
	_, rest, _ := strings.Cut(note, "\nsession ")
	id, _, _ := strings.Cut(rest, " ")
	return id
}

// noteText is the review note for one carry: its outcome, conflicts,
// rules, decisions and open or accepted findings.
func noteText(r *report.Report, res report.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "rebasebot: %s %s · %s\n", res.Outcome, short(res.Carry.SHA), res.Carry.Subject)
	fmt.Fprintf(&b, "session %s onto %s\n", r.Session.ID, short(r.Inputs.Onto))
	if res.Evidence != "" {
		fmt.Fprintf(&b, "evidence: %s\n", res.Evidence)
	}
	switch {
	case res.SquashedInto != "" && res.ReplayedSHA == "":
		fmt.Fprintf(&b, "arranged: %s into the commit of %s\n", res.ArrangeOp, short(res.SquashedInto))
	case res.ArrangeOp == report.ArrangeReword:
		fmt.Fprintf(&b, "arranged: reworded as %s\n", res.RewordedSubject)
	}
	for _, c := range res.Conflicts {
		fmt.Fprintf(&b, "conflict: %s (%s)\n", c.Path, strings.Join(c.Types, ", "))
	}
	for _, pr := range res.Rules {
		fmt.Fprintf(&b, "rule: %s on %s, applied %v\n", pr.Rule, pr.Path, pr.Applied)
	}
	for _, d := range r.Decisions {
		if d.Carry != res.Carry.SHA {
			continue
		}
		b.WriteString(decisionLine(d) + "\n")
	}
	writeChecks(&b, "", res.Checks...)
	return b.String()
}

// writeChecks writes a line for each accepted or open check.
func writeChecks(b *strings.Builder, indent string, cs ...report.Check) {
	for _, c := range cs {
		switch {
		case c.Accepted != nil:
			fmt.Fprintf(b, "%saccepted %s %s %s by %s: %s\n", indent, c.Name, c.ID, place(c, asWritten), c.Accepted.Actor.Name, c.Accepted.Reason)
		case c.Open():
			fmt.Fprintf(b, "%s%s %s %s %s\n", indent, c.Result, c.Name, c.ID, place(c, asWritten))
		}
	}
}

// decisionLine is d in a review note. foldLine reads it.
func decisionLine(d report.Decision) string {
	line := fmt.Sprintf("decision %s: %s, %s by %s <%s> (%s)", d.ID, d.Kind, d.Status, d.Actor.Name, d.Actor.Email, d.Actor.Kind)
	if d.Flag != nil {
		line += " for " + d.Flag.Name + " " + d.Flag.ID
	}
	if d.Reason != "" {
		line += ": " + d.Reason
	}
	if len(d.FoldedIn) > 0 {
		line = strings.ReplaceAll(line, "\n", " ") + "; folds in " + strings.Join(d.FoldedIn, ", ")
	}
	return line
}

// foldedText lists the carries an arrangement folds into res's commit,
// each with its own outcome and open findings, for that commit's note.
func foldedText(r *report.Report, res report.Result) string {
	head := res.Carry.SHA
	if res.SquashedInto != "" {
		head = res.SquashedInto
	}
	var b strings.Builder
	for _, o := range r.Results {
		if o.Carry.SHA == res.Carry.SHA || o.Outcome == report.Dropped || o.Carry.SHA != head && o.SquashedInto != head {
			continue
		}
		role := o.ArrangeOp
		if o.Carry.SHA == head {
			role = "head"
		}
		fmt.Fprintf(&b, "folds in %s %s · %s (%s)\n", o.Outcome, short(o.Carry.SHA), o.Carry.Subject, role)
		for _, d := range r.Decisions {
			if d.Carry == o.Carry.SHA && len(d.FoldedIn) > 0 {
				b.WriteString("  " + decisionLine(d) + "\n")
			}
		}
		writeChecks(&b, "  ", o.Checks...)
	}
	return b.String()
}

// prepNoteText is the review note for a trailing regenerate or refresh
// commit: its command, evidence and any open or accepted findings on it.
func prepNoteText(r *report.Report, pr report.Prep) string {
	var b strings.Builder
	fmt.Fprintf(&b, "rebasebot: %s · %s\n", pr.Name, pr.Subject)
	fmt.Fprintf(&b, "session %s onto %s\n", r.Session.ID, short(r.Inputs.Onto))
	fmt.Fprintf(&b, "command: %s\n", pr.Command)
	if pr.Evidence != "" {
		fmt.Fprintf(&b, "evidence: %s\n", pr.Evidence)
	}
	tag := prepTag(pr)
	for _, c := range r.FinalChecks {
		if strings.Contains(c.Evidence, tag) || c.Command == pr.Command {
			writeChecks(&b, "", c)
		}
	}
	return b.String()
}

// openUnmapped lists unmapped commits that no saved resolution folds in.
func openUnmapped(r *report.Report) []report.Unmapped {
	if r.Publication == nil {
		return nil
	}
	var out []report.Unmapped
	for _, u := range r.Publication.Unmapped {
		folded := false
		for _, d := range r.Decisions {
			if d.Kind == report.DecisionResolve && d.Status == report.DecisionActive && slices.Contains(d.FoldedIn, u.SHA) {
				folded = true
			}
		}
		if !folded {
			out = append(out, u)
		}
	}
	return out
}

// foldActions offer each carry that an unmapped commit can fold into.
func foldActions(us []report.Unmapped) []report.Action {
	var as []report.Action
	for _, u := range us {
		if len(u.Candidates) == 0 {
			as = append(as, report.Action{Command: "git show " + short(u.SHA), Description: fmt.Sprintf("inspect %s · %s, which touches no carry's paths; fold it into the carry it belongs to with rebasebot edit <carry> --fold-in %s", short(u.SHA), u.Subject, short(u.SHA))})
		}
		for _, c := range u.Candidates {
			as = append(as, report.Action{Command: "rebasebot edit " + short(c) + " --fold-in " + short(u.SHA), Description: fmt.Sprintf("fold %s · %s into %s, then run rebasebot continue", short(u.SHA), u.Subject, short(c))})
		}
	}
	return as
}

// unmappedError blocks publication until every unmapped commit is
// folded into a carry.
func unmappedError(us []report.Unmapped) error {
	return &AmbiguousError{Msg: fmt.Sprintf("%s on the PR branch %s not part of any carry; fold each into its carry before publishing; nothing pushed",
		plural(len(us), "commit", "commits"), map[bool]string{true: "is", false: "are"}[len(us) == 1]), Choices: foldActions(us)}
}

// foreignError refuses to overwrite a branch rebasebot never published. A
// job that moves from another tool meets it once, on that tool's branch.
func foreignError(pub *report.Publication, observed string) error {
	return &AmbiguousError{Msg: fmt.Sprintf("%s/%s already exists at %s and rebasebot did not publish it (no %s); rebasebot never overwrites it; nothing pushed",
		pub.Remote, pub.Branch, short(observed), recordRef(pub.Branch)),
		Choices: []report.Action{
			{Command: "rebasebot publish --to " + quote(pub.Remote+"/<another-branch>"), Description: "publish to a branch of its own"},
			{Command: "git push " + quote(pub.Remote) + " --delete " + quote(pub.Branch), Description: "only if another tool left the branch behind and its PR has merged or closed: delete it, then run this command again"},
		}}
}

// publish pushes r and, unless PushOnly, reconciles its PR and check.
// stage1 is sync --to. What the branch holds is replaced only by the rule
// of branchState. The session is saved after the push and again after the
// PR update, never on a dry run. dir is where the command ran, which g may
// not be.
func publish(g git.Repo, dir string, r *report.Report, o PublishOptions, stage1 bool) (err error) {
	if r.Head == "" {
		return fmt.Errorf("session %s replayed nothing because its plan does not reproduce the destination; nothing to publish; run rebasebot plan --onto %s --explain", r.Session.ID, quote(r.Inputs.Onto))
	}
	if r.Stop != nil && r.Stop.At != "" {
		return &AmbiguousError{Msg: "the replay is stopped at " + short(r.Stop.At) + "; step through the rest before publishing; nothing pushed",
			Choices: []report.Action{{Command: "rebasebot next", Description: "open the carry it stopped at"}}}
	}
	pub, err := target(g, r, o)
	if err != nil {
		return err
	}
	ep, err := resolveRemote(g, pub.Remote, o.GitHub)
	if err != nil {
		return err
	}
	repo := ep.repo
	pub.Repo = repo
	if ep.gh != nil && !o.PushOnly && pub.BaseRepo == "" {
		pub.BaseRepo = baseRepo(g, ep, pub.Base, r.Inputs.DestTip)
	}
	if !o.PushOnly && pub.Branch == pub.Base {
		return &AmbiguousError{Msg: fmt.Sprintf("the PR would merge %s into itself; publish to a branch of its own; nothing pushed", pub.Branch),
			Choices: []report.Action{{Command: "rebasebot publish --to " + quote(pub.Remote+"/rebase-"+pub.Base), Description: "open the PR from rebase-" + pub.Base + " into " + pub.Base}}}
	}
	id := r.Session.ID
	refs, err := lsRemote(g, ep.env, pub.Remote, branchRef(pub.Branch), recordRef(pub.Branch), notesRef(pub.Base), syncPrefix(id)+"*", reviewPrefix(pub.Base)+"*", keptPrefix(pub.Branch)+"*", branchRef(pub.Base))
	if err != nil {
		return err
	}
	observedNotes := refs[notesRef(pub.Base)]
	res := &report.PublishResult{DryRun: o.DryRun, Target: pub.Remote + "/" + pub.Branch, Shape: pub.Shape}
	r.Publish = res

	var f forge.Forge
	var look forge.Lookup
	if !o.PushOnly {
		if f, err = ep.open(pub.BaseRepo, pub.ForgeDir, o.GitHub); err != nil {
			return err
		}
		if look, err = forge.Find(f, repo, pub.Branch, pub.Base); err != nil {
			return err
		}
	}
	var rec *forge.Record
	if look.Open != nil {
		if rec, err = forge.ParseRecord(look.Open.Body); err != nil {
			return err
		}
	}
	// A session that never read the branch may know nothing of what people
	// did on its PR, as when a job runs sync --no-publish and then publish.
	// It respects a pause as sync --to does, and leaves the branch alone
	// like it unless it has decisions of its own, which would stay
	// unpublished without a word.
	unread := !o.PROnly && pub.ExpectedHead == ""
	if (stage1 || unread && !o.PushOnly) && look.Open != nil && !o.IgnorePause {
		if i := slices.IndexFunc(look.Open.Labels, func(l string) bool { return slices.Contains(r.Inputs.Policy.PauseLabels(), l) }); i >= 0 {
			return paused(r, pub, look.Open, look.Open.Labels[i])
		}
	}
	if stage1 && look.Open != nil && rec == nil {
		return leaveAlone(r, pub, look.Open, "it has no rebasebot record, so a person opened it", "", "", "rebasebot resume "+quote(look.Open.URL))
	}
	if look.Open != nil && rec == nil {
		return &AmbiguousError{Msg: fmt.Sprintf("PR #%d (%s) from %s was not opened by rebasebot; rebasebot does not take it over; nothing pushed", look.Open.Number, look.Open.URL, pub.Branch),
			Choices: []report.Action{{Command: "rebasebot publish --to " + quote(pub.Remote+"/<another-branch>"), Description: "publish to a branch of its own"}}}
	}
	prs := &look
	if o.PushOnly {
		prs = nil
	}
	at, err := readBranch(g, ep, r, pub, refs, prs, rec)
	if err != nil {
		return err
	}
	if !o.PushOnly {
		// Work published after that PR was closed did not end with it.
		if closed, same := look.ClosedUnchanged(id); same && at.touched() == "" {
			res.Action = "up-to-date"
			res.PR = prState(closed, "unchanged")
			r.Outcome = report.UpToDate
			r.Reason = fmt.Sprintf("PR #%d was %s with these inputs; rebasebot does not reopen it", closed.Number, closed.State)
			r.Summary = append(r.Summary, fmt.Sprintf("PR #%d (%s) was %s with these same inputs. Nothing pushed; it stays %s.", closed.Number, closed.URL, closed.State, closed.State))
			r.NextActions = []report.Action{{Command: "rebasebot sync --onto <newer-upstream> --to " + quote(res.Target), Description: "open a new PR once upstream has new commits"}}
			return nil
		}
	}
	if at.foreign() && pub.ExpectedHead == "" {
		return foreignError(pub, at.head)
	}
	resume := at.resumeCommand(r, pub, look.Open)
	unattended := stage1 || unread && !resolverWork(r)
	if unattended {
		if why := at.touched(); why != "" {
			dest, onto := at.inputs()
			err := leaveAlone(r, pub, look.Open, why, dest, onto, resume)
			if look.Open == nil && !o.PushOnly {
				needsPerson(r, pub, why, resume)
			}
			if rec != nil && at.session != nil && rec.Revision < at.session.Revision {
				r.Summary = append(r.Summary, fmt.Sprintf("The last publication stopped before it updated the PR, which still describes revision %d instead of %d. Publishing after the resume updates it.", rec.Revision, at.session.Revision))
			}
			return err
		}
	}
	if unattended && look.Open != nil && !r.Inputs.Policy.RebuildWhenDestMoves() && r.RefreshCommit == "" {
		if dest, onto := at.inputs(); onto == r.Inputs.Onto && dest != r.Inputs.DestTip {
			return waitForUpstream(r, look.Open, dest, resume)
		}
	}

	head := r.Head
	var pushed map[string]string
	if pub.Shape == report.ShapeLinear {
		if head, pushed, err = linear(g, r); err != nil {
			return err
		}
	}
	res.Head = head
	m, content, err := buildManifest(g, r, pub, repo, head, pushed)
	if err != nil {
		return err
	}
	rv, err := reviews(g, r, pub.Base, pushed)
	if err != nil {
		return err
	}
	people, err := newKeeper(g, ep, r, pub, refs, look.All, head)
	if err != nil {
		return err
	}
	defer people.close()
	if res.Kept, err = people.read(); err != nil {
		return err
	}
	prev := 0
	unchanged := false
	var gone []report.Decision
	if at.session != nil {
		prev = at.session.Revision
		unchanged = at.head == head && at.session.SyncID == id && contentOf(g, at.record) == content
	}
	if o.PROnly && !unchanged {
		return notPushed(pub, at.head, head)
	}
	if unchanged {
		// Everything is already on the remote, perhaps from a push that
		// stopped before the PR update. Only the PR and check remain.
		res.Action, res.Revision, res.Manifest = "unchanged", prev, at.record
		pub.Revision, pub.Manifest, pub.PublishedHead, pub.ExpectedHead, pub.SyncID, pub.Content = prev, at.record, head, head, id, content
	} else {
		if err := at.replaceable(r, pub, resume); err != nil {
			return err
		}
		if at.head == "" || at.over {
			// Commits pushed to the branch are gone with it, or kept.
			if pub.Unmapped = nil; r.Publication != nil {
				r.Publication.Unmapped = nil
			}
		} else if at.session != nil {
			gone = noLongerApplied(r, at.session.Session)
		}
		if us := openUnmapped(r); len(us) > 0 {
			return unmappedError(us)
		}
		pin, lacks, err := people.keep(at)
		if errors.Is(err, errMoved) {
			return lostLease(g, ep, r, pub, at, observedNotes, resume, stage1)
		}
		if err != nil {
			return err
		}
		rev := prev + 1
		var mc string
		for {
			m.Revision = rev
			if mc, err = writeManifest(g, r, m, content); err != nil {
				return err
			}
			got := refs[syncPrefix(id)+fmt.Sprintf("rev-%d", rev)]
			if got == "" || got == mc {
				break
			}
			rev++
		}
		res.Action, res.Revision, res.Manifest = "pushed", rev, mc
		pinned := map[string]string{syncPrefix(id) + fmt.Sprintf("rev-%d", rev): mc}
		for ref, sha := range m.Inputs {
			pinned[ref] = sha
		}
		kept := pin != nil && people.lists(pin.Ref)
		if pin != nil && !kept {
			pinned[pin.Ref] = pin.New
		}
		var immutable []string
		for _, ref := range report.SortedKeys(pinned) {
			if refs[ref] != pinned[ref] {
				res.Pushed = append(res.Pushed, report.RefUpdate{Ref: ref, Old: refs[ref], New: pinned[ref]})
				immutable = append(immutable, pinned[ref]+":"+ref)
			}
		}
		if observedNotes != "" {
			if _, err := g.RunEnv(ep.env, nil, []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", pub.Remote, notesRef(pub.Base)}); err != nil {
				return err
			}
		}
		notes, err := writeNotes(g, r, pushed, observedNotes, rev)
		if err != nil {
			return err
		}
		leased := []report.RefUpdate{
			{Ref: branchRef(pub.Branch), Old: at.head, New: head},
			{Ref: recordRef(pub.Branch), Old: at.record, New: mc},
			{Ref: notesRef(pub.Base), Old: observedNotes, New: notes},
		}
		if kept {
			// With the branch, so that neither happens without the other.
			leased = append(leased, *pin)
		}
		if lacks != nil {
			res.Kept = append(slices.DeleteFunc(res.Kept, func(k report.KeptCommits) bool { return k.Ref == lacks.Ref }), *lacks)
			// The next run reads them in this order. Another one would
			// change the PR.
			slices.SortFunc(res.Kept, func(a, b report.KeptCommits) int { return strings.Compare(a.Ref, b.Ref) })
		}
		for _, u := range leased {
			if u.Old != u.New {
				res.Pushed = append(res.Pushed, u)
			}
		}
		if !o.DryRun {
			// Immutable inputs and the manifest first, so the branch never
			// names a session a fresh checkout cannot fetch.
			if len(immutable) > 0 {
				if _, err := g.RunEnv(ep.env, nil, append([]string{"push", "--porcelain", "--", pub.Remote}, immutable...)); err != nil {
					return fmt.Errorf("pushing the session inputs to %s failed; nothing on the branch changed; rerun the same command: %w", pub.Remote, err)
				}
			}
			args := []string{"push", "--porcelain", "--atomic"}
			var specs []string
			for _, u := range leased {
				args = append(args, "--force-with-lease="+u.Ref+":"+u.Old)
				specs = append(specs, u.New+":"+u.Ref)
			}
			out, err := g.RunEnv(ep.env, nil, append(append(args, "--", pub.Remote), specs...), 1)
			if err != nil {
				if bytes.Contains(out, []byte("stale info")) || strings.Contains(err.Error(), "stale info") {
					return lostLease(g, ep, r, pub, at, observedNotes, resume, stage1)
				}
				return fmt.Errorf("pushing %s to %s failed; the session inputs are on the remote and a rerun reconciles them: %w", pub.Branch, pub.Remote, err)
			}
			g.Run(nil, []string{"update-ref", notesRef(pub.Base), notes})
		}
		pub.Revision, pub.Manifest, pub.PublishedHead, pub.ExpectedHead, pub.SyncID, pub.Content = rev, mc, head, head, id, content
		pub.Unmapped = nil
	}
	defer func() {
		if err == nil || o.DryRun {
			return
		}
		if res.PR == nil && look.Open != nil {
			res.PR = prState(look.Open, "failed")
		}
		err = &PushedError{Publish: res, Err: err}
	}()
	// The review refs follow the branch: a rerun after a partial push
	// rebuilds them, and refs for carries no longer reviewed go.
	rvUpdates, rvSpecs := reviewUpdates(refs, pub.Base, rv)
	if o.PROnly && len(rvSpecs) > 0 {
		return &AmbiguousError{Msg: fmt.Sprintf("the review refs under %s on %s do not match this session, so the PR would link resolutions that are not there; rebasebot pr pushes nothing", reviewPrefix(pub.Base), pub.Remote),
			Choices: pushChoices(pub)}
	}
	var pruned []string
	if !o.DryRun {
		r.Publication, r.Published = pub, true
		if err := save(g, r); err != nil {
			return err
		}
		if pub.Revision > 0 {
			// This session now holds the target, so older sessions
			// for it are superseded.
			pruned = pruneSuperseded(g, dir, r)
		}
	}
	res.Pushed = append(res.Pushed, rvUpdates...)
	if !o.DryRun && len(rvSpecs) > 0 {
		if _, err := g.RunEnv(ep.env, nil, append([]string{"push", "--porcelain", "--", pub.Remote}, rvSpecs...)); err != nil {
			return fmt.Errorf("the branch is pushed, but pushing its review refs under %s failed; rerun the same command: %w", reviewPrefix(pub.Base), err)
		}
	}
	summary := func() {
		publishSummary(r, pub, res)
		if len(gone) > 0 {
			r.Summary = append(r.Summary, fmt.Sprintf("Revision %d applied what this one does not: %s. That revision stays at %srev-%d.", prev, listDecisions(gone), syncPrefix(at.session.SyncID), prev))
		}
		r.Summary = append(r.Summary, pruned...)
		keptSummary(r, pub, res)
	}
	if o.PushOnly {
		summary()
		return nil
	}
	if look.Open != nil && !o.DryRun {
		// People may have changed it while this ran.
		now, err := f.Get(look.Open.URL)
		if err != nil {
			return fmt.Errorf("the branch is pushed, but reading the PR failed; rerun rebasebot publish to reconcile it: %w", err)
		}
		look.Open = now
	}
	d, err := desiredPR(r, pub, repo, head, res.Revision, prReviewsFor(ep, repo, pub.Base, rv))
	if err != nil {
		return err
	}
	if look.Open != nil && draftByHand(g, ep, pub, refs, look.Open, at.session) {
		d.Draft, d.Record.DraftByHand = true, true
	}
	ch, err := forge.Apply(f, look, d, o.DryRun)
	if err != nil {
		if o.DryRun {
			return fmt.Errorf("previewing the PR update failed; nothing was pushed or changed: %w", err)
		}
		if ch.PR != nil && ch.PR.Number > 0 {
			look.Open = ch.PR
		}
		return fmt.Errorf("the branch is pushed, but updating the PR failed; rerun rebasebot publish to reconcile it: %w", err)
	}
	res.PR = prState(ch.PR, ch.Action)
	res.PR.Fields, res.PR.Kept = ch.Fields, ch.Kept
	if ch.Replaces != nil {
		res.PR.Replaces = ch.Replaces.URL
	}
	if !o.DryRun {
		// The forge may report the new head a moment after the push.
		for i := 0; i < 10 && ch.PR.HeadSHA != head; i++ {
			time.Sleep(time.Duration(i*50) * time.Millisecond)
			if got, err := f.Get(ch.PR.URL); err == nil {
				ch.PR = got
			}
		}
		if ch.PR.HeadSHA != head {
			return fmt.Errorf("the forge still reports %s as the head of %s, not the pushed %s; rerun rebasebot publish", short(ch.PR.HeadSHA), ch.PR.URL, short(head))
		}
	}
	cr := checkRun(r, head, ch.PR.URL)
	// A dry run has not pushed head, so the forge does not know it yet
	// and holds no check on it: a real run would post one.
	posted := true
	if !o.DryRun || at.head == head {
		if posted, err = forge.Post(f, cr, o.DryRun); err != nil {
			if o.DryRun {
				return fmt.Errorf("previewing the %s check failed; nothing was pushed or changed: %w", forge.CheckName, err)
			}
			return fmt.Errorf("the PR is updated, but posting the %s check failed; rerun rebasebot publish: %w", forge.CheckName, err)
		}
	}
	res.Check = &report.CheckState{Name: cr.Name, HeadSHA: cr.HeadSHA, Conclusion: string(cr.Conclusion), Posted: posted}
	if !o.DryRun && (pub.PR != ch.PR.URL || pub.Number != ch.PR.Number) {
		pub.PR, pub.Number = ch.PR.URL, ch.PR.Number
		if err := save(g, r); err != nil {
			return err
		}
	}
	summary()
	if mc, ok := f.(forge.MergeCommits); ok && pub.Shape == report.ShapeSynthetic && r.SyncMerge != "" {
		if allowed, err := mc.AllowsMergeCommits(); err == nil && !allowed {
			r.Summary = append(r.Summary, fmt.Sprintf("Warning: %s does not allow merge commits. Land this PR with a merge commit; a squash or rebase rewrites the carries' commits, which the review notes and the next sync key on.", pub.BaseRepo))
		}
	}
	return nil
}

func prState(pr *forge.PR, action string) *report.PRState {
	return &report.PRState{URL: pr.URL, Number: pr.Number, Action: action, State: string(pr.State), Draft: pr.Draft, Title: pr.Title}
}

// PushedError is a publication that failed when the branch already held its
// head. Publish says what the run left on the remote, and names the PR if the
// branch has one.
type PushedError struct {
	Publish *report.PublishResult
	Err     error
}

func (e *PushedError) Error() string { return e.Err.Error() }

func (e *PushedError) Unwrap() error { return e.Err }

// notPushed is pr meeting a branch that does not hold this session.
func notPushed(pub *report.Publication, observed, head string) error {
	why := fmt.Sprintf("%s/%s holds another revision of this session or another session", pub.Remote, pub.Branch)
	switch {
	case observed == "":
		why = fmt.Sprintf("the branch %s is not on %s yet", pub.Branch, pub.Remote)
	case observed != head:
		why = fmt.Sprintf("%s/%s is at %s, not at this session's head %s", pub.Remote, pub.Branch, short(observed), short(head))
	}
	return &AmbiguousError{Msg: why + "; rebasebot pr opens the PR for a session already pushed and pushes nothing", Choices: pushChoices(pub)}
}

// pushChoices are the commands that push the session pr needs.
func pushChoices(pub *report.Publication) []report.Action {
	to := quote(pub.Remote + "/" + pub.Branch)
	return []report.Action{
		{Command: "rebasebot push --to " + to, Description: "push the branch, session refs and review refs, then rerun rebasebot pr"},
		{Command: "rebasebot publish --to " + to, Description: "or push and update the PR in one step"},
	}
}

// paused is a sync, or a session that never read the PR, meeting an open
// PR that carries a pause label. It changes nothing.
func paused(r *report.Report, pub *report.Publication, pr *forge.PR, label string) error {
	res := r.Publish
	res.Action = "paused"
	res.PR = prState(pr, "unchanged")
	r.Outcome = report.Paused
	r.Reason = fmt.Sprintf("PR #%d carries the pause label %s", pr.Number, label)
	r.Summary = append(r.Summary, fmt.Sprintf("PR #%d (%s) carries the pause label %s, so rebasebot left the PR and %s/%s as they are. Nothing pushed.", pr.Number, pr.URL, label, pub.Remote, pub.Branch))
	r.NextActions = []report.Action{
		{Command: "rebasebot resume " + quote(pr.URL), Description: "work on the paused PR; publish updates it after a resume"},
		{Command: "rebasebot sync --onto " + quote(r.Inputs.OntoArg) + " --to " + quote(pub.Remote+"/"+pub.Branch) + " --ignore-pause", Description: "or update the PR anyway with this sync"},
	}
	return nil
}

// waitForUpstream is a sync, or a session that never read the PR and has no
// decisions, meeting an open PR with no resolver work when only the
// destination moved, from dest, and the policy sets
// rebuild-when-dest-moves: false. A push would reset its approvals, so it
// waits for upstream or refresh changes. resume moves the PR anyway.
func waitForUpstream(r *report.Report, pr *forge.PR, dest, resume string) error {
	res := r.Publish
	res.Action = "left-alone"
	res.PR = prState(pr, "unchanged")
	r.Summary = append(r.Summary, fmt.Sprintf("Only the destination moved, from %s to %s, since PR #%d (%s) was published. pr.rebuild-when-dest-moves is false, so the PR waits for upstream or refresh changes. Nothing pushed.",
		short(dest), short(r.Inputs.DestTip), pr.Number, pr.URL))
	r.NextActions = []report.Action{{Command: resume, Description: "move the PR onto the new destination anyway, then publish"}}
	return nil
}

// leaveAlone is a sync, or a session that never read the branch and has no
// decisions, meeting a branch it may not replace because of why. dest and
// onto are the inputs of the last publication. It changes nothing and says
// whether they moved and which command, resume, picks the work up.
func leaveAlone(r *report.Report, pub *report.Publication, pr *forge.PR, why, dest, onto, resume string) error {
	res := r.Publish
	res.Action = "left-alone"
	what := "The branch " + res.Target
	if pr != nil {
		res.PR = prState(pr, "unchanged")
		what = fmt.Sprintf("PR #%d (%s)", pr.Number, pr.URL)
	}
	line := fmt.Sprintf("%s was left as is because %s. Nothing pushed.", what, why)
	do := "continue the work on it"
	switch destMoved, ontoMoved := dest != "" && dest != r.Inputs.DestTip, onto != "" && onto != r.Inputs.Onto; {
	case destMoved && ontoMoved:
		line = fmt.Sprintf("The destination moved from %s to %s and upstream from %s to %s. ", short(dest), short(r.Inputs.DestTip), short(onto), short(r.Inputs.Onto)) + line
		do = "move it onto the new destination and upstream and recheck its decisions"
	case destMoved:
		line = fmt.Sprintf("The destination moved from %s to %s. ", short(dest), short(r.Inputs.DestTip)) + line
		do = "move it onto the new destination and recheck its decisions"
	case ontoMoved:
		line = fmt.Sprintf("Upstream moved from %s to %s. ", short(onto), short(r.Inputs.Onto)) + line
		do = "move it onto the new upstream and recheck its resolutions"
	}
	r.Summary = append(r.Summary, line)
	r.NextActions = []report.Action{{Command: resume, Description: do}}
	return nil
}

// needsPerson makes that the outcome of r when no PR into the base shows the
// work that kept it off the branch. Nobody is asked to look at that work then,
// and it stops every later sync as well.
func needsPerson(r *report.Report, pub *report.Publication, why, resume string) {
	target := pub.Remote + "/" + pub.Branch
	work := "decisions are saved on " + target
	if why != holdsWork {
		work = "someone pushed to " + target
	}
	r.Outcome = report.NeedsResolver
	r.Reason = fmt.Sprintf("%s, but no PR into %s is open; run %s, then rebasebot publish, or delete the branch if nobody needs that work", work, pub.Base, resume)
	r.Summary = append(r.Summary, fmt.Sprintf("No PR into %s is open for it. Resume and publish it to open one, or delete the branch if nobody needs that work.", pub.Base))
	r.NextActions = append(r.NextActions, report.Action{Command: "git push " + quote(pub.Remote) + " --delete " + quote(pub.Branch), Description: "or discard that work, so the next sync starts over"})
}

// lostLease says what moved on the remote between publish's read, at, and
// its push. The notes belong to every PR into the base, so they move when
// another one is published.
func lostLease(g git.Repo, ep *endpoint, r *report.Report, pub *report.Publication, at branchState, notes, resume string, stage1 bool) error {
	again := report.Action{Command: "rebasebot publish --to " + quote(pub.Remote+"/"+pub.Branch), Description: "publish again"}
	if stage1 {
		again = report.Action{Command: "rebasebot sync --onto " + quote(r.Inputs.Onto) + " --to " + quote(pub.Remote+"/"+pub.Branch), Description: "sync again, which leaves work of other people alone"}
	}
	refs, err := lsRemote(g, ep.env, pub.Remote, branchRef(pub.Branch), recordRef(pub.Branch), notesRef(pub.Base))
	if err != nil {
		return fmt.Errorf("%s changed while this command ran, so nothing on the branch changed; rerun the same command: %w", pub.Remote, err)
	}
	head, record := refs[branchRef(pub.Branch)], refs[recordRef(pub.Branch)]
	if head == at.head && record == at.record {
		why := "a ref moved and moved back"
		if refs[notesRef(pub.Base)] != notes {
			why = fmt.Sprintf("another PR into %s updated the review notes they share", pub.Base)
		}
		return &AmbiguousError{Msg: fmt.Sprintf("the push lost a race: %s. %s is as it was. Nothing pushed. Local edits are saved.", why, capital(publishedName(pub))), Choices: []report.Action{again}}
	}
	name := func(sha string) string {
		if sha == "" {
			return "no branch"
		}
		return short(sha)
	}
	moved := fmt.Sprintf("%s, now %s", name(at.head), name(head))
	if head == at.head {
		moved = "its session record moved, and the head did not"
	}
	if !stage1 {
		again = report.Action{Command: resume, Description: "inspect what changed and reapply matching decisions"}
	}
	return &AmbiguousError{Msg: fmt.Sprintf("%s changed while this command ran (%s). Nothing pushed. Local edits are saved.", publishedName(pub), moved), Choices: []report.Action{again}}
}

// publishSummary says what happened and what to run next.
func publishSummary(r *report.Report, pub *report.Publication, res *report.PublishResult) {
	where := res.Target
	if res.PR != nil && res.PR.URL != "" {
		where = res.PR.URL
	}
	readiness := "ready for review"
	if res.PR != nil && res.PR.Draft {
		readiness = "still a draft, because a person made it one"
	}
	if r.Outcome != report.Ready || len(openUnmapped(r)) > 0 {
		var marks []string
		if res.PR != nil && res.PR.Draft && needsDraft(r) {
			marks = append(marks, "draft")
		}
		if ls := r.Inputs.Policy.ResolverLabels(); len(ls) > 0 {
			marks = append(marks, "labels: "+strings.Join(ls, ", "))
		}
		if len(marks) > 0 {
			readiness = "marked as needing a resolver (" + strings.Join(marks, "; ") + ")"
		} else {
			readiness = "marked as needing a resolver"
		}
	}
	switch {
	case res.Action == "unchanged" && len(res.Pushed) > 0:
		verb := "Rebuilt"
		if res.DryRun {
			verb = "Would rebuild"
		}
		r.Summary = append(r.Summary, fmt.Sprintf("%s already has revision %d at %s. %s its review refs under %s.", where, res.Revision, short(res.Head), verb, reviewPrefix(pub.Base)))
	case res.Action == "unchanged" && res.PR != nil && res.PR.Action == "unchanged" && (res.Check == nil || !res.Check.Posted):
		r.Summary = append(r.Summary, fmt.Sprintf("Up to date: %s already has revision %d at %s. Nothing pushed.", where, res.Revision, short(res.Head)))
	case res.Action == "unchanged" && res.PR == nil:
		r.Summary = append(r.Summary, fmt.Sprintf("Up to date: %s already holds revision %d at %s. Nothing pushed.", where, res.Revision, short(res.Head)))
	case res.DryRun && res.PR != nil:
		r.Summary = append(r.Summary, fmt.Sprintf("Would publish revision %d at %s to %s and %s PR %s, %s. Nothing pushed.", res.Revision, short(res.Head), res.Target, verbFor(res.PR.Action), res.PR.Name(), readiness))
	case res.DryRun:
		r.Summary = append(r.Summary, fmt.Sprintf("Would push revision %d at %s to %s. Nothing pushed.", res.Revision, short(res.Head), res.Target))
	case res.PR != nil:
		r.Summary = append(r.Summary, fmt.Sprintf("Published revision %d at %s to %s. PR %s %s, %s.", res.Revision, short(res.Head), res.Target, where, res.PR.Action, readiness))
	default:
		r.Summary = append(r.Summary, fmt.Sprintf("Pushed revision %d at %s to %s with its session and review notes. No PR changed.", res.Revision, short(res.Head), res.Target))
	}
	if res.PR != nil && res.PR.Replaces != "" {
		r.Summary = append(r.Summary, "It replaces "+res.PR.Replaces+".")
	}
	switch {
	case res.DryRun && res.PR != nil && r.Command == "pr":
		r.NextActions = []report.Action{{Command: "rebasebot pr", Description: "apply this update"}}
	case res.DryRun && res.PR != nil:
		r.NextActions = []report.Action{{Command: "rebasebot publish", Description: "apply this update"}}
	case res.DryRun:
		r.NextActions = []report.Action{{Command: "rebasebot push", Description: "push it"}}
	case pub.PR != "":
		r.NextActions = []report.Action{{Command: "rebasebot resume " + quote(pub.PR), Description: "pick the PR up in another checkout"}}
		if r.Outcome != report.Ready {
			what := "keep resolving the carries that need work"
			if r.Plan.Merge() {
				what = "resolve the merge"
			}
			r.NextActions = append([]report.Action{{Command: "rebasebot next", Description: what}}, r.NextActions...)
		}
	default:
		r.NextActions = []report.Action{{Command: "rebasebot status", Description: "see saved progress"}}
	}
}

func verbFor(action string) string {
	switch action {
	case "created":
		return "open"
	case "updated":
		return "update"
	}
	return "keep"
}

// needsDraft reports whether rebasebot marks the PR that shows s as a draft.
func needsDraft(s *report.Report) bool {
	return (s.Outcome != report.Ready || len(openUnmapped(s)) > 0) && s.Inputs.Policy.ResolverDraft()
}

// draftByHand reports whether a person made the open PR pr a draft, which
// rebasebot then never takes back. It is rebasebot's own draft only when the
// publication that the PR's record names asked for one. That may be an older
// one than m, the last on the branch, when a command stopped before it updated
// the PR. A draft that nothing explains counts as a person's.
func draftByHand(g git.Repo, ep *endpoint, pub *report.Publication, refs map[string]string, pr *forge.PR, m *manifest) bool {
	if !pr.Draft {
		return false
	}
	rec, err := forge.ParseRecord(pr.Body)
	if err != nil || rec == nil || rec.DraftByHand {
		return true
	}
	if m == nil || m.SyncID != rec.SyncID || m.Revision != rec.Revision {
		ref := syncPrefix(rec.SyncID) + fmt.Sprintf("rev-%d", rec.Revision)
		sha := refs[ref]
		if sha == "" {
			refs, err := lsRemote(g, ep.env, pub.Remote, ref)
			if sha = refs[ref]; err != nil || sha == "" {
				return true
			}
		}
		if m, err = readManifest(g, ep.env, pub.Remote, ref, sha); err != nil {
			return true
		}
	}
	return !needsDraft(m.Session)
}

// desiredPR is what the PR should show for this publication. The
// policy's pr: section sets its title and how a PR that needs a
// resolver is marked; a ready PR loses the tool's labels.
func desiredPR(r *report.Report, pub *report.Publication, repo, head string, rev int, rv prReviews) (forge.Desired, error) {
	pol := r.Inputs.Policy
	title := fmt.Sprintf("Sync upstream %s into %s", short(r.Inputs.Onto), pub.Base)
	if r.SyncMerge == "" && r.RefreshCommit != "" {
		title = fmt.Sprintf("Refresh %s", pub.Base)
	}
	if t, ok, err := pol.PRTitle(titleData(r, pub)); ok {
		if err != nil {
			return forge.Desired{}, fmt.Errorf("%s pr.title: %w", policy.File, err)
		}
		title = t
	}
	var labels []string
	if r.Outcome != report.Ready || len(openUnmapped(r)) > 0 {
		labels = slices.Clone(pol.ResolverLabels())
	}
	return forge.Desired{HeadRepo: repo, HeadBranch: pub.Branch, BaseBranch: pub.Base, Title: title,
		Text: func(url string) string { return prText(r, url, rv) }, Draft: needsDraft(r), Labels: labels,
		Record: forge.Record{SyncID: r.Session.ID, Revision: rev, PublishedHead: head, DestTip: r.Inputs.DestTip, Onto: r.Inputs.Onto,
			InputsHash: r.Session.ID, HasResolverWork: resolverWork(r)}}, nil
}

// titleData is what pr.title can name. Onto.Ref is the ref --onto
// named or onto: chose, without refs/heads/, refs/tags/ or refs/remotes/,
// or the short commit when that was a commit ID.
func titleData(r *report.Report, pub *report.Publication) policy.PRTitleData {
	ref := report.RefName(r.Inputs.OntoArg)
	if r.Inputs.NamesCommit() {
		ref = short(r.Inputs.Onto)
	}
	return policy.PRTitleData{
		Onto: policy.OntoRef{SHA: r.Inputs.Onto, Short: short(r.Inputs.Onto), Ref: ref},
		Dest: policy.DestRef{SHA: r.Inputs.DestTip, Short: short(r.Inputs.DestTip), Branch: pub.Base},
	}
}

// prReviews is what the PR body says about each carry's review commits.
type prReviews struct {
	byCarry map[string]review
	// prefix holds the review refs.
	prefix string
	// commitURL links a commit of the head repository on the forge's web
	// pages, or is nil on a forge without them.
	commitURL func(sha string) string
}

// prReviewsFor indexes the review commits for the PR body. On GitHub each
// links to its commit page in the head repository.
func prReviewsFor(ep *endpoint, repo, base string, rv []review) prReviews {
	p := prReviews{byCarry: map[string]review{}, prefix: reviewPrefix(base)}
	for _, x := range rv {
		p.byCarry[x.Carry] = x
	}
	if ep != nil && ep.gh != nil {
		web := "https://" + ep.gh.Host + "/" + repo
		p.commitURL = func(sha string) string { return web + "/commit/" + sha }
	}
	return p
}

// prText is the managed section of the PR body: what needs attention,
// the exact resume command, open findings, decisions, preparation commits, then
// per-carry outcomes with their review commits, the rule or resolver
// behind each settled path, the optional review notes, and upstream's
// delta on owned paths. It stays within maxPRText, cutting the later
// parts first.
func prText(r *report.Report, url string, rv prReviews) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**rebasebot: %s.** %s.\n\n", r.Outcome, sentence(capital(r.Reason)))
	switch {
	case r.SyncMerge == "" && len(r.Results) == 0 && r.RefreshCommit != "":
		fmt.Fprintf(&b, "Refreshes %s (already contains upstream %s).\n\n", short(r.Inputs.DestTip), short(r.Inputs.Onto))
	case r.Plan.Merge() && len(r.Results) == 1:
		fmt.Fprintf(&b, "Merges upstream %s into %s (%s) since merge base %s: %s.\n\n", codeSpan(ontoName(r.Inputs)), codeSpan(destName(r.Inputs)), short(r.Inputs.DestTip), short(r.Plan.SourceOld), r.Results[0].Outcome)
	default:
		fmt.Fprintf(&b, "Replays %d carries from %s onto upstream %s: %s.\n\n", len(r.Results), short(r.Inputs.DestTip), short(r.Inputs.Onto), report.CountLine(r.Counts()))
	}
	if r.Publish != nil {
		b.WriteString(prKept(r.Publish.Kept))
	}
	b.WriteString(prLeaving(r))
	b.WriteString(prAdvice(r))
	if url != "" {
		fmt.Fprintf(&b, "To work on it in any checkout, run\n\n    rebasebot resume %s\n\n", url)
	}
	var pending []string
	for _, res := range r.Results {
		if res.Outcome == report.Pending {
			var ps []string
			for _, c := range res.Conflicts {
				ps = append(ps, codeSpan(c.Path))
			}
			pending = append(pending, fmt.Sprintf("- %s · %s: %s", short(res.Carry.SHA), codeSpan(res.Carry.Subject), strings.Join(ps, ", ")))
		}
	}
	if len(pending) > 0 {
		b.WriteString("Paths needing a resolver:\n\n" + strings.Join(pending, "\n") + "\n\n")
	}
	if s := openFindings(r); s != "" {
		b.WriteString(s + "\n")
	}
	var ds []string
	for _, d := range r.Decisions {
		if d.Status != report.DecisionActive {
			continue
		}
		line := fmt.Sprintf("- %s %s · %s by %s (%s)", d.Kind, short(d.Carry), codeSpan(d.Subject), codeSpan(d.Actor.Name), d.Actor.Kind)
		if d.Kind == report.DecisionArrange {
			line = fmt.Sprintf("- arrange · %s by %s (%s)", codeSpan(d.Subject), codeSpan(d.Actor.Name), d.Actor.Kind)
		}
		if d.Reason != "" {
			line += ": " + codeSpan(d.Reason)
		}
		ds = append(ds, line)
		if d.Arrangement != nil {
			for _, e := range d.Arrangement.Entries {
				l := fmt.Sprintf("  - %s %s", e.Op, short(e.Carry))
				if e.Op == report.ArrangeReword {
					subject, _, _ := strings.Cut(e.Message, "\n")
					l += ": " + codeSpan(subject)
				}
				ds = append(ds, l)
			}
		}
	}
	if len(ds) > 0 {
		b.WriteString("Decisions:\n\n" + strings.Join(ds, "\n") + "\n\n")
	}
	if len(r.Preparation) > 0 {
		var ps []string
		for _, pr := range r.Preparation {
			line := fmt.Sprintf("- %s (%s)", pr.Name, pr.Status)
			if pr.Commit != "" {
				line += fmt.Sprintf(": %s · %s", short(pr.Commit), codeSpan(pr.Subject))
			}
			if files := pr.Ignored(); files != "" {
				line += "\n  - " + codeSpan(files)
			}
			ps = append(ps, line)
		}
		b.WriteString("Preparation:\n\n" + strings.Join(ps, "\n") + "\n\n")
	}
	switch {
	case len(rv.byCarry) > 0 && r.Plan.Merge():
		fmt.Fprintf(&b, "The merge has two review commits under %s: `conflicts:` is Git's merge with its markers on upstream, and `resolution:` puts the published tree on top, so their diff is the resolution.\n\n", codeSpan(rv.prefix+r.Inputs.DestTip))
	case len(rv.byCarry) > 0:
		fmt.Fprintf(&b, "Each carry that a rule, a resolver or an accepted flag changed has two review commits under %s: `conflicts:` is Git's merge with its markers, and `resolution:` puts the published tree on top.\n\n", codeSpan(rv.prefix+"<carry>"))
	}
	head := fitText(b.String(), maxPRText-maxOmitted)
	b.Reset()
	b.WriteString(head)
	more := "rebasebot report shows everything"
	if url != "" {
		more = "rebasebot resume " + url + " and then rebasebot report show everything"
	}
	// add writes s while it fits. The first part that does not fit is
	// counted in one line, and nothing after it is written.
	cut := false
	add := func(s string, omitted func() string) bool {
		if cut {
			return false
		}
		if b.Len()+len(s) > maxPRText-maxOmitted {
			fmt.Fprintf(&b, "\n%s not shown to keep the PR description under GitHub's limit; %s.\n", capital(omitted()), more)
			cut = true
			return false
		}
		b.WriteString(s)
		return true
	}
	if len(r.Results) > 0 {
		const tableHeader = "| Carry | Outcome | Replayed |\n| --- | --- | --- |\n"
		for i, res := range r.Results {
			outcome := string(res.Outcome)
			switch {
			case res.SquashedInto != "":
				outcome += fmt.Sprintf(" · %s into %s", res.ArrangeOp, short(res.SquashedInto))
			case res.ArrangeOp == report.ArrangeReword:
				outcome += " · reworded: " + codeCell(res.RewordedSubject)
			}
			replayed := short(res.ReplayedSHA)
			if x, ok := rv.byCarry[res.Carry.SHA]; ok {
				if rv.commitURL != nil {
					replayed += fmt.Sprintf(" · [resolution](%s)", rv.commitURL(x.Resolution))
				} else {
					replayed += " · resolution " + short(x.Resolution)
				}
			}
			row := fmt.Sprintf("| %s · %s | %s | %s |\n", short(res.Carry.SHA), codeCell(res.Carry.Subject), outcome, replayed)
			if i == 0 {
				row = tableHeader + row
			}
			if !add(row, func() string { return plural(len(r.Results)-i, "more carry is", "more carries are") }) {
				break
			}
		}
	}
	settled := settledPaths(r)
	for i, l := range settled {
		if i == 0 {
			l = "\nHow each settled path was resolved:\n\n" + l
		}
		if !add(l+"\n", func() string { return plural(len(settled)-i, "more settled path is", "more settled paths are") }) {
			break
		}
	}
	if notes := prNotes(r); notes != "" {
		add(notes, func() string {
			return plural(r.ReviewNotes(), "optional review note is", "optional review notes are")
		})
	}
	deltas := ownedDeltas(r)
	for i, d := range deltas {
		if i == 0 {
			d = "\n" + d
		}
		if !add(d, func() string {
			return plural(len(deltas)-i, "more upstream delta on an owned path is", "more upstream deltas on owned paths are")
		}) {
			break
		}
	}
	return b.String()
}

// settledPaths names the rule or resolver behind each path a rule or a
// resolver settled, one line per carry.
func settledPaths(r *report.Report) []string {
	var out []string
	for _, res := range r.Results {
		lead := fmt.Sprintf("- %s · %s: ", short(res.Carry.SHA), codeSpan(res.Carry.Subject))
		var ps []string
		byRule := map[string]bool{}
		for _, pr := range res.Rules {
			if pr.Applied {
				byRule[pr.Path] = true
				ps = append(ps, fmt.Sprintf("%s by rule `%s` (%s line %d)", codeSpan(pr.Path), pr.Rule, policy.File, pr.Line))
			}
		}
		if res.Outcome == report.Proposed {
			by := "a saved resolution"
			if d := activeDecision(r, report.DecisionResolve, res.Carry.SHA); d != nil {
				by = fmt.Sprintf("resolver %s (%s), decision %s", codeSpan(d.Actor.Name), d.Actor.Kind, d.ID)
			}
			var cs []string
			for _, c := range res.Conflicts {
				if !byRule[c.Path] {
					cs = append(cs, codeSpan(c.Path))
				}
			}
			if len(cs) == 0 {
				ps = append(ps, "edited by "+by)
			} else {
				ps = append(ps, strings.Join(cs, ", ")+" by "+by)
			}
		}
		if len(ps) > 0 {
			out = append(out, lead+strings.Join(ps, "; "))
		}
	}
	return out
}

// maxDelta bounds each owned path's upstream delta in the PR body.
const maxDelta = 4000

// ownedDeltas shows, for each owned path a rule settled, what upstream
// changed there, folded so it does not crowd the page.
func ownedDeltas(r *report.Report) []string {
	var out []string
	for _, res := range r.Results {
		for _, pr := range res.Rules {
			if !pr.Applied || pr.Rule != policy.RuleOwned || pr.UpstreamDelta == "" {
				continue
			}
			delta := pr.UpstreamDelta
			if len(delta) > maxDelta {
				delta = delta[:maxDelta]
				if i := strings.LastIndexByte(delta, '\n'); i > 0 {
					delta = delta[:i+1]
				}
				delta = strings.ToValidUTF8(delta, "") + "... cut; rebasebot show " + short(res.Carry.SHA) + " shows the rest\n"
			}
			out = append(out, fmt.Sprintf("<details><summary>Upstream's delta on owned %s · %s · %s</summary>\n\n%s\n\n</details>\n",
				codeHTML(pr.Path), short(res.Carry.SHA), codeHTML(res.Carry.Subject), codeBlock(delta)))
		}
	}
	return out
}

// maxPRText bounds the managed text of a PR body, well under GitHub's
// 65,536 characters, so the hidden record after it and a person's own
// text fit. maxOmitted is room for the line that counts omitted rows.
const (
	maxPRText  = 60000
	maxOmitted = 400
)

// fitText cuts text at a line boundary to at most n bytes and says how
// much it cut.
func fitText(text string, n int) string {
	if len(text) <= n {
		return text
	}
	cut := text[:n-maxOmitted]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	}
	cut = strings.ToValidUTF8(cut, "")
	return cut + fmt.Sprintf("\n%d more characters are not shown to keep the PR description under GitHub's limit; rebasebot report shows everything.\n\n", len(text)-len(cut))
}

// checkRun is the rebasebot check for head on the PR at prURL. It
// passes only when the session is ready and no unmapped commit waits.
func checkRun(r *report.Report, head, prURL string) forge.CheckRun {
	c := forge.CheckRun{Name: forge.CheckName, HeadSHA: head, Conclusion: forge.Fail, Annotations: []forge.Annotation{}, DetailsURL: checkDetailsURL(prURL)}
	us := openUnmapped(r)
	if r.Outcome == report.Ready && len(us) == 0 {
		c.Conclusion = forge.Pass
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s.", r.Outcome, sentence(capital(r.Reason)))
	byActor := map[string]int{}
	add := func(res *report.Result, ck report.Check) {
		level := ""
		msg := ck.Name + ": " + report.OneLine(ck.Evidence)
		switch {
		case ck.Accepted != nil:
			level = "notice"
			byActor[ck.Accepted.Actor.Name]++
			msg = fmt.Sprintf("accepted by %s: %s (%s)", report.OneLine(ck.Accepted.Actor.Name), report.OneLine(ck.Accepted.Reason), msg)
		case ck.Result == report.Fail:
			level = "failure"
		case ck.Result == report.Flag:
			level = "warning"
		default:
			return
		}
		if res != nil {
			msg = short(res.Carry.SHA) + " · " + report.OneLine(res.Carry.Subject) + ": " + msg
		}
		for _, l := range shownLines(ck) {
			msg += "\n| " + report.OneLine(l)
		}
		for _, p := range about(ck) {
			c.Annotations = append(c.Annotations, forge.Annotation{Path: p, Line: ck.Line, Level: level, Message: msg})
		}
	}
	for i := range r.Results {
		res := &r.Results[i]
		for _, cf := range res.Conflicts {
			if res.Outcome == report.Pending {
				c.Annotations = append(c.Annotations, forge.Annotation{Path: cf.Path, Level: "failure", Message: short(res.Carry.SHA) + " · " + report.OneLine(res.Carry.Subject) + ": unresolved conflict"})
			}
		}
		for _, ck := range res.Checks {
			add(res, ck)
		}
	}
	for _, ck := range r.FinalChecks {
		add(nil, ck)
	}
	for _, name := range report.SortedKeys(byActor) {
		fmt.Fprintf(&b, " %s accepted by %s.", plural(byActor[name], "flag", "flags"), codeSpan(name))
	}
	if n := len(us); n > 0 {
		fmt.Fprintf(&b, " %s to no carry.", plural(n, "commit on the branch belongs", "commits on the branch belong"))
	}
	if s := strings.TrimSpace(openFindings(r)); s != "" {
		b.WriteString("\n\n" + s)
	}
	if len(us) > 0 {
		b.WriteString("\n\nCommits on the branch that no carry accounts for:")
		for _, u := range us {
			fmt.Fprintf(&b, "\n- %s %s", short(u.SHA), codeSpan(u.Subject))
			if len(u.Candidates) > 0 {
				fmt.Fprintf(&b, " (carries touching the same paths: %s)", shorts(u.Candidates))
			}
		}
		resume := "rebasebot resume <PR URL>"
		if r.Publication != nil && r.Publication.PR != "" {
			resume = "rebasebot resume " + quote(r.Publication.PR)
		}
		fmt.Fprintf(&b, "\n\nTo fold each into its carry, run %s, then `rebasebot edit <carry> --fold-in <commit>`, `rebasebot continue` and `rebasebot publish`.", codeSpan(resume))
	}
	c.Summary = b.String()
	return c
}

// checkDetailsURL is the page a check links: the GitHub Actions run
// posting it when there is one, else the PR.
func checkDetailsURL(prURL string) string {
	id, repo := strings.TrimSpace(os.Getenv("GITHUB_RUN_ID")), strings.TrimSpace(os.Getenv("GITHUB_REPOSITORY"))
	if id == "" || repo == "" {
		return prURL
	}
	server := strings.TrimRight(strings.TrimSpace(os.Getenv("GITHUB_SERVER_URL")), "/")
	if server == "" {
		server = "https://github.com"
	}
	return server + "/" + repo + "/actions/runs/" + id
}
