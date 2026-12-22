package plan

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// An empty carry changes nothing, wherever it stands among the others.
func TestAppliedReadsEmptyCarries(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	write := func(name, text string) report.Carry {
		if name != "" {
			if err := os.WriteFile(filepath.Join(g.Dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			run("add", "-A")
		}
		run("commit", "-q", "--allow-empty", "-m", "carry")
		return report.Carry{SHA: run("rev-parse", "HEAD"), BaseTree: run("rev-parse", "HEAD^^{tree}"), Tree: run("rev-parse", "HEAD^{tree}")}
	}
	run("commit", "-q", "--allow-empty", "-m", "base")
	base := run("rev-parse", "HEAD")
	carries := []report.Carry{write("", ""), write("a", "1\n"), write("", ""), write("", ""), write("b", "1\n"), write("", "")}
	for rev, want := range map[string][]effect{
		base:                     {holds, changes, holds, holds, changes, holds},
		run("rev-parse", "HEAD"): {holds, holds, holds, holds, holds, holds},
	} {
		if got, err := applied(g, carries, rev); err != nil || !slices.Equal(got, want) {
			t.Errorf("applied to %s: %v %v, want %v", rev, got, err, want)
		}
	}
	if got, err := applied(g, carries[2:4], base); err != nil || !slices.Equal(got, []effect{holds, holds}) {
		t.Errorf("only empty carries: %v %v", got, err)
	}
}
