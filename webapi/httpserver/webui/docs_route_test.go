package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// The documentation route's shape in the export, and what this handler
// has to do with it.
//
// The app prerenders docs/<audience>/<page> from the repository's own
// docs/ tree, which gives the export a layout no other route produces:
// docs/user.html and a docs/user/ directory beside it, because "user"
// is both a page and a parent. Rule 2 of ServeHTTP (try name+".html")
// is what serves both, and a change to the resolution order that
// preferred the directory would answer /docs/user with the SPA
// fallback instead -- a 200 showing the dashboard, which is the failure
// this pins.
func TestSPAHandlerServesDocumentationPages(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html":          {Data: []byte("<html><body>dashboard</body></html>")},
		"docs/user.html":      {Data: []byte("<html><body>user guide</body></html>")},
		"docs/user/jobs.html": {Data: []byte("<html><body>submitting a job</body></html>")},
		"docs/operator.html":  {Data: []byte("<html><body>operator guide</body></html>")},
		"docs/user/jobs.txt":  {Data: []byte("flight payload")},
		// A picture a page references. The documentation tree is
		// copied into the app's public/ at build time so that the
		// relative path in the Markdown -- ../images/<file> from a
		// page in user/ -- resolves here too.
		"docs/images/workflow-graph.svg": {Data: []byte("<svg/>")},
	}
	h := NewSPAHandlerFS(fsys)

	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
		return rec
	}

	for path, want := range map[string]string{
		"/docs/user":      "user guide",
		"/docs/user/jobs": "submitting a job",
		"/docs/operator":  "operator guide",
		// Next prefetches the route payload beside the page.
		"/docs/user/jobs.txt": "flight payload",
		// The picture a page points at. It is an exact file, so it is
		// rule 1 rather than rule 2 -- but it sits under /docs/, where
		// everything else is resolved by extension or falls through to
		// the SPA, and a fall-through here would answer an <img> with
		// the dashboard's HTML.
		"/docs/images/workflow-graph.svg": "<svg/>",
	} {
		rec := get(path)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, rec.Code)
			continue
		}
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: served %q, wanted %q", path, rec.Body.String(), want)
		}
	}

	// A slug the export did not write falls through to the SPA, as every
	// unknown path does. Recorded rather than wished away: the app's
	// router has no documentation page for it either, so what a reader
	// sees is the dashboard, and the test that stops that happening to a
	// real page is on the other side, in the frontend's
	// generateStaticParams guard.
	if body := get("/docs/user/not-a-page").Body.String(); !strings.Contains(body, "dashboard") {
		t.Errorf("unknown documentation slug: served %q", body)
	}
}

// A catch-all route's chunks are served, and traversal is still refused.
//
// Next.js names a catch-all route's directory after its parameter, so
// the documentation route's JavaScript lives under
// _next/static/chunks/app/docs/[...slug]/. That directory name contains
// "...", and the guard on serveFile used to test for ".." as a
// SUBSTRING -- so every chunk under it was answered 404 and /docs/user
// arrived as HTML with no JavaScript behind it. The page did not render.
//
// The two halves are pinned together on purpose: the fix narrows a
// security check, and the narrowing is only correct if the traversal
// cases below still fail.
func TestSafeEmbeddedPathAllowsCatchAllRoutes(t *testing.T) {
	for _, name := range []string{
		"_next/static/chunks/app/docs/[...slug]/page-bdabadf00f74a748.js",
		"_next/static/chunks/app/archive/[id]/page-4f83283eda0ed204.js",
		"docs/user.html",
		"index.html",
		"...",
		"a...b/c",
	} {
		if !isSafeEmbeddedPath(name) {
			t.Errorf("isSafeEmbeddedPath(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"",
		"/etc/passwd",
		"../etc/passwd",
		"a/../../etc/passwd",
		"a/..",
		"..",
		"a//b",
		"a/\x00b",
		"./a",
		"a/./b",
	} {
		if isSafeEmbeddedPath(name) {
			t.Errorf("isSafeEmbeddedPath(%q) = true, want false", name)
		}
	}
}

// The route end to end: a request for a catch-all chunk reaches the
// file rather than a 404.
func TestSPAHandlerServesCatchAllRouteChunk(t *testing.T) {
	const chunk = "_next/static/chunks/app/docs/[...slug]/page-bdabadf00f74a748.js"
	fsys := fstest.MapFS{
		"index.html":     {Data: []byte("<html><body>dashboard</body></html>")},
		"docs/user.html": {Data: []byte("<html><body>user guide</body></html>")},
		chunk:            {Data: []byte("export const page = 1;")},
	}
	h := NewSPAHandlerFS(fsys)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/"+chunk, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (the page renders without this chunk's JavaScript)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "export const page") {
		t.Errorf("served %q", rec.Body.String())
	}
}
