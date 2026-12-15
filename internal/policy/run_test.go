package policy

import (
	"os"
	"path/filepath"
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
	res, tree, err := Prepare(g, dest, step, Inputs{Onto: onto, Dest: dest, Base: base}, time.Minute)
	if err != nil || res.Status != Passed || tree == "" {
		t.Fatalf("Prepare: res=%+v tree=%q err=%v", res, tree, err)
	}
	got, err := g.Out("cat-file", "blob", tree+":out.txt")
	if err != nil {
		t.Fatal(err)
	}
	if want := onto + " " + dest + " " + base; got != want {
		t.Fatalf("out.txt = %q, want %q", got, want)
	}

	res, tree, err = Prepare(g, dest, step, Inputs{Onto: onto, Dest: dest}, time.Minute)
	if err != nil || res.Status != Passed || tree == "" {
		t.Fatalf("Prepare without Base: res=%+v tree=%q err=%v", res, tree, err)
	}
	got, err = g.Out("cat-file", "blob", tree+":out.txt")
	if err != nil {
		t.Fatal(err)
	}
	if want := onto + " " + dest + " UNSET"; got != want {
		t.Fatalf("out.txt without Base = %q, want %q", got, want)
	}
}
