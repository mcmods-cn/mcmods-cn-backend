// Package routeinventory reads the route declarations used by both audit tools.
package routeinventory

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Route struct {
	Method, Path, Guard, Permission, Handler string
	Position                                 token.Position
}

func ParsePackage(directory string) (*token.FileSet, []*ast.File, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, nil, err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(directory, entry.Name()), nil, 0)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, file)
	}
	return fset, files, nil
}

func Routes(fset *token.FileSet, files []*ast.File) []Route {
	var routes []Route
	constants := packageStringConstants(files)
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			registration, bindings := registrationCall(call)
			if registration == nil {
				return true
			}
			pattern := stringValue(bound(registration.Args[0], bindings), constants)
			method, path, ok := strings.Cut(pattern, " ")
			if !ok {
				return true
			}
			handler := bound(registration.Args[1], bindings)
			route := Route{Method: method, Path: path, Position: fset.Position(call.Pos()), Guard: "public"}
			if wrapper, ok := handler.(*ast.CallExpr); ok {
				route.Guard = nameOf(wrapper.Fun)
				if route.Guard == "requirePermission" && len(wrapper.Args) > 0 {
					route.Permission = stringValue(bound(wrapper.Args[0], bindings), constants)
				}
			}
			for {
				wrapper, ok := handler.(*ast.CallExpr)
				if !ok || len(wrapper.Args) == 0 {
					break
				}
				handler = bound(wrapper.Args[len(wrapper.Args)-1], bindings)
			}
			route.Handler = nameOf(handler)
			routes = append(routes, route)
			return true
		})
	}
	return routes
}

func packageStringConstants(files []*ast.File) map[string]string {
	constants := make(map[string]string)
	for _, file := range files {
		for _, decl := range file.Decls {
			group, ok := decl.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			for _, spec := range group.Specs {
				def := spec.(*ast.ValueSpec)
				for i, value := range def.Values {
					if i < len(def.Names) {
						constants[def.Names[i].Name] = stringValue(value, nil)
					}
				}
			}
		}
	}
	return constants
}

func isHandleFunc(call *ast.CallExpr) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "HandleFunc" && len(call.Args) == 2
}

// A local registration closure forwards its parameters in a single HandleFunc
// call. Bind the call-site arguments so the report names the actual handler and
// the source line with the route pattern.
func registrationCall(call *ast.CallExpr) (*ast.CallExpr, map[string]ast.Expr) {
	if isHandleFunc(call) {
		return call, nil
	}
	name, ok := call.Fun.(*ast.Ident)
	if !ok || name.Obj == nil {
		return nil, nil
	}
	assignment, ok := name.Obj.Decl.(*ast.AssignStmt)
	if !ok || len(assignment.Rhs) != 1 {
		return nil, nil
	}
	closure, ok := assignment.Rhs[0].(*ast.FuncLit)
	if !ok || len(closure.Body.List) != 1 {
		return nil, nil
	}
	statement, ok := closure.Body.List[0].(*ast.ExprStmt)
	if !ok {
		return nil, nil
	}
	registration, ok := statement.X.(*ast.CallExpr)
	if !ok || !isHandleFunc(registration) || closure.Type.Params.NumFields() != len(call.Args) {
		return nil, nil
	}
	bindings := make(map[string]ast.Expr)
	i := 0
	for _, field := range closure.Type.Params.List {
		for _, parameter := range field.Names {
			bindings[parameter.Name] = call.Args[i]
			i++
		}
	}
	return registration, bindings
}

func bound(expr ast.Expr, bindings map[string]ast.Expr) ast.Expr {
	if name, ok := expr.(*ast.Ident); ok && bindings[name.Name] != nil {
		return bindings[name.Name]
	}
	return expr
}

func stringValue(expr ast.Expr, constants map[string]string) string {
	if name, ok := expr.(*ast.Ident); ok && (name.Obj == nil || name.Obj.Kind == ast.Con) {
		return constants[name.Name]
	}
	if literal, ok := expr.(*ast.BasicLit); ok && literal.Kind == token.STRING {
		value, _ := strconv.Unquote(literal.Value)
		return value
	}
	return ""
}

func nameOf(expr ast.Expr) string {
	switch value := expr.(type) {
	case *ast.Ident:
		return value.Name
	case *ast.SelectorExpr:
		return value.Sel.Name
	default:
		var buffer bytes.Buffer
		_ = format.Node(&buffer, token.NewFileSet(), expr)
		return buffer.String()
	}
}
