package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// cardTestServer is a routed server with MCP on unless mutate turns it off.
func cardTestServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		Logger:         newTestLogger(t),
		ScheddName:     "ap.example",
		ScheddAddr:     testnet.HangUpAddr(t),
		EnableMCP:      true,
		OAuth2DBPath:   t.TempDir() + "/oauth2.db",
		OAuth2Issuer:   "http://localhost:8080",
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		UIDDomain:      "d",
		SessionTTL:     time.Hour,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.setupRoutes()
	return srv
}

// cardTestGet sends one request through the server's mux.
func cardTestGet(t *testing.T, srv *Server, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func decodeCardBody(t *testing.T, rec *httptest.ResponseRecorder) mcpServerCard {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var card mcpServerCard
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatalf("decoding card: %v\n%s", err, rec.Body.String())
	}
	return card
}

// isRoutedPath reports whether path reaches a handler other than the "/"
// catch-all or the /api/ 404.
func isRoutedPath(t *testing.T, srv *Server, path string) bool {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	_, pattern := srv.mux.Handler(req)
	return pattern != "" && pattern != "/" && pattern != apiNotFoundPattern
}

func TestMCPServerCardSchema(t *testing.T) {
	srv := cardTestServer(t, nil)
	rec := cardTestGet(t, srv, http.MethodGet, "http://ap2001.chtc.wisc.edu/mcp/server-card", nil)
	if got := rec.Header().Get("Content-Type"); got != "application/mcp-server-card+json" {
		t.Errorf("Content-Type = %q", got)
	}
	card := decodeCardBody(t, rec)
	t.Logf("card: %s", rec.Body.String())

	// Required fields and their schema constraints.
	if card.Schema != "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json" {
		t.Errorf("$schema = %q", card.Schema)
	}
	if n := utf8.RuneCountInString(card.Name); n < 3 || n > 200 || !mcpServerCardNamePattern.MatchString(card.Name) {
		t.Errorf("name %q violates the schema", card.Name)
	}
	if card.Name != "edu.wisc.chtc.ap2001/htcondor" {
		t.Errorf("name = %q, want edu.wisc.chtc.ap2001/htcondor", card.Name)
	}
	if card.Version == "" || len(card.Version) > 255 {
		t.Errorf("version = %q", card.Version)
	}
	if n := utf8.RuneCountInString(card.Description); n < 1 || n > 100 {
		t.Errorf("description has %d characters: %q", n, card.Description)
	}
	if n := utf8.RuneCountInString(card.Title); n < 1 || n > 100 {
		t.Errorf("title has %d characters: %q", n, card.Title)
	}
	if card.Title != "HTCondor access point ap.example" {
		t.Errorf("title = %q", card.Title)
	}
	if card.WebsiteURL != "http://ap2001.chtc.wisc.edu" {
		t.Errorf("websiteUrl = %q", card.WebsiteURL)
	}

	// No property outside the schema's.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	allowed := []string{"$schema", "name", "version", "description", "title", "websiteUrl", "repository", "icons", "remotes", "_meta"}
	for k := range raw {
		if !slices.Contains(allowed, k) {
			t.Errorf("card carries %q, which the schema does not define", k)
		}
	}

	if len(card.Remotes) != 1 {
		t.Fatalf("remotes = %+v, want one", card.Remotes)
	}
	remote := card.Remotes[0]
	if remote.Type != "streamable-http" {
		t.Errorf("remote type = %q", remote.Type)
	}
	if remote.URL != card.WebsiteURL+mcpPath {
		t.Errorf("remote url = %q, want %q", remote.URL, card.WebsiteURL+mcpPath)
	}
	if !isRoutedPath(t, srv, strings.TrimPrefix(remote.URL, card.WebsiteURL)) {
		t.Errorf("remote url %s is not routed", remote.URL)
	}
	if !slices.Equal(remote.SupportedProtocolVersions, []string{"2024-11-05"}) {
		t.Errorf("supportedProtocolVersions = %v, want the built-in transport's", remote.SupportedProtocolVersions)
	}
}

func TestMCPServerCardSDKProtocolVersions(t *testing.T) {
	srv := cardTestServer(t, func(c *Config) { c.MCPUseSDKTransport = true })
	card := decodeCardBody(t, cardTestGet(t, srv, http.MethodGet, "http://ap.example.org/mcp/server-card", nil))
	if len(card.Remotes) != 1 || !slices.Equal(card.Remotes[0].SupportedProtocolVersions, mcp.SupportedProtocolVersions()) {
		t.Errorf("remotes = %+v, want the SDK's versions %v", card.Remotes, mcp.SupportedProtocolVersions())
	}
}

func TestMCPServerCardHTTP(t *testing.T) {
	srv := cardTestServer(t, nil)
	const target = "http://ap.example.org/mcp/server-card"
	cors := map[string]string{
		"Access-Control-Allow-Origin":   "*",
		"Access-Control-Allow-Methods":  "GET",
		"Access-Control-Allow-Headers":  "Content-Type, If-None-Match",
		"Access-Control-Expose-Headers": "ETag",
	}
	checkCORS := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		for k, want := range cors {
			if got := rec.Header().Get(k); got != want {
				t.Errorf("%s: %s = %q, want %q", name, k, got, want)
			}
		}
	}

	get := cardTestGet(t, srv, http.MethodGet, target, map[string]string{"Origin": "https://elsewhere.example"})
	checkCORS("GET", get)
	if got := get.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q", got)
	}
	etag := get.Header().Get("ETag")
	if len(etag) < 3 || etag[0] != '"' || etag[len(etag)-1] != '"' {
		t.Fatalf("ETag = %q, want a quoted strong tag", etag)
	}

	head := cardTestGet(t, srv, http.MethodHead, target, nil)
	checkCORS("HEAD", head)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD: status %d, %d body bytes", head.Code, head.Body.Len())
	}
	if head.Header().Get("ETag") != etag {
		t.Errorf("HEAD ETag = %q, GET's %q", head.Header().Get("ETag"), etag)
	}

	opts := cardTestGet(t, srv, http.MethodOptions, target, map[string]string{"Access-Control-Request-Method": "GET"})
	checkCORS("OPTIONS", opts)
	if opts.Code != http.StatusNoContent {
		t.Errorf("OPTIONS status = %d", opts.Code)
	}

	for _, inm := range []string{etag, `W/` + etag, `"other", ` + etag, "*"} {
		nm := cardTestGet(t, srv, http.MethodGet, target, map[string]string{"If-None-Match": inm})
		checkCORS("304", nm)
		if nm.Code != http.StatusNotModified || nm.Body.Len() != 0 {
			t.Errorf("If-None-Match %s: status %d, %d body bytes", inm, nm.Code, nm.Body.Len())
		}
		if nm.Header().Get("ETag") != etag {
			t.Errorf("If-None-Match %s: ETag = %q", inm, nm.Header().Get("ETag"))
		}
	}
	if stale := cardTestGet(t, srv, http.MethodGet, target, map[string]string{"If-None-Match": `"stale"`}); stale.Code != http.StatusOK {
		t.Errorf("a stale If-None-Match got %d", stale.Code)
	}

	post := cardTestGet(t, srv, http.MethodPost, target, nil)
	if post.Code != http.StatusMethodNotAllowed || post.Header().Get("Allow") != "GET, HEAD, OPTIONS" {
		t.Errorf("POST: status %d, Allow %q", post.Code, post.Header().Get("Allow"))
	}

	// A browser navigation still gets the card, not the setup page.
	nav := cardTestGet(t, srv, http.MethodGet, target, map[string]string{"Accept": "text/html", "Sec-Fetch-Mode": "navigate"})
	if nav.Header().Get("Content-Type") != mcpServerCardMediaType {
		t.Errorf("browser navigation got Content-Type %q", nav.Header().Get("Content-Type"))
	}
}

func TestMCPServerCardName(t *testing.T) {
	cases := []struct{ base, want string }{
		{"https://ap2001.chtc.wisc.edu", "edu.wisc.chtc.ap2001/htcondor"},
		{"https://AP40.uw.osg-htc.org:8443", "org.osg-htc.uw.ap40/htcondor"},
		{"https://ap.example.org./", "org.example.ap/htcondor"},
		{"http://localhost:8080", "localhost/htcondor"},
		{"http://192.0.2.10:8080", "192.0.2.10/htcondor"},
		{"http://[2001:db8::1]:8080", "2001-db8--1/htcondor"},
		{"http://[fe80::1%25eth0]:8080", "fe80--1-eth0/htcondor"},
		{"http://under_score.example", "example.under-score/htcondor"},
		{"", "localhost/htcondor"},
		{"http://" + strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 50), ""},
	}
	for _, tc := range cases {
		host, isIP := discoveryHost(tc.base)
		got := mcpServerCardName(host, isIP)
		if !mcpServerCardNamePattern.MatchString(got) || len(got) < 3 || len(got) > 200 {
			t.Errorf("%q: name %q violates the schema", tc.base, got)
		}
		if tc.want != "" && got != tc.want {
			t.Errorf("%q: name = %q, want %q", tc.base, got, tc.want)
		}
	}
}

func TestMCPServerCardVersionString(t *testing.T) {
	for in, want := range map[string]string{"v1.2.3": "1.2.3", "1.2.3": "1.2.3", "dev": "dev", "": "dev", "vNext": "vNext"} {
		if got := mcpServerCardVersion(in); got != want {
			t.Errorf("mcpServerCardVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMCPServerCardLinks(t *testing.T) {
	t.Run("HTTP_API_BASE_URL", func(t *testing.T) {
		srv := cardTestServer(t, func(c *Config) { c.HTTPBaseURL = "https://api.example.org/" })
		card := decodeCardBody(t, cardTestGet(t, srv, http.MethodGet, "http://10.0.0.5:8080/mcp/server-card",
			map[string]string{"X-Forwarded-Host": "ignored.example.com"}))
		if card.WebsiteURL != "https://api.example.org" || card.Remotes[0].URL != "https://api.example.org/mcp" {
			t.Errorf("links = %q, %q", card.WebsiteURL, card.Remotes[0].URL)
		}
		if card.Name != "org.example.api/htcondor" {
			t.Errorf("name = %q", card.Name)
		}
	})
	t.Run("forwarded", func(t *testing.T) {
		srv := cardTestServer(t, nil)
		card := decodeCardBody(t, cardTestGet(t, srv, http.MethodGet, "http://10.0.0.5:8080/mcp/server-card",
			map[string]string{"X-Forwarded-Host": "proxy.example.com", "X-Forwarded-Proto": "https"}))
		if card.WebsiteURL != "https://proxy.example.com" || card.Remotes[0].URL != "https://proxy.example.com/mcp" {
			t.Errorf("links = %q, %q", card.WebsiteURL, card.Remotes[0].URL)
		}
		if card.Name != "com.example.proxy/htcondor" {
			t.Errorf("name = %q", card.Name)
		}
	})
}

func TestAICatalog(t *testing.T) {
	srv := cardTestServer(t, nil)
	rec := cardTestGet(t, srv, http.MethodGet, "https://ap.example.org/.well-known/ai-catalog.json", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	t.Logf("catalog: %s", rec.Body.String())
	if got := rec.Header().Get("Content-Type"); got != "application/ai-catalog+json" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Errorf("Cache-Control = %q", got)
	}
	var cat struct {
		SpecVersion string `json:"specVersion"`
		Host        struct {
			DisplayName string `json:"displayName"`
		} `json:"host"`
		Entries []map[string]string `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cat); err != nil {
		t.Fatal(err)
	}
	if cat.SpecVersion != "0.9" || cat.Host.DisplayName != "HTCondor access point ap.example" {
		t.Errorf("catalog = %+v", cat)
	}
	if len(cat.Entries) != 1 {
		t.Fatalf("entries = %v", cat.Entries)
	}
	e := cat.Entries[0]
	if e["identifier"] != "urn:air:ap.example.org:htcondor:mcp" || e["type"] != "application/mcp-server-card+json" {
		t.Errorf("entry = %v", e)
	}
	if _, ok := e["data"]; ok {
		t.Errorf("entry carries both url and data: %v", e)
	}
	if e["url"] != "https://ap.example.org/mcp/server-card" {
		t.Errorf("entry url = %q", e["url"])
	}
	card := decodeCardBody(t, cardTestGet(t, srv, http.MethodGet, e["url"], nil))
	if card.Remotes[0].URL != "https://ap.example.org/mcp" {
		t.Errorf("the catalog's card names %q", card.Remotes[0].URL)
	}

	if opts := cardTestGet(t, srv, http.MethodOptions, "https://ap.example.org/.well-known/ai-catalog.json", nil); opts.Code != http.StatusNoContent {
		t.Errorf("OPTIONS status = %d", opts.Code)
	}
	if head := cardTestGet(t, srv, http.MethodHead, "https://ap.example.org/.well-known/ai-catalog.json", nil); head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD: status %d, %d body bytes", head.Code, head.Body.Len())
	}
}

func TestMCPDiscoveryDocumentsNeedMCP(t *testing.T) {
	srv := cardTestServer(t, func(c *Config) { c.EnableMCP = false })

	cat := cardTestGet(t, srv, http.MethodGet, "https://ap.example.org/.well-known/ai-catalog.json", nil)
	if cat.Code != http.StatusNotFound || !strings.HasPrefix(cat.Header().Get("Content-Type"), "application/json") {
		t.Errorf("catalog without MCP: status %d, Content-Type %q", cat.Code, cat.Header().Get("Content-Type"))
	}

	card := cardTestGet(t, srv, http.MethodGet, "https://ap.example.org/mcp/server-card", nil)
	if card.Code == http.StatusOK && card.Header().Get("Content-Type") == mcpServerCardMediaType {
		t.Errorf("card served without MCP: %s", card.Body.String())
	}
	if isRoutedPath(t, srv, "/mcp/server-card") {
		t.Error("/mcp/server-card is routed without MCP")
	}
}
