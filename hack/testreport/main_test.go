package main

import (
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSummarize(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		body     string
		extra    map[string]string
		args     []string
		optional string
		required []string
		ok       bool
		want     []string
		not      []string
	}{
		"pass": {
			body:     `func TestA(t *testing.T) { t.Log("chatter") }`,
			required: []string{"example:TestA"},
			ok:       true,
			want:     []string{"ok   example: 1 passed", "0 skipped"},
			not:      []string{"chatter"},
		},
		"failure": {
			body: `func TestA(t *testing.T) { t.Log("chatter") }
			func TestB(t *testing.T) { t.Run("sub", func(t *testing.T) { t.Error("the cause") }) }`,
			want: []string{"the cause", "--- FAIL: TestB/sub", "PROBLEM example failed"},
			not:  []string{"chatter"},
		},
		"optional skip": {
			body: `func TestA(t *testing.T) {}
			func TestB(t *testing.T) { t.Skip("set A_REPO") }`,
			optional: "example:TestB",
			ok:       true,
			want:     []string{"1 skipped", "SKIP example:TestB: a_test.go:7: set A_REPO"},
		},
		"skip that is not optional": {
			body:     `func TestCrash(t *testing.T) { t.Run("drop", func(t *testing.T) { t.Skip("only all") }) }`,
			optional: "example:TestCras|example:TestCrash/dro",
			required: []string{"example:TestCrash"},
			want:     []string{"SKIP example:TestCrash/drop", "PROBLEM example:TestCrash/drop was skipped but has to run"},
		},
		"wrong-package same-name required": {
			body: `func TestOther(t *testing.T) {}`,
			extra: map[string]string{
				"other/b_test.go": "package other\nimport \"testing\"\nfunc TestA(t *testing.T) {}\n",
			},
			required: []string{"example:TestA"},
			want:     []string{"ok   example/other: 1 passed", "PROBLEM required test example:TestA did not pass"},
		},
		"wrong-package same-name optional skip": {
			body: `func TestA(t *testing.T) {}
			func TestB(t *testing.T) { t.Skip("wrong pkg") }`,
			extra: map[string]string{
				"other/b_test.go": "package other\nimport \"testing\"\nfunc TestB(t *testing.T) { t.Skip(\"allowed pkg\") }\n",
			},
			optional: "example/other:TestB",
			required: []string{"example:TestA"},
			want:     []string{"2 skipped", "SKIP example:TestB:", "SKIP example/other:TestB:", "PROBLEM example:TestB was skipped but has to run"},
			not:      []string{"PROBLEM example/other:TestB"},
		},
		"unknown crash skip": {
			body: `func TestCrashRecovery(t *testing.T) {
				t.Run("first sync", func(t *testing.T) {})
				t.Run("publish", func(t *testing.T) { t.Skip("only all") })
				t.Run("unknown case", func(t *testing.T) { t.Skip("only all") })
			}`,
			optional: "example:TestCrashRecovery/publish",
			required: []string{"example:TestCrashRecovery", "example:TestCrashRecovery/first_sync"},
			want: []string{
				"2 skipped",
				"SKIP example:TestCrashRecovery/publish:",
				"SKIP example:TestCrashRecovery/unknown_case:",
				"PROBLEM example:TestCrashRecovery/unknown_case was skipped but has to run",
			},
			not: []string{"PROBLEM example:TestCrashRecovery/publish"},
		},
		"allowed extended crash skip": {
			body: `func TestCrashRecovery(t *testing.T) {
				t.Run("first sync", func(t *testing.T) {})
				t.Run("publish", func(t *testing.T) { t.Skip("only all") })
			}`,
			optional: "example:TestCrashRecovery/publish",
			required: []string{"example:TestCrashRecovery", "example:TestCrashRecovery/first_sync"},
			ok:       true,
			want:     []string{"1 skipped", "SKIP example:TestCrashRecovery/publish:"},
		},
		"unqualified required does not match": {
			body:     `func TestA(t *testing.T) {}`,
			required: []string{"TestA"},
			want:     []string{"PROBLEM required test TestA did not pass"},
		},
		"pattern that matches nothing": {
			body:     `func TestA(t *testing.T) {}`,
			args:     []string{"-run=^TestGone$"},
			required: []string{"example:TestGone"},
			want:     []string{"PROBLEM no test passed", "PROBLEM required test example:TestGone did not pass"},
		},
		"one required test gone": {
			body:     `func TestA(t *testing.T) {}`,
			required: []string{"example:TestA", "example:TestGone"},
			want:     []string{"PROBLEM required test example:TestGone did not pass"},
		},
		"build failure": {
			body: `func TestA(t *testing.T) { undefined() }`,
			want: []string{"undefined: undefined", "PROBLEM example failed"},
		},
		"panic": {
			body: `func TestA(t *testing.T) { panic("the cause") }`,
			want: []string{"panic: the cause", "PROBLEM example failed"},
		},
		"exit after the tests": {
			body: `func TestA(t *testing.T) {}
			func TestMain(m *testing.M) { m.Run(); println("the cause"); os.Exit(3) }`,
			want: []string{"the cause", "PROBLEM example failed"},
		},
		"timeout": {
			body: `func TestA(t *testing.T) { time.Sleep(time.Minute) }`,
			args: []string{"-timeout=100ms"},
			want: []string{"panic: test timed out", "PROBLEM example failed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			files := map[string]string{
				"go.mod":    "module example\n",
				"a_test.go": "package a\nimport (\"os\"; \"testing\"; \"time\")\nvar _, _ = os.Exit, time.Sleep\n\n\n" + c.body + "\n",
			}
			maps.Copy(files, c.extra)
			for file, text := range files {
				full := filepath.Join(dir, file)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", append(append([]string{"test", "-json", "-vet=off"}, c.args...), "./...")...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off")
			events, _ := cmd.Output()
			report := check(t, string(events), c.optional, c.required, c.ok, c.want...)
			for _, bad := range c.not {
				if strings.Contains(report, bad) {
					t.Errorf("the report unexpectedly contains %q", bad)
				}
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

func check(t *testing.T, events, optional string, required []string, ok bool, want ...string) string {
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
	return out.String()
}

// Exercise the shell's real skip and coverage rules with an incomplete test stream.
func TestCheckProfiles(t *testing.T) {
	dir := t.TempDir()
	script, err := os.ReadFile("../check.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "hack"), 0o755); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "testreport")
	if out, err := exec.Command("go", "build", "-o", report, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for name, body := range map[string]string{
		"hack/check.sh": string(script),
		"python3":       "#!/bin/sh\nexit 0\n",
		"gofmt":         "#!/bin/sh\nexit 0\n",
		"go": `#!/bin/sh
case "$1" in
vet) exit 0 ;;
build) cp ./testreport "$3" ;;
test) cat ;;
*) exit 1 ;;
esac
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const engine = "github.com/openshift-eng/rebasebot/internal/engine"
	for _, profile := range []string{"full", "deep"} {
		cmd := exec.Command("./hack/check.sh", profile)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader(`{"Action":"skip","Package":"` + engine + `","Test":"TestCrashRecovery/publish"}
{"Action":"skip","Package":"` + engine + `","Test":"TestCrashRecovery/unknown"}
{"Action":"pass","Package":"` + engine + `"}
`)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("%s passed without required cases", profile)
		}
		for _, test := range []string{"TestCrashRecovery/unknown was skipped", "TestCrashRecovery/first_sync did not pass", "TestGeneratedHistories/seeds/60 did not pass", "TestPublishing/seeds/10 did not pass", "TestGeneratedVendoredMerges/23 did not pass"} {
			if !strings.Contains(string(out), engine+":"+test) {
				t.Errorf("%s failed to report %s: %.400s", profile, test, out)
			}
		}
		if strings.Contains(string(out), engine+":TestCrashRecovery/publish was skipped") != (profile == "deep") {
			t.Errorf("%s applied the wrong rule to publish", profile)
		}
	}
}

func TestReportWriteFailure(t *testing.T) {
	const events = `{"Action":"pass","Package":"example","Test":"TestA"}
{"Action":"pass","Package":"example"}
`
	reader, writer := io.Pipe()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if summarize(strings.NewReader(events), writer, nil, nil) {
		t.Fatal("reported success after a broken pipe")
	}
}
