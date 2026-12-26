package plan

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
)

// modules makes a repository with submodules a, b and c at version 1, whose
// ignore setting is ignore. commit gives each path@version of moves that
// version of its submodule.
func modules(t *testing.T, ignore string) (g git.Repo, run func(...string) string, write func(name, text string), commit func(subject string, moves ...string)) {
	t.Helper()
	g, run = scratch(t)
	write = func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(g.Dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", name)
	}
	tick := 1700000000
	commit = func(subject string, moves ...string) {
		t.Helper()
		for _, m := range moves {
			path, version, _ := strings.Cut(m, "@")
			run("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat(version, 40)+","+path)
		}
		tick++
		run("commit", "-q", "-m", subject, "--date", fmt.Sprintf("%d +0000", tick))
	}
	var s strings.Builder
	for _, m := range []string{"a", "b", "c"} {
		fmt.Fprintf(&s, "[submodule %q]\n\tpath = %s\n\turl = ../%s\n\tignore = %s\n", m, m, m, ignore)
	}
	write(".gitmodules", s.String())
	commit("base", "a@1", "b@1", "c@1")
	run("branch", "upstream")
	return g, run, write, commit
}

// replace starts a sync of main onto upstream: the merge that gives main
// upstream's tree, before the carries.
func replace(run func(...string) string, upstream string) {
	subject := "Merge upstream " + run("rev-parse", upstream) + " into " + run("rev-parse", "main")
	run("reset", "-q", "--hard", run("commit-tree", upstream+"^{tree}", "-p", "main", "-p", upstream, "-m", subject))
}

// leaving says what the sync of main onto upstream takes out of the fork.
func leaving(t *testing.T, g git.Repo, run func(...string) string) (upstreams, forks []string) {
	t.Helper()
	p, err := Build(g, run("rev-parse", "main"), run("rev-parse", "upstream"))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Parse([]byte("classify:\n  - {subject: '^UPSTREAM: (\\d+):', as: upstream-pr, pr: $1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := FindLeaving(g, p, pol, "upstream^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range l.Commits {
		upstreams = append(upstreams, c.Subject)
	}
	for _, x := range l.Fork {
		forks = append(forks, x.Carry.Subject)
	}
	return upstreams, forks
}

// A repository can tell Git to leave a submodule out of every list of
// changes. What goes with the old upstream does not depend on that: of these
// commits, the new upstream has the move of b and has gone on from it, and
// the fix without the move of c.
func TestFindLeavingListsIgnoredSubmodulesOfTheOldUpstream(t *testing.T) {
	t.Parallel()
	for _, ignore := range []string{"none", "all"} {
		t.Run(ignore, func(t *testing.T) {
			t.Parallel()
			g, run, write, commit := modules(t, ignore)
			run("checkout", "-q", "-b", "release")
			commit("release: move a", "a@2")
			commit("release: move b", "b@2")
			write("fix.txt", "fix\n")
			commit("release: fix, and move c", "c@2")
			run("checkout", "-q", "main")
			replace(run, "release")
			write("fork.txt", "fork\n")
			commit("carry")
			run("checkout", "-q", "upstream")
			commit("upstream: move b", "b@2")
			commit("upstream: move b again", "b@3")
			write("fix.txt", "fix\n")
			commit("upstream: fix")
			got, _ := leaving(t, g, run)
			if want := []string{"release: fix, and move c", "release: move a"}; !slices.Equal(got, want) {
				t.Errorf("only the old upstream has %q, want %q", got, want)
			}
		})
	}
}

// Upstream moved from a release line that had merged the fork's pull request
// to a line that did not. The fork's change goes, unless the new line has a
// copy of its own, which its subject or its author date shows.
func TestFindLeavingSkipsAChangeTheNewUpstreamHasItsOwnCopyOf(t *testing.T) {
	t.Parallel()
	const fix = "UPSTREAM: 5: fix"
	for _, c := range []struct {
		name, copy string
		dated      bool
		want       []string
	}{
		{"no copy", "upstream: other work", false, []string{fix}},
		{"a copy with its subject", fix, false, nil},
		{"a copy with its author date", "upstream: fix by hand", true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, run, write, commit := modules(t, "none")
			write("fix.txt", "fix\n")
			commit(fix)
			date := run("log", "-1", "--format=%at +0000")
			run("checkout", "-q", "-b", "release", "upstream")
			write("fix.txt", "fix\n")
			run("commit", "-q", "-m", "Take the fork's fix (#5)")
			run("checkout", "-q", "main")
			replace(run, "release")
			run("checkout", "-q", "upstream")
			write("up.txt", "up\n")
			commit(c.copy)
			if c.dated {
				run("commit", "-q", "--amend", "--no-edit", "--date", date)
			}
			if _, got := leaving(t, g, run); !slices.Equal(got, c.want) {
				t.Errorf("the fork loses %q, want %q", got, c.want)
			}
		})
	}
}
