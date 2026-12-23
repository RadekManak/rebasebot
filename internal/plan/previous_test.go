package plan

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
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

// Commits without a message share their subject and nothing else.
func TestPreviousSyncWithoutSubjects(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	add := line(run)
	unnamed := func(name string) {
		add(name)
		run("commit", "-q", "--amend", "--allow-empty-message", "-m", "")
	}
	add("base")
	run("branch", "upstream")
	run("branch", "release")
	unnamed("carry")
	run("checkout", "-q", "release")
	unnamed("fix")
	run("checkout", "-q", "upstream")
	add("next")
	run("checkout", "-q", "main")
	want := run("commit-tree", "release^{tree}", "-p", "main", "-p", "release", "-m", "merge upstream/release")
	if got, _, _, err := PreviousSync(g, want, run("rev-parse", "upstream")); err != nil || got != want {
		t.Errorf("previous sync %q, want %s: %v", got, want, err)
	}
}

// A merge of three branches in the destination that a sync replaced leaves
// no plan to compare with. The commits' authors then tell a branch of the
// fork from an upstream line that moved away.
func TestPreviousSyncOverADestinationWithoutAPlan(t *testing.T) {
	t.Parallel()
	for name, fork := range map[string]bool{"the fork's branch": true, "another upstream line": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			add := line(run)
			add("base")
			run("branch", "upstream")
			run("branch", "release")
			for _, b := range []string{"a", "b"} {
				run("checkout", "-q", "-b", b)
				add("carry " + b)
				run("checkout", "-q", "main")
			}
			add("carry main")
			run("merge", "-q", "--no-ff", "-m", "Merge branches", "a", "b")
			run("checkout", "-q", "release")
			if fork {
				run("cherry-pick", "a", "b", "main^1")
			} else {
				add("fix 1")
			}
			run("checkout", "-q", "main")
			run("merge", "-q", "--no-ff", "-s", "ours", "-m", "merge upstream/release", "release")
			run("read-tree", "-u", "--reset", "release")
			run("commit", "-q", "--amend", "--no-edit")
			run("checkout", "-q", "upstream")
			add("next")
			prev, _, _, err := PreviousSync(g, run("rev-parse", "main"), run("rev-parse", "upstream"))
			if err != nil {
				t.Fatal(err)
			}
			if found := prev != ""; found == fork {
				t.Errorf("the merge counts as the previous sync: %v", found)
			}
		})
	}
}

// The fork merged upstream after its last sync, and a clone that ends before
// the new upstream meets that merge shows upstream's own merge of three
// branches as the fork's.
func TestBuildRefusesAShallowCloneOverWhatItCannotRead(t *testing.T) {
	t.Parallel()
	_, run := scratch(t)
	add := line(run)
	add("base")
	run("checkout", "-q", "-b", "release")
	add("fix")
	run("checkout", "-q", "-b", "upstream", "main")
	run("checkout", "-q", "main")
	add("carry 1")
	run("merge", "-q", "--no-ff", "-m", "Merge upstream "+run("rev-parse", "release")+" into "+run("rev-parse", "main"), "release")
	run("read-tree", "-u", "--reset", "release")
	run("commit", "-q", "--amend", "--no-edit")
	for _, b := range []string{"a", "b"} {
		run("checkout", "-q", "-b", b, "upstream")
		add("topic " + b)
	}
	run("checkout", "-q", "upstream")
	add("work")
	run("merge", "-q", "--no-ff", "-m", "Merge branches", "a", "b")
	run("checkout", "-q", "main")
	run("merge", "-q", "--no-ff", "-m", "Merge branch 'upstream'", "upstream")
	add("carry 2")
	run("checkout", "-q", "upstream")
	for i := range 4 {
		add(fmt.Sprintf("next %d", i))
	}
	for depth, refused := range map[string]bool{"4": true, "50": false} {
		dir := t.TempDir()
		run("clone", "-q", "--depth="+depth, "--no-single-branch", "file://"+run("rev-parse", "--show-toplevel"), dir)
		_, err := Build(git.Repo{Dir: dir}, run("rev-parse", "main"), run("rev-parse", "upstream"))
		if refused && !errors.As(err, new(*Shallow)) || !refused && err != nil {
			t.Errorf("with %s commits of each branch: %v", depth, err)
		}
	}
}
