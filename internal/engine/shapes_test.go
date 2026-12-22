package engine_test

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// text is a regular file with n numbered lines, of which edits replaces
// some.
func text(prefix string, n int, edits map[int]string) file {
	var b strings.Builder
	for i := range n {
		if l, ok := edits[i]; ok {
			b.WriteString(l + "\n")
			continue
		}
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}
	return file{modeFile, b.String()}
}

// with is t with changes put over it. An empty file removes its path.
func (t tree) with(changes tree) tree {
	out := maps.Clone(t)
	for _, p := range slices.Sorted(maps.Keys(changes)) {
		if f := changes[p]; f.mode == "" {
			delete(out, p)
		} else {
			out.put(p, f)
		}
	}
	return out
}

// repository writes base with one commit for each upstream and fork tree
// on top of it, checked out at the fork.
func repository(t *testing.T, base tree, upstream, fork []tree) string {
	t.Helper()
	h := &history{shapes: map[string]int{}}
	first := h.commit("base\n", base)
	h.onto, h.dest = first, first
	for i, u := range upstream {
		h.onto = h.commit(fmt.Sprintf("upstream %d\n", i+1), u, h.onto)
	}
	for i, f := range fork {
		h.dest = h.commit(fmt.Sprintf("carry %d\n", i+1), f, h.dest)
	}
	dir := filepath.Join(t.TempDir(), "repo")
	mkdir(t, dir)
	h.write(t, dir)
	return dir
}

func syncUpstream(t *testing.T, dir string) *report.Report {
	t.Helper()
	r, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// repair opens carry i, applies each git command in its worktree and
// continues.
func repair(t *testing.T, dir string, r *report.Report, i int, cmds ...[]string) *report.Report {
	t.Helper()
	n, err := engine.Next(dir, "", r.Results[i].Carry.SHA, false, "next")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		run(t, n.Repair.Worktree, nil, c...)
	}
	out, err := engine.Continue(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// repairWith opens carry i, writes files over its worktree and continues.
func repairWith(t *testing.T, dir string, r *report.Report, i int, files tree) *report.Report {
	t.Helper()
	n, err := engine.Next(dir, "", r.Results[i].Carry.SHA, false, "next")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		f, full := files[p], filepath.Join(n.Repair.Worktree, p)
		if err := os.RemoveAll(full); err != nil {
			t.Fatal(err)
		}
		switch f.mode {
		case "":
			continue
		case modeLink:
			err = os.Symlink(f.data, full)
		case modeExec:
			err = os.WriteFile(full, []byte(f.data), 0o755)
		default:
			err = os.WriteFile(full, []byte(f.data), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	run(t, n.Repair.Worktree, nil, "add", "-A")
	out, err := engine.Continue(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func wantOutcome(t *testing.T, r *report.Report, want report.Outcome) {
	t.Helper()
	if r.Outcome != want {
		t.Errorf("outcome %s, want %s\n%s", r.Outcome, want, evidence(r))
	}
}
