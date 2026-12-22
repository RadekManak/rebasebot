package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A cited range is placed on the head only where it can be nowhere else.
// Each letter is one line of the file.
func TestInHead(t *testing.T) {
	dir := t.TempDir()
	g := git.Repo{Dir: dir}
	run := func(args ...string) string {
		t.Helper()
		out, err := g.Out(args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run("init", "-q")
	commit := func(text string) string {
		t.Helper()
		body := ""
		if text != "" {
			body = strings.Join(strings.Split(text, ""), "\n") + "\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", "f")
		run("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
		return run("rev-parse", "HEAD")
	}
	for _, c := range []struct {
		name, was, now      string
		line, end, want, to int
	}{
		{"unchanged file", "abcxabc", "abcxabc", 5, 5, 5, 5},
		{"lines added above", "abcde", "xyabcde", 3, 4, 5, 6},
		{"lines removed above", "abcdef", "cdef", 4, 5, 2, 3},
		{"lines changed above and below", "abcdefg", "xxbcdey", 3, 4, 4, 5},
		{"changed line", "abcde", "abxde", 3, 3, 0, 0},
		{"range with one changed line", "abcde", "abxde", 2, 4, 0, 0},
		{"line added inside the range", "abcde", "abcxde", 2, 4, 0, 0},
		{"line added beside the range", "abcde", "abxcde", 3, 4, 4, 5},
		{"removed line", "abcde", "abde", 3, 3, 0, 0},
		{"moved block", "abcdefgh", "efghabcd", 2, 2, 0, 0},
		{"copy added above", "abcd", "bxabcd", 2, 2, 4, 4},
		{"the only copy left is another one", "axbyax", "byax", 1, 2, 0, 0},
		{"repeated line told apart by its neighbours", "a}b}c", "za}b}c", 4, 4, 5, 5},
		{"repeated line alone between changes", "a}b}c", "a}x}c", 4, 4, 0, 0},
		{"emptied file", "abc", "", 2, 2, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			was := commit(c.was)
			head := commit(c.now)
			got, err := newTracer(g, &report.Report{Head: head}).inHead(report.Cite{Commit: was, Path: "f", Line: c.line, EndLine: c.end})
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case c.want == 0 && got != nil:
				t.Fatalf("placed at %s, want no place", got.Where())
			case c.want != 0 && (got == nil || got.Line != c.want || got.EndLine != c.to):
				t.Fatalf("placed at %+v, want %d-%d", got, c.want, c.to)
			case got != nil && c.now[got.Line-1:got.EndLine] != c.was[c.line-1:c.end]:
				t.Fatalf("placed on %q, cited %q", c.now[got.Line-1:got.EndLine], c.was[c.line-1:c.end])
			}
		})
	}
}
