package plan

import (
	"fmt"
	"strings"
	"testing"
)

// line returns a function that adds a commit, with a file and a date of its
// own, to the branch that is checked out.
func line(run func(...string) string) func(subject string) {
	date := 1700000000
	return func(subject string) {
		date++
		run("update-index", "--add", "--cacheinfo", "100644,"+run("hash-object", "-w", ".git/HEAD")+","+strings.ReplaceAll(strings.ReplaceAll(subject, " ", "-"), ":", ""))
		run("commit", "-q", "--date", fmt.Sprintf("@%d +0000", date), "-m", subject)
		run("checkout", "-q", "--", ".")
	}
}

// A merge that takes the whole tree of a parent which does not contain the
// other is a sync when that parent is upstream, by history or by the subject.
func TestPreviousSync(t *testing.T) {
	t.Parallel()
	const title = "merge upstream/main into main"
	for name, c := range map[string]struct {
		subject string
		ours    bool // The merge has upstream as its first parent.
		moved   bool // Upstream is force-moved afterwards.
		builtOn bool // The branch starts from the fork's own commit.
		sync    bool
	}{
		"upstream by history":              {subject: "x", sync: true},
		"the fork merged into upstream":    {subject: "x", ours: true, sync: true},
		"under a sync's subject":           {subject: title, sync: true},
		"upstream moves away":              {subject: "x", moved: true},
		"the first parent moves away":      {subject: title, ours: true, moved: true},
		"moves away, a sync's subject":     {subject: title, moved: true, sync: true},
		"moves away, this tool's subject":  {moved: true, sync: true},
		"a branch of the fork":             {subject: "x", builtOn: true},
		"a branch, under a sync's subject": {subject: title, builtOn: true},
		"a branch, under this tool's":      {builtOn: true, moved: true, sync: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			base := commitTree(t, g, run, tree{"a": text("1 2 3")})
			fork := commitTree(t, g, run, tree{"a": text("1 fork 3")}, base)
			from := base
			if c.builtOn {
				from = fork
			}
			up := commitTree(t, g, run, tree{"a": text("1 up 3")}, from)
			if c.subject == "" {
				c.subject = "Merge upstream " + up + " into " + fork
			}
			first, second := fork, up
			if c.ours {
				first, second = up, fork
			}
			dest := run("commit-tree", up+"^{tree}", "-p", first, "-p", second, "-m", c.subject)
			on := up
			if c.moved || c.builtOn {
				on = base
			}
			onto := commitTree(t, g, run, tree{"a": text("1 up 3"), "new": text("n")}, on)
			prev, sync, _, err := PreviousSync(g, dest, onto)
			if err != nil || (prev != "") != c.sync || c.sync && (prev != dest || sync.Upstream != up || sync.Dest != fork) {
				t.Errorf("previous sync %q (%+v): %v, want one %v", prev, sync, err, c.sync)
			}
		})
	}
}
