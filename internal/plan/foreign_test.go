package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// tree is what a commit has, by path. A path that ends in * is executable.
type tree map[string]string

// commitTree commits t and returns the commit.
func commitTree(t *testing.T, g git.Repo, run func(...string) string, files tree, parents ...string) string {
	t.Helper()
	run("read-tree", "--empty")
	for name, text := range files {
		file := filepath.Join(g.Dir, ".git", "blob")
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		mode := "100644"
		if n, ok := strings.CutSuffix(name, "*"); ok {
			name, mode = n, "100755"
		}
		run("update-index", "--add", "--cacheinfo", mode+","+run("hash-object", "-w", "--no-filters", file)+","+name)
	}
	args := []string{"commit-tree", run("write-tree"), "-m", "x"}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return run(args...)
}

// text has one line for each word.
func text(words string) string {
	return strings.Join(strings.Fields(words), "\n") + "\n"
}

// A revert takes upstream's changes out only when it undoes a merge that
// brought them. The commit it names shows that, or that it changes the same
// files back.
func TestFindForeignTellsARevertOfASyncFromOthers(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		history func(run func(...string) string)
		want    []string // Subject and kind.
	}{
		"names the merge": {func(run func(...string) string) {
			run("revert", "--no-edit", "-m", "1", "HEAD")
		}, []string{"Revert \"Merge upstream by hand\" undoes-merge"}},
		"names the merge, and keeps a file": {func(run func(...string) string) {
			run("revert", "--no-commit", "-m", "1", "HEAD")
			run("checkout", "HEAD", "u2.txt")
			run("commit", "-q", "-m", "Take out a part of the sync", "-m", "Reverts "+run("rev-parse", "HEAD")+" but for u2.")
		}, []string{"Take out a part of the sync undoes-merge"}},
		"names nothing": {func(run func(...string) string) {
			run("revert", "--no-commit", "-m", "1", "HEAD")
			run("commit", "-q", "-m", "Back out the last sync")
		}, []string{"Back out the last sync undoes-merge"}},
		"names nothing, after more work": {func(run func(...string) string) {
			sync := run("rev-parse", "HEAD")
			run("mv", "fork.txt", "ours.txt")
			run("commit", "-q", "-m", "carry: rename")
			run("revert", "--no-commit", "-m", "1", sync)
			run("commit", "-q", "-m", "Back out the last sync")
		}, []string{"Back out the last sync undoes-merge"}},
		"reverted again": {func(run func(...string) string) {
			run("revert", "--no-edit", "-m", "1", "HEAD")
			run("revert", "--no-edit", "HEAD")
		}, nil},
		"reverted again without a name": {func(run func(...string) string) {
			run("revert", "--no-edit", "-m", "1", "HEAD")
			run("revert", "--no-commit", "HEAD")
			run("commit", "-q", "-m", "Take the sync after all")
		}, nil},
		"reverted three times": {func(run func(...string) string) {
			run("revert", "--no-edit", "-m", "1", "HEAD")
			run("revert", "--no-edit", "HEAD")
			run("revert", "--no-commit", "HEAD")
			run("commit", "-q", "-m", "Once more", "-m", "This reverts commit "+run("rev-parse", "HEAD")+".")
		}, []string{"Revert \"Merge upstream by hand\" undoes-merge"}},
		"a merge of the fork's own": {func(run func(...string) string) {
			run("checkout", "-q", "-b", "feature")
			run("commit", "-q", "--allow-empty", "-m", "carry: start")
			run("rm", "-q", "fork.txt")
			run("commit", "-q", "-m", "carry: feature")
			run("checkout", "-q", "main")
			run("merge", "-q", "--no-ff", "-m", "Merge branch 'feature'", "feature")
			run("revert", "--no-edit", "-m", "1", "HEAD")
		}, nil},
		"speaks of the merge only": {func(run func(...string) string) {
			sync := run("rev-parse", "HEAD")
			run("rm", "-q", "fork.txt")
			run("commit", "-q", "-m", "carry: clean up after "+sync)
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			onto := mergedByHand(run)
			c.history(run)
			got := foreign(t, g, run("rev-parse", "main"), onto)
			if !slices.Equal(got, c.want) {
				t.Errorf("found %q, want %q", got, c.want)
			}
		})
	}
}

// mergedByHand makes a fork that merged upstream, and a newer upstream,
// which it returns. The fork's branch main is checked out.
func mergedByHand(run func(...string) string) string {
	add := func(f string) {
		run("commit", "-q", "--allow-empty", "-m", "before "+f)
		run("update-index", "--add", "--cacheinfo", "100644,"+run("hash-object", "-w", ".git/HEAD")+","+f)
		run("commit", "-q", "-m", "add "+f)
		run("checkout", "-q", "--", ".")
	}
	add("up.txt")
	run("branch", "upstream")
	add("fork.txt")
	run("checkout", "-q", "upstream")
	add("u1.txt")
	add("u2.txt")
	run("checkout", "-q", "main")
	run("merge", "-q", "--no-ff", "-m", "Merge upstream by hand", "upstream")
	run("checkout", "-q", "upstream")
	add("u3.txt")
	run("checkout", "-q", "main")
	return run("rev-parse", "upstream")
}

// A merge can hold a change of its own, and a sync replays it as a commit.
// The fork had it before the sync, so it reverts nothing of that sync, even
// if it changes the same files back.
func TestFindForeignKnowsTheReplayOfAMerge(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	put := func(f, rev string) {
		run("update-index", "--add", "--cacheinfo", "100644,"+run("rev-parse", rev)+","+f)
	}
	run("commit", "-q", "--allow-empty", "-m", "base")
	put("up.txt", run("hash-object", "-w", ".git/HEAD"))
	run("commit", "-q", "-m", "add up")
	run("branch", "upstream")
	run("commit", "-q", "--allow-empty", "-m", "carry: main")
	run("checkout", "-q", "-f", "-b", "feature", "upstream")
	run("commit", "-q", "--allow-empty", "-m", "carry: feature")
	run("checkout", "-q", "main")
	run("merge", "-q", "--no-ff", "--no-commit", "feature")
	run("rm", "-q", "up.txt")
	run("commit", "-q", "--date=1600000000 +0000", "-m", "Merge branch 'feature' without up")
	merge := run("rev-parse", "main")

	run("checkout", "-q", "upstream")
	put("up.txt", run("hash-object", "-w", ".git/config"))
	run("commit", "-q", "-m", "edit up")
	run("checkout", "-q", "-f", "main")
	run("reset", "-q", "--hard", run("commit-tree", "upstream^{tree}", "-p", "main", "-p", "upstream", "-m", "merge upstream/main into main"))
	run("rm", "-q", "up.txt")
	run("commit", "-q", "-C", merge)
	copied := run("rev-parse", "main")

	run("checkout", "-q", "upstream")
	put("more.txt", "HEAD:up.txt")
	run("commit", "-q", "-m", "add more")
	p, err := Build(g, copied, run("rev-parse", "upstream"))
	if err != nil || len(p.Carries) != 1 || p.Carries[0].SHA != copied {
		t.Fatalf("carries %+v, %v; want %s", p.Carries, err, copied)
	}
	if got := foreign(t, g, copied, p.SourceNew); len(got) > 0 {
		t.Errorf("found %q", got)
	}
}

func foreign(t *testing.T, g git.Repo, dest, onto string) []string {
	t.Helper()
	p, err := Build(g, dest, onto)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := FindForeign(g, p)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fs {
		got = append(got, f.Carry.Subject+" "+string(f.Kind))
	}
	return got
}

// The PR title and the subjects that a squash merge gives a sync.
func TestSquashSubject(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]bool{
		"Merge upstream/main into main (#1)":                                              true,
		"merge upstream/release-1.2":                                                      true,
		"Merge upstream 0123456789ab into ba9876543210":                                   true,
		"Merge upstream 0123456789ab into ba9876543210 (#12)":                             true,
		"Merge https://github.com/kubernetes/autoscaler:master (0123456) into main (#77)": true,
		"Merge upstream changes to the Makefile":                                          false,
		"UPSTREAM: <carry>: Merge upstream/main":                                          false,
		"Merge pull request #1 from bot":                                                  false,
		"Merge https://example.com/notes into the docs":                                   false,
	} {
		if got := squashSubject.MatchString(s); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
}

// A merge that takes upstream's version of a file changes back what a commit
// before it did. That commit is a carry whose change the merge gave up, and
// reverts nothing.
func TestFindForeignLeavesACarryThatTheMergeHas(t *testing.T) {
	t.Parallel()
	g, run := scratch(t)
	commit := func(words, other string, parents ...string) string {
		return commitTree(t, g, run, tree{"f": text(words), "g": other + "\n"}, parents...)
	}
	first := commit("1 2 3 4 5 6 7 8 9", "g")
	theirs := commit("1 u 3 4 5 6 7 8 9", "g", first)
	one := commit("1 f 3 4 5 6 7 8 9", "fork", first)
	two := commit("1 f 3 4 5 6 7 f 9", "fork", one)
	merge := commit("1 u 3 4 5 6 7 8 9", "fork", two, theirs)
	if got := foreign(t, g, merge, commit("1 u 3 4 5 6 7 8 9 10", "g", theirs)); len(got) > 0 {
		t.Errorf("found %q", got)
	}
}
