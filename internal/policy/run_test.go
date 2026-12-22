package policy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

func initTestRepo(t *testing.T) (git.Repo, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	g := git.Repo{Dir: dir}
	runGit := func(args ...string) string {
		t.Helper()
		out, err := g.Out(args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	commit := func(msg, file, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", file)
		runGit("commit", "-q", "-m", msg)
		return runGit("rev-parse", "HEAD")
	}
	base := commit("base", "base.txt", "base\n")
	runGit("branch", "upstream")
	dest := commit("carry: fork", "fork.txt", "fork\n")
	runGit("checkout", "-q", "upstream")
	onto := commit("upstream: change", "up.txt", "up\n")
	runGit("update-ref", "refs/tags/v1.0.0", onto)
	runGit("checkout", "-q", "main")
	return g, base, dest, onto
}

func TestRunPassesPinnedInputsWithoutCopyingRefs(t *testing.T) {
	g, base, dest, onto := initTestRepo(t)
	t.Setenv("REBASEBOT_ONTO", "ambient-onto")
	t.Setenv("REBASEBOT_DEST", "ambient-dest")
	t.Setenv("REBASEBOT_BASE", "ambient-base")
	t.Setenv("GITHUB_TOKEN", "secret-token")

	outFile := filepath.Join(t.TempDir(), "env.txt")
	check := `printf 'ONTO=%s\nDEST=%s\nBASE=%s\nREFS=%s\nTAGS=%s\nTOKEN=%s\n' ` +
		`"$REBASEBOT_ONTO" "$REBASEBOT_DEST" "${REBASEBOT_BASE-UNSET}" ` +
		`"$(git for-each-ref)" "$(git tag -l)" "$GITHUB_TOKEN" > ` + outFile +
		` && git merge-base --is-ancestor "$REBASEBOT_BASE" "$REBASEBOT_ONTO"` +
		` && git log --oneline "$REBASEBOT_BASE..HEAD" >/dev/null`
	results, err := Run(g, dest, []Step{{Command: check}}, Inputs{Onto: onto, Dest: dest, Base: base}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != Passed {
		t.Fatalf("Run: %+v", results)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "ONTO=" + onto + "\nDEST=" + dest + "\nBASE=" + base + "\nREFS=\nTAGS=\nTOKEN=\n"
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	// Omitting Base must leave REBASEBOT_BASE unset, never inheriting the caller's ambient value.
	omitCheck := `test "$REBASEBOT_ONTO" = ` + onto + ` && test "$REBASEBOT_DEST" = ` + dest + ` && test "${REBASEBOT_BASE+set}" != set`
	results, err = Run(g, dest, []Step{{Command: omitCheck}}, Inputs{Onto: onto, Dest: dest}, time.Minute)
	if err != nil || len(results) != 1 || results[0].Status != Passed {
		t.Fatalf("Run without Base: %+v err=%v", results, err)
	}
}

func TestRunRejectsInvalidOrMissingInputSHAs(t *testing.T) {
	t.Parallel()
	g, _, dest, onto := initTestRepo(t)
	marker := filepath.Join(t.TempDir(), "ran")
	step := Step{Command: "touch " + marker}

	for name, in := range map[string]Inputs{
		"ref instead of sha": {Onto: "refs/tags/v1.0.0", Dest: dest},
		"short sha":          {Onto: onto[:12], Dest: dest},
		"missing commit":     {Onto: strings.Repeat("0", 40), Dest: dest},
	} {
		t.Run(name, func(t *testing.T) {
			results, err := Run(g, dest, []Step{step}, in, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Status != Broken {
				t.Fatalf("got %+v, want Broken", results)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("command ran despite invalid input %+v", in)
			}
		})
	}
}

func TestPreparePassesPinnedInputs(t *testing.T) {
	g, base, dest, onto := initTestRepo(t)
	t.Setenv("REBASEBOT_BASE", "ambient-base")

	step := Step{Command: `printf '%s %s %s\n' "$REBASEBOT_ONTO" "$REBASEBOT_DEST" "${REBASEBOT_BASE-UNSET}" > out.txt`}
	res, w, err := Prepare(g, dest, step, nil, Inputs{Onto: onto, Dest: dest, Base: base}, time.Minute)
	if err != nil || res.Status != Passed || w.Tree == "" {
		t.Fatalf("Prepare: res=%+v written=%+v err=%v", res, w, err)
	}
	got, err := g.Out("cat-file", "blob", w.Tree+":out.txt")
	if err != nil {
		t.Fatal(err)
	}
	if want := onto + " " + dest + " " + base; got != want {
		t.Fatalf("out.txt = %q, want %q", got, want)
	}

	res, w, err = Prepare(g, dest, step, nil, Inputs{Onto: onto, Dest: dest}, time.Minute)
	if err != nil || res.Status != Passed || w.Tree == "" {
		t.Fatalf("Prepare without Base: res=%+v written=%+v err=%v", res, w, err)
	}
	got, err = g.Out("cat-file", "blob", w.Tree+":out.txt")
	if err != nil {
		t.Fatal(err)
	}
	if want := onto + " " + dest + " UNSET"; got != want {
		t.Fatalf("out.txt without Base = %q, want %q", got, want)
	}
}

// Which files that .gitignore matches a command's tree has: those its
// outputs name. It mentions the others only when they look meant for the
// repository.
func TestPrepareTakesIgnoredFilesItsOutputsName(t *testing.T) {
	t.Parallel()
	g, _, dest, _ := initTestRepo(t)
	ignore := func(rules string) string {
		return "printf '" + strings.ReplaceAll(rules, "\n", `\n`) + "' > .gitignore; "
	}
	vendored := "mkdir -p vendor/x/bin && touch vendor/x/a.go vendor/x/bin/tool.go"
	for name, c := range map[string]struct {
		run     string
		outputs []string
		// has are the paths the tree gains, besides .gitignore.
		has, ignored, leftOut []string
	}{
		"a file in an ignored directory": {ignore("bin/\n") + vendored, []string{".gitignore", "vendor/**"},
			[]string{"vendor/x/a.go", "vendor/x/bin/tool.go"}, []string{"vendor/x/bin/tool.go"}, nil},
		"a whole ignored directory": {ignore("vendor/\n") + vendored, []string{".gitignore", "vendor/**"},
			[]string{"vendor/x/a.go", "vendor/x/bin/tool.go"}, []string{"vendor/x/a.go", "vendor/x/bin/tool.go"}, nil},
		"one ignored file by name": {ignore("*.sum\n") + "touch go.work.sum 'odd[1].sum'", []string{".gitignore", "go.work.sum"},
			[]string{"go.work.sum"}, []string{"go.work.sum"}, []string{"odd[1].sum"}},
		"wildcards alone name nothing": {ignore("bin/\n*.log\n") + "mkdir bin && touch bin/tool x.log", []string{"**"},
			nil, nil, []string{"x.log"}},
		"build caches are not mentioned": {ignore("bin/\nnode_modules/\n") + "mkdir -p bin node_modules/p && touch bin/tool node_modules/p/i.js", []string{".gitignore"},
			nil, nil, nil},
		"what the command added to Git is": {ignore("bin/\ndist/\n") + "mkdir bin dist && touch bin/tool bin/cache dist/a && git add -f bin/tool && git add -f dist/a && git -c user.name=T -c user.email=t@example.com commit -qm x && git read-tree --empty && git add -f bin/tool", []string{".gitignore"},
			nil, nil, []string{"bin/tool", "dist/a"}},
		"a damaged index hides nothing": {ignore("bin/\n") + vendored + " && echo > .git/index && rm .git/HEAD && echo ref: refs/heads/none > .git/HEAD", []string{".gitignore", "vendor/**"},
			[]string{"vendor/x/a.go", "vendor/x/bin/tool.go"}, []string{"vendor/x/bin/tool.go"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			res, w, err := Prepare(g, dest, Step{Command: c.run}, c.outputs, Inputs{}, time.Minute)
			if err != nil || res.Status != Passed {
				t.Fatalf("Prepare: %+v err=%v", res, err)
			}
			has, err := g.Lines("diff-tree", "-r", "--name-only", "--diff-filter=A", dest, w.Tree)
			if err != nil {
				t.Fatal(err)
			}
			has = slices.DeleteFunc(has, func(p string) bool { return p == ".gitignore" })
			for _, cmp := range []struct {
				what      string
				got, want []string
			}{{"tree gained", has, c.has}, {"Ignored", w.Ignored, c.ignored}, {"LeftOut", w.LeftOut, c.leftOut}} {
				slices.Sort(cmp.got)
				if !slices.Equal(cmp.got, cmp.want) {
					t.Errorf("%s %q, want %q", cmp.what, cmp.got, cmp.want)
				}
			}
		})
	}
}

// A command can commit in its checkout, with the identity it is given.
func TestCommandsCommitWithTheGivenIdentity(t *testing.T) {
	t.Parallel()
	g, _, dest, _ := initTestRepo(t)
	in := Inputs{Name: "Ann O'Bot", Email: "ann@example.com"}
	step := Step{Command: `touch new && git add new && git commit -qm new && test "$(git log -1 --format='%an <%ae> %cn <%ce>')" = "Ann O'Bot <ann@example.com> Ann O'Bot <ann@example.com>"`}
	res, err := Run(g, dest, []Step{step}, in, time.Minute)
	if err != nil || res[0].Status != Passed {
		t.Errorf("Run: %+v err=%v", res, err)
	}
}
