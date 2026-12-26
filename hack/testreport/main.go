// Command testreport reads the output of go test -json, prints what failed
// and what was skipped, and fails when a check that should have run did not.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
)

func main() {
	optional := flag.String("optional", "", "regular expression for the full names of tests that may be skipped")
	require := flag.String("require", "", "comma-separated tests that must pass")
	flag.Parse()
	may, err := regexp.Compile("^(" + *optional + ")$")
	if err != nil || flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: go test -json ... | testreport [-optional <regexp>] [-require <test>,...]")
		os.Exit(2)
	}
	required := strings.FieldsFunc(*require, func(r rune) bool { return r == ',' })
	if !summarize(os.Stdin, os.Stdout, may, required) {
		os.Exit(1)
	}
}

type event struct {
	Action, Package, Test, Output string
	Elapsed                       float64
}

type results struct {
	output []event
	// hidden is how much of output came before each test's PASS or SKIP
	// line. A panic or a race after that line belongs to the package.
	hidden map[string]int
	passed int
}

func (p *results) failureOutput() string {
	var b strings.Builder
	for i, e := range p.output {
		if i >= p.hidden[e.Test] && !strings.HasPrefix(e.Output, "=== ") {
			b.WriteString(e.Output)
		}
	}
	return b.String()
}

func (p *results) reason(test string) string {
	var b strings.Builder
	for _, e := range p.output {
		if text := strings.TrimSpace(e.Output); e.Test == test && !strings.HasPrefix(text, "=== ") && !strings.HasPrefix(text, "--- ") {
			b.WriteString(" " + text)
		}
	}
	return b.String()
}

func (p *results) log(e event) {
	p.output = append(p.output, e)
	text := strings.TrimSpace(e.Output)
	if e.Test != "" && (strings.HasPrefix(text, "--- PASS: ") || strings.HasPrefix(text, "--- SKIP: ")) {
		p.hidden[e.Test] = len(p.output)
	}
}

type run struct {
	out             io.Writer
	optional        *regexp.Regexp
	open            map[string]*results
	passed          map[string]bool
	skips, problems []string
}

func (r *run) record(e event) {
	if e.Action == "build-output" {
		fmt.Fprint(r.out, e.Output)
	}
	if e.Package == "" {
		return
	}
	p := r.open[e.Package]
	if p == nil {
		p = &results{hidden: map[string]int{}}
		r.open[e.Package] = p
	}
	switch {
	case e.Action == "output":
		p.log(e)
	case e.Test == "":
		r.finishPackage(e, p)
	case e.Action == "pass":
		p.passed++
		r.passed[e.Test] = true
	case e.Action == "skip":
		r.skips = append(r.skips, fmt.Sprintf("SKIP %s %s:%s", e.Package, e.Test, p.reason(e.Test)))
		if !r.optional.MatchString(e.Test) {
			r.problems = append(r.problems, e.Test+" was skipped but has to run")
		}
	}
}

func (r *run) finishPackage(e event, p *results) {
	switch e.Action {
	case "pass", "skip":
		if p.passed > 0 {
			fmt.Fprintf(r.out, "ok   %s: %d passed in %.1fs\n", e.Package, p.passed, e.Elapsed)
		}
	case "fail":
		fmt.Fprintf(r.out, "%sFAIL %s after %.1fs\n", p.failureOutput(), e.Package, e.Elapsed)
		r.problems = append(r.problems, e.Package+" failed")
	default:
		return
	}
	delete(r.open, e.Package)
}

func summarize(in io.Reader, out io.Writer, optional *regexp.Regexp, required []string) bool {
	r := run{out: out, optional: optional, open: map[string]*results{}, passed: map[string]bool{}}
	lines := bufio.NewReader(in)
	for {
		line, err := lines.ReadString('\n')
		if line != "" {
			var e event
			if json.Unmarshal([]byte(line), &e) != nil {
				fmt.Fprint(out, line)
				r.problems = append(r.problems, "go test printed a line that is not JSON: "+strings.TrimSpace(line))
			} else {
				r.record(e)
			}
		}
		if err != nil {
			if err != io.EOF {
				r.problems = append(r.problems, err.Error())
			}
			break
		}
	}
	for _, name := range slices.Sorted(maps.Keys(r.open)) {
		fmt.Fprint(out, r.open[name].failureOutput())
		r.problems = append(r.problems, name+" did not finish")
	}
	if len(r.passed) == 0 {
		r.problems = append(r.problems, "no test passed")
	}
	for _, test := range required {
		if !r.passed[test] {
			r.problems = append(r.problems, "required test "+test+" did not pass")
		}
	}
	fmt.Fprintf(out, "%d skipped\n", len(r.skips))
	for _, s := range r.skips {
		fmt.Fprintln(out, s)
	}
	for _, p := range r.problems {
		fmt.Fprintln(out, "PROBLEM", p)
	}
	return len(r.problems) == 0
}
