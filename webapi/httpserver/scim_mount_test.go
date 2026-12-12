package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
)

// scimServer is htcondor-api with SCIM on, an administrator group, and
// (when groups is non-nil) an account database to read live groups from.
func scimServer(t *testing.T, groups *fakeGroups) *Server {
	t.Helper()
	srv, err := NewServer(Config{
		Logger:         newTestLogger(t),
		ScheddName:     "ap.example",
		ScheddAddr:     "127.0.0.1:1",
		EnableMCP:      true,
		OAuth2DBPath:   t.TempDir() + "/oauth2.db",
		OAuth2Issuer:   "http://localhost:8080",
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		UIDDomain:      "example.org",
		SessionTTL:     time.Hour,
		SCIM:           SCIMConfig{Enable: true, Groups: "false", Mirror: "false", MaxResults: 200, MaxStaleness: 30 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.webuiAdminGroups = newGroupSet("condor-admins")
	if groups != nil {
		srv.localIdentity = &localIdentity{groups: groups}
	}
	srv.setupRoutes()
	return srv
}

// mintKey stores an API key and returns its bearer string.
func mintKey(t *testing.T, srv *Server, creator string, scopes []string, service bool, checked time.Time) string {
	t.Helper()
	minted, err := apikey.Mint()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(24 * time.Hour)
	if _, err := srv.apiKeyStore.Insert(context.Background(), minted.KeyID, minted.SecretHash, "k", creator, scopes, &exp, service); err != nil {
		t.Fatal(err)
	}
	if !checked.IsZero() {
		if _, err := srv.apiKeyStore.db.ExecContext(context.Background(),
			`UPDATE api_keys SET entitlements_checked_at = ? WHERE key_id = ?`, checked.UTC(), minted.KeyID); err != nil {
			t.Fatal(err)
		}
	}
	return minted.Full
}

func scimRequest(t *testing.T, srv *Server, method, path, bearer string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	body := ""
	if method == http.MethodPost {
		body = `{"userName":"newuser"}`
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/scim+json")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// The administrator check runs on every request: someone removed from the
// administrator group loses SCIM on their next request, service key or not.
func TestSCIMAdminCheckOnUse(t *testing.T) {
	groups := &fakeGroups{groups: map[string][]string{"root": {"condor-admins"}, "alice": {"users"}}}
	srv := scimServer(t, groups)

	for _, service := range []bool{false, true} {
		groups.groups["root"] = []string{"condor-admins"}
		key := mintKey(t, srv, "root", []string{scopeSCIMRead}, service, time.Time{})
		if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", key, nil); rec.Code != http.StatusOK {
			t.Fatalf("service=%v: an administrator's scim:read key: %d %s", service, rec.Code, rec.Body.String())
		}
		// Read, not write.
		if rec := scimRequest(t, srv, "POST", "/scim/v2/Users", key, nil); rec.Code != http.StatusForbidden {
			t.Errorf("service=%v: a scim:read key wrote: %d", service, rec.Code)
		}
		groups.groups["root"] = []string{"users"}
		if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", key, nil); rec.Code != http.StatusForbidden {
			t.Errorf("service=%v: a key whose creator left the administrator group: %d", service, rec.Code)
		}
	}

	// A key minted by someone who is not an administrator.
	key := mintKey(t, srv, "alice", []string{scopeSCIMWrite}, false, time.Time{})
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", key, nil); rec.Code != http.StatusForbidden {
		t.Errorf("a non-administrator's key: %d", rec.Code)
	}
	// A key with no SCIM scope.
	groups.groups["root"] = []string{"condor-admins"}
	key = mintKey(t, srv, "root", []string{"metrics"}, false, time.Time{})
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", key, nil); rec.Code != http.StatusForbidden {
		t.Errorf("a metrics key: %d", rec.Code)
	}
	// A scim:write key passes on to the directory: with no schedd behind
	// this server that is 503, which is past authorization.
	key = mintKey(t, srv, "root", []string{scopeSCIMWrite}, false, time.Time{})
	if rec := scimRequest(t, srv, "GET", "/scim/v2/Users", key, nil); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("a scim:write key reading with no schedd: %d %s", rec.Code, rec.Body.String())
	}
	// No credential, a bad one, or a session cookie: 401.
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"none":    scimRequest(t, srv, "GET", "/scim/v2/Users", "", nil),
		"bad key": scimRequest(t, srv, "GET", "/scim/v2/Users", "htca-v1-nope.nope", nil),
		"cookie":  scimRequest(t, srv, "GET", "/scim/v2/Users", "", &http.Cookie{Name: "htcondor_session", Value: "x", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}),
	} {
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
}

// Where groups come from the token, the last verification stands within the
// staleness window and not past it.
func TestSCIMAdminCheckWithTokenGroups(t *testing.T) {
	srv := scimServer(t, nil)
	fresh := mintKey(t, srv, "root", []string{scopeSCIMRead}, false, time.Now().Add(-time.Minute))
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", fresh, nil); rec.Code != http.StatusOK {
		t.Errorf("verified a minute ago: %d %s", rec.Code, rec.Body.String())
	}
	stale := mintKey(t, srv, "root", []string{scopeSCIMRead}, true, time.Now().Add(-3*time.Hour))
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", stale, nil); rec.Code != http.StatusForbidden {
		t.Errorf("a service key verified three hours ago, nothing to re-verify with: %d", rec.Code)
	}
	// The token's own groups must still name an administrator group.
	ok, _, _ := srv.scimHolderIsAdmin(t.Context(), "root", time.Now(), []string{"users"})
	if ok {
		t.Error("a token whose groups name no administrator group was admitted")
	}
	ok, _, _ = srv.scimHolderIsAdmin(t.Context(), "root", time.Now(), []string{"condor-admins"})
	if !ok {
		t.Error("a fresh administrator token was refused")
	}
	// No administrator group configured: nobody.
	srv.webuiAdminGroups = newGroupSet("")
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", fresh, nil); rec.Code != http.StatusForbidden {
		t.Errorf("with no administrator group: %d", rec.Code)
	}
}

func TestSCIMNotMountedWhenDisabled(t *testing.T) {
	srv := routedServerForContract(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/scim/v2/Users", nil)
	if _, pattern := srv.mux.Handler(req); strings.HasPrefix(pattern, "/scim") {
		t.Errorf("SCIM is routed with HTTP_API_SCIM_ENABLE off: %s", pattern)
	}
}

// The authorizer itself refuses a credential with no SCIM scope; the SCIM
// handler's own scope check is a second line, not the only one.
func TestSCIMAuthorizerRequiresAScope(t *testing.T) {
	groups := &fakeGroups{groups: map[string][]string{"root": {"condor-admins"}}}
	srv := scimServer(t, groups)
	for scopes, want := range map[string]int{"metrics": http.StatusForbidden, scopeSCIMRead: 0, scopeSCIMWrite: 0} {
		key := mintKey(t, srv, "root", []string{scopes}, false, time.Time{})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/scim/v2/Users", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		caller, err := scimAuthorizer{h: srv.Handler}.Authorize(req)
		switch {
		case want != 0 && (err == nil || err.Status != want):
			t.Errorf("%s: caller %+v err %v, want %d", scopes, caller, err, want)
		case want == 0 && (err != nil || !caller.Read || caller.Write != (scopes == scopeSCIMWrite) || !caller.Constraint || caller.Holder != "root"):
			t.Errorf("%s: caller %+v err %v", scopes, caller, err)
		}
	}
}
