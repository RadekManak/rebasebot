package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// decodeStrict decodes the single JSON value on stdout into v, refusing
// unknown fields and trailing values.
func decodeStrict(t *testing.T, res result, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(res.stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout is not one object: %v\nstdout:\n%s\nstderr:\n%s", err, res.stdout, res.stderr)
	}
	if dec.More() {
		t.Fatalf("more than one JSON value on stdout:\n%s", res.stdout)
	}
}

// tree lists every file under dir with its contents, so a test can tell
// that a read-only command wrote nothing.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		b.WriteString(p + "\n")
		if !d.IsDir() {
			c, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.Write(c)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return b.String()
}

// Without any session, status --all says so, suggests a sync and exits 0.
func TestStatusAllWithNoSessions(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	text := r.cli("status", "--all")
	if text.code != 0 || !strings.Contains(text.stdout, "No saved sessions in this repository. Nothing changed.") || !strings.Contains(text.stdout, "rebasebot sync --onto <upstream> --no-publish") {
		t.Fatalf("exit %d:\n%s%s", text.code, text.stdout, text.stderr)
	}
	var l report.Listing
	res := r.cli("status", "--all", "--json")
	decodeStrict(t, res, &l)
	if res.code != 0 || l.Version != report.Version || l.Command != "status" || l.Sessions == nil || len(l.Sessions) != 0 || len(l.NextActions) != 1 {
		t.Fatalf("exit %d listing %+v", res.code, l)
	}
	if !strings.Contains(res.stdout, `"sessions": []`) {
		t.Fatalf("an empty listing must still name its sessions:\n%s", res.stdout)
	}
	if _, err := os.Stat(filepath.Join(r.dir, ".git", "rebasebot")); !os.IsNotExist(err) {
		t.Fatalf("status --all created the sessions directory: %v", err)
	}
}

// status --all lists every session, including damaged ones, with the
// exact commands that continue each. It writes nothing, and each printed
// command reaches its own session.
func TestStatusAllListsEverySession(t *testing.T) {
	t.Parallel()
	f := newRepairFork(t)
	first, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	f.git("checkout", "-q", "upstream")
	f.commit("upstream extra", map[string]string{"extra": "1\n"})
	f.git("checkout", "-q", "main")
	second, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	opened, _ := f.json("next", "--state-dir", second.Session.Dir)
	if opened.Repair == nil {
		t.Fatal("next opened no repair")
	}
	root := filepath.Dir(first.Session.Dir)
	broken := filepath.Join(root, "0123456789ab")
	if err := os.Mkdir(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(broken, "report.json"), "{not json")
	empty := filepath.Join(root, "abcdefabcdef")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	before, refs := tree(t, root), f.git("for-each-ref")
	main := f.git("status", "--porcelain") + f.git("rev-parse", "HEAD")

	var l report.Listing
	res := f.cli("status", "--all", "--json")
	decodeStrict(t, res, &l)
	if res.code != 0 || len(l.Sessions) != 4 || !strings.Contains(l.Reason, "4 saved sessions") || !strings.Contains(l.Reason, "2 unreadable") {
		t.Fatalf("exit %d reason %q sessions %d", res.code, l.Reason, len(l.Sessions))
	}
	byID := map[string]report.SessionEntry{}
	for _, s := range l.Sessions {
		byID[s.ID] = s
	}
	if s := byID["0123456789ab"]; !strings.Contains(s.Error, "checksum") || s.Dir != broken {
		t.Fatalf("damaged record: %+v", s)
	}
	if s := byID["abcdefabcdef"]; !strings.Contains(s.Error, "cannot read the session") {
		t.Fatalf("directory without a record: %+v", s)
	}
	one, two := byID[first.Session.ID], byID[second.Session.ID]
	if one.Error != "" || one.Repair != nil || one.DestTip != first.Inputs.DestTip || one.Onto != first.Inputs.Onto || one.Outcome != report.NeedsResolver || one.Head != first.Head {
		t.Fatalf("first session: %+v", one)
	}
	if two.Repair == nil || two.Repair.Worktree != opened.Repair.Worktree || !two.RepairPresent || two.Carries != 3 {
		t.Fatalf("second session: %+v", two)
	}
	want := map[string]string{first.Session.ID: "rebasebot next", second.Session.ID: "rebasebot continue"}
	for id, verb := range want {
		s := byID[id]
		found := false
		for _, a := range s.NextActions {
			if !strings.Contains(a.Command, "--state-dir") {
				t.Fatalf("%s: unscoped action %q", id, a.Command)
			}
			if strings.HasPrefix(a.Command, verb+" ") {
				found = true
			}
			if strings.HasPrefix(a.Command, "rebasebot status") || strings.HasPrefix(a.Command, "rebasebot report") {
				out := f.sh(a.Command + " --json")
				var got report.Report
				if err := json.Unmarshal([]byte(out.stdout), &got); err != nil || out.code != 0 || got.Session == nil || got.Session.ID != id {
					t.Fatalf("%q did not reach session %s: %v\n%s", a.Command, id, err, out.stderr)
				}
			}
		}
		if !found {
			t.Fatalf("%s: no %s in %v", id, verb, s.NextActions)
		}
	}

	text := f.cli("status", "--all")
	for _, want := range []string{"4 saved sessions", "Session 0123456789ab cannot be read", "Open repair · " + opened.Repair.Carry[:7], "State dir .git/rebasebot/" + first.Session.ID + "\n", "rebasebot continue --state-dir"} {
		if !strings.Contains(text.stdout, want) {
			t.Fatalf("text lacks %q:\n%s", want, text.stdout)
		}
	}
	if text.code != 0 {
		t.Fatalf("text exit %d", text.code)
	}

	if tree(t, root) != before || f.git("for-each-ref") != refs || f.git("status", "--porcelain")+f.git("rev-parse", "HEAD") != main {
		t.Fatal("status --all changed the sessions, refs or main checkout")
	}

	// A repair whose worktree is gone points at next, which recreates it.
	if err := os.RemoveAll(opened.Repair.Worktree); err != nil {
		t.Fatal(err)
	}
	var gone report.Listing
	decodeStrict(t, f.cli("status", "--all", "--json"), &gone)
	for _, s := range gone.Sessions {
		if s.ID == second.Session.ID && (s.RepairPresent || !strings.HasPrefix(s.NextActions[1].Command, "rebasebot next --state-dir")) {
			t.Fatalf("missing worktree: %+v", s)
		}
	}
}

// --all lists every session, so it refuses a single --state-dir.
func TestStatusAllRefusesStateDir(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	got, code := r.json("status", "--all", "--state-dir", rep.Session.Dir)
	if code != 1 || got.Outcome != report.Error || !strings.Contains(got.Reason, "either --all or --state-dir") {
		t.Fatalf("exit %d outcome %s (%s)", code, got.Outcome, got.Reason)
	}
}

// status --all lists leftover worktree directories under .rebasebot/wt/<id>/
// whose session directory no longer exists.
func TestStatusAllListsOrphanWorktrees(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	orphan := filepath.Join(r.dir, ".rebasebot", "wt", "deadbeef0000", "1234567890ab")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	var got report.Listing
	decodeStrict(t, r.cli("status", "--all", "--json"), &got)
	if len(got.OrphanWorktrees) != 1 || got.OrphanWorktrees[0] != orphan {
		t.Fatalf("orphan_worktrees = %v, want [%s]", got.OrphanWorktrees, orphan)
	}
	text := r.cli("status", "--all")
	if text.code != 0 || !strings.Contains(text.stdout, "Orphan repair worktrees with no saved session (1):") ||
		!strings.Contains(text.stdout, ".rebasebot/wt/deadbeef0000/1234567890ab") {
		t.Fatalf("text exit %d:\n%s", text.code, text.stdout)
	}
}
