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
	optional := flag.String("optional", "", "regular expression for package:test names that may be skipped")
	require := flag.String("require", "", "comma-separated package:test names that must pass")
	flag.Parse()
	usage := func() {
		fmt.Fprintln(os.Stderr, "usage: go test -json ... | testreport [-optional <regexp>] [-require <package>:<test>,...]")
		os.Exit(2)
	}
	may, err := regexp.Compile("^(" + *optional + ")$")
	if err != nil || flag.NArg() > 0 {
		usage()
	}
	required := strings.FieldsFunc(*require, func(r rune) bool { return r == ',' })
	for _, id := range required {
		if !validTestID(id) {
			usage()
		}
	}
	if !summarize(os.Stdin, os.Stdout, may, required) {
		os.Exit(1)
	}
}

func testID(pkg, test string) string {
	return pkg + ":" + test
}

func validTestID(id string) bool {
	pkg, test, ok := strings.Cut(id, ":")
	return ok && pkg != "" && test != ""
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
	writeErr        error
	optional        *regexp.Regexp
	open            map[string]*results
	passed          map[string]bool
	skips, problems []string
}

func (r *run) printf(format string, args ...any) {
	if r.writeErr == nil {
		_, r.writeErr = fmt.Fprintf(r.out, format, args...)
	}
}

func (r *run) record(e event) {
	if e.Action == "build-output" {
		r.printf("%s", e.Output)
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
		r.passed[testID(e.Package, e.Test)] = true
	case e.Action == "skip":
		id := testID(e.Package, e.Test)
		r.skips = append(r.skips, fmt.Sprintf("SKIP %s:%s", id, p.reason(e.Test)))
		if !r.optional.MatchString(id) {
			r.problems = append(r.problems, id+" was skipped but has to run")
		}
	}
}

func (r *run) finishPackage(e event, p *results) {
	switch e.Action {
	case "pass", "skip":
		if p.passed > 0 {
			r.printf("ok   %s: %d passed in %.1fs\n", e.Package, p.passed, e.Elapsed)
		}
	case "fail":
		r.printf("%sFAIL %s after %.1fs\n", p.failureOutput(), e.Package, e.Elapsed)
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
				r.printf("%s", line)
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
		r.printf("%s", r.open[name].failureOutput())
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
	r.printf("%d skipped\n", len(r.skips))
	for _, s := range r.skips {
		r.printf("%s\n", s)
	}
	for _, p := range r.problems {
		r.printf("PROBLEM %s\n", p)
	}
	return len(r.problems) == 0 && r.writeErr == nil
}
