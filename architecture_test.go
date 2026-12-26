package rebasebot_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var forbiddenDeps = map[string][]string{
	"internal":        {"cmd"},
	"internal/git":    {"."},
	"internal/replay": {"internal/engine", "internal/forge"},
	"internal/verify": {"internal/engine", "internal/plan", "internal/replay"},
}

func TestArchitecture(t *testing.T) {
	doc, err := os.ReadFile("ARCHITECTURE.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations(projectDeps(t, "."), string(doc)) {
		t.Error(v)
	}
}

// A package or import can exist only on one system. Collect the transitive
// dependencies of each build before combining them for the package map.
func projectDeps(t *testing.T, dir string) map[string][]string {
	t.Helper()
	deps := map[string][]string{}
	for _, system := range []string{"linux", "darwin", "windows"} {
		cmd := exec.Command("go", "list", "-f", `{{if or .GoFiles .CgoFiles}}{{.Module.Path}} {{.ImportPath}} {{join .Deps " "}}{{end}}`, "./...")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOOS="+system, "GOARCH=amd64", "GOWORK=off")
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: go list: %v", system, err)
		}
		for line := range strings.Lines(string(out)) {
			fields := strings.Fields(line)
			module := fields[0]
			local := func(path string) (string, bool) {
				if path == module {
					return ".", true
				}
				return strings.CutPrefix(path, module+"/")
			}
			name, _ := local(fields[1])
			all := deps[name]
			for _, path := range fields[2:] {
				if dep, ok := local(path); ok {
					all = append(all, dep)
				}
			}
			deps[name] = all
		}
	}
	return deps
}

func under(pkg, parent string) bool {
	return parent == "." || pkg == parent || strings.HasPrefix(pkg, parent+"/")
}

var mapped = regexp.MustCompile("(?m)^\\| `([^`]+)` \\| *[^| ]")

func violations(deps map[string][]string, doc string) []string {
	var out []string
	rows := map[string]bool{}
	for _, m := range mapped.FindAllStringSubmatch(doc, -1) {
		rows[m[1]] = true
		if _, ok := deps[m[1]]; !ok {
			out = append(out, fmt.Sprintf("ARCHITECTURE.md lists missing package %s", m[1]))
		}
	}
	for pkg := range deps {
		if !rows[pkg] {
			out = append(out, fmt.Sprintf("%s has no row with its responsibility in ARCHITECTURE.md", pkg))
		}
	}
	for from, banned := range forbiddenDeps {
		found := false
		for pkg, all := range deps {
			if !under(pkg, from) {
				continue
			}
			found = true
			for _, dep := range all {
				if slices.ContainsFunc(banned, func(b string) bool { return under(dep, b) }) {
					out = append(out, fmt.Sprintf("%s must not depend on %s", pkg, dep))
				}
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("the rule for %s matches no package", from))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestArchitectureNamesEachViolation(t *testing.T) {
	dir := t.TempDir()
	for file, src := range map[string]string{
		"go.mod":                           "module example.org/project\n\ngo 1.26\n",
		"cmd/tool/flags.go":                "package flags",
		"lib/lib.go":                       "package lib",
		"internal/git/git.go":              "package git",
		"internal/git/git_windows.go":      `package git; import _ "example.org/project/lib"`,
		"internal/engine/engine.go":        "package engine",
		"internal/forge/local/local.go":    "package local",
		"internal/replay/replay.go":        `package replay; import (_ "example.org/project/internal/engine"; _ "example.org/project/internal/forge/local")`,
		"internal/mid/mid.go":              `package mid; import _ "example.org/project/internal/replay"`,
		"internal/verify/verify.go":        `package verify; import _ "example.org/project/internal/mid"`,
		"internal/verify/verify_test.go":   `package verify; import _ "example.org/project/cmd/tool"`,
		"internal/onlytests/only_test.go":  "package onlytests",
		"internal/platform/flags_linux.go": `package platform; import _ "example.org/project/cmd/tool"`,
	} {
		path := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var doc strings.Builder
	for _, pkg := range []string{"cmd/tool", "lib", "internal/engine", "internal/forge/local", "internal/git", "internal/old", "internal/platform", "internal/replay", "internal/verify"} {
		fmt.Fprintf(&doc, "| `%s` | Does its job. |\n", pkg)
	}
	doc.WriteString("| `internal/mid` | |\n")
	want := []string{
		"ARCHITECTURE.md lists missing package internal/old",
		"internal/git must not depend on lib",
		"internal/mid has no row with its responsibility in ARCHITECTURE.md",
		"internal/platform must not depend on cmd/tool",
		"internal/replay must not depend on internal/engine",
		"internal/replay must not depend on internal/forge/local",
		"internal/verify must not depend on internal/engine",
		"internal/verify must not depend on internal/replay",
	}
	if got := violations(projectDeps(t, dir), doc.String()); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
