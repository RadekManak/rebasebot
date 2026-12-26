package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

const (
	recordFile     = "report.json"
	checksumFile   = "report.json.sha256"
	provenanceFile = "replay-provenance.json"
)

const (
	// sessionRefs holds the head of each saved session.
	sessionRefs = "refs/rebasebot/sessions/"
	// savedRefs holds the resolutions that decisions name.
	savedRefs = "refs/rebasebot/saved/"
)

// Sessions live under the common git directory, so every worktree of the
// repository sees them and none of them is in a working tree.
func sessionsDir(g git.Repo) (string, error) {
	d, err := g.GitDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "rebasebot"), nil
}

// save writes the report as the session record. The staging refs hold the
// commits it names first, and the session's refs move to them last. The
// rename of the record is what commits it: a crash before leaves the last
// session as it was, and settle finishes one after.
func save(g git.Repo, r *report.Report) error {
	root, err := sessionsDir(g)
	if err != nil {
		return err
	}
	r.Session.Dir = filepath.Join(root, r.Session.ID)
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := forgetNothing(g); err != nil {
		return err
	}
	if err := stage(g, r); err != nil {
		return err
	}
	if err := writeRecord(r.Session.Dir, append(b, '\n')); err != nil {
		dropStaging(g, r)
		return fmt.Errorf("the session in %s could not be saved and stays as it was: %w", r.Session.Dir, err)
	}
	writeProvenance(r.Session.Dir, r.LocalProvenance)
	if err := promote(g, r); err != nil {
		return fmt.Errorf("session %s is saved, but moving its refs failed; the next command that changes sessions moves them: %w", r.Session.ID, err)
	}
	return nil
}

// noRecord stands in a checksum file for the record that a first save has
// none of to replace.
const noRecord = "-"

// writeRecord replaces the record in dir. While it does, the checksum file
// also names the record being replaced, so whichever of the two is on disk
// is whole and valid at every moment.
func writeRecord(dir string, b []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		// A command that was killed while it wrote left this.
		if (strings.HasPrefix(e.Name(), "."+recordFile) || strings.HasPrefix(e.Name(), "."+provenanceFile)) && strings.HasSuffix(e.Name(), ".tmp") {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	sum, replaced := checksum(b)+"\n", noRecord
	if old, err := readRecord(dir); err == nil {
		replaced = checksum(old)
	}
	if err := writeAtomic(filepath.Join(dir, checksumFile), []byte(sum+replaced+"\n")); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, recordFile), b); err != nil {
		return err
	}
	// The session is saved. If this fails, the longer file is as valid.
	writeAtomic(filepath.Join(dir, checksumFile), []byte(sum))
	return nil
}

// hasRecord reports whether a save ever finished in dir. A checksum file
// without a record then means that somebody removed it, which readRecord
// reports, unless a first save was stopped between the two.
func hasRecord(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, recordFile)); err == nil {
		return true
	}
	sums, err := os.ReadFile(filepath.Join(dir, checksumFile))
	return err == nil && !strings.HasSuffix(string(sums), "\n"+noRecord+"\n")
}

// readRecord returns the record in dir once it matches its checksum. The
// error is os.ErrNotExist only when no save ever finished there.
func readRecord(dir string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(dir, recordFile))
	sums, serr := os.ReadFile(filepath.Join(dir, checksumFile))
	if errors.Is(err, os.ErrNotExist) && hasRecord(dir) {
		return nil, fmt.Errorf("session %s has lost its record %s", dir, recordFile)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the session in %s: %w", dir, err)
	}
	if err := serr; err != nil {
		return nil, fmt.Errorf("session record %s has no checksum, so nothing shows that it is whole: %v", dir, err)
	}
	if !slices.Contains(strings.Fields(string(sums)), checksum(b)) {
		return nil, fmt.Errorf("session record %s does not match its checksum; it was edited or damaged", dir)
	}
	return b, nil
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// beforeWrite is called before each change to a session's files. Tests
// stop the process there.
var beforeWrite = func(path string) {}

func writeAtomic(path string, data []byte) error { return local.WriteAtomic(path, data, beforeWrite) }

// AmbiguousError refuses a command that could mean several things and
// lists the exact choices.
type AmbiguousError struct {
	Msg     string
	Choices []report.Action
}

func (e *AmbiguousError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("%d saved sessions match; choose one with --state-dir", len(e.Choices))
}

var errNoSession = errors.New("no saved session in this repository; run rebasebot sync --onto <upstream> --no-publish first, or rebasebot resume <pr-url> to pick up a published PR")

// Load reads a saved session for cmd. Without stateDir it takes the only
// session, the one whose open repair is the current worktree, the one
// this worktree is bound to, or the only one whose destination is HEAD,
// and otherwise refuses with the exact choices. It never reads the
// network.
func Load(g git.Repo, stateDir, cmd string) (*report.Report, error) {
	if stateDir != "" {
		return read(stateDir)
	}
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	dirs, err := sessionDirs(root)
	if err != nil {
		return nil, err
	}
	switch len(dirs) {
	case 0:
		return nil, errNoSession
	case 1:
		return read(dirs[0])
	}
	if top, err := g.Out("rev-parse", "--show-toplevel"); err == nil {
		for _, d := range dirs {
			if r, err := read(d); err == nil && r.Repair != nil && samePath(r.Repair.Worktree, top) {
				return r, nil
			}
		}
	}
	// A bound session is taken even when its record is damaged, so the
	// damage is reported instead of hidden behind another choice. A
	// pointer to a session that is gone is ignored.
	if id := boundSession(g); id != "" {
		if d := filepath.Join(root, id); slices.Contains(dirs, d) {
			return read(d)
		}
	}
	head, err := g.Commit("HEAD")
	if err != nil {
		return nil, err
	}
	var here []string
	for _, d := range dirs {
		if r, err := read(d); err == nil && r.Inputs.DestTip == head {
			here = append(here, d)
		}
	}
	if len(here) == 1 {
		return read(here[0])
	}
	if len(here) > 1 {
		dirs = here
	}
	amb := &AmbiguousError{}
	for _, d := range dirs {
		amb.Choices = append(amb.Choices, report.Action{
			Command:     "rebasebot " + cmd + " --state-dir " + quote(d),
			Description: describe(d),
		})
	}
	return nil, amb
}

// sessionPointerFile names the session a worktree works on. It lives in
// the worktree's own git directory, so each linked worktree has its own
// and Git removes it with the worktree.
const sessionPointerFile = "rebasebot-session"

// bindSession makes id the session that commands run in g's worktree
// load without --state-dir.
func bindSession(g git.Repo, id string) error {
	d, err := g.WorktreeGitDir()
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(d, sessionPointerFile), []byte(id+"\n"))
}

// boundSession is the session g's worktree is bound to, or "" when it
// is bound to none or the pointer does not hold a session ID.
func boundSession(g git.Repo) string {
	d, err := g.WorktreeGitDir()
	if err != nil {
		return ""
	}
	return boundIn(d)
}

// boundIn is boundSession for the worktree whose own git directory is d.
func boundIn(d string) string {
	b, err := os.ReadFile(filepath.Join(d, sessionPointerFile))
	if err != nil {
		return ""
	}
	id := string(bytes.TrimSpace(b))
	if !validSessionID(id) {
		return ""
	}
	return id
}

func validSessionID(id string) bool {
	_, err := hex.DecodeString(id)
	return err == nil && len(id) == 12
}

// saveAndBind saves r and binds the caller's worktree, dir, to it, so
// later commands there load this session without --state-dir, and publish
// takes it even if an earlier sync had set it aside. dir is
// where the command ran, not the main worktree it may run git in.
func saveAndBind(g git.Repo, dir string, r *report.Report) error {
	if err := save(g, r); err != nil {
		return err
	}
	if err := bindSession(git.Repo{Dir: dir}, r.Session.ID); err != nil {
		return fmt.Errorf("session %s is saved, but binding the worktree %s to it failed: %w", r.Session.ID, dir, err)
	}
	marks, err := asideMarks(r.Session.Dir)
	for _, m := range marks {
		if err == nil {
			err = os.Remove(m)
		}
	}
	if err != nil {
		return fmt.Errorf("session %s is saved, but publish would still leave it out: %w", r.Session.ID, err)
	}
	return nil
}

// samePublishTarget reports whether a and b publish to the same branch
// of the same repository.
func samePublishTarget(a, b *report.Publication) bool {
	return a != nil && b != nil && a.Branch == b.Branch && a.Repo == b.Repo
}

// pruneSuperseded removes the saved sessions that keep replaces: those
// publishing to the same target, so a newer PR or upstream leaves one
// session per target. It runs under the session lock after keep is
// saved. Damaged records and sessions with an open repair worktree stay.
// Leftover repair worktrees under .rebasebot/wt/<id>/ are removed first
// (dirty ones are backed up under refs/rebasebot/backup/<id>/); a
// session with a worktree that cannot be safely removed stays so no
// worktree is orphaned. The saved and backup refs of a removed session
// stay too: carried decisions still name refs/rebasebot/saved/<id>/,
// and backups are the user's. The directory goes after the refs, so a
// session that a crash left half removed is found and removed again. A
// session whose unpublished decisions keep does not have stays as well.
// It returns the summary lines about what it removed and kept.
func pruneSuperseded(g git.Repo, callerDir string, keep *report.Report) []string {
	root, err := sessionsDir(g)
	if err != nil {
		return nil
	}
	dirs, err := sessionDirs(root)
	if err != nil {
		return nil
	}
	main, _ := mainWorktree(g)
	pub := keep.Publication
	var pruned, lines []string
	for _, d := range dirs {
		if filepath.Base(d) == keep.Session.ID {
			continue
		}
		other, err := read(d)
		if err != nil || !samePublishTarget(other.Publication, keep.Publication) {
			continue
		}
		if other.Repair != nil && exists(other.Repair.Worktree) {
			continue
		}
		if ds := lacking(keep, unpublishedWork(g, other)); len(ds) > 0 {
			from := pub.PR
			if from == "" {
				from = pub.Remote + "/" + pub.Branch
			}
			lines = append(lines, fmt.Sprintf("Session %s for %s/%s stays, because it holds work that was never published and that this session does not have: %s. rebasebot resume %s brings it in.",
				other.Session.ID, pub.Remote, pub.Branch, listDecisions(ds), quote(from)))
			continue
		}
		if other.Repair != nil {
			s := &session{g: g, r: other}
			// The record holds what its last command said.
			other.Summary = nil
			if s.forget(other.Repair) != nil {
				continue
			}
			lines = append(lines, other.Summary...)
		}
		if main != "" {
			wtRoot := filepath.Join(main, ".rebasebot", "wt", other.Session.ID)
			if !cleanSessionWorktrees(g, callerDir, other, wtRoot) {
				continue
			}
		}
		id := other.Session.ID
		refs, _ := g.Lines("for-each-ref", "--format=%(refname)", sessionRefs+id, "refs/rebasebot/steps/"+id)
		for _, ref := range refs {
			g.Run(nil, []string{"update-ref", "-d", ref})
		}
		beforeWrite(d)
		away := filepath.Join(root, "."+id+prunedSuffix)
		if err := os.Rename(d, away); err != nil {
			continue
		}
		beforeWrite(away)
		os.RemoveAll(away)
		label := id
		if n := other.Publication.Number; n > 0 {
			label += fmt.Sprintf(" (PR #%d)", n)
		}
		pruned = append(pruned, label)
	}
	if len(pruned) > 0 {
		lines = append([]string{fmt.Sprintf("Removed superseded %s %s for %s/%s; %s saved decisions and backups stay under refs/rebasebot/.",
			map[bool]string{true: "session", false: "sessions"}[len(pruned) == 1], strings.Join(pruned, ", "), pub.Remote, pub.Branch,
			map[bool]string{true: "its", false: "their"}[len(pruned) == 1])}, lines...)
	}
	return lines
}

// prunedSuffix ends the name a session directory has while it is removed.
const prunedSuffix = ".removed"

// cleanSessionWorktrees removes leftover repair worktrees under wtRoot
// for a superseded session before its record is pruned. Clean saved
// leftovers are removed directly; dirty owned leftovers, emptied ones and
// those that match no carry are backed up under
// refs/rebasebot/backup/<id>/ first. Any entry that is not an
// owned detached worktree, holds a nested repository, or contains the
// caller's working directory is left alone and keeps the session alive.
func cleanSessionWorktrees(g git.Repo, callerDir string, other *report.Report, wtRoot string) bool {
	entries, err := os.ReadDir(wtRoot)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	empty, err := g.EmptyTree()
	if err != nil {
		return false
	}
	s := &session{g: g, r: other, here: resolve(callerDir)}
	remove := func(name string) error {
		wt := filepath.Join(wtRoot, name)
		if name == poolWorktreeName {
			if s.inside(wt) {
				return errors.New("caller inside pooled worktree")
			}
			if _, err := s.ownedLeftover(wt); err != nil {
				return err
			}
			if poolTree, ok := s.cleanPoolTree(wt); ok && poolTree != "" {
				_, err := g.Run(nil, []string{"worktree", "remove", "--force", wt})
				return err
			}
		}
		i := slices.IndexFunc(other.Results, func(res report.Result) bool { return short(res.Carry.SHA) == name })
		var res report.Result
		if i >= 0 {
			res = other.Results[i]
		} else {
			res.Carry.SHA = name
			tree, err := (git.Repo{Dir: wt}).Tree("HEAD")
			if err != nil {
				return err
			}
			res.FinalTree = tree
		}
		rep, st, clean, err := s.leftover(res, wt)
		if err != nil {
			return err
		}
		if !clean || i < 0 || st.tree == empty {
			if _, _, err := s.backup(rep, st); err != nil {
				return err
			}
		}
		_, err = g.Run(nil, []string{"worktree", "remove", "--force", wt})
		return err
	}
	gone := true
	for _, e := range entries {
		if !e.IsDir() || remove(e.Name()) != nil {
			gone = false
		}
	}
	if !gone {
		return false
	}
	_ = os.Remove(wtRoot)
	return true
}

// sessionDirs lists the session directories under root, sorted. A damaged
// session that was moved aside no longer has a session's name. It reads
// the directory instead of globbing, because root is a real path that may
// hold pattern characters such as [ and *.
func sessionDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		d := filepath.Join(root, e.Name())
		if e.IsDir() && validSessionID(e.Name()) && hasRecord(d) {
			dirs = append(dirs, d)
		}
	}
	return dirs, nil
}

func describe(dir string) string {
	r, err := read(dir)
	if err != nil {
		return "session " + filepath.Base(dir) + ": " + err.Error()
	}
	return fmt.Sprintf("session %s: %s onto %s from %s, %s", filepath.Base(dir), r.Command, short(r.Inputs.Onto), short(r.Inputs.DestTip), r.Outcome)
}

// read loads one session record and checks it against its checksum.
func read(dir string) (*report.Report, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	b, err := readRecord(dir)
	if err != nil {
		return nil, err
	}
	var format struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &format); err != nil {
		return nil, fmt.Errorf("session record %s is damaged: %w", dir, err)
	}
	if !report.Reads(format.Version) {
		return nil, fmt.Errorf("session record %s has version %d; this build reads versions %d and %d", dir, format.Version, report.Version, report.VersionFolded)
	}
	var r report.Report
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("session record %s is damaged: %w", dir, err)
	}
	r.Publish = nil
	if r.Session == nil || filepath.Base(dir) != r.Session.ID {
		return nil, fmt.Errorf("session record %s does not name its own session", dir)
	}
	if !validSessionID(r.Session.ID) || r.Session.Ref != sessionRefs+r.Session.ID {
		return nil, fmt.Errorf("session record %s has an invalid session ID or ref", dir)
	}
	r.LocalProvenance = readProvenance(dir)
	return &r, nil
}

type provenanceRecord struct {
	ReplayGit  string `json:"replay_git,omitempty"`
	ReplayHash string `json:"replay_hash,omitempty"`
	ChecksGit  string `json:"checks_git,omitempty"`
	ChecksHash string `json:"checks_hash,omitempty"`
}

func readProvenance(dir string) *report.LocalProvenance {
	b, err := os.ReadFile(filepath.Join(dir, provenanceFile))
	if err != nil {
		return nil
	}
	var p provenanceRecord
	if err := json.Unmarshal(b, &p); err != nil {
		return nil
	}
	if p.ReplayGit == "" && p.ChecksGit == "" {
		return nil
	}
	return &report.LocalProvenance{
		ReplayGit:  p.ReplayGit,
		ReplayHash: p.ReplayHash,
		ChecksGit:  p.ChecksGit,
		ChecksHash: p.ChecksHash,
	}
}

func writeProvenance(dir string, p *report.LocalProvenance) {
	path := filepath.Join(dir, provenanceFile)
	if p == nil || (p.ReplayGit == "" && p.ChecksGit == "") {
		_ = os.Remove(path)
		return
	}
	b, err := json.Marshal(provenanceRecord{
		ReplayGit:  p.ReplayGit,
		ReplayHash: p.ReplayHash,
		ChecksGit:  p.ChecksGit,
		ChecksHash: p.ChecksHash,
	})
	if err != nil {
		return
	}
	_ = writeAtomic(path, append(b, '\n'))
}

// LoadReport reads a saved session for the report command.
func LoadReport(dir, stateDir string) (*report.Report, error) {
	r, err := Load(git.Repo{Dir: dir}, stateDir, "report")
	if err != nil {
		return nil, err
	}
	r.Command = "report"
	if r.Head != "" {
		r.NextActions = syncActions(r)
	}
	return r, nil
}

var quote = policy.ShellWord
