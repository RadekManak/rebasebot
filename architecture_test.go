package rebasebot_test

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/openshift-eng/rebasebot/"

// forbidden lists the project packages that a package, and any below it, may
// not depend on, directly or through others.
var forbidden = map[string][]string{
	"internal":        {"cmd"},
	"internal/git":    {"cmd", "hack", "internal"},
	"internal/replay": {"internal/engine", "internal/forge"},
	"internal/verify": {"internal/engine", "internal/plan", "internal/replay"},
}

// Build constraints can hide an import, so each system has its own graph.
func TestArchitecture(t *testing.T) {
	doc, err := os.ReadFile("ARCHITECTURE.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, system := range []string{"linux", "darwin", "windows"} {
		cmd := exec.Command("go", "list", "-f", `{{if or .GoFiles .CgoFiles}}{{.ImportPath}} {{join .Deps " "}}{{end}}`, "./...")
		cmd.Env = append(os.Environ(), "GOOS="+system)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: go list: %v", system, err)
		}
		deps := map[string][]string{}
		for line := range strings.Lines(string(out)) {
			var own []string
			for _, p := range strings.Fields(line) {
				if p, ok := strings.CutPrefix(p, module); ok {
					own = append(own, p)
				}
			}
			deps[own[0]] = own[1:]
		}
		for _, v := range violations(deps, string(doc)) {
			t.Errorf("%s: %s", system, v)
		}
	}
}

func under(pkg, parent string) bool { return pkg == parent || strings.HasPrefix(pkg, parent+"/") }

var mapped = regexp.MustCompile("(?m)^\\| `([^`]+)` \\| *[^| ]")

// violations compares the packages and their indirect dependencies with the
// table in doc and with forbidden.
func violations(deps map[string][]string, doc string) []string {
	var out []string
	rows := map[string]bool{}
	for _, m := range mapped.FindAllStringSubmatch(doc, -1) {
		rows[m[1]] = true
		if _, ok := deps[m[1]]; !ok {
			out = append(out, fmt.Sprintf("ARCHITECTURE.md maps %s, which is no package", m[1]))
		}
	}
	for pkg := range deps {
		if !rows[pkg] {
			out = append(out, fmt.Sprintf("%s has no row with its responsibility in ARCHITECTURE.md", pkg))
		}
	}
	for from, banned := range forbidden {
		found := false
		for pkg, all := range deps {
			if !under(pkg, from) {
				continue
			}
			found = true
			for _, dep := range all {
				if !under(dep, from) && slices.ContainsFunc(banned, func(b string) bool { return under(dep, b) }) {
					out = append(out, fmt.Sprintf("%s must not depend on %s", pkg, dep))
				}
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("the rule for %s matches no package", from))
		}
	}
	slices.SortFunc(out, cmp.Compare[string])
	return slices.Compact(out)
}

func TestArchitectureNamesEachViolation(t *testing.T) {
	good := map[string][]string{
		"cmd/tool":             {"internal/engine", "internal/git"},
		"internal/engine":      {"internal/forge/local", "internal/git", "internal/replay", "internal/verify"},
		"internal/forge/local": {"internal/git"},
		"internal/git":         nil,
		"internal/replay":      {"internal/git"},
		"internal/verify":      {"internal/git"},
	}
	var doc strings.Builder
	for pkg := range good {
		fmt.Fprintf(&doc, "| `%s` | Does its job. |\n", pkg)
	}
	for name, c := range map[string]struct {
		pkg  string
		deps []string
		doc  string
		want []string
	}{
		"nothing":            {"internal/git", nil, doc.String(), nil},
		"unmapped package":   {"internal/new", nil, doc.String(), []string{"internal/new has no row with its responsibility in ARCHITECTURE.md"}},
		"empty row":          {"internal/new", nil, doc.String() + "| `internal/new` | |\n", []string{"internal/new has no row with its responsibility in ARCHITECTURE.md"}},
		"stale row":          {"internal/git", nil, doc.String() + "| `internal/old` | Did a job. |\n", []string{"ARCHITECTURE.md maps internal/old, which is no package"}},
		"verify on replay":   {"internal/verify", []string{"internal/replay"}, doc.String(), []string{"internal/verify must not depend on internal/replay"}},
		"replay on engine":   {"internal/replay", []string{"internal/engine"}, doc.String(), []string{"internal/replay must not depend on internal/engine"}},
		"replay on a forge":  {"internal/replay", []string{"internal/forge/local"}, doc.String(), []string{"internal/replay must not depend on internal/forge/local"}},
		"internal on cmd":    {"internal/engine", []string{"cmd/tool"}, doc.String(), []string{"internal/engine must not depend on cmd/tool"}},
		"git on the project": {"internal/git", []string{"internal/verify"}, doc.String(), []string{"internal/git must not depend on internal/verify"}},
	} {
		deps := maps.Clone(good)
		deps[c.pkg] = c.deps
		if got := violations(deps, c.doc); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	delete(good, "internal/replay")
	if got := violations(good, strings.ReplaceAll(doc.String(), "| `internal/replay` | Does its job. |\n", "")); !slices.Equal(got, []string{"the rule for internal/replay matches no package"}) {
		t.Errorf("a renamed package: got %q", got)
	}
}
