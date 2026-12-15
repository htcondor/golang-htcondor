package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// discoveryServer stands up a routed server. baseURL is HTTP_API_BASE_URL;
// empty makes the documents derive their links from the request.
func discoveryServer(t *testing.T, baseURL string, mcp bool) *Server {
	t.Helper()
	cfg := newTestConfig(t)
	cfg.ScheddName = "ap.example.edu"
	cfg.HTTPBaseURL = baseURL
	cfg.EnableMCP = mcp
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.setupRoutes()
	return srv
}

func getDiscovery(t *testing.T, srv *Server, method, target string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func TestAPICatalogIsRFC9727Linkset(t *testing.T) {
	srv := discoveryServer(t, "https://ap.example.edu/", false)
	rec := getDiscovery(t, srv, http.MethodGet, apiCatalogPath, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", apiCatalogPath, rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Content-Type"),
		`application/linkset+json; profile="https://www.rfc-editor.org/info/rfc9727"`; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if got := rec.Header().Get("Link"); got != `</.well-known/api-catalog>; rel="api-catalog"` {
		t.Errorf("Link = %q", got)
	}

	var doc struct {
		Linkset []map[string]json.RawMessage `json:"linkset"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, rec.Body.String())
	}
	if len(doc.Linkset) != 1 {
		t.Fatalf("linkset has %d contexts, want 1", len(doc.Linkset))
	}
	ctx := doc.Linkset[0]
	var anchor string
	_ = json.Unmarshal(ctx["anchor"], &anchor)
	if anchor != "https://ap.example.edu/api/v1" {
		t.Errorf("anchor = %q; the configured base URL's trailing slash must not double", anchor)
	}
	hrefs := func(rel string) []string {
		var targets []linkTarget
		if err := json.Unmarshal(ctx[rel], &targets); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		var out []string
		for _, l := range targets {
			out = append(out, l.Href)
		}
		return out
	}
	for rel, want := range map[string]string{
		"service-desc": "https://ap.example.edu/openapi.json",
		"service-doc":  "https://ap.example.edu/llms.txt",
		"status":       "https://ap.example.edu/healthz",
	} {
		if got := hrefs(rel); !slices.Contains(got, want) {
			t.Errorf("%s = %v, want it to include %s", rel, got, want)
		}
	}
}

// Every link the catalog hands out has to be something this server
// answers, or the catalog sends a client to the SPA catch-all.
func TestAPICatalogLinksAreRouted(t *testing.T) {
	srv := discoveryServer(t, "https://ap.example.edu", false)
	for _, ctx := range apiCatalogFor("").Linkset {
		for _, targets := range [][]linkTarget{ctx.ServiceDesc, ctx.ServiceDoc, ctx.Status} {
			for _, l := range targets {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, l.Href, nil)
				if _, pattern := srv.mux.Handler(req); pattern == "" || pattern == "/" || pattern == apiNotFoundPattern {
					t.Errorf("the catalog links %s, which no route serves", l.Href)
				}
			}
		}
	}
}

// RFC 9727 section 2: HEAD answers with the api-catalog Link header.
func TestAPICatalogHead(t *testing.T) {
	srv := discoveryServer(t, "", false)
	rec := getDiscovery(t, srv, http.MethodHead, apiCatalogPath, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD: %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Link"), `rel="api-catalog"`) {
		t.Errorf("HEAD carries no api-catalog Link header: %q", rec.Header().Get("Link"))
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD wrote a body of %d bytes", rec.Body.Len())
	}
}

func TestDiscoveryRefusesOtherMethods(t *testing.T) {
	srv := discoveryServer(t, "", false)
	for _, path := range []string{apiCatalogPath, llmsTxtPath} {
		rec := getDiscovery(t, srv, http.MethodPost, path, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want 405", path, rec.Code)
		}
		if rec.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("POST %s: Allow = %q", path, rec.Header().Get("Allow"))
		}
	}
}

// With no HTTP_API_BASE_URL the links name the host the caller reached,
// as the proxy forwarded it.
func TestDiscoveryDerivesBaseFromRequest(t *testing.T) {
	srv := discoveryServer(t, "", false)
	rec := getDiscovery(t, srv, http.MethodGet, llmsTxtPath, func(r *http.Request) {
		r.Host = "internal:8080"
		r.Header.Set("X-Forwarded-Host", "ap.example.org")
		r.Header.Set("X-Forwarded-Proto", "https")
	})
	if !strings.Contains(rec.Body.String(), "(https://ap.example.org/openapi.json)") {
		t.Errorf("llms.txt does not link the forwarded host:\n%s", rec.Body.String())
	}
}

func TestLLMsTxt(t *testing.T) {
	srv := discoveryServer(t, "https://ap.example.edu", true)
	rec := getDiscovery(t, srv, http.MethodGet, llmsTxtPath, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", llmsTxtPath, rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("llms.txt is not readable cross-origin")
	}
	body := rec.Body.String()
	// llms.txt's one required element is the H1 title, first.
	if !strings.HasPrefix(body, "# HTCondor access point ap.example.edu\n") {
		t.Errorf("llms.txt does not open with its title:\n%s", body[:min(len(body), 200)])
	}
	for _, want := range []string{
		"\n> ",                                  // the summary blockquote
		"(https://ap.example.edu/openapi.json)", // absolute links
		"(https://ap.example.edu/mcp)",          // MCP is on
		"## The REST API",                       // the shared guide
		"PUT /api/v1/jobs/{id}/input",           // ...including its traps
		"## Where the job's output goes",        // and the submit-file rule
	} {
		if !strings.Contains(body, want) {
			t.Errorf("llms.txt lacks %q", want)
		}
	}
}

func TestLLMsTxtOmitsMCPWhenOff(t *testing.T) {
	srv := discoveryServer(t, "https://ap.example.edu", false)
	body := getDiscovery(t, srv, http.MethodGet, llmsTxtPath, nil).Body.String()
	if strings.Contains(body, "/mcp)") {
		t.Error("llms.txt links an MCP endpoint this server does not serve")
	}
}
