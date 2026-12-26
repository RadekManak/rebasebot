package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBudget(t *testing.T) {
	src := `package sample
//line fake.go:999
func Plain(a, b bool) {
	if a && b {} else if a || b {} else {}
}
type Box[T any] struct{}
func ((*Box[T])) Read(ch chan int) {
	for range ch {
		func() {
			select {
			case <-ch:
				switch any(ch).(type) {
				case int:
					if true {}
				default:
				}
			default:
			}
		}()
	}
}
func init() {}
func init() { if true {} }
var task = func(){ if true {} }`
	m, err := measureFile("sample.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]funcMetrics{
		"Plain":       {3, 3, 5, 1},
		"(*Box).Read": {7, 15, 5, 4},
		"init":        {22, 1, 1, 0},
		"init#2":      {23, 1, 2, 1},
		"var task":    {24, 1, 2, 1},
	}
	if m.lines != 24 || !reflect.DeepEqual(m.funcs, want) {
		t.Fatalf("got %+v, want 24 lines and %+v", m, want)
	}
}

func TestBudgetLimits(t *testing.T) {
	sample := func(n int) fileMetrics {
		return fileMetrics{750 + n, map[string]funcMetrics{"F": {3, 100 + n, 15 + n, 4 + n}}}
	}
	for _, pair := range [][2]int{{0, -1}, {1, 1}, {1, 2}} {
		if got := compare("p.go", sample(pair[0]), sample(pair[1])); len(got) > 0 {
			t.Errorf("unexpected violations: %v", got)
		}
	}
	for _, n := range []int{0, 1} {
		got := compare("p.go", sample(n+1), sample(n))
		if len(got) != 4 {
			t.Errorf("want four violations, got %v", got)
		}
	}
}

func TestBudgetGit(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if _, err := git(root, "", args...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, source string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want ...string) {
		t.Helper()
		got, err := check(root, "HEAD")
		if err != nil || len(got) != len(want) {
			t.Fatalf("got %v, %v, want %v", got, err, want)
		}
		for i, part := range want {
			if !strings.Contains(got[i], part) {
				t.Errorf("missing %q in %q", part, got[i])
			}
		}
	}
	run("init", "-q")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	run("config", "commit.gpgsign", "false")
	const path = "old\nfile.go"
	old := "package p\n" + strings.Repeat("// pad\n", 759)
	write(path, old)
	write(".gitignore", "ignored.go\n")
	run("add", ".")
	run("commit", "-qm", "base")
	for _, name := range []string{"p/huge_test.go", "p/testdata/bad.go", "ignored.go"} {
		write(name, "invalid")
	}
	expect()
	write(path, old+"\n")
	expect("file lines 761 exceeds base 760")
	run("add", path)
	expect("file lines 761 exceeds base 760")
	write(path, strings.TrimSuffix(old, "// pad\n"))
	expect()
	run("commit", "-qam", "reduce excess")
	write(path, old)
	write("p/new_windows.go", "package p\nvar task = func(){"+strings.Repeat("if true {}; ", 15)+"}")
	expect("file lines 760 exceeds base 759", "var task: cyclomatic complexity 16 exceeds limit 15")
	if err := os.Remove(filepath.Join(root, path)); err != nil {
		t.Fatal(err)
	}
	expect("var task: cyclomatic complexity")
	for _, rev := range []string{"--all", "unknown", "HEAD:.gitignore"} {
		if _, err := check(root, rev); err == nil {
			t.Errorf("accepted invalid base %q", rev)
		}
	}
	write("bad.go", "invalid")
	if _, err := check(root, "HEAD"); err == nil {
		t.Error("accepted a syntax error")
	}
}

func TestDeletedAndIgnoredFiles(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if _, err := git(root, "", args...); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	for _, path := range []string{"deleted.go", ".scratch/probe.go", "_tmp/bad.go", ".hidden.go"} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("invalid"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "deleted.go")
	run("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--no-gpg-sign", "-qm", "base")
	run("rm", "-q", "deleted.go")
	t.Setenv("GIT_COMMON_DIR", t.TempDir())
	t.Setenv("GIT_INDEX_FILE", filepath.Join(root, "other"))
	if got, err := check(root, "HEAD"); err != nil || len(got) > 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}
