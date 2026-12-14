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

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

const (
	recordFile   = "report.json"
	checksumFile = "report.json.sha256"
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

// save writes the report as the session record, then its checksum. Each
// file is replaced atomically, so a crash or a concurrent save leaves
// either a whole record or a checksum mismatch that Load refuses.
func save(g git.Repo, r *report.Report) error {
	if r.Session == nil {
		return nil
	}
	root, err := sessionsDir(g)
	if err != nil {
		return err
	}
	r.Session.Dir = filepath.Join(root, r.Session.ID)
	if err := os.MkdirAll(r.Session.Dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := writeAtomic(filepath.Join(r.Session.Dir, recordFile), b); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(r.Session.Dir, checksumFile), []byte(checksum(b)+"\n"))
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeAtomic writes through a unique temporary file in the same
// directory and renames it into place, so concurrent writers never share
// a temporary file.
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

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

// Load reads a saved session for cmd. Without stateDir it takes the only
// session, the one whose open repair is the current worktree, or the only
// one whose destination is HEAD, and otherwise refuses with the exact
// choices.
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
		return nil, errors.New("no saved session in this repository; run rebasebot sync --onto <upstream> --no-publish first, or rebasebot resume <pr-url> to pick up a published PR")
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

// sessionDirs lists the session directories under root, sorted. It reads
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
		if _, err := os.Stat(filepath.Join(d, recordFile)); e.IsDir() && err == nil {
			dirs = append(dirs, d)
		}
	}
	slices.Sort(dirs)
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
	b, err := os.ReadFile(filepath.Join(dir, recordFile))
	if err != nil {
		return nil, fmt.Errorf("cannot read the session in %s: %w", dir, err)
	}
	want, err := os.ReadFile(filepath.Join(dir, checksumFile))
	if err != nil {
		return nil, fmt.Errorf("session record %s has no checksum: %w", dir, err)
	}
	if checksum(b) != string(bytes.TrimSpace(want)) {
		return nil, fmt.Errorf("session record %s does not match its checksum; it was edited or is being saved; rerun the sync", dir)
	}
	var r report.Report
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("session record %s is damaged: %w", dir, err)
	}
	if r.Version != report.Version {
		return nil, fmt.Errorf("session record %s has version %d; this build reads version %d", dir, r.Version, report.Version)
	}
	r.Publish = nil
	if r.Session == nil || filepath.Base(dir) != r.Session.ID {
		return nil, fmt.Errorf("session record %s does not name its own session", dir)
	}
	if _, err := hex.DecodeString(r.Session.ID); err != nil || len(r.Session.ID) != 12 || r.Session.Ref != "refs/rebasebot/sessions/"+r.Session.ID {
		return nil, fmt.Errorf("session record %s has an invalid session ID or ref", dir)
	}
	return &r, nil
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

// quote makes s one shell word.
func quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./:@%+=,", c))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
