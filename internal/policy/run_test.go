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

// runGit runs git in g without the global configuration, which could ignore
// a fixture's files.
func runGit(t *testing.T, g git.Repo, args ...string) string {
	t.Helper()
	out, err := g.RunEnv([]string{"GIT_CONFIG_GLOBAL=" + os.DevNull}, nil,
		append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...))
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T) (g git.Repo, dest, onto string) {
	t.Helper()
	g = git.Repo{Dir: t.TempDir()}
	runGit(t, g, "init", "-q", "-b", "main")
	commit := func(msg, file, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(g.Dir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, g, "add", file)
		runGit(t, g, "commit", "-q", "-m", msg)
		return runGit(t, g, "rev-parse", "HEAD")
	}
	commit("base", "base.txt", "base\n")
	runGit(t, g, "branch", "upstream")
	dest = commit("carry: fork", "fork.txt", "fork\n")
	runGit(t, g, "checkout", "-q", "upstream")
	onto = commit("upstream: change", "up.txt", "up\n")
	runGit(t, g, "update-ref", "refs/tags/v1.0.0", onto)
	runGit(t, g, "checkout", "-q", "main")
	return g, dest, onto
}

func TestRunRejectsInvalidOrMissingInputSHAs(t *testing.T) {
	t.Parallel()
	g, dest, onto := initTestRepo(t)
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

// Which files that .gitignore matches a command's tree has: those its
// outputs name. It mentions the others only when they look meant for the
// repository.
func TestPrepareTakesIgnoredFilesItsOutputsName(t *testing.T) {
	t.Parallel()
	g, dest, _ := initTestRepo(t)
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
	g, dest, _ := initTestRepo(t)
	in := Inputs{Name: "Ann O'Bot", Email: "ann@example.com"}
	step := Step{Command: `touch new && git add new && git commit -qm new && test "$(git log -1 --format='%an <%ae> %cn <%ce>')" = "Ann O'Bot <ann@example.com> Ann O'Bot <ann@example.com>"`}
	res, err := Run(g, dest, []Step{step}, in, time.Minute)
	if err != nil || res[0].Status != Passed {
		t.Errorf("Run: %+v err=%v", res, err)
	}
}
