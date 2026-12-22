// Command rebasebot-convert turns a configuration of the Python rebasebot
// into the Go CLI's .rebasebot.yaml and sync command, and reports what
// became of every flag. It reads shell, YAML and command lines without
// running any of them.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/convert"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/version"
)

const usage = `rebasebot-convert turns a Python rebasebot configuration into the Go CLI's
.rebasebot.yaml and sync command. For every flag it says whether it was
converted exactly, converted with different behaviour, or not converted and
what to do about it. It never runs what it reads. A value only the job can
compute is reported, not guessed.

Usage
  rebasebot-convert [flags] <file>...
  rebasebot-convert [flags] < file
  rebasebot-convert [flags] rebasebot --source ... --dest ... --rebase ...

A file is a ci-operator config, a GitHub Actions workflow, an OADP
rebase-configs/*.env.sh file, or shell code that calls rebasebot. An OADP
config also reads ../versions/<version>.env, as run-oadp-rebase.sh does.

Examples
  rebasebot-convert ci-operator/config/openshift/foo/openshift-foo-main__periodics.yaml
  rebasebot-convert --policy job.sh > .rebasebot.yaml
  rebasebot-convert --json rebase-configs/*.env.sh | jq '.conversions[].status'
  rebasebot-convert rebasebot --source kubernetes/foo:main --dest openshift/foo:main \
      --rebase my-fork/foo:rebase-main --tag-policy strict
  pbpaste | rebasebot-convert

Exit codes
  0  every setting was converted, some perhaps with different behaviour
  1  an input could not be read or calls no Python rebasebot; the others
     were still converted
  2  converted, but at least one setting needs a person

Flags
`

const (
	exitError  = 1
	exitPerson = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// output is the --json document.
type output struct {
	Version     int                   `json:"version"`
	Conversions []*convert.Conversion `json:"conversions"`
	Errors      []inputError          `json:"errors"`
}

type inputError struct {
	Source convert.Source `json:"source"`
	Error  string         `json:"error"`
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rebasebot-convert", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the conversions as one JSON document")
	policyOnly := fs.Bool("policy", false, "print only the .rebasebot.yaml of a single conversion, and a summary on stderr")
	showVersion := fs.Bool("version", false, "print the release, commit and Go version it was built from")
	fs.Usage = func() {}
	fail := func(err error) int {
		fmt.Fprint(stderr, report.Printable(fmt.Sprintf("rebasebot-convert: %v\n", err)))
		return exitError
	}
	// Python flags given without the word rebasebot are a common slip, and
	// fs.Parse would only call the first one unknown.
	if len(args) > 0 && (strings.HasPrefix(args[0], "--source") || strings.HasPrefix(args[0], "--dest") || strings.HasPrefix(args[0], "--rebase")) {
		return fail(fmt.Errorf("%s is a Python rebasebot flag; put the word rebasebot before the command line, as in rebasebot-convert rebasebot %s ...", args[0], args[0]))
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return 0
		}
		fmt.Fprintln(stderr, "see rebasebot-convert --help")
		return exitError
	}
	if *showVersion {
		fmt.Fprint(stdout, version.Text("rebasebot-convert"))
		return 0
	}
	if *asJSON && *policyOnly {
		return fail(errors.New("--json and --policy exclude each other; the JSON document holds the policy"))
	}
	out := output{Version: 1, Conversions: []*convert.Conversion{}, Errors: []inputError{}}
	add := func(cmds []convert.Command, src convert.Source, err error) {
		if err != nil {
			out.Errors = append(out.Errors, inputError{Source: src, Error: err.Error()})
		}
		for _, cmd := range cmds {
			c, err := convert.Convert(cmd)
			if err != nil {
				out.Errors = append(out.Errors, inputError{Source: cmd.Source, Error: err.Error()})
				continue
			}
			out.Conversions = append(out.Conversions, c)
		}
	}
	switch files := fs.Args(); {
	case len(files) == 0 || len(files) == 1 && files[0] == "-":
		b, err := io.ReadAll(stdin)
		if err != nil {
			return fail(fmt.Errorf("cannot read stdin: %w", err))
		}
		if strings.TrimSpace(string(b)) == "" {
			return fail(errors.New("stdin is empty; name a file, pipe a configuration in, or see --help"))
		}
		cmds, err := convert.Read("stdin", b, nil)
		add(cmds, convert.Source{File: "stdin"}, err)
	case filepath.Base(files[0]) == "rebasebot" && len(files) > 1:
		add(convert.ReadArgs(files), convert.Source{}, nil)
	default:
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				add(nil, convert.Source{File: f}, err)
				continue
			}
			cmds, err := convert.Read(f, b, func(rel string) ([]byte, error) {
				return os.ReadFile(filepath.Join(filepath.Dir(f), rel))
			})
			add(cmds, convert.Source{File: f}, err)
		}
	}
	if err := out.print(stdout, stderr, *asJSON, *policyOnly); err != nil {
		return fail(err)
	}
	return out.exit()
}

func (o output) print(stdout, stderr io.Writer, asJSON, policyOnly bool) error {
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(o)
	}
	for _, e := range o.Errors {
		fmt.Fprint(stderr, report.Printable(fmt.Sprintf("rebasebot-convert: %s: %s\n", e.Source, e.Error)))
	}
	if policyOnly {
		switch n := len(o.Conversions); {
		case n == 0:
			return nil
		case n > 1:
			return fmt.Errorf("--policy prints the policy of one conversion, and the input holds %d", n)
		case o.Conversions[0].Policy == "":
			return fmt.Errorf("%s has no policy: %s", o.Conversions[0].Source, o.Conversions[0].Reason)
		}
		c := o.Conversions[0]
		fmt.Fprint(stdout, c.Policy)
		fmt.Fprintf(stderr, "rebasebot-convert: %d converted exactly, %d with different behaviour, %d not converted; run without --policy for the report\n",
			len(c.Exact), len(c.Different), len(c.NotConverted))
		return nil
	}
	for i, c := range o.Conversions {
		if i > 0 {
			fmt.Fprintf(stdout, "\n%s\n\n", strings.Repeat("=", 72))
		}
		fmt.Fprint(stdout, report.Printable(c.Text()))
	}
	return nil
}

func (o output) exit() int {
	if len(o.Errors) > 0 {
		return exitError
	}
	for _, c := range o.Conversions {
		if c.Status == convert.NeedsPerson {
			return exitPerson
		}
	}
	return 0
}
