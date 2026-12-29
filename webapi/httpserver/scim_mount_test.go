package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
)

// scimServer is htcondor-api with SCIM on, an administrator group, and
// (when groups is non-nil) an account database to read live groups from.
func scimServer(t *testing.T, groups *fakeGroups) *Server {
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
	// A user-record oracle vouching that the creator is an active user
	// says nothing about administrator membership: still refused.
	srv.revocationOracles = []RevocationOracle{activeOracle{}}
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", stale, nil); rec.Code != http.StatusForbidden {
		t.Errorf("an oracle answering Active admitted a stale key: %d", rec.Code)
	}
	// An OAuth2 token: its grant's groups must name the administrator
	// group; with none, or with no live source, it is refused.
	for _, c := range []struct {
		groups []string
		want   bool
	}{{[]string{"condor-admins"}, true}, {[]string{"users"}, false}, {nil, false}} {
		ok, _, why := srv.scimHolderIsAdmin(t.Context(), scimOAuth2, "root", time.Time{}, c.groups)
		if ok != c.want {
			t.Errorf("token groups %v: admitted %v (%s)", c.groups, ok, why)
		}
	}
	// The access token's issue time is not a membership verification.
	if ok, _, _ := srv.scimHolderIsAdmin(t.Context(), scimOAuth2, "root", time.Now(), nil); ok {
		t.Error("a fresh token with no groups was admitted")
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

// activeOracle vouches for every user.
type activeOracle struct{}

func (activeOracle) Name() string { return "active" }
func (activeOracle) Check(context.Context, string, []string) (ReauthDecision, error) {
	return ReauthDecision{Status: UserStatusActive}, nil
}

// A key carrying a SCIM scope must expire, within the maximum lifetime.
func TestSCIMKeyExpiry(t *testing.T) {
	groups := &fakeGroups{groups: map[string][]string{"root": {"condor-admins"}}}
	srv := scimServer(t, groups)
	minted, err := apikey.Mint()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.apiKeyStore.Insert(context.Background(), minted.KeyID, minted.SecretHash, "k", "root",
		[]string{scopeSCIMRead}, nil, false); err != nil {
		t.Fatal(err)
	}
	if rec := scimRequest(t, srv, "GET", "/scim/v2/ServiceProviderConfig", minted.Full, nil); rec.Code != http.StatusForbidden {
		t.Errorf("a SCIM key with no expiry: %d", rec.Code)
	}
	now := time.Now()
	long := now.Add(DefaultSCIMAPIKeyMaxLifetime + time.Hour)
	ok := now.Add(DefaultSCIMAPIKeyMaxLifetime - time.Hour)
	if validateSCIMKeyExpiry([]string{scopeSCIMWrite}, now, &long, DefaultSCIMAPIKeyMaxLifetime) == nil {
		t.Error("a SCIM key living longer than the maximum was accepted")
	}
	if validateSCIMKeyExpiry([]string{scopeSCIMWrite}, now, nil, DefaultSCIMAPIKeyMaxLifetime) == nil {
		t.Error("a SCIM key with no expiry was accepted")
	}
	if err := validateSCIMKeyExpiry([]string{scopeSCIMWrite}, now, &ok, DefaultSCIMAPIKeyMaxLifetime); err != nil {
		t.Errorf("a SCIM key within the maximum: %v", err)
	}
	if err := validateSCIMKeyExpiry([]string{"metrics"}, now, nil, DefaultSCIMAPIKeyMaxLifetime); err != nil {
		t.Errorf("a non-SCIM key: %v", err)
	}
}

// A SCIM grant is for SCIM only: mixing with any scope but openid is
// refused.
func TestSCIMScopeMixing(t *testing.T) {
	for scopes, want := range map[string]bool{
		"scim:read":                      false,
		"openid scim:read scim:write":    false,
		"scim:read mcp:read":             true,
		"scim:write offline_access":      true,
		"scim:read condor:/READ":         true,
		"mcp:read mcp:write":             false,
		"anyuser:read scim:write openid": true,
	} {
		if got := scimScopeMixError(strings.Fields(scopes)); got != want {
			t.Errorf("%q: mix error %v, want %v", scopes, got, want)
		}
	}
}

// Protected accounts: root, condor, QUEUE_SUPER_USERS, OAuth2 service
// subjects, and the configured patterns.
func TestSCIMProtectedAccounts(t *testing.T) {
	srv := scimServer(t, nil)
	srv.scimConfig.ProtectedUsers = []string{"svc-*", "*@example.org-not"}
	for id, want := range map[string]bool{"root": true, "condor": true, "svc-backup": true, "alice": false} {
		if got := srv.scimProtected(t.Context(), id) != ""; got != want {
			t.Errorf("%s protected = %v, want %v", id, got, want)
		}
	}
	if _, err := srv.oauth2Provider.GetStorage().GetDB().ExecContext(context.Background(),
		`INSERT INTO oauth2_clients (id, client_secret, redirect_uris, grant_types, response_types, scopes, public, service_subject)
		 VALUES ('svc', '', '[]', '[]', '[]', '[]', 0, 'robot@example.org')`); err != nil {
		t.Skipf("cannot insert a client row directly: %v", err)
	}
	if srv.scimProtected(t.Context(), "robot") == "" {
		t.Error("an OAuth2 client's service subject is not protected")
	}
}

// The mix refusal at the token and device endpoints.
func TestSCIMScopeMixRefusedAtEndpoints(t *testing.T) {
	srv := scimServer(t, nil)
	for _, path := range []string{srv.oauth2EndpointPath("token"), srv.oauth2EndpointPath("device/authorize")} {
		form := url.Values{"grant_type": {"client_credentials"}, "client_id": {placementClientID}, "scope": {"scim:read mcp:read"}}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_scope") {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

// A client registered for SCIM and other scopes cannot get both in one
// token: the token endpoint refuses the mix.
func TestSCIMScopeMixRefusedForRegisteredClient(t *testing.T) {
	srv := scimServer(t, nil)
	c, err := srv.createOAuth2Client(t.Context(), clientCreateSpec{
		Name: "mixed", GrantTypes: []string{"client_credentials"}, Scopes: []string{scopeSCIMRead, "mcp:read"},
		Origin: ClientOriginAdmin, ServiceSubject: "robot",
	})
	if err != nil {
		t.Fatalf("createOAuth2Client: %v", err)
	}
	try := func(scope string) *httptest.ResponseRecorder {
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {scope}}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, srv.oauth2EndpointPath("token"), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(c.ID, c.Secret)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	if rec := try("scim:read mcp:read"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "SCIM scopes cannot be combined") {
		t.Errorf("mixed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := try("mcp:read"); strings.Contains(rec.Body.String(), "SCIM scopes cannot be combined") {
		t.Errorf("mcp:read alone was refused as a mix: %s", rec.Body.String())
	}
}
