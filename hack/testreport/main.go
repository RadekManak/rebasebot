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

// results is what one package has printed so far.
type results struct {
	output []event
	// hidden is how much of output came before each test's PASS or SKIP
	// line. A panic or a race after that line belongs to the package.
	hidden map[string]int
	passed int
}

// failure is the output of everything that did not pass.
func (p *results) failure() string {
	var b strings.Builder
	for i, e := range p.output {
		if i >= p.hidden[e.Test] && !strings.HasPrefix(e.Output, "=== ") {
			b.WriteString(e.Output)
		}
	}
	return b.String()
}

// reason is the text a skipped test gave.
func (p *results) reason(test string) string {
	var b strings.Builder
	for _, e := range p.output {
		if text := strings.TrimSpace(e.Output); e.Test == test && !strings.HasPrefix(text, "=== ") && !strings.HasPrefix(text, "--- ") {
			b.WriteString(" " + text)
		}
	}
	return b.String()
}

// summarize reports whether every package and every required test passed and
// only tests that optional matches were skipped.
func summarize(in io.Reader, out io.Writer, optional *regexp.Regexp, required []string) bool {
	open := map[string]*results{}
	passed := map[string]bool{}
	var skips, problems []string
	lines := bufio.NewReader(in)
	for {
		line, err := lines.ReadString('\n')
		if line != "" {
			var e event
			if json.Unmarshal([]byte(line), &e) != nil {
				fmt.Fprint(out, line)
				problems = append(problems, "go test printed a line that is not JSON: "+strings.TrimSpace(line))
				continue
			}
			if e.Action == "build-output" {
				fmt.Fprint(out, e.Output)
			}
			if e.Package == "" {
				continue
			}
			p := open[e.Package]
			if p == nil {
				p = &results{hidden: map[string]int{}}
				open[e.Package] = p
			}
			switch {
			case e.Action == "output":
				p.output = append(p.output, e)
				if text := strings.TrimSpace(e.Output); e.Test != "" && (strings.HasPrefix(text, "--- PASS: ") || strings.HasPrefix(text, "--- SKIP: ")) {
					p.hidden[e.Test] = len(p.output)
				}
			case e.Test != "" && e.Action == "pass":
				p.passed++
				passed[e.Test] = true
			case e.Test != "" && e.Action == "skip":
				skips = append(skips, fmt.Sprintf("SKIP %s %s:%s", e.Package, e.Test, p.reason(e.Test)))
				if !optional.MatchString(e.Test) {
					problems = append(problems, e.Test+" was skipped but has to run")
				}
			case e.Test == "" && (e.Action == "pass" || e.Action == "skip"):
				if p.passed > 0 {
					fmt.Fprintf(out, "ok   %s: %d tests and subtests passed in %.1fs\n", e.Package, p.passed, e.Elapsed)
				}
				delete(open, e.Package)
			case e.Test == "" && e.Action == "fail":
				fmt.Fprintf(out, "%sFAIL %s after %.1fs\n", p.failure(), e.Package, e.Elapsed)
				problems = append(problems, e.Package+" failed")
				delete(open, e.Package)
			}
		}
		if err != nil {
			if err != io.EOF {
				problems = append(problems, err.Error())
			}
			break
		}
	}
	for _, name := range slices.Sorted(maps.Keys(open)) {
		fmt.Fprint(out, open[name].failure())
		problems = append(problems, name+" did not finish")
	}
	if len(passed) == 0 {
		problems = append(problems, "no test passed")
	}
	for _, test := range required {
		if !passed[test] {
			problems = append(problems, "required test "+test+" did not pass")
		}
	}
	fmt.Fprintf(out, "%d skipped\n", len(skips))
	for _, s := range skips {
		fmt.Fprintln(out, s)
	}
	for _, p := range problems {
		fmt.Fprintln(out, "PROBLEM", p)
	}
	return len(problems) == 0
}
