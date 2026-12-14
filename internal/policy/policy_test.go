package policy

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseAcceptsTheSupportedSettings(t *testing.T) {
	p, err := Parse([]byte("upstream: https://example.com/up.git\nonto: latest-tag:v*\nstrategy: replay\nverify:\n  - make verify\n  - |\n    go build ./...\n    go test ./...\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"make verify", "go build ./...\ngo test ./...\n"}
	if !slices.Equal(p.Verify, want) || p.Upstream != "https://example.com/up.git" || p.Onto != "latest-tag:v*" || p.Strategy != "replay" {
		t.Fatalf("%+v", p)
	}
	for _, empty := range []string{"", "# only a comment\n", "---\n"} {
		if p, err := Parse([]byte(empty)); err != nil || len(p.Verify) != 0 {
			t.Errorf("%q: %+v %v", empty, p, err)
		}
	}
}

// Every input that could drop or change a requirement is refused with
// the line to fix.
func TestParseFailsClosed(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"verify:\n  - make\nverify:\n  - true\n", "line 3: verify is set twice"},
		{"verfy:\n  - make\n", "line 1: unknown setting verfy"},
		{"rules:\n  - {paths: [a], as: owned}\n", "line 1: rules is not supported"},
		{"extends: git:x@main:y.yaml\n", "extends is not supported"},
		{"strategy: merge\n", "strategy \"merge\" is not supported"},
		{"verify: make test\n", "verify must list at least one"},
		{"verify: []\n", "verify must list at least one"},
		{"verify:\n  - 42\n", "line 2: each verify entry must be a nonempty string"},
		{"verify:\n  - ''\n", "each verify entry must be a nonempty string"},
		{"verify:\n  - [make]\n", "each verify entry must be a nonempty string"},
		{"base: &b make\nverify:\n  - *b\n", "unknown setting base"},
		{"verify:\n  - &b make\n  - *b\n", "line 3: each verify entry"},
		{"<<: {verify: [make]}\n", "setting names must be plain strings"},
		{"- make\n", "must be a mapping"},
		{"verify:\n  - make\n---\nverify: []\n", "more than one YAML document"},
		{"verify: [make\n", ".rebasebot.yaml"},
		{"upstream: 3\n", "upstream must be a nonempty string"},
	} {
		_, err := Parse([]byte(c.in))
		var pe *Error
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an *Error containing %q", c.in, err, c.want)
		}
	}
}

func TestReferences(t *testing.T) {
	for _, c := range []struct {
		cmd              string
		paths, ambiguous []string
	}{
		{"./check", []string{"check"}, nil},
		{"python3 -B test.py", []string{"test.py"}, nil},
		{"make verify && hack/verify-gofmt.sh", []string{"hack/verify-gofmt.sh"}, nil},
		{"GOFLAGS=-mod=vendor env -i FOO=1 bash -e ./hack/x.sh arg/y", []string{"hack/x.sh"}, nil},
		{`test "$(cat a)" = fork && test -z "$TOKEN"`, nil, nil},
		{"go build ./... && go test ./pkg/...", nil, nil},
		{"timeout 5m ./run.sh", []string{"run.sh"}, nil},
		{"sh -c 'exit 0'", nil, nil},
		{"python3 -m pytest tests/", nil, nil},
		{"/usr/bin/make verify", nil, nil},
		{"if ./a; then (./b | ./c); fi", []string{"a", "b", "c"}, nil},
		{"cd hack && ./verify.sh", nil, []string{"./verify.sh"}},
		{"$ROOT/hack/check.sh", nil, []string{"$ROOT/hack/check.sh"}},
		{"./hack/verify-*.sh", nil, []string{"./hack/verify-*.sh"}},
		{"make > out/log.txt", nil, nil},
		{"./a/../b.sh ../outside.sh", []string{"b.sh"}, nil},
	} {
		paths, ambiguous := References(c.cmd)
		if !slices.Equal(paths, c.paths) || !slices.Equal(ambiguous, c.ambiguous) {
			t.Errorf("%q: got %q %q, want %q %q", c.cmd, paths, ambiguous, c.paths, c.ambiguous)
		}
	}
}
