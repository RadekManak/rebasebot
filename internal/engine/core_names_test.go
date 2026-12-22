package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

var checkConst = regexp.MustCompile(`^[Cc]heck[A-Z]`)

// Every name the source gives a check of rebasebot's own is reserved, so a
// new one is out of an analyzer's reach from its first day.
func TestCoreNamesAreReserved(t *testing.T) {
	found := map[string]bool{}
	use := func(e ast.Expr) {
		if l, ok := e.(*ast.BasicLit); ok && l.Kind == token.STRING {
			s, _ := strconv.Unquote(l.Value)
			found[s] = true
		}
	}
	for _, dir := range []string{".", "../report", "../verify", "../replay", "../plan"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			tree, err := parser.ParseFile(token.NewFileSet(), f, src, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(tree, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.ValueSpec:
					for i, name := range n.Names {
						if checkConst.MatchString(name.Name) && i < len(n.Values) {
							use(n.Values[i])
						}
					}
				case *ast.CompositeLit:
					// report.Check{…}, Check{…} and the elements of []Check{{…}}.
					typ := n.Type
					if a, ok := typ.(*ast.ArrayType); ok {
						typ = a.Elt
					}
					if s, ok := typ.(*ast.SelectorExpr); ok {
						typ = s.Sel
					}
					if id, ok := typ.(*ast.Ident); !ok || id.Name != "Check" {
						return true
					}
					ast.Inspect(n, func(n ast.Node) bool {
						if kv, ok := n.(*ast.KeyValueExpr); ok {
							if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Name" {
								use(kv.Value)
							}
						}
						return true
					})
				}
				return true
			})
		}
	}
	if len(found) < 15 {
		t.Fatalf("found only %q; this test no longer reads the source right", report.SortedKeys(found))
	}
	for _, name := range report.SortedKeys(found) {
		if !coreName(name) {
			t.Errorf("an analyzer could call its note %s; add it to coreNames", name)
		}
	}
	for name, core := range map[string]bool{"Upstream_Preserved": true, "upstream.preserved": true, "UPSTREAM-PRESERVED": true, "sibling-set": false, "upstream-preserved-2": false} {
		if coreName(name) != core {
			t.Errorf("coreName(%s) is %v", name, !core)
		}
	}
}
