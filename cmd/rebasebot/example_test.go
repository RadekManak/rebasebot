package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// The example analyzer works as a repository would copy it: it notes the
// carries that edit a file upstream changed too, with evidence the core
// accepts, and no others.
func TestExampleAnalyzer(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("the example needs python3")
	}
	script, err := os.ReadFile("../../docs/examples/shared-files")
	if err != nil {
		t.Fatal(err)
	}
	// fork builds a repository whose downstream commits are the carries of
	// a replay, or together the change of a merge.
	fork := func(t *testing.T, strategy string) (r *repo, shared, removes, own string) {
		r = newRepo(t)
		if err := os.MkdirAll(filepath.Join(r.dir, "hack"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.dir, "hack/shared-files"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("app.txt", filepath.Join(r.dir, "link")); err != nil {
			t.Fatal(err)
		}
		r.commit("base", map[string]string{".rebasebot.yaml": lines("strategy: "+strategy, "analyze: ./hack/shared-files"),
			"hack/shared-files": string(script), "app.txt": numbered(30, nil), "ä ('odd').txt": numbered(30, nil), "data.bin": "\x00one", "own.txt": lines("own"), "tab\there": lines("one")})
		r.git("branch", "upstream")
		shared = r.commit("carry: shared", map[string]string{"app.txt": numbered(30, map[int]string{20: "fork 20", 25: "fork 25"})})
		removes = r.commit("carry: remove a line", map[string]string{"ä ('odd').txt": strings.Replace(numbered(30, nil), "line 20\n", "", 1)})
		own = r.commit("carry: own file", map[string]string{"own.txt": lines("own", "more"), "tab\there": lines("one", "fork")})
		r.git("checkout", "-q", "upstream")
		if err := os.Remove(filepath.Join(r.dir, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("own.txt", filepath.Join(r.dir, "link")); err != nil {
			t.Fatal(err)
		}
		r.commit("upstream: layout", map[string]string{"app.txt": "new outline\nnew layout\n" + numbered(30, nil),
			"ä ('odd').txt": "new top\n" + numbered(30, nil), "data.bin": "\x00two", "tab\there": lines("new", "one")})
		r.git("checkout", "-q", "main")
		return r, shared, removes, own
	}
	places := func(c report.Check) (out []string) {
		for _, ct := range c.Cites {
			out = append(out, ct.Where()+" "+ct.Origins[0].Origin)
		}
		return out
	}

	t.Run("replay", func(t *testing.T) {
		isolate(t)
		r, shared, removes, own := fork(t, "replay")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		if code != 0 || rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryComplete || len(allNotes(rep)) != 2 {
			t.Fatalf("exit %d %s analysis %+v", code, rep.Reason, rep.Analysis)
		}
		for _, c := range []struct {
			carry string
			file  string
			want  []string
		}{
			{shared, "app.txt", []string{"app.txt:22 carry", "app.txt:1-2 upstream"}},
			{removes, "ä ('odd').txt", []string{"ä ('odd').txt:1 upstream"}},
		} {
			notes := analysisNotes(resultFor(t, rep, c.carry).Checks)
			if len(notes) != 1 || notes[0].Kind != "shared-files" || notes[0].Evidence != "Upstream also changed "+c.file+". Does this change still do its job there?" || !slices.Equal(places(notes[0]), c.want) {
				t.Errorf("%s: %+v, want evidence %v", c.file, notes, c.want)
			}
		}
		if notes := analysisNotes(resultFor(t, rep, own).Checks); len(notes) != 0 {
			t.Errorf("the carry with a file of its own has notes %+v", notes)
		}
	})
	t.Run("merge", func(t *testing.T) {
		isolate(t)
		r, _, _, _ := fork(t, "merge")
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		notes := allNotes(rep)
		if code != 0 || rep.Analysis == nil || rep.Analysis.Status != report.AdvisoryComplete || len(notes) != 1 {
			t.Fatalf("exit %d %s analysis %+v", code, rep.Reason, rep.Analysis)
		}
		if want := []string{"app.txt:22 carry", "app.txt:1-2 upstream", "ä ('odd').txt:1 upstream"}; !slices.Equal(places(notes[0]), want) {
			t.Errorf("evidence %v, want %v", places(notes[0]), want)
		}
	})
}
