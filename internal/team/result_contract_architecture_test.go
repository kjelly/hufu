package team

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Exercise the guard itself, including code that legitimately mentions the
// same vocabulary outside a runtime decision.
func TestContractDataflowBusinessBranchCounterexample(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"team", `if team == "hufu-pr" { return }`, 1},
		{"nested locator", `switch issue.Pointer { case "/structured_payload/findings/1/match": return }`, 1},
		{"generic envelope", `if field == "findings" || field == "summary" { return }`, 0},
		{"diagnostic", `println("hufu-pr")`, 0},
		{"fixture", `if team == "hufu-pr" { return }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "result.go"
			if tc.name == "fixture" {
				path = "result_test.go"
			}
			if got := businessBranches(t, path, "package team\nfunc check() {"+tc.body+"}"); len(got) != tc.want {
				t.Fatalf("found %v, want %d business branches", got, tc.want)
			}
		})
	}
}

func TestContractDataflowRuntimeDecisions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("runtime sources: %v", err)
	}
	for _, file := range files {
		for _, location := range businessBranches(t, file, nil) {
			t.Errorf("%s: derive result behavior from the contract", location)
		}
	}
}

// Inspect decisions in production code. Fields below structured_payload
// belong to individual schemas. The stored payload's value prefix and the
// submission envelope itself are shared protocol, independent of the team.
func businessBranches(t *testing.T, file string, source any) []string {
	t.Helper()
	if strings.HasSuffix(file, "_test.go") {
		return nil
	}
	fset := token.NewFileSet()
	tree, err := parser.ParseFile(fset, file, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var locations []string
	check := func(expr ast.Expr) {
		literal, ok := expr.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return
		}
		value, err := strconv.Unquote(literal.Value)
		if err != nil {
			t.Fatal(err)
		}
		path, payload := strings.CutPrefix(value, "/structured_payload/")
		switch value {
		case "hufu-pr", "web-research", "article-debate", "ssh-ops":
		default:
			if !payload || strings.TrimSuffix(path, "/") == "" || strings.TrimSuffix(path, "/") == "value" {
				return
			}
		}
		locations = append(locations, fset.Position(expr.Pos()).String())
	}
	ast.Inspect(tree, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BinaryExpr:
			if n.Op == token.EQL || n.Op == token.NEQ {
				check(n.X)
				check(n.Y)
			}
		case *ast.CaseClause:
			for _, expr := range n.List {
				check(expr)
			}
		case *ast.IndexExpr:
			check(n.Index)
		case *ast.CallExpr:
			if fn, ok := n.Fun.(*ast.SelectorExpr); ok {
				switch fn.Sel.Name {
				case "HasPrefix", "HasSuffix", "Contains", "EqualFold":
					for _, arg := range n.Args {
						check(arg)
					}
				}
			}
		}
		return true
	})
	return locations
}
