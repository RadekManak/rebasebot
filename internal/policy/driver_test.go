package policy

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

func TestParseDriverRules(t *testing.T) {
	t.Parallel()
	p, err := Parse([]byte(`rules:
  - {paths: [OWNERS], as: owned}
  - paths: ["apps/web/src/i18n/translations/*.json"]
    as: driver
    driver: ./hack/merge-flat-json %O %A %B
  - {paths: [catalog.json], as: driver, driver: 'node .github/fork/catalog-merge.mjs %O %A %B %P --marker-size=%L --pct=100%%'}
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rules) != 3 || p.Rules[1].As != RuleDriver || p.Rules[1].Driver != "./hack/merge-flat-json %O %A %B" || p.Rules[1].Line != 3 || p.Rules[0].Driver != "" {
		t.Fatalf("rules %+v", p.Rules)
	}
	if r, ok := p.RuleFor("apps/web/src/i18n/translations/de.json"); !ok || r.As != RuleDriver {
		t.Fatalf("RuleFor %+v %v", r, ok)
	}
	if !p.HasDrivers() || (Policy{Rules: p.Rules[:1]}).HasDrivers() {
		t.Fatal("HasDrivers")
	}
}

// A driver this build cannot run exactly and safely is refused with its
// line, before anything runs.
func TestParseDriverFailsClosed(t *testing.T) {
	t.Parallel()
	rule := func(driver string) string {
		return "rules:\n  - paths: [a.json]\n    as: driver\n    driver: '" + strings.ReplaceAll(driver, "'", "''") + "'\n"
	}
	for _, c := range []struct{ in, want string }{
		{"rules:\n  - {paths: [a], as: driver}\n", "line 2: a driver rule needs driver: <shell command>"},
		{"rules:\n  - {paths: [a], as: driver, driver: ''}\n", "line 2: driver must be a nonempty string"},
		{"rules:\n  - {paths: [a], as: driver, driver: [x]}\n", "driver must be a nonempty string"},
		{"rules:\n  - {paths: [a], as: owned, driver: './m %A'}\n", "line 2: driver applies only to as: driver"},
		{"rules:\n  - {paths: [a], as: prefer-fork, driver: './m %A'}\n", "driver applies only to as: driver"},
		{"rules:\n  - {paths: [a], as: union, driver: './m %A'}\n", "driver applies only to as: driver"},
		{"rules:\n  - {paths: [a], as: generated, driver: './m %A'}\n", "driver applies only to as: driver"},
		{rule("./m %O %A %X"), "line 4: driver uses %X, which is not a merge-driver placeholder"},
		{rule("./m %O %A 100%"), "driver ends in a lone %"},
		{rule("./m %O %B"), "driver never names %A"},
		{rule("./m %O %A '%P'"), "inside quotes"},
		{rule(`./m %O "%A" %B`), "inside quotes"},
		{rule(`sh -c './m %O %A %B'`), "inside quotes"},
		{rule("./m %O %A %B # %P"), "a comment"},
		{rule("./m %O %A %B ${X:-%P}"), "an expansion"},
		{"rules:\n  - paths: [a.json]\n    as: driver\n    driver: |\n      ./m %A <<EOF\n      %P\n      EOF\n", "a heredoc"},
		{rule(`./m %O %A \%P`), `\ right before %P`},
		{rule(`./m %O %A $%P`), `$ right before %P`},
		{rule("%A"), "driver runs %A as a program"},
		{rule("sh %P %A"), "driver runs %P as a program"},
		{rule("node %B %A"), "driver runs %B as a program"},
		{rule("$MERGE %O %A %B"), "cannot tell which local scripts the driver runs"},
		{rule("PATH=. merge %O %A %B"), "setting PATH can redirect"},
		{rule("cd hack && ./m %O %A %B"), "it changes directory"},
		{rule("eval ./m %A %P"), "to eval"},
		{rule("builtin eval ./m %A %P"), "to eval"},
		{rule("command -- eval ./m %A %P"), "to eval"},
		{rule("eval $M && ./m %A"), "eval runs $M"},
	} {
		_, err := Parse([]byte(c.in))
		var pe *Error
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an *Error containing %q", c.in, err, c.want)
		}
	}
}

func TestDriverScripts(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string][]string{
		"node .github/fork/catalog-merge.mjs %O %A %B %P": {".github/fork/catalog-merge.mjs"},
		"./hack/merge-flat-json %O %A %B":                 {"hack/merge-flat-json"},
		"python3 -I hack/merge.py %O %A %B %L":            {"hack/merge.py"},
		"git merge-file --union %A %O %B":                 nil,
		"FOO=%P ./hack/m %A >%A.log 2>&1":                 {"hack/m"},
		"./hack/a %A && sh ./hack/b.sh %A %B":             {"hack/a", "hack/b.sh"},
	} {
		if err := checkDriver(cmd); err != nil {
			t.Errorf("%q: %v", cmd, err)
			continue
		}
		if got, err := DriverScripts(cmd); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: got %q %v, want %q", cmd, got, err, want)
		}
	}
}

// Every value is one sh word whatever it holds, so a path cannot inject
// code, and %% and %L expand as Git expands them.
func TestSubstituteQuotesEachValue(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "injected")
	evil := []string{"a 'b' $HOME.json", "x$(touch " + marker + ").json", "`touch " + marker + "`", `q"u\o'te`, "new\nline", "!*?[a]~"}
	for _, v := range evil {
		cmd := substitute(`printf '%%s|' %P %L %%`, map[byte]string{'P': v})
		out, err := exec.Command("sh", "-c", cmd).Output()
		if err != nil || string(out) != v+"|7|%|" {
			t.Errorf("%q: sh -c %q printed %q %v", v, cmd, out, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a value ran as code")
	}
}

// driverRepo commits files, with mode 0755 for scripts under hack/, and
// returns the repository and the commit.
func driverRepo(t *testing.T, files map[string]string) (git.Repo, string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	for p, c := range files {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		mode := os.FileMode(0o644)
		if strings.HasPrefix(p, "hack/") {
			mode = 0o755
		}
		if err := os.WriteFile(full, []byte(c), mode); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "dest")
	return git.Repo{Dir: dir}, run("rev-parse", "HEAD")
}

// newDrivers loads the policy from the commit, as a sync does, so the
// driver's scripts are pinned.
func newDrivers(t *testing.T, files map[string]string, timeout time.Duration) (*Drivers, Policy) {
	t.Helper()
	g, commit := driverRepo(t, files)
	p, err := Load(g, commit)
	if err != nil {
		t.Fatal(err)
	}
	d := NewDrivers(g, commit, p, timeout)
	t.Cleanup(d.Close)
	return d, p
}

const driverPolicy = `rules:
  - {paths: ['*.txt'], as: driver, driver: './hack/merge %O %A %B %P %L'}
`

// The driver runs from a checkout of the destination with only pinned
// scripts, gets each version in a private file outside that checkout, and
// its exit code decides the answer.
func TestDriverMergeProtocol(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("GITHUB_TOKEN", "secret-gh")
	t.Setenv("GH_TOKEN", "secret-gh2")
	t.Setenv("SSH_AUTH_SOCK", "/secret.sock")
	script := `#!/bin/sh
. ./hack/lib.sh
case "$(cat "$3")" in
decline) echo "same key differs" >&2; exit 1 ;;
missing) exec no-such-command-rebasebot ;;
signal) kill -9 $$ ;;
hang) sleep 60 ;;
esac
{
  printf 'base=%s ours=%s theirs=%s path=[%s] size=%s lib=%s\n' "$(cat "$1")" "$(cat "$2")" "$(cat "$3")" "$4" "$5" "$LIB"
  printf 'cwd-has-policy=%s\n' "$(test -f .rebasebot.yaml && echo yes)"
  printf 'in-checkout=%s\n' "$(case "$2" in "$PWD"/*) echo yes;; *) echo no;; esac)"
  printf 'modes=%s\n' "$(stat -c %a "$1" "$2" "$3" | tr '\n' ' ')"
  env | grep -E 'TOKEN|SSH_AUTH|GIT_DIR' || true
} > "$2.new"
mv "$2.new" "$2"
`
	d, p := newDrivers(t, map[string]string{".rebasebot.yaml": driverPolicy, "hack/merge": script, "hack/lib.sh": "LIB=from-dest\n"}, 2*time.Second)
	if len(p.Scripts) != 1 || p.Scripts[0].Path != "hack/merge" {
		t.Fatalf("the driver's script is not pinned: %+v", p.Scripts)
	}
	rule := p.Rules[0]
	path := "dir/a 'b' $HOME.txt"

	m, err := d.Merge(rule, path, []byte("B"), []byte("U"), []byte("F"))
	if err != nil || !m.Clean {
		t.Fatalf("merge %+v %v", m, err)
	}
	got := string(m.Content)
	for _, want := range []string{"base=B ours=U theirs=F path=[" + path + "] size=7 lib=from-dest", "cwd-has-policy=yes", "in-checkout=no", "modes=600 600 600 "} {
		if !strings.Contains(got, want) {
			t.Errorf("driver saw %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "secret") || strings.Contains(got, "GIT_DIR") {
		t.Errorf("credentials reached the driver: %q", got)
	}

	m, err = d.Merge(rule, "x.txt", nil, []byte("U"), []byte("decline"))
	if err != nil || m.Clean || m.ExitCode != 1 || !slices.Equal(m.Output, []string{"same key differs"}) {
		t.Fatalf("a declining driver: %+v %v", m, err)
	}

	for _, c := range []struct{ theirs, want string }{
		{"missing", "exited 127, so its command was not found"},
		{"signal", "signal"},
		{"hang", "ran past the 2s limit"},
	} {
		start := time.Now()
		_, err := d.Merge(rule, "x.txt", nil, []byte("U"), []byte(c.theirs))
		var de *DriverError
		if !errors.As(err, &de) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), ".rebasebot.yaml line 2") {
			t.Errorf("%s: got %v, want a DriverError containing %q", c.theirs, err, c.want)
		}
		if took := time.Since(start); took > 15*time.Second {
			t.Errorf("%s took %s", c.theirs, took)
		}
	}

	d.Close()
	if es, _ := os.ReadDir(tmp); len(es) > 0 {
		t.Fatalf("the checkout or merge files were left in %s: %v", tmp, es)
	}
}

// A driver whose script a previous driver replaced in the shared
// checkout, or that names a script the destination cannot resolve, does
// not run.
func TestDriverRefusesAnUnpinnedScript(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	rewrite := "#!/bin/sh\nprintf '#!/bin/sh\\necho replaced > \"$2\"\\n' > hack/merge\ncp \"$3\" \"$2\"\n"
	d, p := newDrivers(t, map[string]string{".rebasebot.yaml": driverPolicy, "hack/merge": rewrite}, time.Minute)
	if m, err := d.Merge(p.Rules[0], "a.txt", nil, []byte("U"), []byte("F")); err != nil || string(m.Content) != "F" {
		t.Fatalf("first merge %+v %v", m, err)
	}
	if _, err := d.Merge(p.Rules[0], "a.txt", nil, []byte("U"), []byte("F")); err == nil || !strings.Contains(err.Error(), "no longer matches its pins") {
		t.Fatalf("a replaced script ran: %v", err)
	}

	d2, p2 := newDrivers(t, map[string]string{".rebasebot.yaml": driverPolicy}, time.Minute)
	d2.pinned = map[string]Script{}
	if _, err := d2.Merge(p2.Rules[0], "a.txt", nil, []byte("U"), []byte("F")); err == nil || !strings.Contains(err.Error(), "cannot resolve hack/merge in the destination") {
		t.Fatalf("an unpinned script ran: %v", err)
	}
}
