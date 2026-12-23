package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// edit is a commit that sets lines of a.txt.
type edit struct {
	subject string
	at      map[int]string
}

// foldedFork is a fork that merged main into the branch bot, and then bot into
// main. Both changed a.txt from the same parent.
type foldedFork struct {
	*repo
	ours, theirs []string // The commits of main and of bot before the merge.
	merge        string
}

const foldedPolicy = `subjects:
  recovered: "UPSTREAM: <carry>: folded into merge {{.Merge.Short}}"
classify:
  - {subject: '^UPSTREAM: <drop>', as: drop}
  - {subject: '^UPSTREAM: <carry>', as: carry}
  - {subject: '^UPSTREAM: (\d+)', as: upstream-pr, pr: '$1'}
`

// newFoldedFork merges the two sides so that a.txt has the lines in merged.
func newFoldedFork(t *testing.T, ours, theirs []edit, merged map[int]string) *foldedFork {
	t.Helper()
	f := &foldedFork{repo: newRepo(t)}
	f.commit("base", map[string]string{"a.txt": numbered(9, nil), "up.txt": lines("up"), ".rebasebot.yaml": foldedPolicy})
	f.git("branch", "upstream")
	f.fold(ours, theirs, merged)
	return f
}

// fold makes the two sides and their merge on main, and a commit on upstream.
func (f *foldedFork) fold(ours, theirs []edit, merged map[int]string) {
	f.t.Helper()
	side := func(es []edit) (shas []string) {
		at := map[int]string{}
		for _, e := range es {
			for n, l := range e.at {
				at[n] = l
			}
			shas = append(shas, f.commit(e.subject, map[string]string{"a.txt": numbered(9, at)}))
		}
		return shas
	}
	f.git("checkout", "-q", "-b", "bot")
	f.theirs = side(theirs)
	f.git("checkout", "-q", "main")
	f.ours = side(ours)
	f.tick++
	f.git("read-tree", "main")
	f.write("a.txt", numbered(9, merged))
	f.git("add", "-A")
	f.merge = f.git("commit-tree", f.git("write-tree"), "-p", "bot", "-p", "main", "-m", "Merge branch 'main' into bot")
	f.git("branch", "-q", "-f", "bot", f.merge)
	f.git("reset", "-q", "--hard", "main")
	f.mergeNoFF("bot", "Merge pull request #2 from bot")
	f.commit("UPSTREAM: <carry>: later work", map[string]string{"later.txt": lines("later")})
	f.git("checkout", "-q", "upstream")
	f.commit("upstream: u1", map[string]string{"up.txt": lines("u1")})
	f.git("checkout", "-q", "main")
}

// folded is the one folded carry of rep and its result.
func (f *foldedFork) folded(rep report.Report) (report.Carry, report.Result) {
	f.t.Helper()
	i := slices.IndexFunc(rep.Plan.Carries, func(c report.Carry) bool { return c.Kind == report.KindFolded })
	if i < 0 || rep.Plan.Carries[i].SHA != f.merge || rep.Version != report.VersionFolded {
		f.t.Fatalf("version %d with carries %+v, want one for merge %s", rep.Version, rep.Plan.Carries, f.merge)
	}
	if len(rep.Results) == 0 {
		return rep.Plan.Carries[i], report.Result{}
	}
	return rep.Plan.Carries[i], resultFor(f.t, rep, f.merge)
}

// acceptMerge accepts what a person has to look at in the carry of merge sha:
// one finding on what the merge decided, with lines.
func (r *repo) acceptMerge(rep report.Report, sha string, lines ...string) report.Report {
	r.t.Helper()
	open := openChecks(resultFor(r.t, rep, sha).Checks)
	if len(open) != 1 || open[0].Kind != "merge" || !slices.Equal(open[0].Lines, lines) {
		r.t.Fatalf("%s (%s) with findings %+v\nwant lines %q", rep.Outcome, rep.Reason, open, lines)
	}
	got, code := r.json("accept", "--flag", open[0].ID, "--reason", "as merged")
	if code != 0 || got.Outcome != report.Ready {
		r.t.Fatalf("accept: exit %d, %s (%s)", code, got.Outcome, got.Reason)
	}
	return got
}

// lost is the line of such a finding on a.txt for a change of commit sha.
func lost(sha, line string) string { return "a.txt: lost from " + sha[:12] + ": " + line }

func shasOf(cs []report.Carry) (shas []string) {
	for _, c := range cs {
		shas = append(shas, c.SHA)
	}
	return shas
}

// Only the commits that conflict fold, whatever the other side did, and the
// side that needs fewer of them goes last.
func TestAFoldTakesTheFewestCommits(t *testing.T) {
	t.Parallel()
	one := []edit{{"one", map[int]string{3: "one"}}}
	many := []edit{{"many 1", map[int]string{3: "many 1"}}, {"many 2", map[int]string{3: "many 2"}}, {"many 3", map[int]string{8: "many 3"}}}
	for name, c := range map[string]struct {
		ours, theirs []edit
		merged       map[int]string
		// first and folds are the places of commits in ours and theirs.
		want func(f *foldedFork) (before, folds []string)
		swap bool
	}{
		"ours":   {one, many, map[int]string{3: "one", 8: "many 3"}, func(f *foldedFork) ([]string, []string) { return f.theirs, f.ours }, true},
		"theirs": {many, one, map[int]string{3: "one", 8: "many 3"}, func(f *foldedFork) ([]string, []string) { return f.ours, f.theirs }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFoldedFork(t, c.ours, c.theirs, c.merged)
			rep, code := f.json("plan", "--onto", "upstream")
			if code != 0 || rep.Plan.Reproduction.Result != report.Pass {
				t.Fatalf("exit %d %+v", code, rep.Plan.Reproduction)
			}
			carry, _ := f.folded(rep)
			before, folds := c.want(f)
			if got, want := shasOf(rep.Plan.Carries), append(slices.Clone(before), f.merge, f.git("rev-parse", "main")); !slices.Equal(got, want) {
				t.Errorf("carries %q, want %q", got, want)
			}
			if got := shasOf(carry.FoldedCommits()); !slices.Equal(got, folds) || carry.Subject != "one" {
				t.Errorf("%q folds %q, want %q", carry.Subject, got, folds)
			}
			if says := strings.Contains(strings.Join(rep.Plan.Explain, "\n"), "first parent replay first"); says != c.swap {
				t.Errorf("explain %q", rep.Plan.Explain)
			}
			text := f.cli("plan", "--onto", "upstream", "--explain").stdout
			for _, w := range []string{"[folds 2 changes]", folds[0][:7] + " one (Dev <dev@example.com>)", "conflicts when it is picked after the commits before it", "as merge " + f.merge[:7]} {
				if !strings.Contains(text, w) {
					t.Errorf("plan --explain lacks %q:\n%s", w, text)
				}
			}
			if r := f.cli("drop", folds[0][:10], "--reason", "x"); r.code == 0 {
				t.Error("a folded commit was dropped on its own")
			}
		})
	}
}

// Git's union driver never conflicts. The commits then pick to a file with
// the lines of both sides, which is not what a person made of them. Only the
// change that the merge itself made has to be folded.
func TestAFoldTakesCommitsThatPickToAnotherTree(t *testing.T) {
	t.Parallel()
	twice := func(name string) []edit {
		return []edit{{name + " 1", map[int]string{3: name + " 1"}}, {name + " 2", map[int]string{3: name + " 2"}}}
	}
	f := newFoldedFork(t, twice("ours"), twice("theirs"), map[int]string{3: "both"})
	f.commit("fork: keep both sides", map[string]string{".gitattributes": lines("a.txt merge=union")})
	rep, code := f.json("sync", "--onto", "upstream", "--no-publish")
	if code != 0 || rep.Plan.Reproduction.Result != report.Pass {
		t.Fatalf("exit %d %+v\n%s", code, rep.Plan.Reproduction, strings.Join(rep.Plan.Explain, "\n"))
	}
	carry, _ := f.folded(rep)
	if want := "the change that is only in merge " + f.merge[:12] + " picks cleanly after the commits before it, but not to what that merge has, so it is one carry, as that merge settled it"; carry.Reason != want {
		t.Errorf("reason %q", carry.Reason)
	}
	if got := f.git("show", rep.Head+":a.txt") + "\n"; got != numbered(9, map[int]string{3: "both"}) {
		t.Errorf("a.txt is\n%s", got)
	}
}

// A fork that moved to a release line still has main's commits behind that
// sync. No tree since has them, so they do not keep the merge from folding
// when the fork moves back to main.
func TestAFoldAfterAMoveToAnotherReleaseLine(t *testing.T) {
	t.Parallel()
	f := &foldedFork{repo: newRepo(t)}
	f.commit("base", map[string]string{"a.txt": numbered(9, nil), "up.txt": lines("up"), ".rebasebot.yaml": foldedPolicy})
	f.git("branch", "upstream")
	f.git("checkout", "-q", "-b", "release")
	f.commit("upstream: release", map[string]string{"release.txt": lines("release")})
	f.git("checkout", "-q", "upstream")
	f.commit("upstream: main", map[string]string{"main.txt": lines("main")})
	f.git("checkout", "-q", "main")
	f.commit("UPSTREAM: <carry>: old", map[string]string{"old.txt": lines("old")})
	f.mergeNoFF("upstream", "Merge upstream/main into main")
	f.tick++
	f.git("reset", "-q", "--hard", f.git("commit-tree", "release^{tree}", "-p", "main", "-p", "release", "-m", "Merge upstream/release into main"))
	f.commit("UPSTREAM: <carry>: old", map[string]string{"old.txt": lines("old")})
	f.fold([]edit{{"one", map[int]string{3: "one"}}}, []edit{{"two", map[int]string{3: "two"}}}, map[int]string{3: "two"})

	rep, code := f.json("replay", "--onto", "upstream")
	c, res := f.folded(rep)
	if code != 3 || rep.Outcome != report.VerificationFailed || res.Outcome != report.Clean {
		t.Fatalf("exit %d %s: %+v is %s", code, rep.Reason, c, res.Outcome)
	}
	if open := openChecks(res.Checks); len(open) != 1 || !slices.Equal(open[0].Lines, []string{lost(f.ours[0], "+one")}) {
		t.Errorf("findings %+v", open)
	}
	if got := f.git("show", rep.FinalTree+":a.txt"); got != strings.TrimSpace(numbered(9, map[int]string{3: "two"})) {
		t.Errorf("a.txt is\n%s", got)
	}
}

// Upstream made a file of a directory in which the fork has a file of its
// own, and a person kept the directory. The fork's commit adds a path below
// the one that the merge took out, and no tree holds both. A person is asked
// about the file that only the merge took out.
func TestAFoldKeepsADirectoryThatBecameAFile(t *testing.T) {
	t.Parallel()
	f := &foldedFork{repo: newRepo(t)}
	f.commit("base", map[string]string{"dir/old.txt": lines("old"), "up.txt": lines("up")})
	f.git("branch", "upstream")
	add := f.commit("UPSTREAM: <carry>: add ours", map[string]string{"dir/ours.txt": lines("ours")})
	f.git("checkout", "-q", "upstream")
	f.git("rm", "-q", "-r", "dir")
	f.commit("upstream: a file will do", map[string]string{"dir": lines("file")})
	f.git("checkout", "-q", "main")
	f.git("rm", "-q", "dir/old.txt")
	f.tick++
	f.merge = f.git("commit-tree", f.git("write-tree"), "-p", "main", "-p", "upstream", "-m", "Merge branch 'upstream'")
	f.git("reset", "-q", "--hard", f.merge)
	f.git("checkout", "-q", "upstream")
	f.commit("upstream: u1", map[string]string{"up.txt": lines("u1")})
	f.git("checkout", "-q", "main")

	rep, code := f.json("replay", "--onto", "upstream")
	c, res := f.folded(rep)
	if code != 3 || res.Outcome != report.Clean || !slices.Equal(shasOf(c.FoldedCommits()), []string{add}) {
		t.Fatalf("exit %d %s: %+v is %s", code, rep.Reason, c, res.Outcome)
	}
	if open := openChecks(res.Checks); len(open) != 1 || open[0].Kind != "merge" || open[0].Path != "dir" {
		t.Errorf("findings %+v", open)
	}
	if got := f.git("ls-tree", "-r", "--name-only", rep.FinalTree); got != "dir/ours.txt\nup.txt" {
		t.Errorf("the final tree has %q", got)
	}
}

// A folded carry goes only when the policy omits everything in it. One that
// stays asks a person about its merge, and also about the part that the policy
// omits.
func TestAFoldFollowsThePolicyOfItsCommits(t *testing.T) {
	t.Parallel()
	const drop, carry = "UPSTREAM: <drop>: ", "UPSTREAM: <carry>: "
	bot := map[int]string{3: "bot 3", 6: "bot 6"}
	for name, c := range map[string]struct {
		subjects [2]string
		merged   map[int]string
		upstream string // Another commit there.
		subject  string // Of the carry, before the merge's name.
		outcome  report.Outcome
		flags    []string // By kind.
		lines    map[int]string
	}{
		"keeps all":  {[2]string{carry + "a", carry + "b"}, bot, "", "UPSTREAM: <carry>: folded into merge ", report.VerificationFailed, []string{"merge"}, bot},
		"omits all":  {[2]string{drop + "a", drop + "b"}, bot, "", "UPSTREAM: <carry>: folded into merge ", report.Ready, nil, map[int]string{3: "main 3", 6: "main 6"}},
		"omits some": {[2]string{drop + "a", carry + "b"}, bot, "", "UPSTREAM: <carry>: folded into merge ", report.VerificationFailed, []string{"policy", "merge"}, bot},
		"omits all but the merge's change": {[2]string{drop + "a", drop + "b"}, map[int]string{3: "bot 3", 6: "both"}, "", "UPSTREAM: <carry>: folded into merge ",
			report.VerificationFailed, []string{"policy", "merge"}, map[int]string{3: "bot 3", 6: "both"}},
		"omits one of upstream's": {[2]string{"UPSTREAM: 12: a", carry + "b"}, bot, "Merge pull request #12 from up/a", "UPSTREAM: <carry>: folded into merge ",
			report.VerificationFailed, []string{"policy", "merge"}, bot},
		// Upstream's pull request 12 lacks the change that won over main's.
		"omits all of upstream's": {[2]string{"UPSTREAM: 12: a", drop + "b"}, bot, "Merge pull request #12 from up/a", "UPSTREAM: <carry>: folded into merge ",
			report.VerificationFailed, nil, map[int]string{3: "main 3", 6: "main 6"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFoldedFork(t, []edit{{carry + "main", map[int]string{3: "main 3"}}, {carry + "main again", map[int]string{6: "main 6"}}},
				[]edit{{c.subjects[0], map[int]string{3: "bot 3"}}, {c.subjects[1], map[int]string{6: "bot 6"}}}, c.merged)
			if c.upstream != "" {
				f.git("checkout", "-q", "-b", "a", "upstream")
				f.commit("a", map[string]string{"new.txt": lines("a")})
				f.git("checkout", "-q", "upstream")
				f.mergeNoFF("a", c.upstream)
				f.git("checkout", "-q", "main")
			}
			rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
			got, res := f.folded(rep)
			if rep.Outcome != c.outcome || !strings.HasPrefix(got.Subject, c.subject) {
				t.Errorf("%s (%s) with %q", rep.Outcome, rep.Reason, got.Subject)
			}
			var flags []string
			notes := 0
			for _, k := range checksNamed(res.Checks, report.CheckFolded) {
				if k.Result == report.Flag {
					flags = append(flags, k.Kind)
				} else if notes++; len(k.Lines) != len(got.Folds) {
					t.Errorf("the note lists %q", k.Lines)
				}
			}
			if !slices.Equal(flags, c.flags) || notes != 1 {
				t.Errorf("flags %q and %d notes, want %q and one: %+v", flags, notes, c.flags, res.Checks)
			}
			if got, want := f.blob(rep.Head, "a.txt"), numbered(9, c.lines); got != want {
				t.Errorf("a.txt\n%swant\n%s", got, want)
			}
		})
	}
}

// The merge took a commit that the policy omits over one that it keeps. The
// fork then has neither, and only a person can say whether it should.
func TestAFoldNamesWhatLostToAnOmittedCommit(t *testing.T) {
	t.Parallel()
	f := newFoldedFork(t, []edit{{"UPSTREAM: <carry>: main", map[int]string{3: "main"}}},
		[]edit{{"UPSTREAM: <drop>: bot", map[int]string{3: "bot"}}, {"UPSTREAM: <carry>: bot too", map[int]string{7: "bot"}}, {"UPSTREAM: <drop>: again", map[int]string{3: "again"}}},
		map[int]string{3: "again", 7: "bot"})
	rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	_, res := f.folded(rep)
	i := slices.IndexFunc(res.Checks, func(c report.Check) bool { return c.Name == report.CheckFolded && c.Kind == "given-up" })
	if rep.Outcome != report.VerificationFailed || i < 0 || !res.Checks[i].Open() || !slices.Equal(res.Checks[i].Paths, []string{"a.txt"}) || len(res.Checks[i].Lines) != 2 {
		t.Fatalf("%s (%s) %+v", rep.Outcome, rep.Reason, res.Checks)
	}
	if got, want := f.blob(rep.Head, "a.txt"), numbered(9, map[int]string{7: "bot"}); got != want {
		t.Errorf("a.txt\n%s", got)
	}
	f.git("branch", "sync1", rep.Head)
	f.landTree("sync1", "Merge pull request #3 from bot/sync1")
	past, _ := f.json("audit", "--sync", rep.SyncMerge)
	_, was := f.folded(past)
	if past.Outcome != report.VerificationFailed || !slices.ContainsFunc(was.Checks, func(c report.Check) bool { return c.Kind == "given-up" && c.Open() }) {
		t.Errorf("audit: %s (%s) %+v", past.Outcome, past.Reason, was.Checks)
	}
}

// Upstream merged the pull request of a commit that had won over an earlier
// carry, but not all of it. Without that commit the earlier carry writes the
// line again that the fork had given up. That is a question besides the one
// about what upstream left out.
func TestAFoldThatGoesNamesTheLinesThatComeBack(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		upstream map[int]string
		renamed  string
		flagged  bool
	}{
		"upstream left that line out": {map[int]string{7: "bot"}, "", true},
		"and renamed the file":        {map[int]string{7: "bot"}, "b.txt", true},
		"upstream has the line":       {map[int]string{3: "main", 7: "bot"}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFoldedFork(t, []edit{{"UPSTREAM: <carry>: main", map[int]string{3: "main"}}},
				[]edit{{"UPSTREAM: 7: bot", map[int]string{3: "bot", 7: "bot"}}}, map[int]string{3: "bot", 7: "bot"})
			f.git("checkout", "-q", "upstream")
			f.commit("bot (#7)", map[string]string{"a.txt": numbered(9, c.upstream)})
			file := "a.txt"
			if c.renamed != "" {
				file = c.renamed
				f.git("mv", "a.txt", file)
				f.commit("upstream: rename", nil)
			}
			f.git("checkout", "-q", "main")
			rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
			var flags []report.Check
			for _, k := range finalCheck(rep, report.CheckForkChange) {
				if k.Kind == "restored" {
					flags = append(flags, k)
				}
			}
			if got, want := f.blob(rep.Head, file), numbered(9, map[int]string{3: "main", 7: "bot"}); got != want {
				t.Errorf("%s\n%swant\n%s", file, got, want)
			}
			if rep.Outcome != report.VerificationFailed || (len(flags) == 1) != c.flagged || rep.OpenChecks() != len(flags)+1 {
				t.Fatalf("%s (%s) %+v", rep.Outcome, rep.Reason, openChecks(rep.FinalChecks))
			}
			if ks := partlyMerged(rep); len(ks) != 1 || !ks[0].Open() || !slices.Equal(ks[0].Lines, []string{"a.txt: +bot"}) {
				t.Errorf("what upstream left out: %+v", ks)
			}
			if c.flagged && (!flags[0].Open() || !slices.Equal(flags[0].Paths, []string{file}) || !slices.Equal(flags[0].Lines, []string{file + ": main"})) {
				t.Errorf("%+v", flags[0])
			}
		})
	}
}

// One commit that the merge settled keeps its name, so the policy of its
// subject holds, and holds again once it has landed.
func TestAFoldOfOneCommitKeepsItsName(t *testing.T) {
	t.Parallel()
	ours := []edit{{"UPSTREAM: <carry>: main", map[int]string{3: "main"}}}
	for name, c := range map[string]struct {
		subject, merged, line string
		tag                   string
		outcome               report.Outcome
	}{
		"carry":              {"UPSTREAM: <carry>: bot", "bot", "bot", "carry", report.VerificationFailed},
		"drop":               {"UPSTREAM: <drop>: bot", "bot", "main", "drop", report.Ready},
		"drop, merge edited": {"UPSTREAM: <drop>: bot", "both", "both", "carry", report.VerificationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFoldedFork(t, ours, []edit{{c.subject, map[int]string{3: "bot"}}}, map[int]string{3: c.merged})
			rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
			got, res := f.folded(rep)
			if named := got.Subject == c.subject; rep.Outcome != c.outcome || got.Tag != c.tag || named != (c.merged == "bot") {
				t.Fatalf("%s (%s) with %q tagged %s: %+v", rep.Outcome, rep.Reason, got.Subject, got.Tag, res.Checks)
			}
			if got, want := f.blob(rep.Head, "a.txt"), numbered(9, map[int]string{3: c.line}); got != want {
				t.Errorf("a.txt\n%swant\n%s", got, want)
			}
			if res.ReplayedSHA == "" {
				return
			}
			msg := f.git("log", "-1", "--format=%an%n%B", res.ReplayedSHA)
			if !strings.HasPrefix(msg, "Dev\n"+got.Subject+"\n") || !strings.HasSuffix(msg, "\nFolded-from-merge: "+f.merge) {
				t.Errorf("message\n%s", msg)
			}
			if c.merged != "bot" && !strings.Contains(msg, "- "+f.theirs[0][:12]+" "+c.subject+" (Dev <dev@example.com>)\n") {
				t.Errorf("the message does not list the commit:\n%s", msg)
			}
		})
	}
}

// A person accepts once what the merge of a folded carry decided. The commit
// that the carry lands as pairs with it in an audit, and is an ordinary carry
// in the next sync, which does not ask again.
func TestAFoldLandsAndPairs(t *testing.T) {
	t.Parallel()
	const carry = "UPSTREAM: <carry>: "
	for name, theirs := range map[string][]edit{
		"one commit":  {{carry + "bot", map[int]string{3: "bot"}}},
		"two commits": {{carry + "bot", map[int]string{3: "bot"}}, {carry + "bot again", map[int]string{6: "again"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFoldedFork(t, []edit{{carry + "main", map[int]string{3: "main"}}, {carry + "main too", map[int]string{6: "main"}}}, theirs, map[int]string{3: "bot", 6: "main"})
			rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
			gone := []string{lost(f.ours[1], "+main")}
			if len(theirs) > 1 {
				gone = slices.Insert(gone, 0, lost(f.theirs[1], "+again"))
			}
			rep = f.acceptMerge(rep, f.merge, gone...)
			_, res := f.folded(rep)
			f.git("branch", "sync1", rep.Head)
			f.landTree("sync1", "Merge pull request #3 from bot/sync1")

			past, _ := f.json("audit", "--sync", rep.SyncMerge)
			_, was := f.folded(past)
			if past.Outcome != report.Ready || was.Landed == nil || was.Landed.SHA != res.ReplayedSHA || !was.Landed.TreeEqual {
				t.Errorf("audit: %s (%s) %+v", past.Outcome, past.Reason, was)
			}

			f.git("checkout", "-q", "upstream")
			f.commit("upstream: u2", map[string]string{"up.txt": lines("u2")})
			f.git("checkout", "-q", "main")
			next, _ := f.json("sync", "--onto", "upstream", "--no-publish")
			i := slices.IndexFunc(next.Plan.Carries, func(c report.Carry) bool { return c.SHA == res.ReplayedSHA })
			if next.Outcome != report.Ready || next.Version != report.Version || i < 0 || next.Plan.Carries[i].Kind != report.KindCommit {
				t.Errorf("next sync: %s (%s), version %d, carries %+v", next.Outcome, next.Reason, next.Version, next.Plan.Carries)
			}
			if got := f.blob(next.Head, "a.txt"); got != f.blob("main", "a.txt") {
				t.Errorf("a.txt\n%s", got)
			}
		})
	}
}

// A decision on a folded carry holds in a fresh clone, which lacks the tree
// that the carry starts from, and when upstream moves on. The PR says what the
// carry stands for and what its merge gave up.
func TestAFoldResumesInAnotherClone(t *testing.T) {
	t.Parallel()
	f := newFoldedFork(t, []edit{{"UPSTREAM: <carry>: main", map[int]string{3: "main"}}, {"UPSTREAM: <carry>: main too", map[int]string{6: "main"}}},
		[]edit{{"UPSTREAM: <carry>: bot", map[int]string{3: "bot"}}, {"UPSTREAM: <drop>: bot too", map[int]string{6: "bot"}}, {"UPSTREAM: <carry>: clean", map[int]string{9: "bot"}}},
		map[int]string{3: "both", 6: "bot", 9: "bot"})
	folds := f.theirs[:2]
	pub := &publishFork{repairFork: &repairFork{repo: f.repo}, remote: t.TempDir()}
	f.git("init", "-q", "--bare", "-b", "main", pub.remote)
	f.git("remote", "add", "origin", pub.remote)
	f.git("push", "-q", "origin", "main", "upstream")

	rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	_, res := f.folded(rep)
	if rep.Outcome != report.VerificationFailed || rep.Publish == nil || rep.Publish.PR == nil {
		t.Fatalf("%s (%s) %+v", rep.Outcome, rep.Reason, res.Checks)
	}
	body := pub.pr(1).Body
	for _, sha := range folds {
		if !strings.Contains(body, sha[:7]) {
			t.Errorf("the PR does not name %s:\n%s", sha[:7], body)
		}
	}
	var ids []string
	for _, k := range checksNamed(res.Checks, report.CheckFolded) {
		if k.Open() {
			ids = append(ids, "--flag", k.ID)
		}
		if k.Kind == "merge" && (len(k.Lines) == 0 || !strings.Contains(body, k.Lines[0])) {
			t.Errorf("the PR lacks the first of the lines %q:\n%s", k.Lines, body)
		}
	}
	if _, code := f.json(append(append([]string{"accept"}, ids...), "--reason", "as merged")...); code != 0 {
		t.Fatalf("accept %q: exit %d", ids, code)
	}
	if _, code := f.json("publish"); code != 0 {
		t.Fatalf("publish: exit %d", code)
	}
	c := &foldedFork{repo: pub.clone(), merge: f.merge}
	got, code := c.json("resume", rep.Publish.PR.URL)
	if code != 0 || got.Outcome != report.Ready {
		t.Fatalf("resume: exit %d, %s (%s)", code, got.Outcome, got.Reason)
	}
	c.folded(got)
	if got, code := c.json("verify"); code != 0 || got.Outcome != report.Ready {
		t.Errorf("verify: exit %d, %s (%s)", code, got.Outcome, got.Reason)
	}
	f.upstreamHas("upstream: u2", map[string]string{"up.txt": lines("u2")})
	f.git("push", "-q", "origin", "upstream")
	c.git("fetch", "-q", "origin")
	if got, code = c.json("resume", rep.Publish.PR.URL, "--onto", "origin/upstream"); code != 0 || got.Outcome != report.Ready || got.Inputs.Onto != f.git("rev-parse", "upstream") {
		t.Fatalf("resume onto %s: exit %d, %s (%s)", got.Inputs.Onto, code, got.Outcome, got.Reason)
	}
	if got, code := c.json("drop", f.merge[:10], "--reason", "not needed"); code != 0 {
		t.Errorf("drop: exit %d (%s)", code, got.Reason)
	} else if s := c.blob(got.Head, "a.txt"); s != numbered(9, map[int]string{3: "main", 6: "main", 9: "bot"}) {
		t.Errorf("a.txt without the carry\n%s", s)
	}
}

// A folded carry can be squashed like any other, and text of the fork that
// looks like a conflict marker counts as that of the commits it stands for.
func TestAFoldCanBeSquashed(t *testing.T) {
	t.Parallel()
	const carry, marker = "UPSTREAM: <carry>: ", "<<<<<<< ours"
	f := newFoldedFork(t, []edit{{carry + "main", map[int]string{3: "main"}}}, []edit{{carry + "bot", map[int]string{3: marker}}}, map[int]string{3: marker})
	rep, _ := f.json("sync", "--onto", "upstream", "--no-publish")
	f.folded(rep)
	rep = f.acceptMerge(rep, f.merge, lost(f.ours[0], "+main"))
	var todo []string
	for i, c := range rep.Plan.Carries {
		op := "pick "
		if i > 0 && c.Kind == report.KindFolded {
			op = "squash "
		}
		todo = append(todo, op+c.SHA)
	}
	got, code := f.arrangeFile(lines(todo...))
	if code != 0 || got.Outcome != report.Ready || got.FinalTree != rep.FinalTree {
		t.Fatalf("arrange: exit %d, %s (%s)", code, got.Outcome, got.Reason)
	}
	if _, res := f.folded(got); res.SquashedInto == "" {
		t.Errorf("not squashed: %+v", res)
	}
}
