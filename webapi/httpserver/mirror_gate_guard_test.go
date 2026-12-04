package httpserver

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every mirror read goes through openMirror (mirror_gate.go), which
// checks the caller, the mirror's freshness for the kind of read, and
// records the outcome. These tests read the package's source and fail
// when a read reaches the mirror some other way, so a new path cannot
// quietly skip the gate, its checks, or its counting.

// locatorSafeMethods are the Locator methods that read no rows: whether
// routing is configured, its health, its settings.
var locatorSafeMethods = []string{"Enabled", "Required", "Health", "Options", "nil-check"}

// locatorAllowed is every other use of the handler's Locator, by file and
// use ("value" for passing the Locator itself), and why it is not a read.
var locatorAllowed = map[string]map[string]string{
	"mirror_gate.go": {
		"Discover": "the gate",
		"Client":   "the gate",
	},
	"handlers_dbmirror.go": {
		"Discover": "the admin status page forces a discovery when the poller has not run",
		"value":    "mirrorHealth reads the Locator's health",
	},
	"handlers_dbmirror_test_query.go": {
		"Discover": "the admin probe of the mirror, which reports each stage rather than routing a read",
		"Client":   "the admin probe of the mirror",
	},
	"handler.go": {
		"Poll":           "the discovery loop",
		"SetRecorder":    "wiring the MCP server's reads onto these metrics",
		"SetTokenSource": "wiring the mirror's credential",
		"Close":          "shutdown",
		"value":          "the field itself, the scrape-time collector, and the MCP server's config",
	},
	"handlers.go": {
		"value": "/readyz reports the Locator's health",
	},
}

// goSources is the non-test Go files in dir, parsed.
func goSources(t *testing.T, dir string) (map[string]*ast.File, *token.FileSet) {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[string]*ast.File{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name) //nolint:gosec // G304: this package's own sources
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(name)] = f
	}
	if len(out) == 0 {
		t.Fatalf("no Go sources in %s", dir)
	}
	return out, fset
}

// locatorUses is every use of a selector named field in f: the method
// called on it, or "value" when the Locator itself is used.
func locatorUses(f *ast.File, field string) []struct {
	use string
	pos token.Pos
} {
	var out []struct {
		use string
		pos token.Pos
	}
	// Selectors that are the receiver of a method call or selection.
	receivers := map[*ast.SelectorExpr]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if inner, ok := n.X.(*ast.SelectorExpr); ok && inner.Sel.Name == field {
				receivers[inner] = n.Sel.Name
			}
		case *ast.BinaryExpr:
			// A comparison with nil uses nothing.
			if id, ok := n.Y.(*ast.Ident); ok && id.Name == "nil" {
				if sel, ok := n.X.(*ast.SelectorExpr); ok && sel.Sel.Name == field {
					receivers[sel] = "nil-check"
				}
			}
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != field {
			return true
		}
		use, ok := receivers[sel]
		if !ok {
			use = "value"
		}
		out = append(out, struct {
			use string
			pos token.Pos
		}{use, sel.Pos()})
		return true
	})
	return out
}

// No file reaches the mirror through the handler's Locator except the
// gate, and the few that only inspect or wire it.
func TestMirrorReadsGoThroughTheGate(t *testing.T) {
	t.Parallel()
	files, fset := goSources(t, ".")
	for name, f := range files {
		for _, u := range locatorUses(f, "dbMirror") {
			if slices.Contains(locatorSafeMethods, u.use) {
				continue
			}
			if _, ok := locatorAllowed[name][u.use]; ok {
				continue
			}
			t.Errorf("%s: dbMirror.%s outside the gate: route the read through openMirror (mirror_gate.go)",
				fset.Position(u.pos), u.use)
		}
	}
}

// locatorTypeAllowed is every file that may name *dbmirror.Locator, and
// why: anything else holding one could dial the mirror under another name.
var locatorTypeAllowed = map[string]string{
	"handler.go":      "the Handler's field",
	"metrics.go":      "the scrape-time collector reads its health",
	"ping_health.go":  "mirrorHealth reads its health",
	"multiap.go":      "multi-AP mode's spoke locator, which the hub federation reads through (webapi/multiap)",
	"multiap_hubs.go": "multi-AP mode's hub locators (webapi/multiap)",
}

// Nothing else holds a Locator, so nothing else can dial one.
func TestOnlyTheGateHoldsAMirrorLocator(t *testing.T) {
	t.Parallel()
	files, fset := goSources(t, ".")
	for name, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Locator" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "dbmirror" {
				return true
			}
			if _, ok := locatorTypeAllowed[name]; !ok {
				t.Errorf("%s: dbmirror.Locator outside the gate: route the read through openMirror (mirror_gate.go)",
					fset.Position(sel.Pos()))
			}
			return true
		})
	}
}

// A read's name labels metrics and spans, so it must come from a fixed
// set: a string constant at the call site, or readName of one.
func TestMirrorReadNamesAreConstants(t *testing.T) {
	t.Parallel()
	files, fset := goSources(t, ".")
	found := 0
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if id, ok := lit.Type.(*ast.Ident); !ok || id.Name != "mirrorRead" {
				return true
			}
			found++
			for _, el := range lit.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Name" {
					continue
				}
				switch v := kv.Value.(type) {
				case *ast.BasicLit:
					if v.Kind == token.STRING {
						continue
					}
				case *ast.CallExpr:
					if fn, ok := v.Fun.(*ast.Ident); ok && fn.Name == "readName" {
						if _, ok := v.Args[0].(*ast.Ident); ok {
							// readName(span): span is the function's
							// parameter, a constant at every caller.
							continue
						}
					}
				case *ast.Ident:
					// streamHistory's parameter, a constant at every
					// caller.
					if v.Name == "read" {
						continue
					}
				}
				t.Errorf("%s: mirrorRead.Name must be a string constant", fset.Position(kv.Pos()))
			}
			return true
		})
	}
	if found < 20 {
		t.Fatalf("found %d mirrorRead literals; the scan is not seeing the package", found)
	}
}

// The MCP server routes its own reads (db_routing.go). Every function
// there that dials or discovers the mirror records what happened on the
// HTTP API server's metrics (recordMirror, recordMirrorResult), or is one
// whose caller does.
func TestMCPMirrorReadsAreRecorded(t *testing.T) {
	t.Parallel()
	files, fset := goSources(t, filepath.Join("..", "mcpserver"))
	// The helpers themselves, and routers whose single caller records the
	// Decision they return.
	recordedByCaller := map[string]string{
		"dbClient":              "the dialing helper",
		"discoverHTCondorDB":    "the discovery helper",
		"tryHistoryFromDB":      "toolQueryHistory records its Decision",
		"tryJobsFromDB":         "toolQueryJobs records its Decision",
		"utilizationFromMirror": "utilizationJobs records its Decision",
	}
	checked := 0
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			dials, records := false, false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "dbClient", "discoverHTCondorDB", "dbClientFn":
					dials = true
				case "recordMirror", "recordMirrorResult", "Record":
					records = true
				case "Client", "Discover":
					if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "dbMirror" {
						dials = true
					}
				}
				return true
			})
			if !dials {
				continue
			}
			checked++
			if _, ok := recordedByCaller[fn.Name.Name]; ok || records {
				continue
			}
			t.Errorf("%s: %s reads the mirror without recording it (recordMirror / recordMirrorResult)",
				fset.Position(fn.Pos()), fn.Name.Name)
		}
	}
	if checked < 5 {
		t.Fatalf("checked %d MCP functions; the scan is not seeing the package", checked)
	}
}
