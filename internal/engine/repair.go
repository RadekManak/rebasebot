package engine

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/plan"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// session is a loaded session and the lock that guards changes to it.
type session struct {
	g      git.Repo
	r      *report.Report
	unlock func()
	// recover holds the commands that restore what setAside backed up.
	recover []report.Action
	// here is the caller's directory. A worktree that contains it is
	// never removed.
	here string
	// leave holds the commands that remove worktrees left in place.
	leave []report.Action
}

// extra appends the recovery and clean-up commands collected while the
// command ran.
func (s *session) extra(r *report.Report) {
	r.NextActions = append(r.NextActions, s.recover...)
	r.NextActions = append(r.NextActions, s.leave...)
}

// resolve makes a path absolute with symlinks resolved, so containment
// checks compare like with like.
func resolve(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if e, err := filepath.EvalSymlinks(p); err == nil {
		p = e
	}
	return p
}

// inside reports whether the caller runs in path or below it.
func (s *session) inside(path string) bool {
	p := resolve(path)
	return s.here == p || strings.HasPrefix(s.here, p+string(filepath.Separator))
}

// open loads the session for cmd. write takes the repository's session
// lock first, so concurrent commands apply one after another to the
// latest record.
func open(dir, stateDir, cmd string, write bool) (*session, error) {
	g := git.Repo{Dir: dir}
	unlock := func() {}
	if write {
		u, err := lockSessions(g)
		if err != nil {
			return nil, err
		}
		unlock = u
	}
	r, err := Load(g, stateDir, cmd)
	if err != nil {
		unlock()
		return nil, err
	}
	here := resolve(dir)
	var (
		mainDir   string
		mainErr   error
		policyErr error
		openWG    sync.WaitGroup
	)
	openWG.Add(1)
	go func() {
		defer openWG.Done()
		mainDir, mainErr = mainWorktree(g)
	}()
	if write {
		cg := g
		cg.AttrSource = r.Inputs.DestTip
		openWG.Add(1)
		go func() {
			defer openWG.Done()
			policyErr = checkSavedPolicy(cg, r)
		}()
	}
	openWG.Wait()
	if mainErr != nil {
		unlock()
		return nil, mainErr
	}
	// Git runs from the main worktree from here on, so removing a repair
	// worktree the caller started in cannot strand the commands after it.
	g.Dir = mainDir
	g.AttrSource = r.Inputs.DestTip
	if policyErr != nil {
		unlock()
		return nil, policyErr
	}
	if err := refuseMergeRepair(r, cmd); err != nil {
		unlock()
		return nil, err
	}
	r.Command = cmd
	r.Summary, r.Focus = nil, nil
	return &session{g: g, r: r, unlock: unlock, here: here}, nil
}

// refuseMergeRepair refuses the commands that pick carries one by one on
// a strategy: merge session, whose one merge is never dropped or moved.
func refuseMergeRepair(r *report.Report, cmd string) error {
	if r.Plan.Merge() && (cmd == "drop" || cmd == "arrange") {
		return fmt.Errorf("strategy: merge merges downstream as one change, so there are no carries to %s; revert a downstream commit in an ordinary PR to the destination, then sync", cmd)
	}
	return nil
}

// replayed refuses a session whose plan stopped before any replay.
func (s *session) replayed() error {
	if s.r.Head == "" {
		return fmt.Errorf("session %s replayed nothing because its plan does not reproduce the destination; run rebasebot plan --onto %s --explain", s.r.Session.ID, quote(s.r.Inputs.Onto))
	}
	return nil
}

// pick resolves a carry argument to its result index.
func (s *session) pick(arg string) (int, error) {
	c, err := findCarry(s.r.Plan.Carries, arg)
	if err != nil {
		return -1, err
	}
	return s.index(c.SHA), nil
}

func (s *session) index(sha string) int {
	return slices.IndexFunc(s.r.Results, func(res report.Result) bool { return res.Carry.SHA == sha })
}

// target is the carry a command acts on: the argument, else the open
// repair, else -1.
func (s *session) target(arg string) (int, error) {
	if arg != "" {
		return s.pick(arg)
	}
	if s.r.Repair != nil {
		if i := s.index(s.r.Repair.Carry); i >= 0 {
			return i, nil
		}
	}
	return -1, nil
}

// needsWork reports whether a carry needs its own repair: a pending
// conflict, or an open finding other than waiting on another carry.
func needsWork(res report.Result) bool {
	if res.Outcome == report.Pending {
		return true
	}
	for _, c := range res.Checks {
		if c.Open() && c.Name != "dependencies-resolved" {
			return true
		}
	}
	return false
}

func firstWork(r *report.Report) int {
	return slices.IndexFunc(r.Results, needsWork)
}

// parentCommit is the written commit carry i replays onto. The merge of
// strategy: merge lands on onto.
func parentCommit(r *report.Report, i int) string {
	if r.Plan.Merge() {
		return r.Inputs.Onto
	}
	for j := i - 1; j >= 0; j-- {
		if r.Results[j].ReplayedSHA != "" {
			return r.Results[j].ReplayedSHA
		}
	}
	return r.SyncMerge
}

// mainWorktree is the repository's main working tree.
func mainWorktree(g git.Repo) (string, error) {
	out, err := g.Run(nil, []string{"worktree", "list", "--porcelain", "-z"})
	if err != nil {
		return "", err
	}
	for _, f := range strings.Split(string(out), "\x00") {
		if p, ok := strings.CutPrefix(f, "worktree "); ok {
			return p, nil
		}
	}
	return "", errors.New("git worktree list shows no main worktree")
}

func registered(g git.Repo, path string) (bool, error) {
	out, err := g.Run(nil, []string{"worktree", "list", "--porcelain", "-z"})
	if err != nil {
		return false, err
	}
	for _, f := range strings.Split(string(out), "\x00") {
		if p, ok := strings.CutPrefix(f, "worktree "); ok && samePath(p, path) {
			return true, nil
		}
	}
	return false, nil
}

func samePath(a, b string) bool {
	if a == b {
		return true
	}
	ia, ea := os.Stat(a)
	ib, eb := os.Stat(b)
	return ea == nil && eb == nil && os.SameFile(ia, ib)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// worktreePath is where carry sha of this session is repaired.
func (s *session) worktreePath(sha string) string {
	return filepath.Join(s.g.Dir, ".rebasebot", "wt", s.r.Session.ID, short(sha))
}

// exclude adds /.rebasebot/ to the repository's local exclude file
// unless Git already ignores it, so repair worktrees never show in the
// main checkout's status.
func (s *session) exclude() (bool, error) {
	mg := git.Repo{Dir: s.g.Dir}
	// check-ignore rejects the literal pathspecs every other command uses.
	_, err := mg.RunEnv([]string{"GIT_LITERAL_PATHSPECS=0"}, nil, []string{"check-ignore", "-q", "--no-index", ".rebasebot/wt/x"}, 1)
	if err == nil {
		return false, nil
	}
	if git.ExitCode(err) != 1 {
		return false, err
	}
	p, err := mg.Out("rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(mg.Dir, p)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	old, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	line := "/.rebasebot/\n"
	if len(old) > 0 && old[len(old)-1] != '\n' {
		line = "\n" + line
	}
	_, err = f.WriteString(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err == nil, err
}

// scopeErr keeps refusal choices tied to this session when other
// sessions exist in the repository.
func (s *session) scopeErr(err error) error {
	var amb *AmbiguousError
	if errors.As(err, &amb) {
		scopeActionList(s.here, s.r, amb.Choices)
	}
	return err
}

// checkWorktreeSlot verifies that path can be opened as the repair
// worktree of carry i before any existing repair worktree is set aside.
// A finished repair worktree of this session whose files are already
// saved is reclaimed cleanly even without reset. With reset, any repair
// worktree of this session left at path (such as one close kept for
// untracked files) is returned for setAside to back up and remove.
func (s *session) checkWorktreeSlot(i int, path string, reset bool) (*report.Repair, bool, error) {
	reg, err := registered(s.g, path)
	if err != nil {
		return nil, false, err
	}
	if exists(path) {
		if reg {
			left, _, clean, lerr := s.leftover(s.r.Results[i], path)
			if reset {
				return left, clean, lerr
			}
			if lerr == nil && clean {
				return left, true, nil
			}
		}
		choices := []report.Action{{Command: "git worktree remove " + quote(path), Description: "remove it if it holds nothing you need, then rerun rebasebot next"}}
		if reg {
			verb, carry := "next", short(s.r.Results[i].Carry.SHA)
			if s.r.Command == "edit" {
				verb = "edit"
			}
			choices = []report.Action{
				{Command: "rebasebot " + verb + " " + carry + " --reset", Description: "back it up in a backup ref, remove it and reopen " + carry},
				{Command: "git worktree remove --force " + quote(path), Description: "or remove it if it holds nothing you need, then rerun rebasebot " + verb},
			}
		}
		return nil, false, &AmbiguousError{Msg: fmt.Sprintf("%s already exists and is not an open repair; save anything you need from it, then remove it", path), Choices: choices}
	}
	if reg {
		return nil, false, &AmbiguousError{Msg: fmt.Sprintf("%s is registered as a worktree that this session did not open; rebasebot will not replace it; nothing changed", path),
			Choices: []report.Action{
				{Command: "git worktree list", Description: "see the worktrees of this repository"},
				{Command: "git worktree prune --dry-run", Description: "check whether it is a stale registration Git can forget"},
			}}
	}
	return nil, false, nil
}

// leftover describes the repair worktree of res left at path and its
// state, so the caller can remove it or back it up first. It refuses
// a worktree that is not this session's, one this command runs in, and
// one holding a nested repository. clean reports whether everything in
// the worktree is already saved, with no untracked or staged-only files.
func (s *session) leftover(res report.Result, path string) (*report.Repair, wtState, bool, error) {
	head, err := s.ownedLeftover(path)
	if err != nil {
		return nil, wtState{}, false, err
	}
	if s.inside(path) {
		return nil, wtState{}, false, &AmbiguousError{Msg: fmt.Sprintf("this would remove %s, and this command runs inside it; nothing changed", path),
			Choices: []report.Action{{Command: "cd " + quote(s.g.Dir) + " && rebasebot next " + short(res.Carry.SHA) + " --reset", Description: "run it from the main worktree"}}}
	}
	rep := &report.Repair{Carry: res.Carry.SHA, Subject: res.Carry.Subject, Worktree: path, Start: head,
		ParentTree: res.ParentTree, InitialTree: res.FinalTree}
	st, err := state(rep)
	if err != nil {
		return nil, wtState{}, false, err
	}
	if len(st.nested) > 0 {
		return nil, wtState{}, false, s.nestedError(rep, st)
	}
	empty, err := s.g.EmptyTree()
	if err != nil {
		return nil, wtState{}, false, err
	}
	// A next that was stopped between adding the worktree and filling it
	// leaves it empty.
	clean := len(st.untracked) == 0 && (finished(path, st) ||
		(len(st.staged) == 0 && (st.tree == empty || st.tree == res.FinalTree || s.savedAnywhere(res.Carry.SHA, st.tree))))
	return rep, st, clean, nil
}

// ownedLeftover verifies that path is a detached repair worktree built
// by this session, even if a later replay rewrote SyncMerge and changed
// the carry's parent commit. Every replay commit of the session descends
// strictly from both DestTip and Onto. The merge of strategy: merge is
// repaired on Onto itself.
func (s *session) ownedLeftover(path string) (string, error) {
	if err := s.isWorktree(path); err != nil {
		return "", err
	}
	wg := git.Repo{Dir: path}
	if branch := wg.Branch(); branch != "" {
		return "", notOurs(path, "is checked out on branch "+branch)
	}
	head, err := wg.Commit("HEAD")
	if err != nil {
		return "", notOurs(path, "has no readable HEAD")
	}
	dest, onto := s.r.Inputs.DestTip, s.r.Inputs.Onto
	if !s.r.Plan.Merge() {
		if head == dest || head == onto {
			return "", notOurs(path, "is checked out at "+short(head)+", which is not a replay commit of this session")
		}
		if err := s.descends(path, head, "destination ", dest); err != nil {
			return "", err
		}
	}
	return head, s.descends(path, head, "upstream ", onto)
}

// notOurs refuses to touch path, which is not this session's repair
// worktree.
func notOurs(path, why string) error {
	return &AmbiguousError{Msg: fmt.Sprintf("%s %s, so rebasebot leaves it alone; nothing changed", path, why),
		Choices: []report.Action{{Command: "git worktree list", Description: "see the worktrees of this repository"}}}
}

// isWorktree refuses a path that is not a worktree of this repository.
func (s *session) isWorktree(path string) error {
	reg, err := registered(s.g, path)
	if err == nil && !reg {
		err = notOurs(path, "is not a worktree of this repository")
	}
	return err
}

// descends refuses the worktree at path unless its head descends from base,
// which name introduces in the message.
func (s *session) descends(path, head, name, base string) error {
	if ok, err := s.g.IsAncestor(base, head); err != nil || !ok {
		return notOurs(path, "is checked out at "+short(head)+", which does not descend from "+name+short(base))
	}
	return nil
}

// savedAnywhere reports whether any non-undone resolution of carry in
// this session already holds tree (even on an earlier parent).
func (s *session) savedAnywhere(carry, tree string) bool {
	return slices.ContainsFunc(s.r.Decisions, func(d report.Decision) bool {
		return d.Kind == report.DecisionResolve && d.Status != report.DecisionUndone && d.Carry == carry && d.Tree == tree
	})
}

const (
	finishedMarkerFile = "rebasebot-finished"
	poolWorktreeName   = ".pool"
	poolTreeMarkerFile = "rebasebot-pool-tree"
	racyMarkerFile     = "rebasebot-racy-sec"
)

func (s *session) poolWorktreePath() string {
	return filepath.Join(s.g.Dir, ".rebasebot", "wt", s.r.Session.ID, poolWorktreeName)
}

func moreWork(r *report.Report) bool {
	return firstWork(r) >= 0 || stopIndex(r) >= 0
}

// removePool deletes a clean parked worktree when the session no longer
// has pending repairs. A dirty or foreign path is left untouched.
func (s *session) removePool() {
	pool := s.poolWorktreePath()
	if !exists(pool) || s.inside(pool) {
		return
	}
	if _, err := s.ownedLeftover(pool); err != nil {
		return
	}
	if poolTree, ok := s.cleanPoolTree(pool); ok && poolTree != "" {
		_, _ = s.g.Run(nil, []string{"worktree", "remove", "--force", pool})
	}
}

// cleanPoolTree returns the tree recorded for a parked pool worktree if
// its working tree and index are still clean, have no Git operation in
// progress, and match that tree.
func (s *session) cleanPoolTree(pool string) (string, bool) {
	pg := git.Repo{Dir: pool}
	if op, err := inProgress(pg); err != nil || op != "" {
		return "", false
	}
	d, err := pg.WorktreeGitDir()
	if err != nil {
		return "", false
	}
	b, err := os.ReadFile(filepath.Join(d, poolTreeMarkerFile))
	if err != nil {
		return "", false
	}
	poolTree := strings.TrimSpace(string(b))
	if !git.IsObjectID(poolTree) {
		return "", false
	}
	var (
		idxTree   string
		idxErr    error
		diffErr   error
		othersOut []byte
		othersErr error
		wg        sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		idxTree, idxErr = pg.Out("write-tree")
	}()
	go func() {
		defer wg.Done()
		crlf, err := pg.Autocrlf()
		if err != nil {
			diffErr = err
			return
		}
		_, diffErr = pg.Run(nil, []string{"--no-optional-locks", "-c", "core.autocrlf=" + crlf, "diff", "--quiet"})
	}()
	go func() {
		defer wg.Done()
		othersOut, othersErr = pg.Run(nil, []string{"ls-files", "-z", "--others"})
	}()
	wg.Wait()
	if idxErr != nil || idxTree != poolTree || diffErr != nil || othersErr != nil || len(othersOut) > 0 {
		return "", false
	}
	return poolTree, true
}

type parkOutcome int

const (
	parked parkOutcome = iota
	parkSkipped
	parkUnsafe
)

// beforePark is called right before close attempts to park a finished
// repair worktree. Tests use it to simulate concurrent edits between the
// closing scan and parking.
var beforePark = func(worktree string) {}

// park moves a clean finished worktree into the session's .pool slot so
// the next repair can update only changed files instead of checking out
// the whole repository from scratch. It returns parkSkipped when pooling
// does not apply (the caller may remove the worktree), parked when moved
// to the pool, and parkUnsafe when the worktree changed, holds an
// in-progress Git operation, or cannot be verified cleanly (the caller
// must preserve the worktree).
func (s *session) park(rep *report.Repair, st wtState) (parkOutcome, string) {
	if !moreWork(s.r) || s.inside(rep.Worktree) || s.owned(rep) != nil {
		return parkSkipped, ""
	}
	pool := s.poolWorktreePath()
	if exists(pool) {
		return parkSkipped, ""
	}
	if reg, err := registered(s.g, pool); err != nil || reg {
		return parkSkipped, ""
	}
	if op, err := inProgress(git.Repo{Dir: rep.Worktree}); err != nil {
		return parkUnsafe, fmt.Sprintf("an unreadable worktree state: %v", err)
	} else if op != "" {
		return parkUnsafe, fmt.Sprintf("a Git %s in progress", op)
	}
	if _, err := s.g.Run(nil, []string{"worktree", "move", rep.Worktree, pool}); err != nil {
		return parkUnsafe, fmt.Sprintf("a worktree that could not be parked: %v", err)
	}
	restore := func(reason string) (parkOutcome, string) {
		if _, merr := s.g.Run(nil, []string{"worktree", "move", pool, rep.Worktree}); merr != nil {
			return parkUnsafe, fmt.Sprintf("a worktree moved to %s with %s that could not be moved back: %v", pool, reason, merr)
		}
		return parkUnsafe, reason
	}
	pg := git.Repo{Dir: pool}
	if op, err := inProgress(pg); err != nil {
		return restore(fmt.Sprintf("an unreadable worktree state: %v", err))
	} else if op != "" {
		return restore(fmt.Sprintf("a Git %s in progress", op))
	}
	poolRep := *rep
	poolRep.Worktree = pool
	st2, err := state(&poolRep)
	if err != nil {
		return restore(fmt.Sprintf("an unreadable worktree state: %v", err))
	}
	if held := s.heldReasons(rep, st2); len(held) > 0 {
		return restore(strings.Join(held, "; "))
	}
	if st2.tree != st.tree {
		return restore("edits made while closing the repair worktree")
	}
	if st2.index != st2.tree || len(st2.unmerged) > 0 {
		crlf, err := pg.Autocrlf()
		if err != nil {
			return restore(fmt.Sprintf("an unreadable core.autocrlf setting: %v", err))
		}
		if _, err := pg.Run(nil, []string{"-c", "core.autocrlf=" + crlf, "add", "-u"}); err != nil {
			return restore(fmt.Sprintf("an index that could not be updated while parking: %v", err))
		}
		if idxTree, err := pg.Out("write-tree"); err != nil || idxTree != st2.tree {
			return restore("edits made while parking the repair worktree")
		}
		if _, err := pg.Run(nil, []string{"--no-optional-locks", "-c", "core.autocrlf=" + crlf, "diff", "--quiet"}); err != nil {
			return restore("edits made while parking the repair worktree")
		}
		if others, err := pg.Run(nil, []string{"ls-files", "-z", "--others"}); err != nil || len(others) > 0 {
			return restore("untracked files added while parking the repair worktree")
		}
	}
	d, err := pg.WorktreeGitDir()
	if err != nil {
		return restore(fmt.Sprintf("an unreadable worktree git dir: %v", err))
	}
	if err := writeAtomic(filepath.Join(d, poolTreeMarkerFile), []byte(st2.tree+"\n")); err != nil {
		return restore(fmt.Sprintf("a pool marker that could not be written: %v", err))
	}
	return parked, ""
}

// reusePool updates the session's parked worktree in place to start and
// targetTree, then moves it to path. Updating inside .pool before moving
// guarantees that any crash leaves either no directory at path (allowing
// retry to fall back to a fresh worktree) or a complete targetTree at
// path (which leftover recognizes as clean).
func (s *session) reusePool(path, start, targetTree string) bool {
	pool := s.poolWorktreePath()
	if !exists(pool) || s.inside(pool) {
		return false
	}
	var (
		ownedErr error
		poolTree string
		ok       bool
		poolWG   sync.WaitGroup
	)
	poolWG.Add(2)
	go func() {
		defer poolWG.Done()
		_, ownedErr = s.ownedLeftover(pool)
	}()
	go func() {
		defer poolWG.Done()
		poolTree, ok = s.cleanPoolTree(pool)
	}()
	poolWG.Wait()
	if ownedErr != nil || !ok {
		return false
	}
	pg := git.Repo{Dir: pool}
	d, err := pg.WorktreeGitDir()
	if err != nil {
		return false
	}
	marker := filepath.Join(d, poolTreeMarkerFile)
	if _, err := pg.Run(nil, []string{"update-ref", "--no-deref", "HEAD", start}); err != nil {
		return false
	}
	if poolTree != targetTree {
		// Remove the pool marker before mutating files/index so a crash
		// mid-switch cannot leave a marker claiming the old tree is intact.
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err := switchWorktreeTree(pg, poolTree, targetTree); err != nil {
			if _, rerr := pg.Run(nil, []string{"-c", "checkout.workers=0", "read-tree", "--reset", "-u", targetTree}); rerr != nil {
				return false
			}
			markRacyIndex(pg)
		}
		if wtTree, err := pg.Out("write-tree"); err != nil || wtTree != targetTree {
			if _, rerr := pg.Run(nil, []string{"-c", "checkout.workers=0", "read-tree", "--reset", "-u", targetTree}); rerr != nil {
				return false
			}
			markRacyIndex(pg)
			if wtTree, err := pg.Out("write-tree"); err != nil || wtTree != targetTree {
				return false
			}
		}
	}
	if _, err := s.g.Run(nil, []string{"worktree", "move", pool, path}); err != nil {
		return false
	}
	if wd, err := (git.Repo{Dir: path}).WorktreeGitDir(); err == nil {
		_ = os.Remove(filepath.Join(wd, poolTreeMarkerFile))
	}
	return true
}

// switchWorktreeTree updates a clean worktree whose index and files match
// fromTree so that both match toTree, touching only paths that differ.
// Complex transitions (submodules, typechanges, .gitattributes changes,
// or file/directory replacements) return an error so the caller falls
// back to git read-tree --reset -u.
func switchWorktreeTree(wg git.Repo, fromTree, toTree string) error {
	out, err := wg.Run(nil, []string{"diff-tree", "-r", "-z", "--raw", "--no-renames", fromTree, toTree})
	if err != nil {
		return err
	}
	parts := strings.Split(string(out), "\x00")
	var (
		deleted    []string
		added      []string
		indexInfo  strings.Builder
		checkoutIn strings.Builder
	)
	zero := strings.Repeat("0", len(fromTree))
	for k := 0; k+1 < len(parts); k += 2 {
		meta, p := parts[k], parts[k+1]
		if !strings.HasPrefix(meta, ":") || p == "" {
			continue
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			return errors.New("unexpected diff-tree output")
		}
		oldMode, newMode, newOID, status := fields[0], fields[1], fields[3], fields[4]
		if oldMode == "160000" || newMode == "160000" || status == "T" {
			return errors.New("fallback for submodule or typechange")
		}
		if p == ".gitattributes" || strings.HasSuffix(p, "/.gitattributes") {
			return errors.New("fallback for .gitattributes change")
		}
		switch status {
		case "D":
			deleted = append(deleted, p)
			fmt.Fprintf(&indexInfo, "0 %s\t%s\x00", zero, p)
		case "A":
			added = append(added, p)
			fmt.Fprintf(&indexInfo, "%s %s\t%s\x00", newMode, newOID, p)
			checkoutIn.WriteString(p)
			checkoutIn.WriteByte(0)
		case "M":
			fmt.Fprintf(&indexInfo, "%s %s\t%s\x00", newMode, newOID, p)
			checkoutIn.WriteString(p)
			checkoutIn.WriteByte(0)
		default:
			return errors.New("fallback for status " + status)
		}
	}
	if hasFileDirConflict(deleted, added) {
		return errors.New("fallback for file/directory replacement")
	}
	for _, p := range deleted {
		full := filepath.Join(wg.Dir, filepath.FromSlash(p))
		if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		pruneEmptyParents(filepath.Dir(full), wg.Dir)
	}
	if indexInfo.Len() > 0 {
		if _, err := wg.Run([]byte(indexInfo.String()), []string{"update-index", "-z", "--index-info"}); err != nil {
			return err
		}
	}
	if checkoutIn.Len() > 0 {
		if _, err := wg.Run([]byte(checkoutIn.String()), []string{"checkout-index", "-f", "-z", "--stdin"}); err != nil {
			return err
		}
	}
	return nil
}

func hasFileDirConflict(deleted, added []string) bool {
	if len(deleted) == 0 || len(added) == 0 {
		return false
	}
	delSet := make(map[string]bool, len(deleted))
	delDirs := make(map[string]bool, len(deleted))
	for _, p := range deleted {
		delSet[p] = true
		for dir := filepath.Dir(p); dir != "." && dir != "/"; dir = filepath.Dir(dir) {
			delDirs[dir] = true
		}
	}
	for _, p := range added {
		if delDirs[p] {
			return true
		}
		for dir := filepath.Dir(p); dir != "." && dir != "/"; dir = filepath.Dir(dir) {
			if delSet[dir] {
				return true
			}
		}
	}
	return false
}

func pruneEmptyParents(dir, stop string) {
	stop = filepath.Clean(stop)
	for cur := filepath.Clean(dir); cur != stop && strings.HasPrefix(cur, stop+string(filepath.Separator)); cur = filepath.Dir(cur) {
		if err := os.Remove(cur); err != nil {
			break
		}
	}
}

// markFinished records what wt holds, st, inside wt's private git directory
// when close had to leave a finished worktree on disk because the caller ran
// inside it, so a later command run outside wt can remove it safely.
func markFinished(wt string, st wtState) {
	d, err := git.Repo{Dir: wt}.WorktreeGitDir()
	if err != nil {
		return
	}
	_ = writeAtomic(filepath.Join(d, finishedMarkerFile), []byte(st.tree+"\n"+st.index+"\n"))
}

// finishedTrees returns the trees of the files and of the index that
// markFinished recorded for wt, or "". Older builds recorded no index.
func finishedTrees(wt string) (tree, index string) {
	d, err := git.Repo{Dir: wt}.WorktreeGitDir()
	if err != nil {
		return "", ""
	}
	b, err := os.ReadFile(filepath.Join(d, finishedMarkerFile))
	if err != nil {
		return "", ""
	}
	tree, index, _ = strings.Cut(strings.TrimSpace(string(b)), "\n")
	return tree, index
}

// finished reports whether wt, which holds st, is as markFinished found it:
// all of it is saved. What next wrote to the index may still be there, and
// differs from the saved files, but nobody staged it.
func finished(wt string, st wtState) bool {
	tree, index := finishedTrees(wt)
	return tree == st.tree && (index == st.index || len(st.staged) == 0)
}

// sweepFinished removes repair worktrees of this session that no repair
// has open and whose files are all saved. close left them behind because
// an earlier command ran inside them, or was stopped before it ran.
func (s *session) sweepFinished() {
	root := filepath.Join(s.g.Dir, ".rebasebot", "wt", s.r.Session.ID)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if e.Name() == poolWorktreeName {
			if !moreWork(s.r) {
				s.removePool()
			}
			continue
		}
		wt := filepath.Join(root, e.Name())
		if s.r.Repair != nil && samePath(s.r.Repair.Worktree, wt) {
			continue
		}
		i := slices.IndexFunc(s.r.Results, func(res report.Result) bool { return short(res.Carry.SHA) == e.Name() })
		if i < 0 {
			continue
		}
		if _, _, clean, err := s.leftover(s.r.Results[i], wt); err == nil && clean {
			_, _ = s.g.Run(nil, []string{"worktree", "remove", "--force", wt})
		}
	}
}

// openWorktree registers a detached worktree at the carry's replayed
// parent and fills it with the carry's current tree. For a pending carry
// the conflicted paths keep Git's markers and get unmerged index entries,
// as git merge would leave them.
func (s *session) openWorktree(i int, reset bool) (*report.Repair, error) {
	r, res := s.r, s.r.Results[i]
	path := s.worktreePath(res.Carry.SHA)
	left, clean, err := s.checkWorktreeSlot(i, path, reset)
	if err != nil {
		return nil, err
	}
	if left != nil {
		if clean {
			if err := s.remove(left); err != nil {
				return nil, err
			}
			s.r.Summary = append(s.r.Summary, fmt.Sprintf("Removed finished repair worktree %s (already saved), so %s opens fresh.", path, short(res.Carry.SHA)))
		} else {
			if err := s.setAside(left); err != nil {
				return nil, err
			}
			s.r.Summary = append(s.r.Summary, fmt.Sprintf("Removed the repair worktree an earlier command left at %s, so %s opens fresh.", path, short(res.Carry.SHA)))
		}
	}
	added, err := s.exclude()
	if err != nil {
		return nil, err
	}
	if added {
		s.r.Summary = append(s.r.Summary, "Added /.rebasebot/ to the repository's info/exclude, so repair worktrees stay out of git status.")
	}
	start, err := s.base(i)
	if err != nil {
		return nil, err
	}
	wg := git.Repo{Dir: path}
	if !s.reusePool(path, start, res.FinalTree) {
		if _, err := s.g.Run(nil, []string{"worktree", "add", "--detach", "--no-checkout", path, start}); err != nil {
			return nil, err
		}
		if _, err := wg.Run(nil, []string{"-c", "checkout.workers=0", "read-tree", "--reset", "-u", res.FinalTree}); err != nil {
			return nil, err
		}
		markRacyIndex(wg)
	}
	rep := &report.Repair{Carry: res.Carry.SHA, Subject: res.Carry.Subject, Worktree: path, Start: start,
		ParentTree: res.ParentTree, InitialTree: res.FinalTree}
	for _, d := range r.Decisions {
		// The worktree starts from this resolution, on its own parent
		// or carried forward, so it still holds what it folded in.
		if d.Kind == report.DecisionResolve && d.Status == report.DecisionActive && d.Carry == res.Carry.SHA && res.Outcome == report.Proposed {
			rep.FoldedIn = slices.Clone(d.FoldedIn)
		}
	}
	if res.Outcome != report.Pending {
		return rep, nil
	}
	for _, c := range res.Conflicts {
		if len(c.Stages) > 0 {
			rep.Conflicted = append(rep.Conflicted, c.Path)
		}
	}
	return rep, markConflicts(wg, res.Conflicts)
}

// base is the commit a repair of carry i starts at: the written commit
// it replays onto, or, when an arrangement folds earlier carries of the
// same commit, a commit of its own replayed parent on top of that one,
// so git diff in the worktree shows only this carry's change. A ref under
// the session's saved refs keeps it.
func (s *session) base(i int) (string, error) {
	r, res := s.r, s.r.Results[i]
	start := parentCommit(r, i)
	tree, err := s.g.Tree(start)
	if err != nil || tree == res.ParentTree {
		return start, err
	}
	msg := fmt.Sprintf("rebasebot base of %s\n\nThe tree %s replays onto. An arrangement folds the carries before it into %s.\n", short(res.Carry.SHA), short(res.ParentTree), short(start))
	base, err := sessionCommit(s.g, r, res.ParentTree, msg, start)
	if err != nil {
		return "", err
	}
	if _, err := s.g.Run(nil, []string{"update-ref", savedRefs + r.Session.ID + "/base-" + short(res.Carry.SHA), base}); err != nil {
		return "", err
	}
	return base, nil
}

// wtState is what a repair worktree holds now.
type wtState struct {
	tree      string   // tracked files as they are on disk, plus staged new files
	index     string   // the index as staged, without unmerged paths
	all       string   // tree with untracked and ignored files too, nested repositories left out
	untracked []string // files continue leaves out
	nested    []string // untracked directories that are Git repositories of their own
	staged    []string // paths whose staged version is neither on disk nor in the initial tree
	unmerged  []string // paths with unmerged index entries
	// links holds the commits an unmerged submodule has, by index stage.
	links map[string]map[string]string
}

// copyIndex copies a worktree's index, so state can stage into it
// without changing the real one.
func copyIndex(wg git.Repo) (string, error) {
	idx, err := wg.Out("rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	return copyIndexFile(idx, wg.Dir)
}

func copyIndexFile(idx, dir string) (string, error) {
	tmp, err := os.CreateTemp("", "rebasebot-index-")
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(idx)
	if errors.Is(err, os.ErrNotExist) {
		// A next that was stopped before it filled the worktree left no
		// index. Git reads a missing one as empty.
		tmp.Close()
		return tmp.Name(), os.Remove(tmp.Name())
	}
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(idx)
	}
	if err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("cannot read the index of %s: %w", dir, err)
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	// Git rereads a file whose mtime is not older than the index's, so
	// the copy keeps the index's mtime: a same-size edit made in the
	// second the worktree was written must not pass as unchanged.
	if err == nil {
		err = os.Chtimes(tmp.Name(), info.ModTime(), info.ModTime())
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// markRacyIndex records the index mtime second after a full read-tree
// checkout, where tens of thousands of files may share that second and
// trigger racy-git rehashing until one parallel refresh updates the stat cache.
func markRacyIndex(wg git.Repo) {
	d, err := wg.WorktreeGitDir()
	if err != nil {
		return
	}
	info, err := os.Stat(filepath.Join(d, "index"))
	if err != nil {
		return
	}
	_ = writeAtomic(filepath.Join(d, racyMarkerFile), []byte(strconv.FormatInt(info.ModTime().Unix(), 10)+"\n"))
}

// refreshWorktreeIndex refreshes the stat cache of clean entries in wg's
// real index once after a full checkout, once the wall clock has moved past
// the checkout second. Using git status -uno runs preloadIndex across threads,
// which is much faster than single-threaded update-index --refresh on a fresh
// checkout. Once refreshed, the marker is removed so subsequent commands do
// not repeat the full scan. It never stages edits or alters unmerged entries.
func refreshWorktreeIndex(wg git.Repo) {
	d, err := wg.WorktreeGitDir()
	if err != nil {
		return
	}
	marker := filepath.Join(d, racyMarkerFile)
	b, err := os.ReadFile(marker)
	if err != nil {
		return
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		_ = os.Remove(marker)
		return
	}
	if time.Now().Unix() <= sec {
		return
	}
	crlf, err := wg.Autocrlf()
	if err != nil {
		return
	}
	if _, err := wg.Run(nil, []string{"-c", "core.autocrlf=" + crlf, "status", "--porcelain=v1", "-uno"}); err == nil {
		_ = os.Remove(marker)
	}
}

// state reads a repair worktree without changing its index or files.
func state(rep *report.Repair) (wtState, error) {
	var st wtState
	wg := git.Repo{Dir: rep.Worktree}
	var (
		othersOut []byte
		othersErr error
		othersWG  sync.WaitGroup
		crlf      string
		crlfErr   error
		crlfWG    sync.WaitGroup
	)
	othersWG.Add(1)
	go func() {
		defer othersWG.Done()
		othersOut, othersErr = wg.Run(nil, []string{"ls-files", "-z", "--others"})
	}()
	crlfWG.Add(1)
	go func() {
		defer crlfWG.Done()
		crlf, crlfErr = wg.Autocrlf()
	}()
	defer func() {
		crlfWG.Wait()
		othersWG.Wait()
	}()
	out, err := wg.Run(nil, []string{"ls-files", "-z", "-u"})
	if err != nil {
		return st, err
	}
	st.links = map[string]map[string]string{}
	for _, f := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(f, "\t")
		if !ok {
			continue
		}
		st.unmerged = replay.AppendNew(st.unmerged, p)
		if e := strings.Fields(meta); len(e) == 3 && e[0] == "160000" {
			if st.links[p] == nil {
				st.links[p] = map[string]string{}
			}
			st.links[p][e[2]] = e[1]
		}
	}
	if len(st.unmerged) == 0 && len(st.links) == 0 {
		// Zero-copy fast path: check write-tree and diff-files directly on the
		// read-only real index in parallel with ls-files --others. When nothing
		// changed on disk (the common case on accept/close), we avoid copying
		// the whole index file to temp and back.
		crlfWG.Wait()
		if crlfErr != nil {
			return st, crlfErr
		}
		var (
			idxTree    string
			idxErr     error
			changedOut []byte
			diffErr    error
			fastWG     sync.WaitGroup
		)
		fastWG.Add(2)
		go func() {
			defer fastWG.Done()
			idxTree, idxErr = wg.Out("write-tree")
		}()
		go func() {
			defer fastWG.Done()
			changedOut, diffErr = wg.Run(nil, []string{"-c", "core.autocrlf=" + crlf, "diff-files", "-z", "--name-only"})
		}()
		fastWG.Wait()
		if idxErr != nil {
			return st, idxErr
		}
		st.index = idxTree
		if diffErr == nil && len(bytes.Trim(changedOut, "\x00")) == 0 {
			othersWG.Wait()
			if othersErr != nil {
				return st, othersErr
			}
			var files []string
			for _, f := range strings.Split(string(othersOut), "\x00") {
				switch {
				case f == "":
				case strings.HasSuffix(f, "/"):
					st.nested = append(st.nested, strings.TrimSuffix(f, "/"))
					st.untracked = append(st.untracked, f)
				default:
					files = append(files, f)
					st.untracked = append(st.untracked, f)
				}
			}
			st.tree = st.index
			st.all = st.tree
			if len(files) == 0 {
				return st, nil
			}
			idxPath, err := wg.Out("rev-parse", "--path-format=absolute", "--git-path", "index")
			if err != nil {
				return st, err
			}
			tmp, err := copyIndexFile(idxPath, wg.Dir)
			if err != nil {
				return st, err
			}
			defer os.Remove(tmp)
			env := []string{"GIT_INDEX_FILE=" + tmp}
			in := strings.Join(files, "\x00") + "\x00"
			if _, err := wg.RunEnv(env, []byte(in), []string{"add", "-f", "--pathspec-from-file=-", "--pathspec-file-nul"}); err != nil {
				return st, err
			}
			if st.all, err = outEnv(wg, env, "write-tree"); err != nil {
				return st, err
			}
			return st, nil
		}
	}
	idxPath, err := wg.Out("rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return st, err
	}
	tmp, err := copyIndexFile(idxPath, wg.Dir)
	if err != nil {
		return st, err
	}
	defer os.Remove(tmp)
	env := []string{"GIT_INDEX_FILE=" + tmp}
	// The index as staged. Unmerged entries come from the session, so
	// they are left out here and kept by the tree below. When there are
	// no unmerged entries, tmp itself holds the staged index.
	if len(st.unmerged) > 0 {
		staged, err := copyIndexFile(idxPath, wg.Dir)
		if err != nil {
			return st, err
		}
		defer os.Remove(staged)
		senv := []string{"GIT_INDEX_FILE=" + staged}
		in := strings.Join(st.unmerged, "\x00") + "\x00"
		if _, err := wg.RunEnv(senv, []byte(in), []string{"update-index", "-z", "--force-remove", "--stdin"}); err != nil {
			return st, err
		}
		if st.index, err = outEnv(wg, senv, "write-tree"); err != nil {
			return st, err
		}
	} else {
		if st.index, err = outEnv(wg, env, "write-tree"); err != nil {
			return st, err
		}
	}
	if err := settleLinks(wg, env, st.links, rep.InitialTree); err != nil {
		return st, err
	}
	crlfWG.Wait()
	if crlfErr != nil {
		return st, crlfErr
	}
	if len(st.links) == 0 {
		// Fast path: diff-files uses the stat cache and parallel preloadIndex
		// to find only tracked paths that differ from the index, avoiding a
		// full index scan and rewrite when few or no files changed.
		changed, derr := wg.RunEnv(env, nil, []string{"-c", "core.autocrlf=" + crlf, "diff-files", "-z", "--name-only"})
		if derr == nil {
			var paths bytes.Buffer
			seen := map[string]bool{}
			for _, p := range strings.Split(string(changed), "\x00") {
				if p != "" && !seen[p] {
					seen[p] = true
					paths.WriteString(p)
					paths.WriteByte(0)
				}
			}
			for _, p := range st.unmerged {
				if p != "" && !seen[p] {
					seen[p] = true
					paths.WriteString(p)
					paths.WriteByte(0)
				}
			}
			if paths.Len() == 0 {
				st.tree = st.index
			} else {
				litEnv := append(slices.Clone(env), "GIT_LITERAL_PATHSPECS=1")
				if _, err := wg.RunEnv(litEnv, paths.Bytes(), []string{"-c", "core.autocrlf=" + crlf, "add", "-u", "--pathspec-from-file=-", "--pathspec-file-nul"}); err != nil {
					return st, err
				}
				if st.tree, err = outEnv(wg, env, "write-tree"); err != nil {
					return st, err
				}
			}
		} else {
			if _, err := wg.RunEnv(env, nil, []string{"-c", "core.autocrlf=" + crlf, "add", "-u"}); err != nil {
				return st, err
			}
			if st.tree, err = outEnv(wg, env, "write-tree"); err != nil {
				return st, err
			}
		}
	} else {
		if _, err := wg.RunEnv(env, nil, []string{"-c", "core.autocrlf=" + crlf, "add", "-u"}); err != nil {
			return st, err
		}
		if st.tree, err = outEnv(wg, env, "write-tree"); err != nil {
			return st, err
		}
	}
	othersWG.Wait()
	if othersErr != nil {
		return st, othersErr
	}
	var files []string
	for _, f := range strings.Split(string(othersOut), "\x00") {
		switch {
		case f == "":
		case strings.HasSuffix(f, "/"):
			// ls-files lists a nested repository as its directory. git add
			// would store only a gitlink, or fail, so no backup holds it.
			st.nested = append(st.nested, strings.TrimSuffix(f, "/"))
			st.untracked = append(st.untracked, f)
		default:
			files = append(files, f)
			st.untracked = append(st.untracked, f)
		}
	}
	st.all = st.tree
	if len(files) > 0 {
		in := strings.Join(files, "\x00") + "\x00"
		if _, err := wg.RunEnv(env, []byte(in), []string{"add", "-f", "--pathspec-from-file=-", "--pathspec-file-nul"}); err != nil {
			return st, err
		}
		if st.all, err = outEnv(wg, env, "write-tree"); err != nil {
			return st, err
		}
	}
	if st.index != st.tree {
		// Compare with what rebasebot wrote into the index: the fold when
		// edit --fold-in applied one, else the saved files.
		if st.staged, err = stagedOnly(wg, st, cmp.Or(rep.FoldTree, rep.InitialTree)); err != nil {
			return st, err
		}
	}
	return st, nil
}

// settleLinks replaces each unmerged submodule that is not checked out by
// its entry in initial, the tree next wrote. git add would fail on it, and
// its empty directory says nothing about which commit to take.
func settleLinks(wg git.Repo, env []string, links map[string]map[string]string, initial string) error {
	var in strings.Builder
	for _, p := range slices.Sorted(maps.Keys(links)) {
		if d := filepath.Join(wg.Dir, p); !isDir(d) || exists(filepath.Join(d, ".git")) {
			continue
		}
		e, err := policy.Entry(wg, initial, p)
		if err != nil {
			return err
		}
		fmt.Fprintf(&in, "0 %s\t%s\x00", strings.Repeat("0", len(initial)), p)
		if e != "" {
			fmt.Fprintf(&in, "%s\t%s\x00", e, p)
		}
	}
	if in.Len() == 0 {
		return nil
	}
	_, err := wg.RunEnv(env, []byte(in.String()), []string{"update-index", "-z", "--index-info"})
	return err
}

func isDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// stagedOnly lists paths whose staged content is neither on disk nor in
// the tree rebasebot wrote, so saving the files on disk would lose it.
func stagedOnly(wg git.Repo, st wtState, initial string) ([]string, error) {
	out, err := wg.Run(nil, []string{"diff-tree", "-r", "-z", "--no-renames", "--name-status", st.index, st.tree})
	if err != nil {
		return nil, err
	}
	var cand []string
	f := strings.Split(string(out), "\x00")
	for k := 0; k+1 < len(f); k += 2 {
		// A means the index lacks the path; nothing staged is at risk.
		if f[k] != "A" && !slices.Contains(st.unmerged, f[k+1]) {
			cand = append(cand, f[k+1])
		}
	}
	if len(cand) == 0 {
		return nil, nil
	}
	changed, err := replay.DiffPaths(wg, st.index, initial)
	return slices.DeleteFunc(cand, func(p string) bool { return !slices.Contains(changed, p) }), err
}

func outEnv(g git.Repo, env []string, args ...string) (string, error) {
	out, err := g.RunEnv(env, nil, args)
	return strings.TrimSpace(string(out)), err
}

// inProgress names a Git operation left running in a worktree.
func inProgress(wg git.Repo) (string, error) {
	d, err := wg.WorktreeGitDir()
	if err != nil {
		return "", err
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "BISECT_LOG"} {
		if exists(filepath.Join(d, name)) {
			return name, nil
		}
	}
	return "", nil
}

// savedTree is what the session holds for the open repair: the latest
// resolution of its carry on this parent, else the tree next wrote.
func (s *session) savedTree(rep *report.Repair) string {
	tree := rep.InitialTree
	for _, d := range s.r.Decisions {
		if resolves(d, rep) {
			tree = d.Tree
		}
	}
	return tree
}

// holds reports whether the session keeps tree for the open repair: next
// wrote it, or a resolution of the carry on this parent saved it.
func (s *session) holds(rep *report.Repair, tree string) bool {
	return tree == rep.InitialTree || slices.ContainsFunc(s.r.Decisions, func(d report.Decision) bool { return resolves(d, rep) && d.Tree == tree })
}

// resolves reports whether d is a resolution of the open repair's carry
// on its parent.
func resolves(d report.Decision, rep *report.Repair) bool {
	return d.Kind == report.DecisionResolve && d.Status != report.DecisionUndone && d.Carry == rep.Carry && d.ParentTree == rep.ParentTree
}

// unsaved reports whether a worktree holds anything the session does not:
// files no decision saved, untracked files, or staged-only versions.
func (s *session) unsaved(rep *report.Repair, st wtState) bool {
	return !s.holds(rep, st.tree) || len(st.untracked) > 0 || len(st.staged) > 0
}

// backup saves a repair worktree as a commit under refs/rebasebot/backup:
// the files on disk with untracked and ignored files, and, when the index
// holds versions found nowhere else, the index as a second parent. It
// returns the ref and the commands that recover each part.
func (s *session) backup(rep *report.Repair, st wtState) (string, []report.Action, error) {
	n := 1
	prefix := "refs/rebasebot/backup/" + s.r.Session.ID + "/"
	refs, err := s.g.Lines("for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return "", nil, err
	}
	for _, ref := range refs {
		// A person may have deleted some of them.
		if k, err := strconv.Atoi(strings.TrimPrefix(ref, prefix)); err == nil {
			n = max(n, k+1)
		}
	}
	ref := prefix + strconv.Itoa(n)
	parents := []string{"-p", rep.Start}
	if len(st.staged) > 0 {
		c, err := s.g.Run([]byte("rebasebot backup of the index of "+rep.Worktree+"\n"), []string{"commit-tree", st.index, "-p", rep.Start})
		if err != nil {
			return "", nil, err
		}
		parents = append(parents, "-p", strings.TrimSpace(string(c)))
	}
	msg := fmt.Sprintf("rebasebot backup of %s for %s\n", rep.Worktree, short(rep.Carry))
	c, err := s.g.Run([]byte(msg), append([]string{"commit-tree", st.all}, parents...))
	if err != nil {
		return "", nil, err
	}
	if _, err := s.g.Run(nil, []string{"update-ref", ref, strings.TrimSpace(string(c)), ""}); err != nil {
		return "", nil, err
	}
	as := []report.Action{{Command: "git diff " + short(rep.InitialTree) + " " + ref, Description: "compare the saved files with what next wrote"}}
	for _, p := range limit(st.staged, 5) {
		as = append(as, report.Action{Command: "git show " + quote(ref+"^2:"+p), Description: "print the staged version of " + p})
	}
	return ref, as, nil
}

// owned refuses a path that is not this session's repair worktree: not
// a registered worktree of this repository, or with a HEAD that does not
// descend from where next started it.
func (s *session) owned(rep *report.Repair) error {
	if err := s.isWorktree(rep.Worktree); err != nil {
		return err
	}
	head, err := git.Repo{Dir: rep.Worktree}.Commit("HEAD")
	if err != nil {
		return notOurs(rep.Worktree, "has no readable HEAD")
	}
	return s.descends(rep.Worktree, head, "", rep.Start)
}

// nestedError refuses to remove a worktree that holds a Git repository
// of its own, which no backup can hold.
func (s *session) nestedError(rep *report.Repair, st wtState) error {
	keep := filepath.Join(s.g.Dir, ".rebasebot", "kept", s.r.Session.ID, short(rep.Carry))
	var as []report.Action
	for _, p := range st.nested {
		as = append(as, report.Action{Command: "mkdir -p " + quote(keep) + " && mv " + quote(filepath.Join(rep.Worktree, p)) + " " + quote(keep+"/"),
			Description: "move the repository " + p + " out of the repair worktree, then rerun the command"})
	}
	return &AmbiguousError{Msg: fmt.Sprintf("%s holds %s with its own history (%s); a backup would keep only a gitlink, so it was not removed; nothing changed",
		rep.Worktree, plural(len(st.nested), "Git repository", "Git repositories"), strings.Join(limit(st.nested, 5), ", ")), Choices: as}
}

// remove unregisters and deletes this session's repair worktree. Callers
// first make sure its contents are saved. A worktree the caller runs in
// stays in place, with the command that removes it after leaving.
func (s *session) remove(rep *report.Repair) error {
	if !exists(rep.Worktree) {
		return s.forget(rep)
	}
	if err := s.owned(rep); err != nil {
		return err
	}
	if s.inside(rep.Worktree) {
		where := rep.Worktree
		if s.here == resolve(rep.Worktree) {
			where = "this repair worktree (.)"
		}
		s.r.Summary = append(s.r.Summary, fmt.Sprintf("Left %s in place because this command runs inside it. The session no longer needs it.", where))
		s.leave = append(s.leave, report.Action{Command: "cd " + quote(s.g.Dir) + " && git worktree remove --force " + quote(rep.Worktree),
			Description: "leave the finished repair worktree and remove it"})
		return nil
	}
	_, err := s.g.Run(nil, []string{"worktree", "remove", "--force", rep.Worktree})
	return err
}

// forget unregisters a repair worktree that a person deleted by hand. Its
// registration would keep the path from being used again, and holds the
// index, so a version found only there is backed up first.
func (s *session) forget(rep *report.Repair) (err error) {
	dir, err := s.adminDir(rep.Worktree)
	if err != nil || dir == "" {
		return err
	}
	// Git reads the index only from a worktree that is there. One left by a
	// failure would pass for an open repair whose files are all deleted.
	link := filepath.Join(rep.Worktree, ".git")
	defer func() {
		if err != nil {
			_, _ = os.Remove(link), os.Remove(rep.Worktree)
		}
	}()
	if err := os.MkdirAll(rep.Worktree, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(link, []byte("gitdir: "+dir+"\n"), 0o644); err != nil {
		return err
	}
	st, err := state(rep)
	if err != nil {
		return err
	}
	if len(st.staged) > 0 {
		st.all = st.index
		ref, as, err := s.backup(rep, st)
		if err != nil {
			return err
		}
		s.r.Summary = append(s.r.Summary, fmt.Sprintf("%s was deleted. Saved the versions of %s that were staged there to %s.", rep.Worktree, strings.Join(limit(st.staged, 5), ", "), ref))
		s.recover = append(s.recover, as...)
	}
	_, err = s.g.Run(nil, []string{"worktree", "remove", "--force", rep.Worktree})
	return err
}

// adminDir is where Git keeps the index and HEAD of the worktree registered
// at path, or "" when none is.
func (s *session) adminDir(path string) (string, error) {
	common, err := s.g.Out("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	root := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		link := strings.TrimSuffix(string(b), "\n")
		if !filepath.IsAbs(link) { // worktree.useRelativePaths
			link = filepath.Join(dir, link)
		}
		if samePath(filepath.Dir(link), path) {
			return dir, nil
		}
	}
	return "", nil
}

// setAsideBefore names the refs that hold edits this session set aside, for
// a command that finds a repair worktree gone.
func (s *session) setAsideBefore() string {
	refs, err := s.g.Lines("for-each-ref", "--sort=version:refname", "--format=%(refname)", "refs/rebasebot/backup/"+s.r.Session.ID+"/")
	if err != nil || len(refs) == 0 {
		return ""
	}
	return " Edits set aside earlier are in " + strings.Join(limit(refs, 5), ", ") + "."
}

// setAside backs up a worktree that holds anything next did not write,
// staged versions included, then removes it. It refuses a worktree that
// holds a nested repository, or one that is not this session's.
func (s *session) setAside(rep *report.Repair) error {
	if exists(rep.Worktree) {
		if err := s.owned(rep); err != nil {
			return err
		}
		st, err := state(rep)
		if err != nil {
			return err
		}
		if len(st.nested) > 0 {
			return s.nestedError(rep, st)
		}
		if s.unsaved(rep, st) {
			ref, as, err := s.backup(rep, st)
			if err != nil {
				return err
			}
			when := " before removing it."
			if s.inside(rep.Worktree) {
				when = "."
			}
			line := fmt.Sprintf("Saved the edits in %s to %s%s", rep.Worktree, ref, when)
			if len(st.staged) > 0 {
				line += fmt.Sprintf(" The staged versions of %s are in %s^2.", strings.Join(limit(st.staged, 5), ", "), ref)
			}
			s.r.Summary = append(s.r.Summary, line)
			s.recover = append(s.recover, as...)
		}
	}
	return s.remove(rep)
}

func (s *session) heldReasons(rep *report.Repair, st wtState) []string {
	var held []string
	if !s.holds(rep, st.tree) {
		held = append(held, "edits no decision saved")
	}
	if len(st.untracked) > 0 {
		held = append(held, "untracked "+strings.Join(limit(st.untracked, 5), ", "))
	}
	if len(st.staged) > 0 {
		held = append(held, "staged versions of "+strings.Join(limit(st.staged, 5), ", ")+" that differ from the saved files (see them with git -C "+quote(rep.Worktree)+" diff --cached)")
	}
	return held
}

// close removes the worktree of a repair that the saved session ended. It
// keeps one that holds anything the session does not. Callers save first:
// until then the worktree may be the only place that holds the edits.
func (s *session) close(rep *report.Repair) {
	if rep == nil {
		if !moreWork(s.r) {
			s.removePool()
		}
		return
	}
	if !exists(rep.Worktree) {
		_ = s.remove(rep)
		if !moreWork(s.r) {
			s.removePool()
		}
		return
	}
	left := func(err error) {
		s.r.Summary = append(s.r.Summary, fmt.Sprintf("Left the finished repair worktree %s in place: %v. The session no longer needs it.", rep.Worktree, err))
	}
	refreshWorktreeIndex(git.Repo{Dir: rep.Worktree})
	st, err := state(rep)
	if err != nil {
		left(err)
		return
	}
	if held := s.heldReasons(rep, st); len(held) > 0 {
		s.r.Summary = append(s.r.Summary, fmt.Sprintf("Kept %s because it holds %s. Remove it with git worktree remove --force %s when you no longer need them.",
			rep.Worktree, strings.Join(held, "; "), quote(rep.Worktree)))
		return
	}
	if s.inside(rep.Worktree) {
		markFinished(rep.Worktree, st)
	}
	beforePark(rep.Worktree)
	switch out, why := s.park(rep, st); out {
	case parked:
	case parkSkipped:
		if err := s.remove(rep); err != nil {
			left(err)
			return
		}
	case parkUnsafe:
		s.r.Summary = append(s.r.Summary, fmt.Sprintf("Kept %s because it holds %s. Remove it with git worktree remove --force %s when you no longer need them.",
			rep.Worktree, why, quote(rep.Worktree)))
		return
	}
	s.sweepFinished()
}

// Next opens the next carry that needs work, or carry when given, in a
// repair worktree. Repeating it returns to the open repair unchanged.
// reset sets the open repair's edits aside in a backup ref first.
func Next(dir, stateDir, carry string, reset bool, cmd string) (out *report.Report, err error) {
	s, err := open(dir, stateDir, cmd, true)
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	defer func() { err = s.scopeErr(err) }()
	return s.next(carry, reset)
}

// next opens carry, or without one the open repair, the stop or the
// first carry that needs work, under the lock the caller holds.
func (s *session) next(carry string, reset bool) (*report.Report, error) {
	i, fresh, err := s.openCarryState(carry, reset)
	if err != nil {
		return nil, err
	}
	if i < 0 {
		s.removePool()
		s.r.Summary = append(s.r.Summary, checksLines(s.r.Publication, false)...)
		return s.r, nil
	}
	var known *wtState
	if fresh && s.r.Repair != nil && s.r.Repair.FoldTree == "" && s.r.Repair.InitialTree == s.savedTree(s.r.Repair) {
		st := wtState{tree: s.r.Repair.InitialTree, index: s.r.Repair.InitialTree, all: s.r.Repair.InitialTree}
		known = &st
	}
	out, err := s.focusRepairWithState(i, known)
	if err == nil {
		s.extra(out)
		out.Summary = append(out.Summary, checksLines(out.Publication, false)...)
	}
	return out, err
}

// openCarry is next without the description: it opens or returns to the
// carry's repair worktree and returns its result index, or -1 with a
// summary when nothing needs repair.
func (s *session) openCarry(carry string, reset bool) (int, error) {
	i, _, err := s.openCarryState(carry, reset)
	return i, err
}

func (s *session) openCarryState(carry string, reset bool) (int, bool, error) {
	r := s.r
	if err := s.replayed(); err != nil {
		return -1, false, err
	}
	i, err := s.target(carry)
	if err != nil {
		return -1, false, err
	}
	if i < 0 {
		i = nextTarget(r)
	}
	if i < 0 {
		r.Summary = append(r.Summary, "Nothing needs repair. "+capital(r.Reason)+".")
		r.NextActions = doneActions(r)
		return -1, false, nil
	}
	res := r.Results[i]
	if classifiedDrop(r, carryOf(r, i)) {
		msg, a := classifyOmitted(r, carryOf(r, i))
		return -1, false, &AmbiguousError{Msg: msg + "; nothing changed", Choices: []report.Action{a}}
	}
	if res.Outcome == report.Dropped {
		return -1, false, &AmbiguousError{Msg: fmt.Sprintf("%s is dropped in this session", short(res.Carry.SHA)),
			Choices: []report.Action{{Command: "rebasebot drop --undo " + short(res.Carry.SHA), Description: "restore it, then open it"}}}
	}
	if rep := r.Repair; rep != nil && rep.Carry == res.Carry.SHA && exists(rep.Worktree) && s.inside(rep.Worktree) && (reset || rep.ParentTree != res.ParentTree) {
		again := "rebasebot next"
		if reset {
			again += " --reset"
		}
		return -1, false, &AmbiguousError{Msg: fmt.Sprintf("this would recreate %s, and this command runs inside it; nothing changed", rep.Worktree),
			Choices: []report.Action{{Command: "cd " + quote(s.g.Dir) + " && " + again, Description: "run it from the main worktree"}}}
	}
	if rep := r.Repair; rep != nil && (rep.Carry != res.Carry.SHA || reset) {
		if rep.Carry != res.Carry.SHA {
			if !reset && exists(rep.Worktree) {
				st, err := state(rep)
				if err != nil {
					return -1, false, err
				}
				if s.unsaved(rep, st) {
					return -1, false, &AmbiguousError{Msg: fmt.Sprintf("%s has unsaved edits for %s; nothing changed", rep.Worktree, short(rep.Carry)),
						Choices: []report.Action{
							{Command: "rebasebot continue", Description: "save and verify those edits first"},
							{Command: "rebasebot next " + short(res.Carry.SHA) + " --reset", Description: "set them aside in a backup ref and open " + short(res.Carry.SHA)},
						}}
				}
			}
			if _, _, err := s.checkWorktreeSlot(i, s.worktreePath(res.Carry.SHA), reset); err != nil {
				return -1, false, err
			}
		}
		if err := s.setAside(rep); err != nil {
			return -1, false, err
		}
		r.Repair = nil
	}
	if rep := r.Repair; rep != nil {
		switch {
		case !exists(rep.Worktree):
			before := s.setAsideBefore()
			if err := s.forget(rep); err != nil {
				return -1, false, err
			}
			r.Summary = append(r.Summary, "The repair worktree was gone, so it was recreated from the saved session."+before)
			r.Repair = nil
		case rep.ParentTree != res.ParentTree:
			st, err := state(rep)
			if err != nil {
				return -1, false, err
			}
			if s.unsaved(rep, st) {
				return -1, false, &AmbiguousError{Msg: fmt.Sprintf("the commits before %s changed since its worktree opened, and %s has edits on the old parent", short(rep.Carry), rep.Worktree),
					Choices: []report.Action{{Command: "rebasebot next --reset", Description: "save the edits to a backup ref and reopen it on the new parent"}}}
			}
			if err := s.setAside(rep); err != nil {
				return -1, false, err
			}
			r.Repair = nil
		default:
			r.Summary = append(r.Summary, "Returning to the open repair. Your edits are where you left them.")
			return i, false, nil
		}
	}
	rep, err := s.openWorktree(i, reset)
	if err != nil {
		return -1, false, err
	}
	r.Repair = rep
	s.sweepFinished()
	if err := save(s.g, r); err != nil {
		return -1, false, err
	}
	return i, true, nil
}

func (s *session) focusRepair(i int) (*report.Report, error) {
	return s.focusRepairWithState(i, nil)
}

func (s *session) focusRepairWithState(i int, known *wtState) (*report.Report, error) {
	r, rep := s.r, s.r.Repair
	f, err := s.focusWithState(i, false, known)
	if err != nil {
		return nil, err
	}
	r.Focus = f
	res := r.Results[i]
	head := fmt.Sprintf("Commit %d of %d · %s · %s", i+1, len(r.Results), short(res.Carry.SHA), res.Carry.Subject)
	if r.Plan.Merge() {
		head = "The merge · " + res.Carry.Subject
	}
	r.Summary = append([]string{head}, r.Summary...)
	switch {
	case res.Outcome == report.Pending:
		r.Summary = append(r.Summary, fmt.Sprintf("%s in %s.", capital(plural(len(res.Conflicts), "conflict", "conflicts")), strings.Join(f.Paths, ", ")))
		var settled []string
		for _, pr := range res.Rules {
			if pr.Applied {
				settled = append(settled, pr.Path+" ("+pr.Rule+")")
			}
		}
		if len(settled) > 0 {
			r.Summary = append(r.Summary, fmt.Sprintf("Policy rules already settled %s in this worktree: %s.",
				plural(len(settled), "other conflicted path", "other conflicted paths"), report.Some(settled, 5)))
		}
	case needsWork(res):
		r.Summary = append(r.Summary, "It replayed, and its findings need a fix or a decision.")
	case rep.FoldTree == "":
		r.Summary = append(r.Summary, "It replayed cleanly. Edit it if it needs a change.")
	}
	if len(f.Upstream) > 0 {
		r.Summary = append(r.Summary, "Upstream commits in this sync touched these files: "+strings.Join(limit(f.Upstream, 3), "; ")+".")
	}
	if rep.FoldTree == "" {
		for _, p := range limit(f.Paths, 5) {
			r.Summary = append(r.Summary, "Edit "+quote(filepath.Join(rep.Worktree, p)))
		}
	}
	r.Summary = append(r.Summary, "Your main checkout is unchanged. Progress is saved locally in "+r.Session.Dir+". Nothing is published.")
	first := report.Action{Command: "rebasebot continue", Description: "save and verify your edits once the files are right"}
	if r.Stop != nil && r.Stop.At == res.Carry.SHA {
		line := fmt.Sprintf("The replay stopped here (--stop-at %s).", r.Stop.Arg())
		switch n := len(r.Results) - i - 1; n {
		case 0:
			line += " It is the last commit."
		case 1:
			line += " The commit after it is replayed provisionally and replayed again when you continue."
		default:
			line += fmt.Sprintf(" The %d commits after it are replayed provisionally and replayed again when you continue.", n)
		}
		r.Summary = append(r.Summary, line)
		if !needsWork(res) {
			first.Description = "keep it as replayed, or save your edits, and go on to the next stop"
		}
	}
	r.NextActions = []report.Action{
		first,
		{Command: "rebasebot show", Description: "inspect the original change and its checks"},
		{Command: "rebasebot drop --dry-run", Description: "preview removing this commit from this sync"},
		{Command: "rebasebot status", Description: "return to this later"},
	}
	return r, nil
}

func (s *session) focus(i int, dependents bool) (*report.Focus, error) {
	return s.focusWithState(i, dependents, nil)
}

func (s *session) focusWithState(i int, dependents bool, known *wtState) (*report.Focus, error) {
	r, res, c := s.r, s.r.Results[i], carryOf(s.r, i)
	f := &report.Focus{Carry: res.Carry.SHA, Subject: res.Carry.Subject, Position: i + 1, Outcome: res.Outcome, Checks: res.Checks, Rules: res.Rules}
	var (
		body        string
		bodyErr     error
		diff        string
		diffErr     error
		touched     []string
		touchedErr  error
		upstream    []string
		upstreamErr error
		wg          sync.WaitGroup
	)
	if c.Kind == report.KindCommit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, bodyErr = s.g.Out("show", "-s", "--format=%b", c.SHA)
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		diff, diffErr = changeDiff(s.g, c)
	}()
	go func() {
		defer wg.Done()
		touched, touchedErr = s.touched(c)
	}()
	var conflictPaths []string
	if len(res.Conflicts) > 0 {
		conflictPaths = make([]string, 0, len(res.Conflicts))
		for _, cf := range res.Conflicts {
			conflictPaths = append(conflictPaths, cf.Path)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			args := []string{"log", "--no-merges", "-n", "5", "--format=%h %s", r.Plan.SourceOld + ".." + r.Inputs.Onto, "--"}
			args = append(args, conflictPaths...)
			upstream, upstreamErr = s.g.Lines(args...)
		}()
	}
	wg.Wait()
	if bodyErr != nil {
		return nil, bodyErr
	}
	if diffErr != nil {
		return nil, diffErr
	}
	if touchedErr != nil {
		return nil, touchedErr
	}
	if upstreamErr != nil {
		return nil, upstreamErr
	}
	f.Body = body
	f.OriginalDiff = diff
	f.Paths = touched
	if len(conflictPaths) > 0 {
		f.Paths = conflictPaths
		f.Upstream = upstream
	} else if len(f.Paths) > 0 {
		args := []string{"log", "--no-merges", "-n", "5", "--format=%h %s", r.Plan.SourceOld + ".." + r.Inputs.Onto, "--"}
		args = append(args, f.Paths...)
		var err error
		if f.Upstream, err = s.g.Lines(args...); err != nil {
			return nil, err
		}
	}
	if dependents {
		for j := i + 1; j < len(r.Results); j++ {
			cj := carryOf(r, j)
			t, err := s.touched(cj)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(t, func(p string) bool { return slices.Contains(touched, p) }) {
				f.Dependents = append(f.Dependents, short(cj.SHA)+" "+cj.Subject)
			}
		}
	}
	for _, d := range r.Decisions {
		if d.Carry == res.Carry.SHA {
			d.Diff = ""
			f.Decisions = append(f.Decisions, d)
		}
	}
	if rep := r.Repair; rep != nil && rep.Carry == res.Carry.SHA {
		f.Worktree = rep.Worktree
		if exists(rep.Worktree) {
			var st wtState
			if known != nil {
				st = *known
			} else {
				var err error
				st, err = state(rep)
				if err != nil {
					return nil, err
				}
			}
			f.Untracked = st.untracked
			if base := s.savedTree(rep); st.tree != base {
				out, err := s.g.Run(nil, []string{"diff-tree", "-r", "-z", "--name-status", "--no-renames", base, st.tree})
				if err != nil {
					return nil, err
				}
				fs := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
				for k := 0; k+1 < len(fs); k += 2 {
					f.Unsaved = append(f.Unsaved, fs[k]+" "+fs[k+1])
				}
			}
		}
	}
	return f, nil
}

func (s *session) touched(c report.Carry) ([]string, error) {
	return replay.DiffPaths(s.g, c.BaseTree, c.Tree)
}

// Continue saves the open repair worktree as the carry's resolution on
// its current parent, replays the carries after it and verifies.
func Continue(dir, stateDir string, allowUnchanged bool) (out *report.Report, err error) {
	s, err := open(dir, stateDir, "continue", true)
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	defer func() { err = s.scopeErr(err) }()
	r, rep := s.r, s.r.Repair
	if rep == nil {
		return nil, &AmbiguousError{Msg: "no repair is open; nothing changed", Choices: []report.Action{{Command: "rebasebot next", Description: "open the next carry that needs work"}}}
	}
	reset := []report.Action{{Command: "rebasebot next --reset", Description: "save the worktree to a backup ref and reopen the carry"}}
	if !exists(rep.Worktree) {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("the repair worktree %s is gone; saved decisions are kept", rep.Worktree),
			Choices: []report.Action{{Command: "rebasebot next", Description: "recreate it"}}}
	}
	wg := git.Repo{Dir: rep.Worktree}
	if op, err := inProgress(wg); err != nil {
		return nil, err
	} else if op != "" {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("a Git operation (%s) is in progress in %s; finish or abort it there; nothing changed", op, rep.Worktree), Choices: reset}
	}
	head, err := wg.Commit("HEAD")
	if err != nil {
		return nil, err
	}
	if ok, err := s.g.IsAncestor(rep.Start, head); err != nil {
		return nil, err
	} else if !ok {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("HEAD in %s is %s, which does not descend from %s where next left it; nothing changed", rep.Worktree, short(head), short(rep.Start)), Choices: reset}
	}
	i := s.index(rep.Carry)
	if i < 0 {
		return nil, fmt.Errorf("the open repair names %s, which is not in this session", short(rep.Carry))
	}
	if r.Results[i].ParentTree != rep.ParentTree {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("the commits before %s changed since its worktree opened; nothing changed", short(rep.Carry)), Choices: reset}
	}
	refreshWorktreeIndex(wg)
	st, err := state(rep)
	if err != nil {
		return nil, err
	}
	var unresolved []string
	// A path is unresolved while it is unmerged and still as next or
	// edit --fold-in wrote it.
	wrote := cmp.Or(rep.FoldTree, rep.InitialTree)
	var unmergedConflicted []string
	for _, p := range rep.Conflicted {
		if slices.Contains(st.unmerged, p) {
			unmergedConflicted = append(unmergedConflicted, p)
		}
	}
	if len(unmergedConflicted) > 0 {
		wroteEntries, errW := s.g.Entries(wrote, unmergedConflicted)
		curEntries, errC := s.g.Entries(st.tree, unmergedConflicted)
		for _, p := range unmergedConflicted {
			var a, b string
			if errW == nil && errC == nil {
				a, b = entryOID(wroteEntries[p]), entryOID(curEntries[p])
			} else {
				ab, _ := s.g.Run(nil, []string{"rev-parse", "--verify", "-q", wrote + ":" + p}, 1)
				bb, _ := s.g.Run(nil, []string{"rev-parse", "--verify", "-q", st.tree + ":" + p}, 1)
				a, b = strings.TrimSpace(string(ab)), strings.TrimSpace(string(bb))
			}
			if a == b {
				unresolved = append(unresolved, p)
			}
		}
	}
	if st.tree == rep.InitialTree && len(st.staged) == 0 && r.Stop != nil && r.Stop.At == rep.Carry && !needsWork(r.Results[i]) {
		// Stepping past a carry kept as replayed records nothing.
		res := r.Results[i]
		if err := s.step(i); err != nil {
			return nil, err
		}
		r.Repair, r.NextActions = nil, syncActions(r)
		if err := save(s.g, r); err != nil {
			return nil, err
		}
		s.close(rep)
		r.Summary = append([]string{fmt.Sprintf("Kept %s · %s as replayed.", short(res.Carry.SHA), res.Carry.Subject)}, r.Summary...)
		s.progress()
		s.extra(r)
		return r, nil
	}
	if st.tree == rep.InitialTree && !allowUnchanged {
		return nil, &AmbiguousError{Msg: fmt.Sprintf("nothing changed in %s since next opened it", rep.Worktree),
			Choices: []report.Action{
				{Command: "rebasebot status", Description: "see the files to edit"},
				{Command: "rebasebot continue --allow-unchanged", Description: "keep the files as they are on purpose; markers, conflicts and intent are still checked"},
			}}
	}
	if len(unresolved) > 0 {
		var as []report.Action
		for _, p := range unresolved {
			if sides := st.links[p]; len(sides) > 0 {
				// git add fails on a submodule that is not checked out.
				for _, side := range []struct{ stage, who string }{{"2", "the commit it is replayed on"}, {"3", "the original commit"}} {
					if c := sides[side.stage]; c != "" {
						as = append(as, report.Action{Command: "git -C " + quote(rep.Worktree) + " update-index --cacheinfo " + quote("160000,"+c+","+p),
							Description: "take " + short(c) + " for submodule " + p + ", as " + side.who + " has it"})
					}
				}
				as = append(as, report.Action{Command: "git -C " + quote(rep.Worktree) + " rm --cached -- " + quote(pathspec(p)), Description: "delete submodule " + p})
				continue
			}
			as = append(as,
				report.Action{Command: "git -C " + quote(rep.Worktree) + " add -- " + quote(pathspec(p)), Description: "keep the file as it is now in " + p},
				report.Action{Command: "git -C " + quote(rep.Worktree) + " rm -- " + quote(pathspec(p)), Description: "delete " + p})
		}
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s still conflicted and unchanged; edit it, or confirm a side with git add or git rm; nothing changed", plural(len(unresolved), "path is", "paths are")), Choices: as}
	}
	latest := ""
	for _, d := range r.Decisions {
		if resolves(d, rep) {
			latest = d.Tree
		}
	}
	if st.tree != latest {
		who, err := actor(s.g)
		if err != nil {
			return nil, err
		}
		id := nextDecisionID(r)
		msg := fmt.Sprintf("rebasebot resolution %s of %s\n", id, short(rep.Carry))
		c, err := s.g.Run([]byte(msg), []string{"commit-tree", st.tree, "-p", rep.Start})
		if err != nil {
			return nil, err
		}
		saved, err := keepResolution(s.g, r, id, strings.TrimSpace(string(c)))
		if err != nil {
			return nil, err
		}
		rules, _ := preservedRules(s.g, r.Results[i].Rules, r.Results[i].FinalTree, st.tree)
		r.Decisions = append(r.Decisions, report.Decision{ID: id, Kind: report.DecisionResolve, Carry: rep.Carry, Subject: rep.Subject,
			ParentTree: rep.ParentTree, Tree: st.tree, Saved: saved, Actor: who, Status: report.DecisionActive, FoldedIn: rep.FoldedIn,
			Rules: rules})
	}
	before := slices.Clone(r.Results)
	if err := replayAll(s.g, r, before); err != nil {
		return nil, err
	}
	res := r.Results[i]
	reopen := reopened(before, r.Results, r.Decisions)
	outside, err := s.outside(i, st.tree)
	if err != nil {
		return nil, err
	}
	if len(st.untracked) > 0 {
		r.Summary = append(r.Summary, fmt.Sprintf("Left out %s not staged: %s. Stage a file with git -C %s add <file> to include it.",
			plural(len(st.untracked), "untracked file", "untracked files"), strings.Join(limit(st.untracked, 5), ", "), quote(rep.Worktree)))
	}
	switch {
	case len(outside) > 0 && r.Plan.Merge():
		r.Summary = append(r.Summary, fmt.Sprintf("You also changed files downstream never touched: %s.", strings.Join(limit(outside, 5), ", ")))
	case len(outside) > 0:
		r.Summary = append(r.Summary, fmt.Sprintf("You also changed files the original commit never touched: %s. If that fix belongs to an earlier commit, open it with rebasebot edit <carry>.", strings.Join(limit(outside, 5), ", ")))
	}
	r.Summary = append(r.Summary, reopen...)
	if needsWork(res) {
		if err := save(s.g, r); err != nil {
			return nil, err
		}
		f, err := s.focus(i, false)
		if err != nil {
			return nil, err
		}
		r.Focus = f
		open := openChecks(res.Checks)
		r.Summary = append([]string{fmt.Sprintf("Saved your edit to %s. %s on it %s review. Nothing pushed.", short(rep.Carry), capital(plural(len(open), "finding", "findings")), needVerb(len(open)))}, r.Summary...)
		r.NextActions = []report.Action{{Command: "rebasebot continue", Description: "save and verify again after fixing the files in " + rep.Worktree}}
		if a, ok := acceptAll(r, i); ok {
			r.NextActions = append(r.NextActions, a)
		}
		r.NextActions = append(r.NextActions,
			report.Action{Command: "rebasebot show", Description: "inspect the original change and every check"},
			report.Action{Command: "rebasebot drop --dry-run", Description: "preview removing this commit instead"})
		return r, nil
	}
	if err := s.step(i); err != nil {
		return nil, err
	}
	r.Repair = nil
	if err := save(s.g, r); err != nil {
		return nil, err
	}
	s.close(rep)
	r.Summary = append([]string{fmt.Sprintf("Verified %s · %s.", short(res.Carry.SHA), res.Carry.Subject)}, r.Summary...)
	if freed := unblocked(before, r.Results); len(freed) > 0 {
		r.Summary = append(r.Summary, "These commits no longer wait on it and replay cleanly: "+strings.Join(freed, ", ")+".")
	}
	s.progress()
	s.extra(r)
	return r, nil
}

// reopened describes each carry a replay reopened: not pending before,
// pending after, with why its saved resolution no longer applies.
func reopened(before, after []report.Result, decisions []report.Decision) []string {
	var out []string
	for j, res := range after {
		if j >= len(before) || before[j].Carry.SHA != res.Carry.SHA || before[j].Outcome == report.Pending || res.Outcome != report.Pending {
			continue
		}
		why := "the commits before it changed"
		for _, d := range decisions {
			if d.Kind == report.DecisionResolve && d.Carry == res.Carry.SHA && d.Status == report.DecisionStale && d.Note != "" {
				why = d.Note
			}
		}
		out = append(out, fmt.Sprintf("Reopened %s · %s: %s.", short(res.Carry.SHA), res.Carry.Subject, why))
	}
	return out
}

func entryOID(meta string) string {
	f := strings.Fields(meta)
	if len(f) == 3 {
		return f[2]
	}
	return ""
}

// preservedRules returns the applied rules whose path has the same entry in
// the trees was and tree, so resolving another conflict in the same carry
// keeps credit and verification scope for paths a rule already settled. A
// rule whose entries Git cannot read is left out, and the first such failure
// is returned with the rest.
func preservedRules(g git.Repo, rules []report.PathRule, was, tree string) ([]report.PathRule, error) {
	var applied []report.PathRule
	var paths []string
	for _, pr := range rules {
		if pr.Applied {
			applied = append(applied, pr)
			paths = append(paths, pr.Path)
		}
	}
	if len(applied) == 0 {
		return nil, nil
	}
	wasEntries, errA := g.Entries(was, paths)
	treeEntries, errB := g.Entries(tree, paths)
	if errA == nil && errB == nil {
		var kept []report.PathRule
		for _, pr := range applied {
			if wasEntries[pr.Path] == treeEntries[pr.Path] {
				kept = append(kept, pr)
			}
		}
		return kept, nil
	}
	var kept []report.PathRule
	var failed error
	for _, pr := range applied {
		a, errA := policy.Entry(g, was, pr.Path)
		b, errB := policy.Entry(g, tree, pr.Path)
		if err := cmp.Or(errA, errB); err != nil {
			failed = cmp.Or(failed, err)
		} else if a == b {
			kept = append(kept, pr)
		}
	}
	return kept, failed
}

// outside lists paths tree changes against the carry's parent that the
// original carry never touched.
func (s *session) outside(i int, tree string) ([]string, error) {
	got, err := replay.DiffPaths(s.g, s.r.Results[i].ParentTree, tree)
	if err != nil {
		return nil, err
	}
	orig, err := s.touched(carryOf(s.r, i))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(got, func(p string) bool { return slices.Contains(orig, p) }), nil
}

// acceptAll is one command accepting every open flag on carry i (or on
// no carry when i < 0) together with the final tree's open flags, which
// usually repeat the same finding. It offers nothing while a failure is
// open there, since acceptance cannot clear one.
func acceptAll(r *report.Report, i int) (report.Action, bool) {
	var cs []report.Check
	if i >= 0 {
		if r.Results[i].Outcome == report.Pending {
			return report.Action{}, false
		}
		cs = append(cs, r.Results[i].Checks...)
	}
	cs = append(cs, r.FinalChecks...)
	cmd, n := "rebasebot accept", 0
	for _, c := range openChecks(cs) {
		switch {
		case c.Result == report.Fail:
			return report.Action{}, false
		case c.Name != "dependencies-resolved" && c.ID != "":
			cmd += " --flag " + c.ID
			n++
		}
	}
	if n == 0 {
		return report.Action{}, false
	}
	return report.Action{Command: cmd + ` --reason "explain why"`, Description: fmt.Sprintf("accept %s with one reason if the change is intentional", plural(n, "flag", "flags"))}, true
}

func openChecks(cs []report.Check) []report.Check {
	return slices.DeleteFunc(slices.Clone(cs), func(c report.Check) bool { return !c.Open() })
}

// openLine counts open findings: unaccepted flags when every one is a
// flag, else findings that need review.
func openLine(open []report.Check) string {
	if !slices.ContainsFunc(open, func(c report.Check) bool { return c.Result != report.Flag }) {
		return plural(len(open), "flag", "flags") + " unaccepted"
	}
	return plural(len(open), "finding", "findings") + " " + needVerb(len(open)) + " review"
}

func needVerb(n int) string {
	if n == 1 {
		return "needs"
	}
	return "need"
}

// unblocked lists carries that waited on a pending carry before and now
// replay cleanly.
func unblocked(before, after []report.Result) []string {
	var out []string
	for j, res := range after {
		if j < len(before) && len(before[j].BlockedBy) > 0 && len(res.BlockedBy) == 0 && res.Outcome == report.Clean {
			out = append(out, short(res.Carry.SHA))
		}
	}
	return out
}

// progress adds what is left and the next command after a change.
func (s *session) progress() {
	r := s.r
	if k := stopIndex(r); k >= 0 {
		r.Summary = append(r.Summary, stopLine(r, k)+" Nothing pushed.")
		r.NextActions = []report.Action{{Command: "rebasebot next", Description: "open it and keep stepping"}}
		if a, ok := s.finishAction(); ok {
			r.NextActions = append(r.NextActions, a)
		}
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
		r.Summary = append(r.Summary, fmt.Sprintf("%s still %s work. Nothing pushed.", capital(plural(n, "commit", "commits")), needVerb(n)))
		r.NextActions = []report.Action{{Command: "rebasebot next", Description: "open the next one, " + short(r.Results[k].Carry.SHA) + " · " + r.Results[k].Carry.Subject}}
		r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot status", Description: "see saved progress"})
		return
	}
	switch r.Outcome {
	case report.Ready:
		all := fmt.Sprintf("All %d commits", len(r.Results))
		switch {
		case r.Plan.Merge():
			all = "The merge is"
		case len(r.Results) == 1:
			all = "The commit is"
		}
		if r.Publication != nil {
			r.Summary = append(r.Summary, all+" resolved. The final tree checks passed. Nothing pushed yet.")
		} else {
			r.Summary = append(r.Summary, all+" resolved. The final tree checks passed. Nothing pushed.")
		}
	default:
		r.Summary = append(r.Summary, fmt.Sprintf("Every commit is resolved, but the result is %s: %s.", r.Outcome, r.Reason))
	}
	r.NextActions = doneActions(r)
}

// doneActions are the commands once no carry needs work.
func doneActions(r *report.Report) []report.Action {
	as := []report.Action{}
	if r.Outcome == report.Ready {
		as = append(as, publishActions(r)...)
		if len(as) == 0 && r.Publication != nil && r.Publication.PR != "" && unpublished(r) == "" {
			as = append(as, report.Action{Command: "rebasebot resume " + quote(r.Publication.PR),
				Description: fmt.Sprintf("PR #%d is up to date and ready for review; resume it in another checkout", r.Publication.Number)})
		}
	}
	if r.Outcome != report.Ready {
		as = append(as, partlyMergedActions(r)...)
		if a, ok := acceptAll(r, -1); ok {
			as = append(as, a)
		}
		as = append(as, report.Action{Command: "rebasebot report", Description: "see the findings on the final tree"})
	}
	as = append(as,
		report.Action{Command: fmt.Sprintf("git log --oneline %s..%s", short(r.Inputs.DestTip), short(r.Head)), Description: "list the local commits, kept at " + r.Session.Ref},
		report.Action{Command: "rebasebot verify", Description: "rerun every check against the saved commits"})
	if r.Outcome != report.Ready {
		as = append(as, publishActions(r)...)
	}
	return as
}

// Drop previews, records or undoes omitting a carry from this sync.
// Without a reason it only previews.
func Drop(dir, stateDir, carry, reason string, undo, dryRun bool) (out *report.Report, err error) {
	write := (undo || reason != "") && !dryRun
	s, err := open(dir, stateDir, "drop", write)
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	defer func() { err = s.scopeErr(err) }()
	r := s.r
	if err := s.replayed(); err != nil {
		return nil, err
	}
	i, err := s.target(carry)
	if err != nil {
		return nil, err
	}
	if i < 0 {
		var as []report.Action
		for _, res := range r.Results {
			if needsWork(res) {
				as = append(as, report.Action{Command: "rebasebot drop " + short(res.Carry.SHA), Description: "preview dropping " + res.Carry.Subject})
			}
		}
		return nil, &AmbiguousError{Msg: "no repair is open; name the carry to drop", Choices: as}
	}
	res := r.Results[i]
	sha := short(res.Carry.SHA)
	if classifiedDrop(r, carryOf(r, i)) {
		msg, a := classifyOmitted(r, carryOf(r, i))
		if undo {
			return nil, &AmbiguousError{Msg: msg + "; drop --undo restores only drops recorded in this session, so nothing changed", Choices: []report.Action{a}}
		}
		r.Summary = append(r.Summary, msg+". Nothing changed.")
		r.NextActions = []report.Action{a}
		if k, ok := partlyMergedFlag(r, res.Carry.SHA); ok {
			r.Summary = append(r.Summary, "The sync still asks about what upstream did not merge of it. Accept that to let it go.")
			r.NextActions = append([]report.Action{{Command: "rebasebot accept --flag " + k.ID + " --dry-run", Description: "preview letting it go"}}, a)
		}
		return r, nil
	}
	if undo {
		d := activeDrop(r, res.Carry.SHA)
		if d == nil {
			return nil, fmt.Errorf("%s is not dropped in this session; nothing changed", sha)
		}
		if !write {
			r.Summary = append(r.Summary, fmt.Sprintf("Would restore %s · %s, dropped as decision %s by %s: %s. Nothing changed.", sha, res.Carry.Subject, d.ID, d.Actor.Name, d.Reason),
				"The commits after it would replay and be verified again.")
			r.NextActions = []report.Action{{Command: "rebasebot drop --undo " + sha, Description: "restore it"}}
			return r, nil
		}
		d.Status, d.Note = report.DecisionUndone, "restored with drop --undo"
		if err := replayAll(s.g, r, slices.Clone(r.Results)); err != nil {
			return nil, err
		}
		if err := save(s.g, r); err != nil {
			return nil, err
		}
		r.Summary = append(r.Summary, fmt.Sprintf("Restored %s · %s to its place in this sync. Replayed and verified the commits after it.", sha, res.Carry.Subject))
		s.progress()
		return r, nil
	}
	if ks := kept(r, groupAt(r, i)); len(ks) > 1 && ks[0] == i {
		var names []string
		for _, k := range ks[1:] {
			names = append(names, short(r.Results[k].Carry.SHA)+" ("+r.Results[k].ArrangeOp+")")
		}
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s heads the commit that the arrangement folds %s into, so dropping it would change what that commit says; rearrange first; nothing changed", sha, strings.Join(names, ", ")),
			Choices: []report.Action{
				{Command: "rebasebot arrange", Description: "make another carry the head of that commit, or pick the folded carries on their own, then drop " + sha},
				{Command: "rebasebot arrange --reset", Description: "undo the arrangement, then drop " + sha},
			}}
	}
	if !write {
		f, err := s.focus(i, true)
		if err != nil {
			return nil, err
		}
		r.Focus = f
	}
	if activeDrop(r, res.Carry.SHA) != nil {
		r.Summary = append(r.Summary, fmt.Sprintf("%s is already dropped in this sync. Nothing changed.", sha))
		r.NextActions = []report.Action{{Command: "rebasebot drop --undo " + sha, Description: "restore it"}}
		return r, nil
	}
	if !write {
		r.Summary = append(r.Summary, fmt.Sprintf("Would omit %s · %s from this sync only. Nothing changed.", sha, res.Carry.Subject))
		switch n := len(r.Focus.Dependents); n {
		case 0:
			r.Summary = append(r.Summary, "No later commit touches its files.")
		default:
			r.Summary = append(r.Summary, fmt.Sprintf("%s its files and will replay without it: %s.", capital(plural(n, "later commit touches", "later commits touch")), strings.Join(limit(r.Focus.Dependents, 5), "; ")))
		}
		cmd := "rebasebot drop " + quote(sha) + " --reason " + quote(cmp.Or(reason, "explain why"))
		r.NextActions = []report.Action{{Command: cmd, Description: "omit it, keeping your reason in the session"}}
		if r.Repair != nil && r.Repair.Carry == res.Carry.SHA {
			r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot continue", Description: "keep it instead, after editing the files in " + r.Repair.Worktree})
		} else {
			r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot next " + sha, Description: "keep it and open it in a repair worktree instead"})
		}
		return r, nil
	}
	var done *report.Repair
	if rep := r.Repair; rep != nil && rep.Carry == res.Carry.SHA {
		if exists(rep.Worktree) {
			if err := s.owned(rep); err != nil {
				return nil, err
			}
			st, err := state(rep)
			if err != nil {
				return nil, err
			}
			if s.unsaved(rep, st) {
				return nil, &AmbiguousError{Msg: fmt.Sprintf("%s has unsaved edits for %s; nothing changed", rep.Worktree, sha),
					Choices: []report.Action{
						{Command: "rebasebot continue", Description: "keep the commit with those edits"},
						{Command: "rebasebot next --reset", Description: "set the edits aside in a backup ref, then drop it"},
					}}
			}
			if len(st.nested) > 0 {
				return nil, s.nestedError(rep, st)
			}
		}
		done, r.Repair = rep, nil
	}
	who, err := actor(s.g)
	if err != nil {
		return nil, err
	}
	diff, err := changeDiff(s.g, carryOf(r, i))
	if err != nil {
		return nil, err
	}
	id := nextDecisionID(r)
	r.Decisions = append(r.Decisions, report.Decision{ID: id, Kind: report.DecisionDrop, Carry: res.Carry.SHA, Subject: res.Carry.Subject,
		Reason: reason, Actor: who, Diff: diff, Status: report.DecisionActive})
	if err := replayAll(s.g, r, slices.Clone(r.Results)); err != nil {
		return nil, err
	}
	if err := s.step(i); err != nil {
		return nil, err
	}
	if err := save(s.g, r); err != nil {
		return nil, err
	}
	s.close(done)
	r.Summary = append(r.Summary, fmt.Sprintf("Dropped %s · %s locally as decision %s. Replayed and verified the commits after it.", sha, res.Carry.Subject, id))
	s.progress()
	r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot drop --undo " + sha, Description: "undo the drop"})
	s.extra(r)
	return r, nil
}

// Accept records one reason for accepting flags. Without a reason it
// previews. Failed checks, pending conflicts and unresolved dependencies
// cannot be accepted.
func Accept(dir, stateDir, carry, check string, flags []string, reason string, dryRun bool) (out *report.Report, err error) {
	write := reason != "" && !dryRun
	s, err := open(dir, stateDir, "accept", write)
	if err != nil {
		return nil, err
	}
	defer s.unlock()
	defer func() { err = s.scopeErr(err) }()
	r := s.r
	if err := s.replayed(); err != nil {
		return nil, err
	}
	type sel struct {
		i int // result index, or -1 for the final tree
		c report.Check
	}
	var picked []sel
	if len(flags) > 0 {
		for k, id := range flags {
			if slices.Contains(flags[:k], id) {
				continue
			}
			found := false
			for i, res := range r.Results {
				for _, c := range res.Checks {
					if c.ID == id {
						picked, found = append(picked, sel{i, c}), true
					}
				}
			}
			for _, c := range r.FinalChecks {
				if c.ID == id {
					picked, found = append(picked, sel{-1, c}), true
				}
			}
			if !found {
				return nil, &AmbiguousError{Msg: fmt.Sprintf("%s is not a current finding; its evidence, parent or result may have changed; nothing changed", id),
					Choices: []report.Action{{Command: "rebasebot report", Description: "list the current flags and their IDs"}}}
			}
		}
	} else {
		if check == "" {
			return nil, errors.New("name the flag with --flag <id> or --check <name>; rebasebot report lists them")
		}
		i, err := s.target(carry)
		if err != nil {
			return nil, err
		}
		if i < 0 {
			return nil, &AmbiguousError{Msg: "no repair is open; name the carry or the flag", Choices: []report.Action{{Command: "rebasebot report", Description: "list the flags and their IDs"}}}
		}
		for _, c := range r.Results[i].Checks {
			if c.Name == check && c.Open() {
				picked = append(picked, sel{i, c})
			}
		}
		if len(picked) == 0 {
			return nil, &AmbiguousError{Msg: fmt.Sprintf("%s has no open %s flag; nothing changed", short(r.Results[i].Carry.SHA), check),
				Choices: []report.Action{{Command: "rebasebot show " + short(r.Results[i].Carry.SHA), Description: "list its checks"}}}
		}
		if len(picked) > 1 {
			var as []report.Action
			all := "rebasebot accept"
			for _, p := range picked {
				as = append(as, report.Action{Command: "rebasebot accept --flag " + p.c.ID + " --dry-run", Description: p.c.Path + ": " + p.c.Evidence})
				all += " --flag " + p.c.ID
			}
			as = append(as, report.Action{Command: all + " --dry-run", Description: "preview all of them with one reason"})
			return nil, &AmbiguousError{Msg: fmt.Sprintf("%d %s flags match; choose by ID; nothing changed", len(picked), check), Choices: as}
		}
	}
	for _, p := range picked {
		where, inspect := "the final tree", "rebasebot report"
		if p.i >= 0 {
			where = short(r.Results[p.i].Carry.SHA)
			inspect = "rebasebot show " + where
		}
		switch {
		case p.c.Result == report.Fail:
			return nil, &AmbiguousError{Msg: fmt.Sprintf("%s failed %s on %s, and acceptance cannot clear a failed check; fix it and run rebasebot continue; nothing changed", p.c.ID, p.c.Name, where),
				Choices: []report.Action{{Command: inspect, Description: "inspect the failure"}}}
		case p.c.Result == report.Note:
			return nil, fmt.Errorf("%s is an advisory note on %s, which needs no acceptance; accept applies only to flags; nothing changed", p.c.ID, where)
		case p.i >= 0 && r.Results[p.i].Outcome == report.Pending:
			return nil, fmt.Errorf("%s still has a pending conflict, and acceptance cannot clear it; resolve it with rebasebot next; nothing changed", where)
		case p.c.Name == "dependencies-resolved":
			return nil, fmt.Errorf("%s waits on earlier conflicts; resolve those, and this flag clears itself; nothing changed", where)
		}
	}
	if !write {
		r.Summary = append(r.Summary, fmt.Sprintf("Would accept %s with one reason. Nothing changed.", plural(len(picked), "flag", "flags")))
		cmd := "rebasebot accept"
		for _, p := range picked {
			where := "final tree"
			if p.i >= 0 {
				where = short(r.Results[p.i].Carry.SHA)
			}
			r.Summary = append(r.Summary, fmt.Sprintf("%s · %s · %s %s: %s", p.c.ID, where, p.c.Name, p.c.Path, p.c.Evidence))
			for _, l := range limit(p.c.Lines, 6) {
				r.Summary = append(r.Summary, "    "+l)
			}
			cmd += " --flag " + p.c.ID
		}
		r.NextActions = []report.Action{{Command: cmd + " --reason " + quote(cmp.Or(reason, "explain why")), Description: "record the acceptance with your reason"}}
		return r, nil
	}
	who, err := actor(s.g)
	if err != nil {
		return nil, err
	}
	var ids []string
	pickedCarry := map[int]bool{}
	for _, p := range picked {
		d := report.Decision{ID: nextDecisionID(r), Kind: report.DecisionAccept, Carry: "final", Subject: "final tree", Reason: reason, Actor: who, Status: report.DecisionActive}
		if p.i >= 0 {
			pickedCarry[p.i] = true
			res := r.Results[p.i]
			d.Carry, d.Subject, d.ParentTree, d.Tree = res.Carry.SHA, res.Carry.Subject, res.ParentTree, res.FinalTree
		} else {
			d.ParentTree, d.Tree = r.SyncMerge, r.FinalTree
			if byLines(p.c) {
				d.Subject = "final tree, without the rest of " + short(p.c.Commit) + " " + subjectOf(r.Plan, p.c.Commit)
			}
		}
		c := p.c
		c.Accepted = nil
		d.Flag = &c
		r.Decisions = append(r.Decisions, d)
		ids = append(ids, d.ID)
	}
	if err := applyAcceptances(s.g, r); err != nil {
		return nil, err
	}
	r.Outcome, r.Reason = "", ""
	r.Decide()
	if r.Stop != nil && r.Stop.At != "" {
		if j := s.index(r.Stop.At); j >= 0 && pickedCarry[j] && !needsWork(r.Results[j]) {
			if err := s.step(j); err != nil {
				return nil, err
			}
		}
	}
	var done *report.Repair
	if rep := r.Repair; rep != nil {
		if k := s.index(rep.Carry); k >= 0 && pickedCarry[k] && !needsWork(r.Results[k]) {
			done, r.Repair = rep, nil
		}
	}
	if err := save(s.g, r); err != nil {
		return nil, err
	}
	s.close(done)
	r.Summary = append(r.Summary, fmt.Sprintf("Accepted %s as %s: %s. The acceptance stays visible in the report.", plural(len(picked), "flag", "flags"), strings.Join(ids, ", "), reason))
	s.progress()
	s.extra(r)
	return r, nil
}

// Show describes one carry without changing anything.
func Show(dir, stateDir, carry string) (out *report.Report, err error) {
	s, err := open(dir, stateDir, "show", false)
	if err != nil {
		return nil, err
	}
	defer func() { err = s.scopeErr(err) }()
	r := s.r
	if err := s.replayed(); err != nil {
		return nil, err
	}
	i, err := s.target(carry)
	if err != nil {
		return nil, err
	}
	if i < 0 {
		i = firstWork(r)
	}
	if i < 0 {
		return nil, &AmbiguousError{Msg: "no repair is open and no carry needs work; name a carry", Choices: []report.Action{{Command: "rebasebot report", Description: "list the carries"}}}
	}
	f, err := s.focus(i, false)
	if err != nil {
		return nil, err
	}
	r.Focus = f
	res := r.Results[i]
	r.Summary = append(r.Summary, fmt.Sprintf("Commit %d of %d · %s · %s · %s", i+1, len(r.Results), short(res.Carry.SHA), res.Carry.Subject, res.Outcome))
	if res.Evidence != "" {
		r.Summary = append(r.Summary, capital(res.Evidence)+".")
	}
	sha := short(res.Carry.SHA)
	switch {
	case r.Repair != nil && r.Repair.Carry == res.Carry.SHA:
		r.NextActions = []report.Action{{Command: "rebasebot continue", Description: "save and verify your edits in " + r.Repair.Worktree}}
	case classifiedDrop(r, carryOf(r, i)):
		msg, a := classifyOmitted(r, carryOf(r, i))
		r.Summary = append(r.Summary, msg+".")
		r.NextActions = []report.Action{a}
		if k, ok := partlyMergedFlag(r, res.Carry.SHA); ok {
			f.Checks = append(slices.Clone(f.Checks), k)
			as := []report.Action{{Command: "rebasebot accept --flag " + k.ID + ` --reason "explain why"`, Description: "let go what upstream did not merge"}}
			touched, err := plan.Touched(s.g, r.Plan.Carries)
			if err != nil {
				return nil, err
			}
			if into := keepIn(r, k.Paths, touched); into != "" {
				as = append(as, report.Action{Command: "rebasebot edit " + into + " --fold-in " + sha, Description: "keep it in " + into + " instead, after taking out what upstream has"})
			}
			r.NextActions = append(as, a)
		}
	case res.Outcome == report.Dropped:
		r.NextActions = []report.Action{{Command: "rebasebot drop --undo " + sha, Description: "restore it"}}
	case needsWork(res):
		r.NextActions = []report.Action{{Command: "rebasebot next " + sha, Description: "open it in a repair worktree"}}
	default:
		r.NextActions = []report.Action{{Command: "rebasebot edit " + sha, Description: "change it anyway in a repair worktree"}}
	}
	if res.ReplayedSHA != "" {
		r.NextActions = append(r.NextActions, report.Action{Command: "git show " + short(res.ReplayedSHA), Description: "see the replayed commit"})
	}
	if res.Outcome != report.Dropped {
		r.NextActions = append(r.NextActions, report.Action{Command: "rebasebot drop " + sha, Description: "preview removing it from this sync"})
	}
	return r, nil
}

// Status shows saved progress, local edits and the next safe command.
// It changes nothing.
func Status(dir, stateDir string) (*report.Report, error) {
	s, err := open(dir, stateDir, "status", false)
	if err != nil {
		return nil, err
	}
	r := s.r
	r.Summary = append(r.Summary, fmt.Sprintf("Session %s · sync of %s onto %s · %s: %s.", r.Session.ID, short(r.Inputs.DestTip), short(r.Inputs.Onto), r.Outcome, r.Reason))
	if r.Head != "" {
		r.Summary = append(r.Summary, fmt.Sprintf("%d commits replayed: %s. Saved at %s, head %s.", len(r.Results), report.CountLine(r.Counts()), r.Session.Ref, short(r.Head)))
		if d := activeArrangement(r); d != nil {
			r.Summary = append(r.Summary, fmt.Sprintf("Arranged as %s (decision %s); rebasebot arrange --print shows the todo.", arrangedLine(r), d.ID))
		}
	}
	switch n := activeDecisions(r); {
	case r.Publication != nil:
		r.Summary = append(r.Summary, publicationLine(r))
		r.Summary = append(r.Summary, checksLines(r.Publication, true)...)
	case n > 0:
		r.Summary = append(r.Summary, fmt.Sprintf("%s recorded locally. Nothing is published until you publish.", capital(plural(n, "decision", "decisions"))))
	}
	if k := stopIndex(r); k >= 0 {
		r.Summary = append(r.Summary, stopLine(r, k))
	}
	if line := s.destMovedOffline(); line != "" {
		r.Summary = append(r.Summary, line)
	}
	rep := r.Repair
	if rep == nil {
		if err := s.replayed(); err != nil {
			r.NextActions = []report.Action{{Command: "rebasebot plan --onto " + quote(r.Inputs.Onto) + " --explain", Description: "see why the plan does not reproduce the destination"}}
			return r, nil
		}
		s.progress()
		r.Summary = r.Summary[:len(r.Summary)-1]
		return r, nil
	}
	i := s.index(rep.Carry)
	if i < 0 {
		return nil, fmt.Errorf("the open repair names %s, which is not in this session", short(rep.Carry))
	}
	f, err := s.focus(i, false)
	if err != nil {
		return nil, err
	}
	r.Focus = f
	r.Summary = append(r.Summary, fmt.Sprintf("Open repair · %s · %s in %s", short(rep.Carry), rep.Subject, rep.Worktree))
	switch {
	case !exists(rep.Worktree):
		r.Summary = append(r.Summary, "The repair worktree is gone. The session and its decisions are saved.")
		r.NextActions = []report.Action{{Command: "rebasebot next", Description: "recreate the worktree for " + short(rep.Carry)}}
	case len(f.Unsaved) > 0:
		r.Summary = append(r.Summary, fmt.Sprintf("%s in the worktree not yet saved to the session.", capital(plural(len(f.Unsaved), "changed file", "changed files"))))
		r.NextActions = []report.Action{{Command: "rebasebot continue", Description: "save and verify your edits when the files are right"}}
	default:
		open, saved := openChecks(r.Results[i].Checks), s.savedTree(rep) != rep.InitialTree
		line, next := "No edits yet", "save and verify your edits after editing those files"
		if saved {
			line, next = "Edits saved", "save and verify again after fixing the files in "+rep.Worktree
		}
		if len(open) > 0 {
			line += "; " + openLine(open)
		}
		r.Summary = append(r.Summary, line+".")
		if !saved {
			for _, p := range limit(f.Paths, 5) {
				r.Summary = append(r.Summary, "Edit "+quote(filepath.Join(rep.Worktree, p)))
			}
		}
		r.NextActions = []report.Action{{Command: "rebasebot continue", Description: next}}
		if a, ok := acceptAll(r, i); ok {
			r.NextActions = append(r.NextActions, a)
		}
	}
	r.NextActions = append(r.NextActions,
		report.Action{Command: "rebasebot show", Description: "inspect the original change and its checks"},
		report.Action{Command: "rebasebot drop --dry-run", Description: "preview removing this commit"})
	return r, nil
}

// destMovedOffline says when a local ref shows the destination moved
// past the session's, without reading any remote. A published session
// looks at its base branch as last fetched; a local one at the branch
// the caller is on, outside the repair worktree.
func (s *session) destMovedOffline() string {
	g, r := s.g, s.r
	if pub := r.Publication; pub != nil {
		remote := pub.Remote + "/" + pub.Base
		for _, c := range []struct{ ref, label string }{{"refs/remotes/" + remote, remote}, {baseRef(pub), remote}, {branchRef(pub.Base), pub.Base}} {
			tip, err := g.Commit(c.ref)
			if err != nil {
				continue
			}
			// A ref behind the session's destination says nothing.
			if line := destMovedWarning(g, r.Inputs.DestTip, tip, c.label, pub.PR); line != "" {
				return line
			}
		}
		return ""
	}
	if rep := r.Repair; rep != nil && s.inside(rep.Worktree) {
		return ""
	}
	caller := git.Repo{Dir: s.here}
	branch := caller.Branch()
	if branch == "" {
		return ""
	}
	tip, err := caller.Commit("HEAD")
	if err != nil || tip == r.Inputs.DestTip {
		return ""
	}
	if ahead, err := g.IsAncestor(r.Inputs.DestTip, tip); err != nil || !ahead {
		return ""
	}
	n, err := g.Out("rev-list", "--count", r.Inputs.DestTip+".."+tip)
	if err != nil {
		return ""
	}
	count, _ := strconv.Atoi(n)
	return fmt.Sprintf("Warning: branch %s moved %s past this session's destination %s (now at %s).", branch, plural(count, "commit", "commits"), short(r.Inputs.DestTip), short(tip))
}

func activeDecisions(r *report.Report) int {
	n := 0
	for _, d := range r.Decisions {
		if d.Status == report.DecisionActive {
			n++
		}
	}
	return n
}

var capital, plural = report.Capitalize, report.Plural
