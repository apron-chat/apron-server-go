package apron_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// apiPointers are the pointer fields of the module's exported types that
// carry a meaning of their own, and the params that point to a basic type,
// "Func#param", each a destination the function sets, each with why (see
// the package documentation, "Values, not pointers").
var apiPointers = map[string]string{
	"apron.Record.Room":           "a union: exactly one is set",
	"apron.Record.Message":        "a union: exactly one is set",
	"apron.Record.Membership":     "a union: exactly one is set",
	"apron.Record.Reactions":      "a union: exactly one is set",
	"feed.Event.Gap":              "a union with the Record: an event is a record or a gap",
	"server.MessageIDs.Clock":     "shared by design: one clock for the server's records",
	"server.Config.Logger":        "slog's idiom: nil is the default",
	"server.Config.ShutdownError": "*apron.Error is the error type: nil is the default",
	"server.Config.HoldFailed":    "*apron.Error is the error type: nil is the default",
	"server.UserChange.Except":    "a connection, by identity: nil is none",
	"commands.Call.Conn":          "a connection, by identity",
	"commands.Call.Form":          "nil selects no form; the zero Form is a bare form",
	"aprontest.Frame.Error":       "*apron.Error is the error type: nil is none",
	"conformance.Config.Server":   "a server, by identity",
}

// TestAPIPointers fails on a pointer in the module's exported API that is
// not on apiPointers: a struct field, or a param to a basic type, and on
// any result that points to a basic type; and on an IsZero method whose
// receiver is not a pointer, which encoding/json/v2 calls by boxing a copy.
func TestAPIPointers(t *testing.T) {
	checkAPIPointers(t, apiPointers, ".", "server", "server/commands", "bot", "client", "feed", "archive", "ext/commandlist", "ext/editors", "ext/emoji", "ext/limits", "ext/media", "ext/pushfilters", "ext/remote", "ext/settings", "aprontest", "conformance")
}

// basicTypes are the types a pointer to which the API never has.
var basicTypes = map[string]bool{
	"bool": true, "string": true, "byte": true, "rune": true, "int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true, "float32": true, "float64": true,
	"LogID": true, "apron.LogID": true, "time.Duration": true,
}

func checkAPIPointers(t *testing.T, allowed map[string]string, dirs ...string) {
	t.Helper()
	seen := map[string]bool{}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			pkg := file.Name.Name
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok || !ts.Name.IsExported() {
							continue
						}
						st, ok := ts.Type.(*ast.StructType)
						if !ok {
							continue
						}
						for _, field := range st.Fields.List {
							star, ok := field.Type.(*ast.StarExpr)
							if !ok {
								continue
							}
							for _, name := range field.Names {
								if !name.IsExported() {
									continue
								}
								key := pkg + "." + ts.Name.Name + "." + name.Name
								seen[key] = true
								switch {
								case basicTypes[typeName(star.X)]:
									t.Errorf("%s: %s points to a basic type: make it a value, an enum, or a Change or Bound", fset.Position(field.Pos()), key)
								case allowed[key] == "":
									t.Errorf("%s: %s is a pointer: make it a value, or allow it, with why", fset.Position(field.Pos()), key)
								}
							}
						}
					}
				case *ast.FuncDecl:
					if !d.Name.IsExported() {
						continue
					}
					name := pkg + "." + d.Name.Name
					if d.Recv != nil {
						recv := d.Recv.List[0].Type
						_, pointer := recv.(*ast.StarExpr)
						if d.Name.Name == "IsZero" && !pointer {
							t.Errorf("%s: %s's IsZero has a value receiver, which encoding/json/v2 calls on a boxed copy", fset.Position(d.Pos()), typeName(recv))
						}
						name = pkg + "." + strings.TrimPrefix(typeName(recv), "*") + "." + d.Name.Name
					}
					for _, p := range d.Type.Params.List {
						if star, ok := p.Type.(*ast.StarExpr); ok && basicTypes[typeName(star.X)] {
							for _, n := range p.Names {
								key := name + "#" + n.Name
								seen[key] = true
								if allowed[key] == "" {
									t.Errorf("%s: %s points to a basic type", fset.Position(p.Pos()), key)
								}
							}
						}
					}
					if d.Type.Results != nil {
						for _, r := range d.Type.Results.List {
							if star, ok := r.Type.(*ast.StarExpr); ok && basicTypes[typeName(star.X)] {
								t.Errorf("%s: %s returns a pointer to a basic type", fset.Position(r.Pos()), name)
							}
						}
					}
				}
			}
		}
	}
	for key := range allowed {
		if !seen[key] {
			t.Errorf("%s is allowed, and is no pointer of the API any more: take it off the list", key)
		}
	}
}

// typeName is how a type is written, without its type arguments.
func typeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return typeName(t.X) + "." + t.Sel.Name
	case *ast.StarExpr:
		return "*" + typeName(t.X)
	case *ast.IndexExpr:
		return typeName(t.X)
	case *ast.IndexListExpr:
		return typeName(t.X)
	}
	return ""
}
