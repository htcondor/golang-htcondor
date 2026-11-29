package httpserver

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"testing"
)

// The job subpaths serveJobByID dispatches by hand, checked against the
// OpenAPI document.
//
// TestEveryRoutedAPIPathIsDocumented cannot see these. It walks the
// patterns registered on the mux, and these are not registered: the mux
// carries "/api/v1/jobs/" and serveJobByID switches on the segment after
// the job id. "/api/v1/jobs/" IS in the document, so that ratchet reads
// the whole family as covered and every hand-dispatched subpath under it
// passes without being looked at.
//
// That is how four endpoints came to be reachable, used, and absent
// from the document with nothing complaining: match-analysis, log, peek
// and warm. A client generated from openapi.json could reach none of
// them.
//
// match-analysis is now IN the document, which is what the frozen list
// in openapi_routes_test.go says each prose-only route is for -- "a
// path to add to openapi.json or a paragraph to stop promising". A
// paragraph in user/jobs.md now tells people to call it for a job that
// never starts, so the promise was the one to keep. Three left.
//
// warm was found by this test rather than by the reading that prompted
// it, which is the argument for having it: three were visible to
// somebody looking for them, and the fourth was not.
//
// THIS COVERS THE JOBS FAMILY ONLY, and the blind spot is not confined
// to it. Every handler that takes a path with strings.TrimPrefix and
// routes on what follows is invisible to the mux-walking ratchet the
// same way; /api/v1/collector/ dispatches "ads", "advertise" and
// "ping", and /collector/ping is absent from openapi.json for exactly
// the reason the four below are. Jobs is covered first because it is
// the largest family, at fifteen subpaths, and because a user-facing
// page now points at one of them.
//
// Generalising means handling the other dispatch shapes -- the
// collector switches on `parts[0] == "x" && len(parts) == 1` rather
// than on a single expression -- which is more AST-matching than one
// test should carry. The honest state is: one family checked, the rest
// known to be exposed.
//
// The switch is read out of the source rather than listed here, so a
// subpath added later is caught the same way. The frozen set below is
// what is known to be missing, and it shrinks: adding a path to
// openapi.json means striking it from here, and this fails in both
// directions.
var jobSubpathsNotInOpenAPI = map[string]string{
	"log":  "the job's event log",
	"peek": "output of a job while it is still running",
	"warm": "opens the ssh-to-job transport ahead of a connection",
}

func TestHandDispatchedJobSubpathsAreDocumented(t *testing.T) {
	dispatched := jobSubpathCases(t)
	if len(dispatched) < 5 {
		t.Fatalf("found %d subpaths in serveJobByID; the switch moved and this test is no longer reading it",
			len(dispatched))
	}

	documented := map[string]bool{}
	for _, p := range openAPIPaths(t) {
		documented[p] = true
	}

	for _, name := range dispatched {
		path := "/api/v1/jobs/{jobId}/" + name
		inDoc := documented[path]
		_, known := jobSubpathsNotInOpenAPI[name]
		switch {
		case inDoc && known:
			t.Errorf("%s is in openapi.json now; remove %q from jobSubpathsNotInOpenAPI", path, name)
		case !inDoc && !known:
			t.Errorf("%s is routed by serveJobByID and absent from openapi.json. "+
				"Add the path, or record it in jobSubpathsNotInOpenAPI with why.", path)
		}
	}

	have := map[string]bool{}
	for _, n := range dispatched {
		have[n] = true
	}
	for name := range jobSubpathsNotInOpenAPI {
		if !have[name] {
			t.Errorf("jobSubpathsNotInOpenAPI names %q, which serveJobByID no longer dispatches", name)
		}
	}
}

// jobSubpathCases returns the string cases of the switch on parts[1]
// inside serveJobByID, which is where a job's subpaths are routed.
//
// Read from the source because there is nowhere else to read it: the
// names never reach the mux, so no amount of asking a running server
// enumerates them.
//
// Only that switch. serveJobByID also switches on the job id itself,
// for the collection endpoints that sit where an id would ("hold",
// "archive", "dag"); those ARE registered patterns and the mux-walking
// ratchet already covers them.
func jobSubpathCases(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "handlers.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing handlers.go: %v", err)
	}
	var fn *ast.FuncDecl
	ast.Inspect(file, func(n ast.Node) bool {
		d, ok := n.(*ast.FuncDecl)
		if ok && d.Name.Name == "serveJobByID" {
			fn = d
			return false
		}
		return true
	})
	if fn == nil {
		t.Fatal("serveJobByID is not in handlers.go any more; this test needs repointing")
	}

	seen := map[string]bool{}
	ast.Inspect(fn, func(n ast.Node) bool {
		sw, ok := n.(*ast.SwitchStmt)
		if !ok || !switchesOnPartsOne(sw) {
			return true
		}
		for _, stmt := range sw.Body.List {
			cl, ok := stmt.(*ast.CaseClause)
			if !ok {
				continue
			}
			for _, e := range cl.List {
				lit, ok := e.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if v, err := strconv.Unquote(lit.Value); err == nil && v != "" {
					seen[v] = true
				}
			}
		}
		return false
	})

	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// switchesOnPartsOne reports whether sw is `switch parts[1]`.
func switchesOnPartsOne(sw *ast.SwitchStmt) bool {
	idx, ok := sw.Tag.(*ast.IndexExpr)
	if !ok {
		return false
	}
	ident, ok := idx.X.(*ast.Ident)
	if !ok || ident.Name != "parts" {
		return false
	}
	lit, ok := idx.Index.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "1"
}
