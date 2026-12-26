package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Each case is a package that the real go test runs.
func TestSummarize(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		body     string
		args     []string
		optional string
		required []string
		ok       bool
		want     []string
		not      string
	}{
		"pass": {body: `func TestA(t *testing.T) { t.Log("chatter") }`, required: []string{"TestA"}, ok: true,
			want: []string{"ok   example: 1 tests", "0 skipped"}, not: "chatter"},
		"failure": {body: `func TestA(t *testing.T) { t.Log("chatter") }
			func TestB(t *testing.T) { t.Run("sub", func(t *testing.T) { t.Error("the cause") }) }`,
			want: []string{"the cause", "--- FAIL: TestB/sub", "PROBLEM example failed"}, not: "chatter"},
		"optional skip": {body: `func TestA(t *testing.T) {}
			func TestB(t *testing.T) { t.Skip("set A_REPO") }`, optional: "TestB", ok: true,
			want: []string{"1 skipped", "SKIP example TestB: a_test.go:7: set A_REPO"}},
		"skip that is not optional": {body: `func TestCrash(t *testing.T) { t.Run("drop", func(t *testing.T) { t.Skip("only all") }) }`,
			optional: "TestCras|TestCrash/dro", required: []string{"TestCrash"},
			want: []string{"SKIP example TestCrash/drop", "PROBLEM TestCrash/drop was skipped but has to run"}},
		"pattern that matches nothing": {body: `func TestA(t *testing.T) {}`, args: []string{"-run=^TestGone$"}, required: []string{"TestGone"},
			want: []string{"PROBLEM no test passed", "PROBLEM required test TestGone did not pass"}},
		"one required test gone": {body: `func TestA(t *testing.T) {}`, required: []string{"TestA", "TestGone"},
			want: []string{"PROBLEM required test TestGone did not pass"}},
		"build failure": {body: `func TestA(t *testing.T) { undefined() }`,
			want: []string{"undefined: undefined", "PROBLEM example failed"}},
		"panic": {body: `func TestA(t *testing.T) { panic("the cause") }`,
			want: []string{"panic: the cause", "PROBLEM example failed"}},
		"exit after the tests": {body: `func TestA(t *testing.T) {}
			func TestMain(m *testing.M) { m.Run(); println("the cause"); os.Exit(3) }`,
			want: []string{"the cause", "PROBLEM example failed"}},
		"timeout": {body: `func TestA(t *testing.T) { time.Sleep(time.Minute) }`, args: []string{"-timeout=100ms"},
			want: []string{"panic: test timed out", "PROBLEM example failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for file, text := range map[string]string{
				"go.mod":    "module example\n",
				"a_test.go": "package a\nimport (\"os\"; \"testing\"; \"time\")\nvar _, _ = os.Exit, time.Sleep\n\n\n" + c.body + "\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", append([]string{"test", "-json", "-vet=off"}, c.args...)...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off")
			events, _ := cmd.Output()
			check(t, string(events), c.optional, c.required, c.ok, c.want...)
			if c.not != "" && strings.Contains(string(events), c.not) && strings.Contains(report(string(events)), c.not) {
				t.Errorf("the report repeats %q of a test that passed", c.not)
			}
		})
	}
}

func TestSummarizeRefusesOutputThatStops(t *testing.T) {
	t.Parallel()
	const begun = `{"Action":"pass","Package":"p","Test":"TestA"}` + "\n"
	check(t, "", "", nil, false, "PROBLEM no test passed")
	check(t, begun+`{"Action":"output","Package":"p","Test":"TestB","Output":"half\n"}`+"\n", "", nil, false, "half", "PROBLEM p did not finish")
	check(t, begun+"go: broken\n"+`{"Action":"pass","Package":"p"}`+"\n", "", nil, false, "PROBLEM go test printed a line that is not JSON: go: broken")
}

func report(events string) string {
	var out strings.Builder
	summarize(strings.NewReader(events), &out, regexp.MustCompile("^()$"), nil)
	return out.String()
}

func check(t *testing.T, events, optional string, required []string, ok bool, want ...string) {
	t.Helper()
	var out strings.Builder
	if got := summarize(strings.NewReader(events), &out, regexp.MustCompile("^("+optional+")$"), required); got != ok {
		t.Errorf("passed %v, want %v", got, ok)
	}
	for _, w := range want {
		if !strings.Contains(out.String(), w) {
			t.Errorf("the report lacks %q", w)
		}
	}
	if t.Failed() {
		t.Logf("report:\n%s", out.String())
	}
}
