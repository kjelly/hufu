package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"strconv"
	"strings"
)

type functionRange struct {
	symbol      string
	first, last int
	name        string
	calls       map[string]bool
}

// Parse before replacing masked lines so a removed brace cannot break
// unrelated function boundaries. Never retain the AST or masked symbols.
func sourceFunctions(path, text string, masked map[int]bool) []functionRange {
	if !strings.HasSuffix(path, ".go") {
		return nil
	}
	set := token.NewFileSet()
	parsed, err := parser.ParseFile(set, path, text, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil
	}
	// A replacement on one line of a raw string or block comment cannot
	// establish that the rest of that token is safe to show.
	if len(masked) > 0 {
		unsafe := false
		check := func(node ast.Node) {
			first, last := set.PositionFor(node.Pos(), false).Line, set.PositionFor(node.End(), false).Line
			if first == last {
				return
			}
			for i := first; i <= last; i++ {
				if masked[i] {
					unsafe = true
					return
				}
			}
		}
		for _, group := range parsed.Comments {
			for _, comment := range group.List {
				check(comment)
			}
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			if lit, ok := node.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				check(lit)
			}
			return !unsafe
		})
		if unsafe {
			return nil
		}
	}
	lines := strings.Split(text, "\n")
	funcs := []functionRange{}
	for _, decl := range parsed.Decls {
		if group, ok := decl.(*ast.GenDecl); ok && group.Tok == token.TYPE {
			for _, spec := range group.Specs {
				first, last := set.PositionFor(spec.Pos(), false).Line, set.PositionFor(spec.End(), false).Line
				symbol := ""
				if !masked[first] {
					symbol = symbolPrefix(lines[first-1])
				}
				funcs = append(funcs, functionRange{first: first, last: last, symbol: symbol})
			}
		}
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		r := functionRange{first: set.PositionFor(fn.Pos(), false).Line, last: set.PositionFor(fn.End(), false).Line}
		clean := true
		for i := r.first; i <= r.last; i++ {
			if masked[i] {
				clean = false
				break
			}
		}
		if clean {
			// Bodyless declarations count for symbol lookup, but have no call graph.
			r.symbol = symbolPrefix(lines[r.first-1])
			if fn.Body != nil {
				r.name = fn.Name.Name
				r.calls = calledNames(fn)
			}
		}
		funcs = append(funcs, r)
	}
	return funcs
}

// These are navigation hints from the same sanitized blob, never evidence
// that similarly named methods resolve to the same receiver. No extra network
// requests or speculative repository paths are needed.
func (reader *contextReader) relatedFunctions(excerpts []sourceExcerpt) []sourceExcerpt {
	anchor := excerpts[0]
	if !strings.HasSuffix(anchor.Location.Path, ".go") {
		return nil
	}
	file := reader.files[contextFileKey{path: anchor.Location.Path, sha: anchor.SHA}]
	n, _ := sourceLine(anchor.Location.Line)
	var target functionRange
	for _, fn := range file.functions {
		if fn.first <= n && n <= fn.last {
			target = fn
			break
		}
	}
	if target.name == "" {
		return nil
	}
	lines := strings.Split(file.text, "\n")
	var related []sourceExcerpt
	for _, fn := range file.functions {
		if fn.name == "" || (!target.calls[fn.name] && !fn.calls[target.name]) {
			continue
		}
		first, last := fn.first, fn.last
		skip := false
		for _, e := range excerpts {
			if e.Location.Path == anchor.Location.Path && e.SHA == anchor.SHA && e.First <= first && first <= e.Last {
				skip = true
			}
		}
		if skip {
			continue
		}
		text := strings.Join(lines[first-1:last], "\n")
		if len(text) > maxExcerptBytes {
			continue
		}
		loc := codeLocation{Path: anchor.Location.Path, Side: anchor.Location.Side, Line: json.Number(strconv.Itoa(first))}
		related = append(related, sourceExcerpt{Location: loc, SHA: anchor.SHA, First: first, Last: last, Text: text})
		if len(related) == 3 {
			break
		}
	}
	return related
}

func calledNames(fn *ast.FuncDecl) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			switch name := call.Fun.(type) {
			case *ast.Ident:
				names[name.Name] = true
			case *ast.SelectorExpr:
				names[name.Sel.Name] = true
			}
		}
		return true
	})
	return names
}

// A fragment can have valid literals without a package declaration.
func validSourceTokens(text string) bool {
	var scan scanner.Scanner
	file := token.NewFileSet().AddFile("", -1, len(text))
	scan.Init(file, []byte(text), nil, 0)
	for {
		_, kind, _ := scan.Scan()
		if scan.ErrorCount > 0 {
			return false
		}
		if kind == token.EOF {
			return true
		}
	}
}
