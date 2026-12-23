package engine_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// People change the PR branch with plain Git. Resume says what publishing
// does with each commit they added, reworded or removed, and asks for a fold
// only where one works.
func TestResumeSaysWhatPeopleDidToTheBranch(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(git func(args ...string))
		want   []string
		// fold is a carry that has the commit's change already.
		fold int
	}{
		"empty": {func(git func(...string)) { git("commit", "--allow-empty", "-m", "Run CI again") },
			[]string{"Run CI again to the PR branch. It makes no change of its own, so publishing leaves it out."}, 0},
		"reworded": {func(git func(...string)) { git("commit", "--amend", "-m", "Say it better") },
			[]string{"· carry 3 on the PR branch as ", "Say it better. Publishing brings the old message back."}, 0},
		"committed again": {func(git func(...string)) { git("commit", "--amend", "--no-edit", "--date=2001-01-01T00:00:00Z") }, nil, 0},
		"last removed": {func(git func(...string)) { git("reset", "--hard", "HEAD^") },
			[]string{"· carry 3 from the PR branch. Publishing puts it back. To leave it out, run rebasebot drop "}, 0},
		"middle removed": {func(git func(...string)) { git("rebase", "--onto", "HEAD~2", "HEAD^") },
			[]string{"· carry 2 from the PR branch. Publishing puts it back. To leave it out, run rebasebot drop "}, 0},
		"squashed": {func(git func(...string)) { git("reset", "--soft", "HEAD~2"); git("commit", "-m", "Both in one") },
			[]string{"Both in one to the PR branch. No carry accounts for it."}, 2},
		"base merged": {func(git func(...string)) {
			git("checkout", "main")
			git("commit", "--allow-empty", "-m", "Main goes on")
			git("rm", "b.txt")
			git("commit", "-m", "Remove b.txt")
			git("push", "origin", "main")
			git("checkout", "sync")
			git("merge", "--no-edit", "-X", "ours", "main~1")
		}, []string{"Merge branch ", "It makes no change of its own"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := crashFork(t)
			published(t, dir)
			p := checkout(t, dir, "person")
			git := func(args ...string) { run(t, p, nil, slices.Insert(args, 1, "-q")...) }
			git("checkout", "sync")
			c.change(git)
			git("push", "-f", "origin", "sync")

			r := must(t, dir, "resume")
			said := strings.Join(r.Summary, "\n")
			for _, w := range c.want {
				if !strings.Contains(said, w) {
					t.Errorf("resume does not say %q:\n%s", w, said)
				}
			}
			if n := strings.Count(said, "Someone "); n != min(1, len(c.want)) {
				t.Errorf("resume names %d changes:\n%s", n, said)
			}
			if c.fold > 0 {
				f, err := engine.FoldIn(dir, "", r.Results[c.fold].Carry.SHA, r.Publication.Unmapped[0].SHA, false, false)
				if err != nil {
					t.Fatal(err)
				}
				if f.Repair != nil || len(f.Publication.Unmapped) > 0 {
					t.Errorf("the fold of a change that the carry has already left work: %q", f.Summary)
				}
				r = f
			}
			if !slices.ContainsFunc(r.NextActions, func(a report.Action) bool { return a.Command == "rebasebot publish" }) {
				t.Errorf("publishing is not offered: %v", r.NextActions)
			}
			must(t, dir, "publish")
			if got, want := run(t, p, nil, "ls-remote", "origin", "refs/heads/sync"), r.Publication.PublishedHead; !strings.HasPrefix(got, want) {
				t.Errorf("the branch is at %s, want the published %s", got, want)
			}
		})
	}
}

// A resolution can leave the files as they are. Its commit is in the PR all
// the same, so taking it off the branch is a change that resume names.
func TestResumeNamesARemovedCommitWithoutAChange(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	withRemote(t, dir)
	must(t, dir, "sync")
	write(t, must(t, dir, "next"), map[int]string{5: "upstream five"})
	must(t, dir, "continue")
	must(t, dir, "publish")
	p := checkout(t, dir, "person")
	run(t, p, nil, "checkout", "-q", "sync")
	if run(t, p, nil, "rev-parse", "HEAD~2^{tree}") != run(t, p, nil, "rev-parse", "HEAD~3^{tree}") {
		t.Fatal("the resolution changes a file")
	}
	someone := func() string {
		return strings.Join(slices.DeleteFunc(must(t, dir, "resume").Summary, func(l string) bool { return !strings.HasPrefix(l, "Someone ") }), "\n")
	}
	run(t, p, nil, "rebase", "-q", "--force-rebase", "HEAD~3")
	run(t, p, nil, "push", "-q", "-f", "origin", "sync")
	if s := someone(); s != "" {
		t.Errorf("the same commits, made again by hand, are not worth a line: %s", s)
	}
	run(t, p, nil, "rebase", "-q", "--onto", "HEAD~3", "HEAD~2")
	run(t, p, nil, "push", "-q", "-f", "origin", "sync")
	if s := someone(); strings.Count(s, "Someone ") != 1 || !strings.Contains(s, "carry 1 from the PR branch. Publishing puts it back.") {
		t.Errorf("resume does not name the removed commit: %q", s)
	}
}

// Dropping the carry of a commit that a person removed leaves the branch as
// they wanted it.
func TestDropWhatWasRemovedFromTheBranch(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	published(t, dir)
	p := checkout(t, dir, "person")
	run(t, p, nil, "push", "-q", "-f", "origin", "origin/sync^:sync")
	r := must(t, dir, "resume")
	k := slices.IndexFunc(r.Summary, func(l string) bool { return strings.HasPrefix(l, "Someone removed ") })
	if k < 0 {
		t.Fatalf("resume names no removed commit: %q", r.Summary)
	}
	_, carry, _ := strings.Cut(r.Summary[k], "run rebasebot drop ")
	r = must(t, dir, "drop", strings.TrimSuffix(carry, "."))
	if s := strings.Join(must(t, dir, "resume").Summary, "\n"); strings.Contains(s, "puts it back") || !strings.Contains(s, "publishing leaves it out too") {
		t.Errorf("resume does not say that the drop settles it: %q", s)
	}
	must(t, dir, "publish")
	run(t, p, nil, "fetch", "-q", "origin", "+sync:refs/new")
	if run(t, p, nil, "rev-parse", "refs/new^{tree}") != run(t, p, nil, "rev-parse", "origin/sync^{tree}") {
		t.Error("the published tree is not the one the person left")
	}
}

// A person resolves a conflict without staging it, and a finding keeps the
// repair worktree open. The resolution is saved, so a commit pushed
// meanwhile folds into it.
func TestFoldInAfterAResolutionThatIsNotStaged(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	withRemote(t, dir)
	must(t, dir, "sync")
	write(t, must(t, dir, "next"), map[int]string{5: "fork five"})
	if r := must(t, dir, "continue"); r.Repair == nil {
		t.Fatalf("the lost upstream line leaves no finding: %q", r.Summary)
	}
	must(t, dir, "publish")
	p := checkout(t, dir, "person")
	run(t, p, nil, "checkout", "-q", "sync")
	if err := os.WriteFile(filepath.Join(p, "b.txt"), []byte("by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, p, nil, "commit", "-qam", "Fix it by hand")
	run(t, p, nil, "push", "-q", "origin", "sync")

	r := must(t, dir, "resume")
	f, err := engine.FoldIn(dir, "", r.Results[0].Carry.SHA, r.Publication.Unmapped[0].SHA, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"a.txt": "fork five\n", "b.txt": "by hand\n"} {
		if b, err := os.ReadFile(filepath.Join(f.Repair.Worktree, file)); err != nil || !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %q: %v\n%s", file, want, err, b)
		}
	}
	// An edit that is not saved still stops the fold.
	write(t, f, map[int]string{5: "fork five", 12: "not saved"})
	if _, err := engine.FoldIn(dir, "", r.Results[0].Carry.SHA, r.Publication.Unmapped[0].SHA, false, false); err == nil {
		t.Error("the fold went over an edit that was not saved")
	}
}

// Two branches that each merged the other's first commit have two merge bases.
// By either one alone they conflict. Git goes by both, so the merge has no
// change of its own to fold in.
func TestResumeSeesThatAMergeWithTwoBasesIsClean(t *testing.T) {
	t.Parallel()
	dir := crashFork(t)
	published(t, dir)
	p := checkout(t, dir, "person")
	git := func(args ...string) { run(t, p, nil, slices.Insert(args, 1, "-q")...) }
	set := func(b string, edits map[int]string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(p, "b.txt"), []byte(text("b", 20, edits).data), 0o644); err != nil {
			t.Fatal(err)
		}
		git("commit", "-a", "-m", b)
	}
	git("checkout", "sync")
	git("branch", "side")
	set("Change line three", map[int]string{3: "person three"})
	git("checkout", "side")
	set("Change line fifteen", map[int]string{3: "fork three", 15: "side fifteen"})
	git("merge", "--no-edit", "sync")
	set("Change line fifteen again", map[int]string{3: "person three", 15: "side fifteen again"})
	git("checkout", "sync")
	git("merge", "--no-edit", "side~2")
	set("Change line three again", map[int]string{3: "person three again", 15: "side fifteen"})
	if n := len(strings.Fields(run(t, p, nil, "merge-base", "--all", "sync", "side"))); n != 2 {
		t.Fatalf("the branches have %d merge bases, want 2", n)
	}
	git("merge", "--no-ff", "-m", "Merge the side branch", "side")
	git("push", "origin", "sync")

	r := must(t, dir, "resume")
	for _, u := range r.Publication.Unmapped {
		if strings.HasPrefix(u.Subject, "Merge ") {
			t.Errorf("resume asks for a fold of %q", u.Subject)
		}
	}
	if n := len(r.Publication.Unmapped); n != 4 {
		t.Errorf("resume asks for %d folds, want the 4 commits that change something: %v", n, r.Publication.Unmapped)
	}
}
