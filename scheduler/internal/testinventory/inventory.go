package testinventory

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Kind string

const (
	KindTest   Kind = "test"
	KindFuzz   Kind = "fuzz"
	KindRunner Kind = "runner"
)

type Declaration struct {
	Kind   Kind   `json:"kind"`
	Name   string `json:"name"`
	Line   int    `json:"line"`
	Offset int    `json:"offset"`
}

func Parse(filename string, src []byte) ([]Declaration, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	testingNames := map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: import path %s: %w", filename, imp.Path.Value, err)
		}
		if path != "testing" {
			continue
		}
		if imp.Name != nil {
			testingNames[imp.Name.Name] = true
		} else {
			testingNames["testing"] = true
		}
	}
	declarations := []Declaration{}
	var refused []error
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		name := fn.Name.Name
		isTest := hasRunnerPrefix(name, "Test")
		if !isTest && !hasRunnerPrefix(name, "Fuzz") {
			continue
		}
		pos := fset.PositionFor(fn.Name.Pos(), false)
		var kind Kind
		switch param := testingParam(fn, testingNames); {
		case isTest && param == "T":
			kind = KindTest
		case !isTest && param == "F":
			kind = KindFuzz
		case name == "TestMain" && param == "M":
			kind = KindRunner
		default:
			refused = append(refused, fmt.Errorf("%s:%d: %s has a test name but not the standard test signature, such as func %s(t *testing.T)", filename, pos.Line, name, name))
			continue
		}
		declarations = append(declarations, Declaration{Kind: kind, Name: name, Line: pos.Line, Offset: pos.Offset})
	}
	if len(refused) > 0 {
		return nil, errors.Join(refused...)
	}
	return declarations, nil
}

func hasRunnerPrefix(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return rest == "" || !unicode.IsLower(r)
}

func testingParam(fn *ast.FuncDecl, testingNames map[string]bool) string {
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) > 1 || fn.Type.Results != nil || fn.Type.TypeParams != nil {
		return ""
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !testingNames[pkg.Name] {
		return ""
	}
	return sel.Sel.Name
}
