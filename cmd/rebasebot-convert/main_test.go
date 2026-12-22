package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

func call(stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = run(args, strings.NewReader(stdin), &out, &errs)
	return code, out.String(), errs.String()
}

const (
	full   = "rebasebot --source up/app:main --dest openshift/app:main --rebase bot/app:r --github-user-token /t\n"
	person = "rebasebot --source up/app:main --dest openshift/app:main --rebase bot/app:r --github-user-token /t --exclude-commits abc\n"
)

func TestExitCodes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good, needs, none := file("good.sh", full), file("person.sh", person), file("none.sh", "make\n")
	skip := file("skip.env.sh", "SKIP_REPO=true\nSOURCE_UPSTREAM_REPO=a/b:c\nDESTINATION_DOWNSTREAM_REPO=d/b:c\nREBASE_REPO=e/b:c\n")
	for _, tc := range []struct {
		name, stdin    string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"converted", full, nil, 0, "upstream: https://github.com/up/app", ""},
		{"dash", full, []string{"-"}, 0, "rebasebot sync --to rebase/r", ""},
		{"arguments", "", strings.Fields(full), 0, "onto: main", ""},
		{"needs a person", person, nil, 2, "--exclude-commits", ""},
		{"file", "", []string{good}, 0, "good.sh", ""},
		{"skipped", "", []string{skip}, 0, "skip.env.sh", ""},
		{"a bad file beside a good one", "", []string{good, none}, 1, "good.sh", "none.sh: it calls no rebasebot"},
		{"a missing file", "", []string{filepath.Join(dir, "nope"), needs}, 1, "person.sh", "no such file"},
		{"empty stdin", " \n", nil, 1, "", "stdin is empty"},
		{"a flag without the program", "", strings.Fields(full)[1:], 1, "", "put the word rebasebot before the command line"},
		{"unknown flag", "", []string{"--yaml"}, 1, "", "yaml"},
		{"both outputs", full, []string{"--json", "--policy"}, 1, "", "exclude each other"},
		{"policy of several", "", []string{"--policy", good, needs}, 1, "", "the input holds 2"},
		{"policy of a skipped config", "", []string{"--policy", skip}, 1, "", "SKIP_REPO"},
		{"help", "", []string{"--help"}, 0, "Exit codes", ""},
	} {
		code, stdout, stderr := call(tc.stdin, tc.args...)
		if code != tc.code || !strings.Contains(stdout, tc.stdout) || !strings.Contains(stderr, tc.stderr) || tc.stderr == "" && stderr != "" || tc.stdout == "" && stdout != "" {
			t.Errorf("%s: exit %d, want %d\nstdout: %s\nstderr: %s", tc.name, code, tc.code, stdout, stderr)
		}
	}
}

func TestPolicyOnly(t *testing.T) {
	t.Parallel()
	code, stdout, stderr := call(person, "--policy")
	if _, err := policy.Parse([]byte(stdout)); err != nil || code != exitPerson || !strings.Contains(stderr, "1 not converted") {
		t.Errorf("exit %d, %v\n%s\n%s", code, err, stdout, stderr)
	}
}

func TestJSON(t *testing.T) {
	t.Parallel()
	code, stdout, stderr := call(person+"rebasebot --source x\n", "--json")
	var doc struct {
		Version     int
		Conversions []struct {
			Status       string
			Policy       string
			Sync         string
			NotConverted []struct{ Setting, Why, Do string } `json:"not_converted"`
		}
		Errors []struct {
			Source struct {
				File string
				Line int
			}
			Error string
		}
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if code != exitError || stderr != "" || doc.Version != 1 || len(doc.Conversions) != 1 || len(doc.Errors) != 1 || doc.Errors[0].Source.Line != 2 {
		t.Fatalf("exit %d, stderr %q\n%s", code, stderr, stdout)
	}
	c := doc.Conversions[0]
	if c.Status != "needs-person" || len(c.NotConverted) != 1 || c.NotConverted[0].Setting != "--exclude-commits" || c.NotConverted[0].Do == "" || c.Policy == "" || c.Sync == "" {
		t.Errorf("%+v", c)
	}
	if _, stdout, _ := call("make\n", "--json"); !strings.Contains(stdout, `"conversions": []`) {
		t.Errorf("no conversions are not an empty list:\n%s", stdout)
	}
}

func TestVersion(t *testing.T) {
	if code, out, _ := call("", "--version"); code != 0 || !strings.HasPrefix(out, "rebasebot-convert ") {
		t.Errorf("--version = %d:\n%s", code, out)
	}
}
