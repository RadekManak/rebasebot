package plan

import (
	"slices"
	"testing"
)

// Where a merge took an upstream line that the new upstream is not on, the
// plan either starts from it or names what it has of that line.
func TestFindTakenNamesUpstreamsCommitsInThePlan(t *testing.T) {
	t.Parallel()
	take := func(run func(...string) string, subject string) {
		run("merge", "-q", "--no-ff", "-m", subject, "release")
	}
	for name, c := range map[string]struct {
		fork  func(run func(...string) string, add func(string))
		want  []string // Its commits, newest first.
		start string   // The old upstream, if not the merge base.
	}{
		"by hand": {func(run func(...string) string, add func(string)) {
			add("carry 1")
			take(run, "Merge remote-tracking branch 'upstream/release' into main")
			add("carry 2")
		}, []string{"fix 2", "fix 1"}, ""},
		"a tag": {func(run func(...string) string, add func(string)) {
			add("carry 1")
			take(run, "Merge tag 'v1.2.3'")
		}, []string{"fix 2", "fix 1"}, ""},
		"one that the fork took out again": {func(run func(...string) string, add func(string)) {
			add("carry 1")
			take(run, "Merge tag 'v1.2.3'")
			run("revert", "--no-edit", "release")
		}, []string{"fix 1"}, ""},
		"a sync before the fork had a commit": {func(run func(...string) string, add func(string)) {
			take(run, "merge upstream/release")
			add("carry 1")
		}, []string{"fix 2", "fix 1"}, ""},
		"this tool's sync before the fork had a commit": {func(run func(...string) string, add func(string)) {
			take(run, "Merge upstream "+run("rev-parse", "--short=12", "release")+" into "+run("rev-parse", "--short=12", "main"))
			add("carry 1")
		}, nil, "release"},
		"a subject that names other commits": {func(run func(...string) string, add func(string)) {
			take(run, "Merge upstream 0123456789ab into ba9876543210")
			add("carry 1")
		}, []string{"fix 2", "fix 1"}, ""},
		"once, for the first of two merges": {func(run func(...string) string, add func(string)) {
			add("carry 1")
			take(run, "Merge branch 'upstream/release'")
			run("checkout", "-q", "release")
			add("fix 3")
			run("checkout", "-q", "main")
			take(run, "Merge branch 'upstream/release'")
		}, []string{"fix 2", "fix 1", "fix 3"}, ""},
		"the fork merged into upstream first": {func(run func(...string) string, add func(string)) {
			add("carry 1")
			run("checkout", "-q", "-b", "sync", "upstream")
			run("merge", "-q", "--no-ff", "-m", "Merge downstream main", "main")
			run("checkout", "-q", "main")
			run("merge", "-q", "--no-ff", "-m", "Merge https://example.com/up:main (0123456) into main (#7)", "sync")
			add("carry 2")
		}, nil, ""},
		"a branch of the fork": {func(run func(...string) string, add func(string)) {
			take(run, "Merge branch 'release'")
			add("carry 1")
		}, nil, ""},
		"the fork's own subjects": {func(run func(...string) string, add func(string)) {
			run("checkout", "-q", "release")
			run("reset", "-q", "--hard", "HEAD~2")
			add("UPSTREAM: <carry>: a")
			add("UPSTREAM: 12: b")
			run("checkout", "-q", "main")
			take(run, "Merge branch 'upstream/release'")
		}, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, run := scratch(t)
			add := line(run)
			add("base")
			run("branch", "release")
			run("branch", "upstream")
			run("checkout", "-q", "release")
			add("fix 1")
			add("fix 2")
			run("checkout", "-q", "upstream")
			add("next")
			run("checkout", "-q", "main")
			c.fork(run, add)
			p, err := Build(g, run("rev-parse", "main"), run("rev-parse", "upstream"))
			if err != nil {
				t.Fatal(err)
			}
			if c.start != "" && p.SourceOld != run("rev-parse", c.start) {
				t.Errorf("the plan starts from %s, want %s", p.SourceOld, c.start)
			}
			ts, err := FindTaken(g, p)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, x := range ts {
				for _, k := range x.Commits {
					got = append(got, k.Subject)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("found %q, want %q", got, c.want)
			}
		})
	}
}
