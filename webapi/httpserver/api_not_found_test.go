package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serveAPINotFound sends one request through the whole server, the
// gates in ServeHTTP included, and returns the response with the
// pattern the mux matched.
func serveAPINotFound(t *testing.T, s *Server, method, path string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	_, pattern := s.mux.Handler(req)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w, pattern
}

// An /api/ path nothing serves is a JSON 404, whatever the method. In a
// shipped build the "/" catch-all is the SPA, which answers such a path
// with index.html and a 200; a client probing for an endpoint read that
// as the endpoint existing.
//
// The matched pattern is asserted as well as the body because the body
// alone cannot tell the two apart here: webui.IsEmbedded() is false in a
// test build, so "/" is handleWelcome, which already writes a JSON 404.
// Which pattern wins is the same in every build.
func TestUnknownAPIPathIsJSON404(t *testing.T) {
	s := prmTestServer(t)

	paths := []string{
		"/api/v1/does-not-exist",
		"/api/v1/interactive/nonesuch",
		"/api/v1/me/nonesuch",
		"/api/v2/jobs",
		"/api/",
	}
	methods := []string{
		http.MethodGet, http.MethodHead, http.MethodPost,
		http.MethodPut, http.MethodPatch, http.MethodDelete,
	}
	for _, path := range paths {
		for _, method := range methods {
			t.Run(method+" "+path, func(t *testing.T) {
				w, pattern := serveAPINotFound(t, s, method, path)
				if pattern != apiNotFoundPattern {
					t.Errorf("matched %q, want the %s 404", pattern, apiNotFoundPattern)
				}
				if w.Code != http.StatusNotFound {
					t.Fatalf("status %d, want 404: %s", w.Code, w.Body.String())
				}
				if ct := w.Header().Get("Content-Type"); ct != "application/json" {
					t.Errorf("Content-Type %q, want application/json", ct)
				}
				if method == http.MethodHead {
					return
				}
				var body ErrorResponse
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("body is not JSON (%v): %s", err, w.Body.String())
				}
				if body.Code != http.StatusNotFound || !strings.Contains(body.Message, path) {
					t.Errorf("body %+v, want code 404 and a message naming %s", body, path)
				}
			})
		}
	}
}

// A CORS preflight for an unknown path is answered like one for any
// other /api/ route, so that a page on an allowed origin goes on to see
// the 404 rather than a CORS failure.
func TestUnknownAPIPathPreflight(t *testing.T) {
	s := prmTestServer(t)
	w, pattern := serveAPINotFound(t, s, http.MethodOptions, "/api/v1/does-not-exist")
	if pattern != apiNotFoundPattern {
		t.Errorf("matched %q, want the %s 404", pattern, apiNotFoundPattern)
	}
	if w.Code != http.StatusNoContent {
		t.Errorf("status %d, want 204", w.Code)
	}
}

// A route registered only when its feature is on is unknown when it is
// off, and is answered as such. /api/v1/aps exists in multi-AP mode only.
func TestFeatureOffAPIRouteIsJSON404(t *testing.T) {
	s := prmTestServer(t)
	if s.multi != nil {
		t.Fatal("test server is in multi-AP mode; /api/v1/aps would be served")
	}
	w, pattern := serveAPINotFound(t, s, http.MethodGet, "/api/v1/aps")
	if pattern != apiNotFoundPattern {
		t.Errorf("matched %q, want the %s 404", pattern, apiNotFoundPattern)
	}
	if w.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", w.Code)
	}
}

// Every route registered under /api/ still wins over the 404: each is a
// longer pattern. Walked from the recorded route table, so a route added
// later is covered without anyone remembering to list it.
func TestRegisteredAPIRoutesStillWin(t *testing.T) {
	s := routedServerForContract(t)

	checked := 0
	for _, p := range s.routePatterns {
		if !strings.HasPrefix(p, "/api/") || p == apiNotFoundPattern {
			continue
		}
		paths := []string{p}
		if strings.HasSuffix(p, "/") {
			paths = append(paths, p+"x")
		}
		for _, path := range paths {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
			if _, got := s.mux.Handler(req); got != p {
				t.Errorf("%s matched %q, want its own route %q", path, got, p)
			}
			checked++
		}
	}
	if checked < 60 {
		t.Fatalf("only %d /api/ paths checked; the walk would prove little", checked)
	}

	// And a few reach their handlers, not the 404, end to end.
	for _, path := range []string{"/api/v1/chat/info", "/api/v1/whoami", "/api/v1/jobs", "/api/v1/jobs/1.0"} {
		w, pattern := serveAPINotFound(t, s, http.MethodGet, path)
		if pattern == apiNotFoundPattern || strings.Contains(w.Body.String(), "No API endpoint is served") {
			t.Errorf("%s reached the 404 (status %d): %s", path, w.Code, w.Body.String())
		}
	}
}

// The web console's pages are outside /api/ and still go to the root
// handler, which is the SPA in a shipped build.
func TestConsolePagesStillReachRoot(t *testing.T) {
	s := prmTestServer(t)
	for _, path := range []string{"/", "/jobs", "/jobs/1.0", "/interactive/terminal/x", "/apiary"} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		if _, pattern := s.mux.Handler(req); pattern != "/" {
			t.Errorf("%s matched %q, want the root handler", path, pattern)
		}
	}
	w, _ := serveAPINotFound(t, s, http.MethodGet, "/")
	if w.Code != http.StatusOK {
		t.Errorf("GET / is %d, want 200", w.Code)
	}
}
