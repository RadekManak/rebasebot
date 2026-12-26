// Command budget rejects new or worsening size and complexity violations.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: budget BASE_REV")
		os.Exit(2)
	}
	problems, err := check(".", os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "budget:", err)
		os.Exit(1)
	}
	for _, problem := range problems {
		fmt.Fprintln(os.Stderr, problem)
	}
	if len(problems) != 0 {
		os.Exit(1)
	}
}

type fileMetrics struct {
	lines int
	funcs map[string]funcMetrics
}

type funcMetrics struct {
	line, lines, complexity, nesting int
}

func compare(path string, current, base fileMetrics) []string {
	var problems []string
	check := func(location, metric string, value, old, limit int) {
		if value <= max(limit, old) {
			return
		}
		capText := fmt.Sprintf("limit %d", limit)
		if old > limit {
			capText = fmt.Sprintf("base %d (limit %d)", old, limit)
		}
		problems = append(problems, fmt.Sprintf("%s: %s %d exceeds %s", location, metric, value, capText))
	}
	check(path, "file lines", current.lines, base.lines, 750)
	for name, fn := range current.funcs {
		old := base.funcs[name]
		where := fmt.Sprintf("%s:%d: %s", path, fn.line, name)
		check(where, "function lines", fn.lines, old.lines, 100)
		check(where, "cyclomatic complexity", fn.complexity, old.complexity, 15)
		check(where, "nesting depth", fn.nesting, old.nesting, 4)
	}
	slices.Sort(problems)
	return problems
}

func measureFile(path string, src []byte) (fileMetrics, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return fileMetrics{}, fmt.Errorf("parse %s: %w", path, err)
	}
	m := fileMetrics{lines: bytes.Count(src, []byte{'\n'}), funcs: map[string]funcMetrics{}}
	if !bytes.HasSuffix(src, []byte{'\n'}) {
		m.lines++
	}
	seen := map[string]int{}
	record := func(name string, fn ast.Node) {
		seen[name]++
		if seen[name] > 1 {
			name = fmt.Sprintf("%s#%d", name, seen[name])
		}
		m.funcs[name] = measureFunc(fset, fn)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				name = receiverName(d.Recv.List[0].Type) + "." + name
			}
			record(name, d)
			return false
		case *ast.ValueSpec:
			for i, value := range d.Values {
				name := d.Names[min(i, len(d.Names)-1)].Name
				ast.Inspect(value, func(node ast.Node) bool {
					if fn, ok := node.(*ast.FuncLit); ok {
						record("var "+name, fn)
						return false
					}
					return true
				})
			}
			return false
		}
		return true
	})
	return m, nil
}

func receiverName(expr ast.Expr) string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return "(*" + receiverName(e.X) + ")"
	case *ast.IndexExpr:
		return receiverName(e.X)
	case *ast.IndexListExpr:
		return receiverName(e.X)
	case *ast.Ident:
		return e.Name
	default:
		return fmt.Sprintf("%T", e)
	}
}

// A closure contributes to its enclosing function. Count only control-flow
// blocks so that else-if chains and nested function bodies add no extra levels.
func measureFunc(fset *token.FileSet, fn ast.Node) funcMetrics {
	start := fset.PositionFor(fn.Pos(), false).Line
	end := fset.PositionFor(fn.End(), false).Line
	m := funcMetrics{line: start, lines: end - start + 1, complexity: 1}
	ast.PreorderStack(fn, nil, func(n ast.Node, stack []ast.Node) bool {
		switch node := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			m.complexity++
		case *ast.CaseClause:
			if node.List != nil {
				m.complexity++
			}
		case *ast.CommClause:
			if node.Comm != nil {
				m.complexity++
			}
		case *ast.BinaryExpr:
			if node.Op == token.LAND || node.Op == token.LOR {
				m.complexity++
			}
		case *ast.BlockStmt:
			m.nesting = max(m.nesting, controlDepth(stack))
		}
		return true
	})
	return m
}

func controlDepth(stack []ast.Node) int {
	depth := 0
	for i, parent := range stack {
		if i+1 < len(stack) {
			if _, block := stack[i+1].(*ast.BlockStmt); !block {
				continue
			}
		}
		switch parent.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			depth++
		}
	}
	return depth
}
