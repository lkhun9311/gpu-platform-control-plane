package gateway

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// Every way a request can leave for an engine or its picker, and the one function each may be used in.
//
// A path that sends without asking the grant has to get its transport somewhere, and shows up here as a new user of one of these names.
// Mutations that turn this red: use sharedTransport in a second place, build an http.Client, or take the question out of either door.
func TestEveryWayToAnEngineAsksTheGrant(t *testing.T) {
	want := map[string][]string{
		// The two doors.
		"mayOpen": {"askPicker", "ask"},
		"ask":     {"RoundTrip", "Read", "askPicker"},
		// What sends, and what each is reached through.
		"transportFor":    {"chatCompletions"},
		"sharedTransport": {"transportFor"},
		"engineTransport": {"transportFor"},
		"newTransport":    {"sharedTransport", "engineTransport", "OpenEngineTLS"},
		"engineTLS":       {"sharedTransport", "UseEngineTLS", "newBackendScraper"},
		"transport":       {"sharedTransport"},
		"picked":          {"engineTransport"},
		// The scraper asks for metrics and carries no request.
		"DefaultTransport": {"newTransport", "newBackendScraper"},
		"DefaultClient":    nil,
		"Client{}":         {"newBackendScraper"},
		"Transport{}":      nil,
		// Each hands on to the transport it was built around.
		"RoundTrip": {"RoundTrip"},
		"Do":        {"scrape"},
	}
	got := map[string]map[string]bool{}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			in := "a declaration of " + f.Name()
			if ok {
				in = fn.Name.Name
			}
			use := func(name string) {
				if _, watched := want[name]; watched {
					if got[name] == nil {
						got[name] = map[string]bool{}
					}
					got[name][in] = true
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					// once.Do and the breaker's own Do take a function and send nothing.
					if n.Sel.Name != "Do" || strings.HasSuffix(exprName(n.X), "client") {
						use(n.Sel.Name)
					}
				case *ast.CallExpr:
					if id, ok := n.Fun.(*ast.Ident); ok {
						use(id.Name)
					}
				case *ast.CompositeLit:
					if sel, ok := n.Type.(*ast.SelectorExpr); ok && exprName(sel.X) == "http" {
						use(sel.Sel.Name + "{}")
					}
				}
				return true
			})
		}
	}
	for name, users := range want {
		have := slices.Sorted(maps.Keys(got[name]))
		slices.Sort(users)
		if !slices.Equal(have, users) {
			t.Errorf("%s is used in %v, want %v: whatever sends a request asks mayOpen first", name, have, users)
		}
	}
}

// exprName is the last name of a plain expression, such as client of b.client.
func exprName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}
