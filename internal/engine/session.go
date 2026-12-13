package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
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

// save writes the report as the session record and marks it latest. It
// writes to a temporary file first so a crash never leaves half a record.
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
	if err := writeAtomic(filepath.Join(r.Session.Dir, "report.json"), append(b, '\n')); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(root, "latest"), []byte(r.Session.ID+"\n"))
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Load reads a saved session: stateDir when given, otherwise the latest.
func Load(g git.Repo, stateDir string) (*report.Report, error) {
	if stateDir == "" {
		root, err := sessionsDir(g)
		if err != nil {
			return nil, err
		}
		id, err := os.ReadFile(filepath.Join(root, "latest"))
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no saved session in this repository; run rebasebot sync --onto <upstream> --no-publish first")
		}
		if err != nil {
			return nil, err
		}
		stateDir = filepath.Join(root, strings.TrimSpace(string(id)))
	}
	b, err := os.ReadFile(filepath.Join(stateDir, "report.json"))
	if err != nil {
		return nil, fmt.Errorf("cannot read the session in %s: %w", stateDir, err)
	}
	var r report.Report
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("session record %s is damaged: %w", stateDir, err)
	}
	if r.Version != report.Version {
		return nil, fmt.Errorf("session record %s has version %d; this build reads version %d", stateDir, r.Version, report.Version)
	}
	return &r, nil
}

// LoadReport reads a saved session for the report command.
func LoadReport(dir, stateDir string) (*report.Report, error) {
	return Load(git.Repo{Dir: dir}, stateDir)
}
