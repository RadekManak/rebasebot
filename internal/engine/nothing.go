package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// nothingFile stands in for a session while none is saved and the last
// sync --no-publish found nothing to do. A job that publishes in a step of
// its own copies it as it copies the sessions. It tells publish that there
// is nothing to publish, where a session that is missing for any other
// reason is an error. A build that does not know the file ignores it.
const nothingFile = ".nothing-to-publish"

type nothing struct {
	DestTip  string `json:"dest_tip"`
	Onto     string `json:"onto"`
	Strategy string `json:"strategy"`
	Reason   string `json:"reason"`
}

func nothingPath(g git.Repo) (string, error) {
	root, err := sessionsDir(g)
	return filepath.Join(root, nothingFile), err
}

// asideFile, in the directory of a session, says that a sync ran later where
// publish would have taken that session. It holds what the sync found when
// that was nothing, and is empty as long as the sync has not got that far. A
// linked worktree adds its name to that of the file; asideMark says where it
// counts. A sync or a resume that saves the session removes the files. Other
// commands that save it leave them, because they do not make it the result of
// the last sync. A build that does not know the file ignores it.
const asideFile = "set-aside"

// setAside marks the session that publish would take in dir. A sync does so
// when it starts, so whatever stops it, no publish passes off that session
// as its result.
func setAside(dir string, found []byte) error {
	g := git.Repo{Dir: dir}
	r, err := Load(g, "", "publish")
	if err != nil {
		// Then publish takes none either and says why.
		return nil
	}
	root, err := sessionsDir(g)
	if err != nil {
		return err
	}
	wt, err := g.WorktreeGitDir()
	if err != nil {
		return err
	}
	name := asideFile
	if !samePath(wt, filepath.Dir(root)) {
		name += "." + filepath.Base(wt)
	}
	if err := os.WriteFile(filepath.Join(root, r.Session.ID, name), found, 0o644); err != nil {
		return fmt.Errorf("cannot record that session %s is from before this sync: %w", r.Session.ID, err)
	}
	return nil
}

// asideMarks lists the marks on the session in dir.
func asideMarks(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	var marks []string
	for _, e := range entries {
		if e.Name() == asideFile || strings.HasPrefix(e.Name(), asideFile+".") {
			marks = append(marks, filepath.Join(dir, e.Name()))
		}
	}
	return marks, err
}

// asideMark is the mark that keeps publish in the worktree of g from taking
// the session id, or "". Only where work on the session goes on, in a worktree
// that is bound to it, the mark of one that is not does not count.
func asideMark(g git.Repo, id string) (string, error) {
	root, err := sessionsDir(g)
	if err != nil {
		return "", err
	}
	marks, err := asideMarks(filepath.Join(root, id))
	if err != nil {
		return "", err
	}
	bound := boundSession(g) == id
	for _, m := range marks {
		maker := filepath.Dir(root)
		if name := strings.TrimPrefix(filepath.Base(m), asideFile); name != "" {
			maker = filepath.Join(maker, "worktrees", name[1:])
		}
		if !bound || boundIn(maker) == id {
			return m, nil
		}
	}
	return "", nil
}

// passedOver answers a publish that named no session and got one that is set
// aside: with the report of the last sync that found nothing, or with a
// refusal. Both are nil when the session is not set aside.
func (s *session) passedOver(cmd string, o PublishOptions) (*report.Report, error) {
	g, id := git.Repo{Dir: s.here}, s.r.Session.ID
	root, err := sessionsDir(g)
	if err != nil {
		return nil, err
	}
	mark, err := asideMark(g, id)
	if err == nil && mark == "" {
		return nil, nil
	}
	var b []byte
	if err == nil {
		b, err = os.ReadFile(mark)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot tell whether session %s is from before the last sync: %w", id, err)
	}
	old := report.Action{Command: "rebasebot " + cmd + " --state-dir " + quote(filepath.Join(root, id)), Description: "publish session " + id + " all the same"}
	if o.To != "" {
		old.Command += " --to " + quote(o.To)
	}
	if o.Base != "" {
		old.Command += " --base " + quote(o.Base)
	}
	if pub := s.r.Publication; pub != nil && o.To == "" {
		o.To, o.Base, o.ForgeDir = pub.Remote+"/"+pub.Branch, cmp.Or(o.Base, pub.Base), cmp.Or(o.ForgeDir, pub.ForgeDir)
	}
	if r := nothingFrom(g, b, cmd, o); r != nil {
		r.Summary = append(r.Summary, fmt.Sprintf("Session %s is from before that sync, so it is left out.", id))
		r.NextActions = []report.Action{old}
		return r, nil
	}
	again := "rebasebot sync --no-publish"
	if onto := s.r.Inputs.OntoArg; onto != "" {
		again = "rebasebot sync --onto " + quote(onto) + " --no-publish"
	}
	return nil, &AmbiguousError{Msg: fmt.Sprintf("session %s is from before the last sync, so it is left out; nothing pushed", id),
		Choices: []report.Action{{Command: again, Description: "sync again, then publish"}, old}}
}

// foundNothing records that r, of a sync in dir, has nothing to publish. The
// caller holds the session lock.
func foundNothing(g git.Repo, dir string, r *report.Report) error {
	p, err := nothingPath(g)
	if err != nil {
		return err
	}
	b, err := json.Marshal(nothing{DestTip: r.Inputs.DestTip, Onto: r.Inputs.Onto, Strategy: r.Plan.Strategy, Reason: r.Reason})
	if err != nil {
		return err
	}
	if dirs, err := sessionDirs(filepath.Dir(p)); err != nil {
		return err
	} else if len(dirs) > 0 {
		return setAside(dir, b)
	}
	// A command that was killed while it wrote left these.
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), "."+nothingFile+".*.tmp"))
	for _, tmp := range left {
		os.Remove(tmp)
	}
	if err := writeAtomic(p, append(b, '\n')); err != nil {
		return fmt.Errorf("cannot record that there is nothing to publish: %w", err)
	}
	return nil
}

// forgetNothing removes that record when a new sync starts or a session is
// about to be saved.
func forgetNothing(g git.Repo) error {
	p, err := nothingPath(g)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot remove what the last sync left: %w", err)
	}
	return nil
}

// nothingToPublish is the report of a publish after a sync that found
// nothing to do, and nil when the last sync was not such a one.
func nothingToPublish(g git.Repo, cmd string, o PublishOptions) *report.Report {
	p, err := nothingPath(g)
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	return nothingFrom(g, b, cmd, o)
}

// nothingFrom is that report from the record b, or nil if b is no such
// record.
func nothingFrom(g git.Repo, b []byte, cmd string, o PublishOptions) *report.Report {
	var n nothing
	if json.Unmarshal(b, &n) != nil || !fullID.MatchString(n.DestTip) || !fullID.MatchString(n.Onto) {
		return nil
	}
	r := &report.Report{Version: report.Version, Command: cmd, Outcome: report.UpToDate, Reason: n.Reason,
		Inputs:  report.Inputs{DestTip: n.DestTip, Onto: n.Onto},
		Summary: []string{fmt.Sprintf("Nothing to publish. The last sync found upstream %s already in %s.", short(n.Onto), short(n.DestTip))},
		Results: []report.Result{}, FinalChecks: []report.Check{}, NextActions: []report.Action{},
		Plan: report.Plan{Strategy: n.Strategy, SourceNew: n.Onto, DestTip: n.DestTip, Carries: []report.Carry{}}}
	var err error
	r.Inputs.Policy, err = loadPolicy(g, n.DestTip)
	if leave(g, r, o, "up-to-date"); err != nil {
		r.Publish.AutoMerge = answer([]report.Hold{cannotTell(err)})
	}
	return r
}
