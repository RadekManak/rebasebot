package policy

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseAcceptsTheSupportedSettings(t *testing.T) {
	t.Parallel()
	p, err := Parse([]byte("upstream: https://example.com/up.git\nonto: latest-tag:v*\nstrategy: replay\nverify:\n  - make verify\n  - |\n    go build ./...\n    go test ./...\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"make verify", "go build ./...\ngo test ./...\n"}
	if !slices.Equal(p.Verify, want) || p.Upstream != "https://example.com/up.git" || p.Onto != "latest-tag:v*" || p.Strategy != "replay" {
		t.Fatalf("%+v", p)
	}
	// Merge plans no commits one by one, so the drop entries for the
	// commits rebasebot writes are not added, and their subjects are free.
	m, err := Parse([]byte("strategy: merge\nregenerate:\n  run: make update\n  outputs: [vendor/**]\nsubjects:\n  regenerate: 'UPSTREAM: <drop>: regenerate'\n"))
	if err != nil || !m.Merge() || len(m.Classify) != 0 || m.Subjects.Regenerate != "UPSTREAM: <drop>: regenerate" {
		t.Fatalf("strategy: merge: %+v %v", m, err)
	}
	for _, empty := range []string{"", "# only a comment\n", "---\n"} {
		if p, err := Parse([]byte(empty)); err != nil || len(p.Verify) != 0 {
			t.Errorf("%q: %+v %v", empty, p, err)
		}
	}
}

// parseFails checks that Parse refuses each input with an *Error that says
// want.
func parseFails(t *testing.T, cases []struct{ in, want string }) {
	t.Helper()
	for _, c := range cases {
		_, err := Parse([]byte(c.in))
		var pe *Error
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an *Error containing %q", c.in, err, c.want)
		}
	}
}

func TestParseRefusesALargePolicy(t *testing.T) {
	t.Parallel()
	largest := "#" + strings.Repeat("x", maxSize-1)
	if _, err := Parse([]byte(largest)); err != nil {
		t.Errorf("%d bytes: %v", len(largest), err)
	}
	var pe *Error
	if _, err := Parse([]byte(largest + "x")); !errors.As(err, &pe) || !strings.Contains(err.Error(), "is 1048577 bytes; this build reads at most 1048576") {
		t.Errorf("%d bytes: got %v", len(largest)+1, err)
	}
}

// Every input that could drop or change a requirement is refused with
// the line to fix.
func TestParseFailsClosed(t *testing.T) {
	t.Parallel()
	parseFails(t, []struct{ in, want string }{
		{"verify:\n  - make\nverify:\n  - true\n", "line 3: verify is set twice"},
		{"verfy:\n  - make\n", "line 1: unknown setting verfy"},
		{"strategy: other\n", "line 1: strategy \"other\" is not replay or merge"},
		{"classify:\n  - {subject: '^x', as: drop}\nstrategy: merge\n", "line 1: classify does not apply under strategy: merge"},
		{"strategy: merge\nsubjects:\n  recovered: 'carry: {{.Merge.Short}}'\n", "line 3: subjects.recovered does not apply under strategy: merge"},
		{"verify: make test\n", "verify must list at least one"},
		{"verify: []\n", "verify must list at least one"},
		{"verify:\n  - 42\n", "line 2: each verify entry must be a nonempty string"},
		{"verify:\n  - ''\n", "each verify entry must be a nonempty string"},
		{"verify:\n  - [make]\n", "each verify entry must be a nonempty string"},
		{"verify:\n  - &b make\n  - *b\n", "line 3: each verify entry"},
		{"<<: {verify: [make]}\n", "setting names must be plain strings"},
		{"- make\n", "must be a mapping"},
		{"verify:\n  - make\n---\nverify: []\n", "more than one YAML document"},
		{"verify: [make\n", ".rebasebot.yaml"},
		{"upstream: 3\n", "upstream must be a nonempty string"},
	})
}

func TestReferences(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cmd   string
		paths []string
	}{
		{"./check", []string{"check"}},
		{`sh "check file"`, []string{"check file"}},
		{`"./check file" --flag`, []string{"check file"}},
		{`./check\ file`, []string{"check file"}},
		{"sh -e -o pipefail ./check", []string{"check"}},
		{"bash -ec './inner; ./other'", []string{"inner", "other"}},
		{"sh -c -- ./hack/x", []string{"hack/x"}},
		{"sh -c -e ./hack/x", []string{"hack/x"}},
		{"sh -c -o errexit +u ./hack/x ./arg", []string{"hack/x"}},
		{"python3 -B test.py", []string{"test.py"}},
		{"python3 -W error -u test.py", []string{"test.py"}},
		{"python3 -m pytest tests/", nil},
		{"sh < hack/script", []string{"hack/script"}},
		{"sh < first 2>&1 < hack/script > out", []string{"hack/script"}},
		{". ./lib.sh && run", []string{"lib.sh"}},
		{"eval ./hack/x", []string{"hack/x"}},
		{`FLAGS+=-v ./hack/x; export FLAGS+=" $X"`, []string{"hack/x"}},
		{"trap ./hack/x EXIT; true", []string{"hack/x"}},
		{"trap -- 'rm -f out; ./hack/x' EXIT INT; true", []string{"hack/x"}},
		{`trap 'rm -rf "$tmp"' EXIT; trap - INT; trap '' TERM; trap -p; trap; make`, nil},
		{"make verify && hack/verify-gofmt.sh", []string{"hack/verify-gofmt.sh"}},
		{"GOFLAGS=-mod=vendor env -i FOO=1 bash -e ./hack/x.sh arg/y", []string{"hack/x.sh"}},
		{`export FOO="$BAR" && make test`, nil},
		{`f() { local dir="$1" n; declare -r x=1; }; f && make test`, nil},
		{`test "$(cat a)" = fork && test -z "$TOKEN"`, nil},
		{"go build ./... && go test ./pkg/... > out.log 2>&1", nil},
		{"timeout -s KILL 5m ./run.sh", []string{"run.sh"}},
		{"stdbuf -oL ./hack/verify.sh", []string{"hack/verify.sh"}},
		{"nice -n 5 timeout --preserve-status 5m ./hack/verify.sh $ARG", []string{"hack/verify.sh"}},
		{"setsid -w ./hack/verify.sh", []string{"hack/verify.sh"}},
		{"/usr/bin/env FOO=1 /usr/bin/timeout 5m ./hack/verify.sh", []string{"hack/verify.sh"}},
		{"time FOO=1 ./hack/x; BAR+=1 FOO=1 ./hack/y", []string{"hack/x", "hack/y"}},
		{"timeout 5m a+=b/check.sh", []string{"a+=b/check.sh"}},
		{"time ! ./hack/x; time ! time ! FOO=1 ./hack/y", []string{"hack/x", "hack/y"}},
		{"env -i -- FOO=1 BAR=./b ./hack/x.sh A=1", []string{"hack/x.sh"}},
		{"env -- - FOO=1 sh ./hack/x.sh", []string{"hack/x.sh"}},
		{`'dir=1/check'; time "a"=b/check; \time c=d/check; time -p e=f/check`, []string{"dir=1/check", "a=b/check", "c=d/check", "e=f/check"}},
		{"git ls-files | xargs timeout 5m ./hack/x.sh; ls | timeout 5m xargs", []string{"hack/x.sh"}},
		{"sh -c 'exit 0'", nil},
		{"/usr/bin/make verify", nil},
		{"if ./a; then (./b | ./c); fi", []string{"a", "b", "c"}},
		{"echo $(./gen)", []string{"gen"}},
		{"./a/../b.sh; sh ../outside.sh", []string{"a/../b.sh"}},
		{"command -v ./x", nil},
		{`[ -n "$CI" ] || make test`, nil},
		{"if [ -x ./hack/verify.sh ]; then ./hack/verify.sh; fi", []string{"hack/verify.sh"}},
		{`while ! [ "$(./poll)" = done ]; do sleep 1; done`, []string{"poll"}},
		{`sh -c '[ -f go.mod ] && ./check'`, []string{"check"}},
	} {
		paths, err := References(c.cmd)
		if err != nil || !slices.Equal(paths, c.paths) {
			t.Errorf("%q: got %q %v, want %q", c.cmd, paths, err, c.paths)
		}
	}
	for _, c := range []struct{ cmd, why string }{
		{"cd hack && ./verify.sh", "changes directory"},
		{"$ROOT/hack/check.sh", "not a fixed word"},
		{`"$ROOT"/check`, "not a fixed word"},
		{"./hack/verify-*.sh", "not a fixed word"},
		{"sh $SCRIPT", "not a fixed word"},
		{"./hack/[v]erify.sh", "not a fixed word"},
		{"[v]erify", "not a fixed word"},
		{"sh hack/[a-z].sh", "not a fixed word"},
		{"[[ -f go.mod ]] && ./check", "not a fixed word"},
		{"[$X] && ./check", "not a fixed word"},
		{"sh hack/*.sh", "not a fixed word"},
		{"bash --rcfile x ./check", "option --rcfile is not supported"},
		{"cat check | sh", "standard input"},
		{"cat checks | xargs env FOO=1", "standard input"},
		{"xargs timeout 5m < checks", "standard input"},
		{"xargs sh < checks", "standard input"},
		{"xargs python3 -c < code", "-c has no value"},
		{"sh < first <<E\n./x\nE", "standard input"},
		{"sh -c \"$CODE\"", "not a fixed word"},
		{"sh -c -- \"$CODE\"", "not a fixed word"},
		{"sh -c -o $OPT 'echo ok'", "not a fixed word"},
		{"sh +o $OPT ./safe.sh", "not a fixed word"},
		{"python3 -W $OPT safe.py", "not a fixed word"},
		{"nice -n $X ./safe.sh", "not a fixed word"},
		{"timeout -k $X 5m ./safe.sh", "not a fixed word"},
		{"timeout $X ./safe.sh", "not a fixed word"},
		{"sh -c -s ./check", "option -s is not supported"},
		{"sh -c -e", "has no code"},
		{"eval \"$X\"", "not a fixed word"},
		{`trap "$X" EXIT`, "not a fixed word"},
		{"env -C hack ./check", "option -C is not supported"},
		{"node -r ./hook.js app.js", "options are not supported"},
		{"sh -c 'cd x && ./y'", "changes directory"},
		{"command cd sub && ./verify.sh", "changes directory"},
		{"builtin cd sub; ./verify.sh", "changes directory"},
		{"eval cd sub; ./verify.sh", "changes directory"},
		{"PATH=.:$PATH check", "setting PATH"},
		{"PATH=hack verify.sh", "setting PATH"},
		{"env PATH=. check", "setting PATH"},
		{"/usr/bin/env PATH=. check", "setting PATH"},
		{"env -- PATH=. check", "setting PATH"},
		{"time PATH=. check", "setting PATH"},
		{"time ! PATH=. check", "setting PATH"},
		{"FOO+=1 PATH=. check", "setting PATH"},
		{"export PATH=.; check", "setting PATH"},
		{"PATH+=:hack; check", "setting PATH"},
		{"export PATH+=:hack; check", "setting PATH"},
		{`export PATH+=":$PWD/hack"; check`, "setting PATH"},
		{`export PATH="$PWD:$PATH"; check`, "setting PATH"},
		{"f() { local PATH=hack; check; }; f", "setting PATH"},
		{"declare -x PATH=hack; check", "setting PATH"},
		{`typeset ENV="$PWD/x.sh"; sh -c true`, "setting ENV"},
		{`export "$VAR"; check`, "not a fixed variable name"},
		{"BASH_ENV=./hack/x.sh bash -c true", "setting BASH_ENV"},
		{"ENV=./hack/x.sh sh -c true", "setting ENV"},
		{"sh 'unterminated", "cannot parse"},
	} {
		if _, err := References(c.cmd); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%q: got %v, want an error containing %q", c.cmd, err, c.why)
		}
	}
}
