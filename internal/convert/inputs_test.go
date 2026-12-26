package convert

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// words renders a command's arguments, one per element.
func words(c Command) []string {
	var out []string
	for _, w := range c.Args {
		out = append(out, w.String())
	}
	return out
}

func TestConcurrentShellQuotes(t *testing.T) {
	for _, name := range []string{"upstream", "downstream"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := "rebasebot --source $'" + name + "\\x2fmain'"
			cmds, err := Read("job", []byte(src), nil)
			if err != nil || len(cmds) != 1 {
				t.Fatalf("read %q: %d commands, %v", src, len(cmds), err)
			}
			if got := words(cmds[0]); !slices.Equal(got, []string{"--source", name + "/main"}) {
				t.Errorf("read %q as %q", src, got)
			}
		})
	}
}

func TestShellArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{"continuation and quotes", "rebasebot --a 'x y' \\\n  --b \"z\"", []string{"--a", "x y", "--b", "z"}},
		{"variable in the block", "V=1\nexport W=\"$V.2\"\nrebasebot --a ${W}", []string{"--a", "1.2"}},
		{"unset variable", "rebasebot --a \"$X\" --b ${Y}z", []string{"--a", "$X", "--b", "${Y}z"}},
		{"default and required", "rebasebot ${A:-d} ${B:?missing}", []string{"${A:-d}", "$B"}},
		{"default on a known variable", "A=x\nB=\nrebasebot ${A:-$C} ${B:-d} ${A:+--y}", []string{"x", "d", "--y"}},
		{"computed from unknown variables", "A=x\nrebasebot ${T#v} \"r:${T%-*}\" ${F:+--force} ${#T} ${T:0:40} ${T/a/b} ${A#$T} ${T^^}",
			[]string{"${T#v}", "r:${T%-*}", "${F:+--force}", "${#T}", "${T:0:40}", "${T/a/b}", "${A#$T}", "${T^^}"}},
		{"split variable", "A='--x 1 --y 2'\nrebasebot $A \"$A\"", []string{"--x", "1", "--y", "2", "--x 1 --y 2"}},
		{"array", "args=(--a 1)\nargs+=(--b '2 3')\nrebasebot \"${args[@]}\"", []string{"--a", "1", "--b", "2 3"}},
		{"array element", "a=(--source x --dest d)\na[1]=y\na[4]=--dry-run\na[-1]+=x\nrebasebot \"${a[@]}\"", []string{"--source", "y", "--dest", "d", "--dry-runx"}},
		{"array element at a known index", "I=1\na=(--source x)\na[I]=y\na[$I+1]=--dry-run\nrebasebot \"${a[@]}\"", []string{"--source", "y", "--dry-run"}},
		{"array built by index", "a[0]=--source\na[1]=x\nb=([0]=--dest [1]=d)\nrebasebot \"${a[@]}\" \"${b[@]}\"", []string{"--source", "x", "--dest", "d"}},
		{"array element at an unknown index", "a=(--source x)\na[$I]=y\nrebasebot --dest d \"${a[@]}\"", []string{"--dest", "d", "${a[@]}"}},
		{"array element after unknown words", "a=(\"$@\")\na[1]=y\nrebasebot --dest d \"${a[@]}\"", []string{"--dest", "d", "${a[@]}"}},
		{"array element in place of unknown words", "a=(\"$@\")\na[0]=y\nrebasebot --dest d \"${a[@]}\"", []string{"--dest", "d", "${a[@]}"}},
		{"array element set again under a condition", "a=(--a --b --c)\nif $X; then a[1]=--d; a[2]+=c; a[0]=--a; fi\nrebasebot \"${a[@]}\"", []string{"--a", "${a[1]}", "${a[2]}"}},
		{"array element set twice under a condition", "a=(--a)\nif $X; then a[1]=--b; a[1]=--c; fi\nrebasebot \"${a[@]}\"", []string{"--a", "--c"}},
		{"array element added after one that may be missing", "a=(--a)\nif $X; then a+=(--b); fi\na[2]=--c\nrebasebot \"${a[@]}\"", []string{"--a", "--b", "--c"}},
		{"array element that others may move", "a=(--a)\nif $X; then a+=(--b); fi\na+=(--c)\na[1]=--d\nrebasebot \"${a[@]}\"", []string{"${a[@]}"}},
		{"array with names for indexes", "declare -A a\na[\"x\"]=y\nrebasebot --dest d \"${a[@]}\"", []string{"--dest", "d", "${a[@]}"}},
		{"prefix removal", "T=refs/tags/v1\nrebasebot ${T#refs/tags/}", []string{"v1"}},
		{"image", "podman run --rm -v x:/y quay.io/org/rebasebot:latest --a b", []string{"--a", "b"}},
		{"docker with a tag and environment", "docker run -e A=b rebasebot --a", []string{"--a"}},
		{"path", "/usr/local/bin/rebasebot --a", []string{"--a"}},
		{"env", "env X=1 rebasebot --a", []string{"--a"}},
		{"pipeline", "set +e\nrebasebot --a 2>&1 | tee log", []string{"--a"}},
		{"condition", "if ! rebasebot --a; then exit 1; fi", []string{"--a"}},
		{"function", "go() { rebasebot --a; }\ngo", []string{"--a"}},
		{"function called after an assignment", "S=old\ngo() { rebasebot --source \"$S\"; }\nS=new\ngo \"$@\"", []string{"--source", "new"}},
		{"function with arguments", "go() { rebasebot --source \"$1\" --dest ${2:-d} \"${@:3}\"; }\ngo a '' --dry-run", []string{"--source", "a", "--dest", "d", "--dry-run"}},
		{"function that shifts", "go() { local s=$1; shift; rebasebot --source $s \"$@\"; }\ngo a --dry-run", []string{"--source", "a", "--dry-run"}},
		{"function with the script's arguments", "go() { rebasebot --source \"$1\" --dest \"$2\" \"$@\"; }\ngo a \"$@\"", []string{"--source", "a", "--dest", "$2", "a", "$@"}},
		{"function with a local variable", "S=a\nf() { local S=b; }\nf\nrebasebot --source $S", []string{"--source", "a"}},
		{"function that sets a variable", "f() { S=b; }\nS=a\nf\nrebasebot --source $S", []string{"--source", "b"}},
		{"function called with a variable", "S=a\ngo() { rebasebot --source $S; }\nS=b go", []string{"--source", "b"}},
		{"function called under a condition", "go() { S=b; rebasebot --source $S; }\nif $X; then go; fi", []string{"--source", "b"}},
		{"function called by another", "go() { rebasebot --source $1; }\nmain() { go \"$S\"; }\nS=a\nmain", []string{"--source", "a"}},
		{"function called again when it fails", "go() { rebasebot --source a; }\ngo || go", []string{"--source", "a"}},
		{"function called by a trap", "go() { rebasebot --source $S $1; }\ntrap go EXIT\nS=a", []string{"--source", "a", "$1"}},
		{"function that runs its arguments", "run() { echo \"+ $*\"; \"$@\"; }\nrun rebasebot --source a", []string{"--source", "a"}},
		{"function named rebasebot", "rebasebot() { podman run img/rebasebot \"$@\"; }\nrebasebot --source a", []string{"--source", "a"}},
		{"function that runs its arguments twice", "run() { \"$@\"; }\nrun rebasebot --source a || run rebasebot --source a", []string{"--source", "a"}},
		{"function that calls itself", "go() { rebasebot --source a; go; }\ngo", []string{"--source", "a"}},
		{"the script's arguments", "rebasebot --source a \"$@\"", []string{"--source", "a", "$@"}},
		{"set --", "set -- --source a\nrebasebot \"$@\"", []string{"--source", "a"}},
		{"nested shell with arguments", "sh -c 'rebasebot --source $1 $2' sh a", []string{"--source", "a"}},
		{"array set again under a condition", "A=(--a 1)\nif $X; then A=(--b); fi\nrebasebot \"${A[@]}\"", []string{"${A[@]}", "--b"}},
		{"array set on both sides of a condition", "if $X; then A=(--a); A=(--b); else A=(--c); fi\nrebasebot \"${A[@]}\"", []string{"${A[@]}", "--c"}},
		{"empty array", "A=()\nrebasebot --a \"${A[@]}\"", []string{"--a"}},
		{"empty array filled under a condition", "A=()\nif $X; then A=(--b); fi\nrebasebot \"${A[@]}\"", []string{"--b"}},
		{"unset array", "A=(--a)\nunset A\nrebasebot --b \"${A[@]}\"\n", []string{"--b"}},
		{"unset and filled", "A=(--a)\nunset -v A\nA+=(--b)\nrebasebot \"${A[@]}\"", []string{"--b"}},
		{"unset variable with a default", "export V=a\nunset V\nrebasebot --a ${V:-b}", []string{"--a", "b"}},
		{"unset under a condition", "A=(--a)\nV=1\nif $X; then unset A V; fi\nrebasebot \"${A[@]}\" --b $V", []string{"${A[@]}", "--b", "$V"}},
		{"unset element", "A=(--a --b)\nunset 'A[0]'\nrebasebot \"${A[@]}\"", []string{"${A[@]}"}},
		{"unset function", "S=a\nunset -f S\nrebasebot --a $S", []string{"--a", "a"}},
		{"arithmetic", "N=2\nrebasebot --a $((N+1))", []string{"--a", "3"}},
		{"unknown arithmetic", "M=$(date +%u)\nrebasebot --a $((M+1)) --b $((U+1))", []string{"--a", "$((M+1))", "--b", "$((U+1))"}},
		{"image after its name", "podman run --name rebasebot -e A=b quay.io/org/rebasebot:latest --source b", []string{"--source", "b"}},
		{"module", "python3 -m rebasebot --source b", []string{"--source", "b"}},
		{"unknown wrapper", "uv run rebasebot --source b", []string{"--source", "b"}},
		{"nested shell", "A=x\nbash -c \"rebasebot --source $A $B\"", []string{"--source", "x", "$B"}},
		{"nested shell with its own variables", "export A=x\nsh -euc 'V=y; rebasebot --source $A --dest $V'", []string{"--source", "x", "--dest", "y"}},
		{"shell in a container", "podman run img bash -c 'rebasebot --source b'", []string{"--source", "b"}},
		{"eval", "CMD='rebasebot --source b'\neval \"$CMD\"", []string{"--source", "b"}},
		{"cleared variable", "A=1\nA=\nrebasebot --a $A --b", []string{"--a", "--b"}},
	} {
		cmds, err := Read("job", []byte(tc.src), nil)
		if err != nil || len(cmds) != 1 {
			t.Errorf("%s: %d commands, %v", tc.name, len(cmds), err)
			continue
		}
		if got := words(cmds[0]); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// Each call with other arguments is a command of its own, and a function
	// that sets a variable under a condition leaves it unknown. A local
	// variable has no value at first. What one function that nobody calls sets
	// says nothing about another. What a shell of its own sets ends with it. A
	// function declared again under a condition leaves the first one possible.
	for src, want := range map[string][]string{
		"S=a\nf() { local S; rebasebot --source ${S:-b}; }\nf\nrebasebot --dest $S":           {"--source b", "--dest a"},
		"S=a\nf() { if false; then local S; fi; rebasebot --source ${S:-b}; }\nf":             {"--source ${S:-b}"},
		"A=(--a)\nf() { local -a A; A+=(--b); local A; rebasebot \"${A[@]}\"; }\nf":           {"--b"},
		"S=a\nf() { local S=\"$S\"; rebasebot --source $S; }\nf":                              {"--source a"},
		"S=a\nf() { declare -g S=b; declare -p S; }\nf\nrebasebot --source $S":                {"--source b"},
		"clean() { S=b; }\nf() { rebasebot --source $S; }\nS=a\ntrap clean EXIT\n\"$ACTION\"": {"--source a"},
		"go() { rebasebot --source $1; }\ngo a\ngo b":                                         {"--source a", "--source b"},
		"if $X; then go() { rebasebot --a; }; else go() { rebasebot --b; }; fi\ngo":           {"--a", "--b"},
		"S=a\nf() { S=b; }\n$X && f\nrebasebot --source $S":                                   {"--source $S"},
		"A=(--a)\nf() { A+=(--b); }\n$X && f\nrebasebot \"${A[@]}\"":                          {"--a --b"},
		"S=a\nf() { if $X; then return; fi; S=b; }\nf\nrebasebot --source $S":                 {"--source $S"},
		"S=a\nf() { S=b; return 0; }\nf\nrebasebot --source $S":                               {"--source b"},
		"S=a\nf() { if $X; then local S; fi; S=b; }\nf\nrebasebot --source $S":                {"--source $S"},
		"f() { rebasebot --a; }\ng() { f() { rebasebot --b; }; }\nif $X; then g; fi\nf":       {"--a", "--b"},
		"S=a\nf() { S=b; }\nif $X; then f() { :; }; fi\nf\nrebasebot --source $S":             {"--source $S"},
		"f() { rebasebot --a; }\n(f() { :; }; f)\ntrap f EXIT":                                {"--a"},
		"S=a\nf() { S=b; }\n(f; rebasebot --dest $S)\nrebasebot --source $S":                  {"--dest b", "--source a"},
		"S=a\nf() { S=b; }\nf | cat\nf &\nrebasebot --source $S":                              {"--source a"},
		"S=a\nbash -c 'S=b; rebasebot --dest $S'\nrebasebot --source $S":                      {"--dest b", "--source a"},
		"S=a\neval 'S=b; rebasebot --dest $S'\nrebasebot --source $S":                         {"--dest b", "--source b"},
	} {
		cmds, err := Read("job", []byte(src), nil)
		var got []string
		for _, c := range cmds {
			got = append(got, strings.Join(words(c), " "))
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s\n%q, %v, want %q", src, got, err, want)
		}
		if last := cmds[len(cmds)-1].Args; strings.Contains(src, "$X && f") && strings.Contains(src, "A+=") && last[len(last)-1].Cond != "$X" {
			t.Errorf("%s\nthe flag has the condition %q", src, last[len(last)-1].Cond)
		}
	}
	// The error says that there is no call, or where rebasebot is named.
	for name, tc := range map[string]struct{ src, want string }{
		"no call":               {"echo rebasebot --a\npip install rebasebot", "names rebasebot on line 1"},
		"install by URL":        {"pipx install git+https://github.com/openshift-eng/rebasebot", "names rebasebot on line 1"},
		"no arguments":          {"make\nrebasebot", "names rebasebot on line 2"},
		"only printed":          {"echo rebasebot --source b", "names rebasebot on line 1"},
		"other program":         {"rebasebot-notify-slack --on error", "names rebasebot on line 1"},
		"nested syntax error":   {"bash -c \"rebasebot --source 'x\"", "names rebasebot on line 1"},
		"step without a call":   {"tests:\n- as: x\n  commands: |\n    make\n    ./rebasebot.sh\n", "names rebasebot on line 5"},
		"only in a comment":     {"# rebasebot runs elsewhere\nmake", "calls no rebasebot"},
		"syntax error":          {"rebasebot --a 'x", "cannot parse"},
		"empty YAML":            {"jobs: {}\n", "calls no rebasebot"},
		"no shell at all":       {"tests:\n- as: x\n", "calls no rebasebot"},
		"something else at all": {"make\n", "calls no rebasebot"},
	} {
		if cmds, err := Read("job", []byte(tc.src), nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %d commands, %v, want %q", name, len(cmds), err, tc.want)
		}
	}
}

func TestShellNeverRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := "V=$(touch " + dir + "/ran)\ntouch " + dir + "/ran\nrebasebot --a \"$V\" \"$(touch " + dir + "/ran)\" <(touch " + dir + "/ran) $((1+1)) *"
	cmds, err := Read("job", []byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := cmds[0].Args[1]; w.Why() == "" {
		t.Errorf("a command substitution gave %+v", w)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Errorf("the code ran: %v %v", entries, err)
	}
}

func TestCIOperator(t *testing.T) {
	t.Parallel()
	const src = `tests:
- as: sync
  steps:
    env:
      BRANCH: release-1
    test:
    - as: run
      env:
      - name: APP
        default: "7"
      - name: TEAM
      commands: |
        # A comment.
        rebasebot --a $BRANCH --b $APP --c $TEAM
- as: other
  commands: make test
- as: second
  commands: rebasebot --a $BRANCH
`
	cmds, err := Read("stdin", []byte(src), nil)
	if err != nil || len(cmds) != 2 {
		t.Fatalf("%d commands, %v", len(cmds), err)
	}
	if got := words(cmds[0]); !slices.Equal(got, []string{"--a", "release-1", "--b", "7", "--c", "$TEAM"}) {
		t.Errorf("arguments %q", got)
	}
	if cmds[0].Source != (Source{File: "stdin", Job: "sync/run", Line: 14}) {
		t.Errorf("source %+v", cmds[0].Source)
	}
	if why := cmds[0].Args[5].Why(); !strings.Contains(why, "declares TEAM without a value") {
		t.Errorf("why %q", why)
	}
	if got := words(cmds[1]); cmds[1].Source.Job != "second" || cmds[1].Source.Line != 18 || !slices.Equal(got, []string{"--a", "$BRANCH"}) {
		t.Errorf("second %+v %q", cmds[1].Source, got)
	}

	// One block that does not parse leaves the other readable.
	cmds, err = Read("x.yaml", []byte("tests:\n- as: a\n  commands: rebasebot 'x\n- as: b\n  commands: rebasebot --a\n"), nil)
	if len(cmds) != 1 || err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Errorf("%d commands, %v", len(cmds), err)
	}
	if _, err := Read("x.yaml", []byte("a: [\n"), nil); err == nil || !strings.Contains(err.Error(), "cannot parse the YAML") {
		t.Errorf("bad YAML: %v", err)
	}
}

func TestWorkflow(t *testing.T) {
	t.Parallel()
	const src = `env: {UP: org/app, REF: "${{ inputs.ref }}"}
jobs:
  sync:
    env: {DEST: o/app}
    steps:
      - name: Sync it
        env:
          UP: org/other
        run: rebasebot --source $UP:$REF --dest $DEST:${{ github.ref_name }}
`
	cmds, err := Read(".github/workflows/x.yml", []byte(src), nil)
	if err != nil || len(cmds) != 1 {
		t.Fatalf("%d commands, %v", len(cmds), err)
	}
	c := cmds[0]
	if got := words(c); !slices.Equal(got, []string{"--source", "org/other:$REF", "--dest", "o/app:${{ github.ref_name }}"}) || c.Source.Job != "sync/Sync it" || c.Source.Line != 9 {
		t.Errorf("%q %+v", got, c.Source)
	}
	if why := c.Args[1].Why(); why != "GitHub Actions sets REF from ${{ inputs.ref }}" {
		t.Errorf("why %q", why)
	}
	if why := c.Args[3].Why(); why != "GitHub Actions fills in ${{ github.ref_name }}" {
		t.Errorf("why %q", why)
	}
}

func TestOADPWithoutVersions(t *testing.T) {
	t.Parallel()
	const src = `TAG="${APP_TAG:?Missing APP_TAG}"
SOURCE_UPSTREAM_REPO="https://github.com/up/app:$TAG"
DESTINATION_DOWNSTREAM_REPO="o/app:oadp-1.9"
REBASE_REPO="b/app:r"
`
	c := convertFile(t, "app_oadp-1.9.env.sh", src, nil)
	if g, it := where(t, c, "--source"); g != "not" || !strings.Contains(it.Why, "APP_TAG") {
		t.Errorf("%s %+v", g, it)
	}
	if g, it := where(t, c, "--conflict-policy"); g != "different" || it.Value != "strict" {
		t.Errorf("the runner's own flags are missing: %s %+v", g, it)
	}
}
