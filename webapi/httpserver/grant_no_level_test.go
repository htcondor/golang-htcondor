package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/siteagent"
)

// newGrantGateServer is a routed server with this server's OAuth2
// provider, a signing key and site agents on, for walking the routes
// with an OAuth2 bearer.
func newGrantGateServer(t *testing.T) *Server {
	t.Helper()
	srv, err := NewServer(Config{
		Logger:         newTestLogger(t),
		ScheddName:     "ap.example",
		ScheddAddr:     testnet.HangUpAddr(t),
		EnableMCP:      true,
		OAuth2DBPath:   t.TempDir() + "/oauth2.db",
		OAuth2Issuer:   "http://localhost:8080",
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		UIDDomain:      "ap.example",
		SessionTTL:     time.Hour,
		SiteAgent:      SiteAgentConfig{Enabled: true, Groups: "*", ClaimWait: time.Second, Lease: 30 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.oauth2Provider.Close() })
	srv.setupRoutes()
	return srv
}

func serveBearer(t *testing.T, srv *Server, bearer, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// noLevelSuccessAllowed are the routes that may answer a bearer whose
// grant holds no HTCondor level with a 2xx: whoami, which says who the
// caller is or that it is nobody; the web UI's session endpoints, which
// read only the browser session and answer a bearer as nobody; and routes
// that serve anybody.
func noLevelSuccessAllowed(path string) bool {
	switch path {
	case "/api/v1/whoami", "/api/v1/auth/me", "/api/v1/auth/logout",
		"/api/v1/chat/info", "/openapi.json", "/docs", "/docs/oauth2-redirect",
		apiCatalogPath, llmsTxtPath, brandingPath, siteagent.PathInstallScript, siteagent.PathManifest:
		return true
	}
	// Not under /api/: the web UI, OAuth2 and discovery documents, health
	// and metrics. None of them acts for the bearer.
	return !strings.HasPrefix(path, "/api/")
}

// TestGrantWithNoLevelReachesNothing walks every route with an access
// token whose grant holds no HTCondor level -- openid and the profile
// scopes, nothing else -- and requires that nothing under /api/ answers
// it with success, beyond whoami and the routes that serve anybody, and
// that no HTCondor credential is minted for it on the way.
func TestGrantWithNoLevelReachesNothing(t *testing.T) {
	for _, scopes := range [][]string{
		{"openid"},
		{"openid", "offline_access", "profile", "email"},
	} {
		t.Run(strings.Join(scopes, "+"), func(t *testing.T) {
			srv := newGrantGateServer(t)
			if len(srv.routePatterns) < 60 {
				t.Fatalf("only %d routes recorded; the walk would prove little", len(srv.routePatterns))
			}
			bearer := mintRESTAccessToken(t, srv.Handler, "alice", scopes)

			var paths []string
			for _, p := range srv.routePatterns {
				paths = append(paths, p)
				if strings.HasSuffix(p, "/") {
					paths = append(paths, p+"x", p+"1.0", p+"x/jobs/k")
				}
			}
			paths = append(paths, siteagent.PathClusterJobsStatus, siteagent.PathTransfersWanted)
			checked := 0
			for _, path := range paths {
				for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
					rec := serveBearer(t, srv, bearer, method, path, "{}")
					checked++
					if rec.Code >= 200 && rec.Code < 300 && !noLevelSuccessAllowed(path) {
						t.Errorf("%s %s = %d for a grant of %q; want a refusal", method, path, rec.Code, scopes)
					}
				}
			}
			if checked < 400 {
				t.Errorf("only %d requests checked", checked)
			}
			if entry, ok := srv.tokenCache.Get(bearer); ok && entry.CondorCredential != "" {
				t.Errorf("an HTCondor credential was minted for a grant of %q", scopes)
			}
		})
	}
}

// TestReadGrantOnClusterAndAnnexRoutes: the cluster and annex handlers
// answer from this server's own database, so the scope gate is what holds
// a read grant to reads there.
func TestReadGrantOnClusterAndAnnexRoutes(t *testing.T) {
	srv := newGrantGateServer(t)
	bearer := mintRESTAccessToken(t, srv.Handler, "alice", []string{"openid", "mcp:read"})

	for _, c := range []struct{ method, path string }{
		{http.MethodPut, siteagent.PathClusters + "/x/jobs/k"},
		{http.MethodDelete, siteagent.PathClusters + "/x/jobs/k"},
		{http.MethodDelete, siteagent.PathClusters + "/x"},
		{http.MethodDelete, annexPath + "/1.0"},
		{http.MethodPost, annexPath},
	} {
		if rec := serveBearer(t, srv, bearer, c.method, c.path, "{}"); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d for mcp:read, want 403: %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	if rec := serveBearer(t, srv, bearer, http.MethodGet, siteagent.PathClusters, ""); rec.Code != http.StatusOK {
		t.Errorf("GET %s = %d for mcp:read, want 200: %s", siteagent.PathClusters, rec.Code, rec.Body.String())
	}
	// The bulk status read is a POST only for its body.
	rec := serveBearer(t, srv, bearer, http.MethodPost, siteagent.PathClusterJobsStatus, `{"ids":[]}`)
	if rec.Code != http.StatusOK {
		t.Errorf("POST %s = %d for mcp:read, want 200: %s", siteagent.PathClusterJobsStatus, rec.Code, rec.Body.String())
	}
}

// TestForwardedIDTokenOnClusterJobsStatus: a forwarded HTCondor IDTOKEN,
// which is how the GAHP authenticates, has no grant scopes and passes
// the gate.
func TestForwardedIDTokenOnClusterJobsStatus(t *testing.T) {
	srv := newGrantGateServer(t)
	bearer := identifiedBearer(t, srv.Handler)
	rec := serveBearer(t, srv, bearer, http.MethodPost, siteagent.PathClusterJobsStatus, `{"ids":[]}`)
	if rec.Code != http.StatusOK {
		t.Errorf("POST %s = %d for a forwarded IDTOKEN, want 200: %s",
			siteagent.PathClusterJobsStatus, rec.Code, rec.Body.String())
	}
}

// TestGrantWithNoLevelRefusedByTheScopeGate: on these routes the scope
// gate, not a failed mint further in, is what refuses a grant that holds
// no HTCondor level.
func TestGrantWithNoLevelRefusedByTheScopeGate(t *testing.T) {
	srv := newGrantGateServer(t)
	bearer := mintRESTAccessToken(t, srv.Handler, "alice", []string{"openid", "profile", "email"})
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/version"},
		{http.MethodGet, "/api/v1/ssh/ca"},
		{http.MethodPost, "/api/v1/ssh/certificate"},
		{http.MethodGet, siteagent.PathClusters},
		{http.MethodGet, siteagent.PathClusters + "/x"},
		{http.MethodPost, siteagent.PathClusterJobsStatus},
		{http.MethodGet, annexPath},
		{http.MethodGet, annexPath + "/clusters"},
	} {
		rec := serveBearer(t, srv, bearer, c.method, c.path, "{}")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "scope") {
			t.Errorf("%s %s = %d %s; want the scope gate's 403", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

// whoami answers a grant holding no HTCondor level from the grant: the
// user, with nothing minted, no collector or schedd asked and no
// credential cached. The same server answering a grant with a level does
// all of that, which is what shows the counters work.
func TestWhoAmIAnswersGrantWithNoLevelFromTheGrant(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.EnableMCP = true
	cfg.OAuth2Issuer = "https://api.example.org"
	cfg.TrustDomain = testTrustDomain
	cfg.SigningKeyPath = writeTestSigningKey(t)
	cfg.UIDDomain = "example.org"
	cfg.ScheddName = ""
	cfg.ScheddAddr = thisAPSchedd
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.oauth2Provider.Close() })
	q := &countingQuery{coll: sharedCollector(t)}
	s.scheddNameQuery = q.query
	s.setupRoutes()

	whoamiAs := func(bearer string) WhoAmIResponse {
		t.Helper()
		rec := serveBearer(t, s, bearer, http.MethodGet, "/api/v1/whoami", "")
		var out WhoAmIResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("whoami = %d %s", rec.Code, rec.Body.String())
		}
		return out
	}

	readTok := mintRESTAccessToken(t, s.Handler, "alice", []string{"openid", "mcp:read"})
	if got := whoamiAs(readTok); !got.Authenticated || got.Schedd != thisAPHost {
		t.Fatalf("control, an mcp:read grant: %+v", got)
	}
	if entry, ok := s.tokenCache.Get(readTok); !ok || entry.CondorCredential == "" || q.calls == 0 {
		t.Fatalf("control: cached %v, collector calls %d", ok, q.calls)
	}
	calls := q.calls

	for _, scopes := range [][]string{{"openid"}, {"openid", "offline_access", "profile", "email"}} {
		tok := mintRESTAccessToken(t, s.Handler, "alice", scopes)
		got := whoamiAs(tok)
		if !got.Authenticated || got.User != "alice" || got.Schedd != "" || got.Assignment != nil {
			t.Errorf("grant of %q: %+v", scopes, got)
		}
		if entry, ok := s.tokenCache.Get(tok); ok && entry.CondorCredential != "" {
			t.Errorf("grant of %q: whoami minted a credential", scopes)
		}
	}
	if q.calls != calls {
		t.Errorf("whoami for grants with no level asked the collector %d times", q.calls-calls)
	}

	// Nothing to mint with, and the answer is the same.
	s.signingKeyPath = ""
	tok := mintRESTAccessToken(t, s.Handler, "alice", []string{"openid"})
	if got := whoamiAs(tok); !got.Authenticated || got.User != "alice" {
		t.Errorf("openid grant with no signing key: %+v", got)
	}
	// A grant with a level is not answered from the grant when its
	// credential cannot be minted: whoami reports what REST would do.
	readTok = mintRESTAccessToken(t, s.Handler, "alice", []string{"openid", "mcp:read"})
	if got := whoamiAs(readTok); got.Authenticated {
		t.Errorf("mcp:read grant with no signing key: %+v", got)
	}
}
