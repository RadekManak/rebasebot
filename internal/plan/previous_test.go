package plan

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
	run("checkout", "-q", "--detach", want)
	run("cherry-pick", "--allow-empty-message", "main")
	if got, _, _, err := PreviousSync(g, run("rev-parse", "HEAD"), run("rev-parse", "upstream")); err != nil || got != want {
		t.Errorf("previous sync %q, want %s: %v", got, want, err)
	}
}

// syncOver merges branch release into main under a sync's subject, with the
// tree of release, and returns the merge.
func syncOver(run func(...string) string) string {
	run("checkout", "-q", "main")
	run("merge", "-q", "--no-ff", "-s", "ours", "-m", "merge upstream/release", "release")
	run("read-tree", "-u", "--reset", "release")
	run("commit", "-q", "--amend", "--no-edit")
	return run("rev-parse", "main")
}

// The fork's own branch, landed under a sync's subject, holds copies of
// carries that upstream took since. Those can be on an upstream line too, so
// they do not count against the branch.
func TestPreviousSyncIsNoBranchWhoseCarriesUpstreamTook(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	add := line(run)
	add("base")
	run("checkout", "-q", "-b", "upstream")
	add("work")
	run("checkout", "-q", "main")
	for _, n := range []string{"a", "b", "c"} {
		add("carry " + n)
	}
	run("revert", "--no-edit", "main~2")
	run("checkout", "-q", "-b", "release", "upstream")
	run("cherry-pick", "upstream..main")
	m := syncOver(run)
	run("checkout", "-q", "upstream")
	run("cherry-pick", m+"^1~1", m+"^1~3")
	add("next")
	if got, _, _, err := PreviousSync(g, m, run("rev-parse", "upstream")); err != nil || got != "" {
		t.Errorf("previous sync %q, want none: %v", got, err)
	}
}

// Upstream renamed the file that the fork's carry deleted. That is no copy
// of the carry.
func TestPreviousSyncRenamedWhatACarryDeleted(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	add := line(run)
	add("base")
	run("branch", "upstream")
	run("branch", "release")
	run("rm", "-q", "base")
	run("commit", "-q", "--date", "@1700000100 +0000", "-m", "carry")
	run("checkout", "-q", "release")
	run("mv", "base", "moved")
	run("commit", "-q", "-m", "fix")
	want := syncOver(run)
	run("rm", "-q", "moved")
	run("commit", "-q", "--date", "@1700000100 +0000", "-m", "carry")
	run("checkout", "-q", "upstream")
	add("next")
	if got, _, _, err := PreviousSync(g, run("rev-parse", "main"), run("rev-parse", "upstream")); err != nil || got != want {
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
			syncOver(run)
			if !fork {
				run("cherry-pick", "a")
			}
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

// dated is the commit sha as it would be some seconds later.
func dated(t *testing.T, g git.Repo, run func(...string) string, sha string, later int) string {
	t.Helper()
	file := filepath.Join(g.Dir, ".git", "commit")
	text := strings.ReplaceAll(run("cat-file", "commit", sha), "1700000000", strconv.Itoa(1700000000+later))
	if err := os.WriteFile(file, []byte(text+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return run("hash-object", "-w", "-t", "commit", file)
}

// A person took upstream's side everywhere, and the fork then renamed a file
// again as one of its commits had. A clone that ends before the two sides of
// the merge meet shows every line of that file as one that came back.
func TestPreviousSyncInAShallowCloneIsNoMergeItCannotRead(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	n := 0
	add := func(files tree, parents ...string) string {
		n++
		return dated(t, g, run, commitTree(t, g, run, files, parents...), n)
	}
	up := add(tree{"a": text("1 2 3 4 5 6 7 8"), "b": text("x")})
	fork := up
	for i := range 4 {
		up = add(tree{"a": text("1 2 3 4 5 6 7 8"), "b": text("x " + strconv.Itoa(i))}, up)
	}
	for i := range 4 {
		fork = add(tree{"c": text("1 2 3 4 5 6 7 8"), "b": text("x fork " + strconv.Itoa(i))}, fork)
	}
	dest := add(tree{"a": text("1 2 3 4 5 6 7 8"), "b": text("x 3")}, fork, up)
	dest = add(tree{"c": text("1 2 3 4 5 6 7 8"), "b": text("x 3")}, dest)
	run("branch", "-f", "main", dest)
	run("branch", "upstream", up)
	for depth, refused := range map[string]bool{"4": true, "50": false} {
		dir := t.TempDir()
		run("clone", "-q", "--depth="+depth, "--no-single-branch", "file://"+run("rev-parse", "--show-toplevel"), dir)
		p, err := Build(git.Repo{Dir: dir}, dest, up)
		if refused && !errors.As(err, new(*Shallow)) || !refused && (err != nil || len(p.Carries) == 0) {
			t.Errorf("with %s commits of each branch: %d carries, %v", depth, len(p.Carries), err)
		}
	}
}

// A person who merges upstream and takes its side in every conflict gets
// upstream's tree when the fork had changed nothing else. That is no sync:
// the carries are gone only because somebody settled the conflicts so, and
// a plan that starts after the merge would not show it. Nor is a merge that
// left out what Git merges by itself, when nothing of that came back. After a
// sync the carries do, as they were or squashed into one commit.
func TestPreviousSyncIsNoMergeThatGaveUpTheCarries(t *testing.T) {
	t.Parallel()
	base := tree{"a": text("1 2 3 4 5 6 7 8"), "b": text("x")}
	upstream := tree{"a": text("1 2 3 up 5 6 7 8"), "b": text("x")}
	one := tree{"a": text("1 2 3 fork 5 6 7 8"), "b": text("x")}
	both, three := tree{"a": one["a"], "b": text("x y")}, tree{"a": one["a"], "b": text("x y z")}
	const title = "merge upstream/main into main"
	for name, c := range map[string]struct {
		fork    tree
		subject string
		after   tree // What the fork has in the end, if a commit follows.
		sync    bool
		carries int
		copied  string // When the author wrote an empty commit that follows.
	}{
		"upstream's side of the only file":  {one, "x", nil, false, 2, ""},
		"and all of it comes back":          {one, "x", one, true, 1, ""},
		"and half of it comes back":         {tree{"a": text("1 2 fork1 fork2 5 6 7 8"), "b": text("x")}, "x", tree{"a": text("1 2 fork1 up 5 6 7 8"), "b": text("x")}, false, 3, ""},
		"and all but its mode comes back":   {tree{"a*": one["a"], "b": text("x")}, "x", one, false, 3, ""},
		"and its mode comes back too":       {tree{"a*": one["a"], "b": text("x")}, "x", tree{"a*": one["a"], "b": text("x")}, true, 1, ""},
		"a file that the fork had renamed":  {tree{"c": one["a"], "b": text("x")}, "x", nil, false, 2, ""},
		"a file that the fork had deleted":  {tree{"b": text("x")}, "x", nil, false, 1, ""}, // Git's own merge keeps the file.
		"another file of the fork's goes":   {both, "x", nil, false, 2, ""},
		"no conflict":                       {tree{"a": base["a"], "b": text("x y")}, "x", nil, false, 2, ""},
		"one line of many comes back":       {tree{"a": one["a"], "b": text("x p q r s")}, "x", tree{"a": upstream["a"], "b": text("x q")}, false, 3, ""},
		"and under a sync's subject":        {tree{"a": one["a"], "b": text("x p q r s")}, title, tree{"a": upstream["a"], "b": text("x q")}, true, 1, ""},
		"only something else follows":       {both, "x", tree{"a": upstream["a"], "b": text("x z")}, false, 3, ""},
		"one of two files comes back":       {both, "x", tree{"a": upstream["a"], "b": both["b"]}, false, 3, ""},
		"a line comes back in another file": {both, "x", tree{"a": text("1 2 3 up 5 6 fork 7 8"), "b": text("x")}, false, 3, ""},
		"two of three things come back":     {three, "x", tree{"a": upstream["a"], "b": three["b"]}, true, 1, ""},
		"everything comes back":             {both, "x", tree{"a": text("1 2 3 up 5 6 fork 7 8"), "b": both["b"]}, true, 1, ""},
		"a sync's subject":                  {both, title, nil, false, 2, ""},
		"a sync's subject, and a file back": {both, title, tree{"a": upstream["a"], "b": both["b"]}, true, 1, ""},
		"and the fork deletes the file":     {tree{"a": text("1 2 3 4 5 6 7"), "b": text("x y")}, title, tree{"b": text("x")}, false, 3, ""},
		"and changes the same line again":   {tree{"a": one["a"], "b": text("w")}, title, tree{"a": text("1 2 3 up 5 6 7 8"), "b": text("z")}, false, 3, ""},
		"and renames one it had deleted":    {tree{"a": one["a"]}, title, tree{"a": upstream["a"], "c": text("x")}, false, 3, ""},
		"and one with a change":             {tree{"b": text("x")}, title, tree{"c": text("1 2 3 up 5 6 7 new"), "b": text("x")}, false, 2, ""},
		"and a line back in a renamed file": {both, title, tree{"c": text("1 2 3 up 5 6 fork 7 8"), "b": text("x")}, true, 1, ""},
		"a sync's subject, nothing to lose": {base, title, nil, true, 0, ""},
		"the subject of this tool":          {both, "", nil, true, 0, ""},
		"and an empty copy of the carry":    {both, title, nil, true, 1, "1700000000 +0000"},
		"and an empty commit of another":    {both, title, nil, false, 3, "1700000060 +0000"},
		"no sync's subject, and a copy":     {both, "x", nil, false, 3, "1700000000 +0000"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			b := commitTree(t, g, run, base)
			fork, up := commitTree(t, g, run, c.fork, b), commitTree(t, g, run, upstream, b)
			if c.subject == "" {
				c.subject = "Merge upstream " + up + " into " + fork
			}
			dest := run("commit-tree", up+"^{tree}", "-p", fork, "-p", up, "-m", c.subject)
			if c.after != nil {
				dest = dated(t, g, run, commitTree(t, g, run, c.after, dest), 60)
			}
			if c.copied != "" {
				run("update-ref", "HEAD", dest)
				run("commit", "-q", "--allow-empty", "--date="+c.copied, "-m", "x")
				dest = run("rev-parse", "HEAD")
			}
			next := tree{"a": upstream["a"], "b": text("x"), "new": text("n")}
			check := func(what, onto string, sync bool, carries int) {
				t.Helper()
				p, err := Build(g, dest, onto)
				if err != nil {
					t.Fatal(err)
				}
				if is := p.PreviousSync != ""; is != sync || len(p.Carries) != carries {
					t.Errorf("%s: previous sync %q and %d carries, want %v and %d", what, p.PreviousSync, len(p.Carries), sync, carries)
				}
			}
			check("upstream moves on", commitTree(t, g, run, next, up), c.sync, c.carries)
			// Upstream drops the commit that the merge took, so it is now the
			// fork's as well, and only a subject can show a sync.
			switch moved := commitTree(t, g, run, next, b); {
			case c.sync && c.subject != "x":
				check("upstream is force-moved", moved, true, c.carries)
			case !c.sync:
				check("upstream is force-moved", moved, false, c.carries+1)
			}
		})
	}
}

// A sync replays what a merge of the fork changed as one commit, with the
// author and date of the merge. That shows the sync also when a later commit
// changed the same line again.
func TestPreviousSyncReplayedAMerge(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	base := commitTree(t, g, run, tree{"a": text("1 2 3")})
	topic := commitTree(t, g, run, tree{"a": text("1 fork 3")}, base)
	up := commitTree(t, g, run, tree{"a": text("1 up 3")}, base)
	for _, copied := range []bool{true, false} {
		merge := dated(t, g, run, run("commit-tree", topic+"^{tree}", "-p", base, "-p", topic, "-m", "topic"), 60)
		dest := run("commit-tree", up+"^{tree}", "-p", merge, "-p", up, "-m", "merge upstream/main into main")
		at := 60
		if !copied {
			at = 120
		}
		dest = dated(t, g, run, commitTree(t, g, run, tree{"a": text("1 fork 3")}, dest), at)
		dest = dated(t, g, run, commitTree(t, g, run, tree{"a": text("1 later 3")}, dest), 180)
		p, err := Build(g, dest, up)
		if err != nil {
			t.Fatal(err)
		}
		if is := p.PreviousSync != ""; is != copied {
			t.Errorf("with a copy of the merge %v, the previous sync is %q", copied, p.PreviousSync)
		}
	}
}
