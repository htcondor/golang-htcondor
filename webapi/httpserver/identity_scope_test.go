package httpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ory/fosite"

	"github.com/htcondor/golang-htcondor/webapi/mcpserver"
)

const (
	iriClientName    = "IRI Facility API (iri.example.edu)"
	iriRedirect      = "https://iri.example.edu/login/callback"
	iriVerifier      = "an-iri-code-verifier-long-enough-for-pkce-0123456789"
	identityDenyText = "This token can only be used to ask who you are"
)

// identityServer is a server with this server's OAuth2 provider, MCP, the web
// UI and the placement routes, and an admin group (condor-admins).
func identityServer(t *testing.T) *onboardingServer {
	t.Helper()
	return placementOAuthServerWith(t, newOnboardFake(), true, true)
}

// mintGrantToken issues a real access token whose stored grant is exactly
// scopes, for subject, under client iri-test-client.
func mintGrantToken(t *testing.T, h *Handler, subject string, scopes ...string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := h.oauth2Provider.GetStorage().GetDB().ExecContext(ctx,
		`INSERT OR IGNORE INTO oauth2_clients (id, client_secret, redirect_uris, grant_types, response_types, scopes, public)
		 VALUES ('iri-test-client', '', '[]', '["authorization_code"]', '["code"]', '[]', 1)`); err != nil {
		t.Fatalf("seed client: %v", err)
	}
	session := DefaultOpenIDConnectSession(subject)
	ar := fosite.NewAccessRequest(session)
	ar.Client = &fosite.DefaultClient{ID: "iri-test-client"}
	ar.GrantedScope = fosite.Arguments(scopes)
	setStandardTokenExpiries(ctx, h.oauth2Provider.config, session)
	strategy := h.oauth2Provider.GetStrategy()
	tok, _, err := strategy.GenerateAccessToken(ctx, ar)
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}
	if err := h.oauth2Provider.GetStorage().CreateAccessTokenSession(ctx,
		strategy.AccessTokenSignature(ctx, tok), ar); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}
	return tok
}

// whoamiBody calls GET /api/v1/whoami through the whole server with
// authorization as the Authorization header, and decodes the answer.
func whoamiBody(t *testing.T, h http.Handler, authorization string) WhoAmIResponse {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", authorization)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out WhoAmIResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("whoami = %d %s", rec.Code, rec.Body.String())
	}
	return out
}

func TestIdentityScopeMixError(t *testing.T) {
	for _, tc := range []struct {
		scopes []string
		mixed  bool
	}{
		{nil, false},
		{[]string{"openid", "mcp:read"}, false},
		{[]string{identityScope}, false},
		{[]string{"openid", identityScope}, false},
		{[]string{identityScope, "mcp:read"}, true},
		{[]string{identityScope, "offline_access"}, true},
		{[]string{identityScope, "profile"}, true},
		{[]string{identityScope, idTokenScope}, true},
		{[]string{identityScope, placementScope}, true},
		{[]string{identityScope, "condor:/READ"}, true},
	} {
		if got := identityScopeMixError(tc.scopes); got != tc.mixed {
			t.Errorf("identityScopeMixError(%v) = %v, want %v", tc.scopes, got, tc.mixed)
		}
	}
}

// The scope is registrable and granted to any signed-in user, but not
// advertised.
func TestIdentityScopeRegistrableNotAdvertised(t *testing.T) {
	s := identityServer(t)
	if !supportedClientScopes[identityScope] {
		t.Error("a client cannot be registered for the identity scope")
	}
	if slices.Contains(s.advertisedScopes(), identityScope) || slices.Contains(oauth2AdvertisedScopes, identityScope) {
		t.Error("the identity scope is advertised")
	}
	if got := s.getScopesForGroups("alice", nil, []string{identityScope}); !slices.Equal(got, []string{identityScope}) {
		t.Errorf("getScopesForGroups = %v", got)
	}
}

// The table-driven confinement check: a bearer holding the identity scope is
// refused with 403 on every route the router serves, in every method, except
// GET /api/v1/whoami.
func TestIdentityBearerIsRefusedEverywhereElse(t *testing.T) {
	for _, grant := range [][]string{{identityScope}, {"openid", identityScope}} {
		t.Run(strings.Join(grant, "+"), func(t *testing.T) {
			s := identityServer(t)
			// A real local user: the gate, not an empty subject, is what
			// keeps the token out.
			access := mintGrantToken(t, s.Handler, "alice", grant...)

			paths := []string{
				"/api/v1/jobs", "/api/v1/jobs/1.0", "/api/v1/templates", "/api/v1/ssh/certificate",
				"/mcp", "/mcp/message", "/api/v1/placement/me", "/api/v1/placement/me/token",
				"/api/v1/whoami/", "/api/v1/auth/me", "/api/v1/version",
			}
			for _, p := range s.routePatterns {
				paths = append(paths, p)
				if strings.HasSuffix(p, "/") {
					paths = append(paths, p+"x", p+"1.0/stdout")
				}
			}
			if len(s.routePatterns) < 100 {
				t.Fatalf("only %d routes registered", len(s.routePatterns))
			}
			methods := []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
			refused, allowed := 0, 0
			for _, path := range paths {
				for _, method := range methods {
					for _, scheme := range []string{"Bearer ", "bearer ", "BEARER  "} {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader([]byte("{}")))
						req.Header.Set("Authorization", scheme+access)
						req.Header.Set("Content-Type", "application/json")
						req.Header.Set("Accept", mcpserver.AcceptHeader)
						rec := httptest.NewRecorder()
						s.ServeHTTP(rec, req)
						cancel()
						if method == http.MethodGet && path == "/api/v1/whoami" {
							allowed++
							var who WhoAmIResponse
							if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &who) != nil ||
								!who.Authenticated || who.User != "alice" {
								t.Errorf("%s %s with %q = %d %s, want alice", method, path, scheme, rec.Code, rec.Body.String())
							}
							continue
						}
						refused++
						if rec.Code != http.StatusForbidden || (method != http.MethodHead && !strings.Contains(rec.Body.String(), identityDenyText)) {
							t.Errorf("%s %s with %q = %d %s, want the gate's 403", method, path, scheme, rec.Code, rec.Body.String())
						}
					}
				}
			}
			if allowed != 3 || refused < 3000 {
				t.Errorf("checked %d refused and %d allowed requests", refused, allowed)
			}
			// Nothing the gate refused was given a credential.
			if _, ok := s.tokenCache.Get(access); ok {
				t.Error("the identity bearer was cached as an authenticated caller")
			}
		})
	}
}

// The placement scope goes through the same gate, with the same reading of
// the Authorization scheme.
func TestPlacementBearerGateReadsSchemeCaseInsensitively(t *testing.T) {
	s := identityServer(t)
	access := mintGrantToken(t, s.Handler, "alice", placementScope)
	for _, scheme := range []string{"Bearer ", "bearer ", "BeArEr "} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", scheme+access)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", mcpserver.AcceptHeader)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "placement token") {
			t.Errorf("placement bearer with %q on /mcp = %d %s", scheme, rec.Code, rec.Body.String())
		}
	}
}

// Asking for the identity scope with anything but openid is refused, at the
// authorization, device and token endpoints alike, even for a client
// registered for every scope asked for.
func TestIdentityScopeCannotBeMixed(t *testing.T) {
	s := identityServer(t)
	const clientID = "iri-mixed-client"
	if err := s.oauth2Provider.GetStorage().CreateClient(context.Background(), &fosite.DefaultClient{
		ID:            clientID,
		RedirectURIs:  []string{iriRedirect},
		GrantTypes:    []string{"authorization_code", "refresh_token", deviceCodeGrant},
		ResponseTypes: []string{"code"},
		Scopes:        []string{"openid", "profile", "offline_access", "mcp:read", identityScope},
		Public:        true,
	}); err != nil {
		t.Fatal(err)
	}
	alice := s.userCookie(t, "alice", "")
	authorize := func(scope string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet,
			s.oauth2EndpointPath("authorize")+"?"+pkceAuthorizeQuery(clientID, scope, "st-"+strings.ReplaceAll(scope, " ", "-")).Encode(), nil)
		req.AddCookie(alice)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	for _, scope := range []string{
		identityScope + " mcp:read", "mcp:read " + identityScope, identityScope + " offline_access",
		"openid profile " + identityScope, identityScope + " " + idTokenScope,
	} {
		if rec := authorize(scope); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_scope") {
			t.Errorf("authorize %q = %d %s %q", scope, rec.Code, rec.Body.String(), rec.Header().Get("Location"))
		}
		rec := s.form(t, nil, s.oauth2EndpointPath("device/authorize"), url.Values{"client_id": {clientID}, "scope": {scope}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_scope") {
			t.Errorf("device authorize %q = %d %s", scope, rec.Code, rec.Body.String())
		}
		rec = s.form(t, nil, s.oauth2EndpointPath("token"), url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"x"}, "client_id": {clientID}, "scope": {scope},
		})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_scope") {
			t.Errorf("token %q = %d %s", scope, rec.Code, rec.Body.String())
		}
	}
	// Scopes are split on any run of spaces, at the device endpoint as at
	// the others.
	if rec := s.form(t, nil, s.oauth2EndpointPath("device/authorize"),
		url.Values{"client_id": {clientID}, "scope": {"openid  " + identityScope}}); rec.Code != http.StatusOK {
		t.Errorf("device authorize with a double space: %d %s", rec.Code, rec.Body.String())
	}
	// Alone, or with openid, it reaches the consent page.
	for _, scope := range []string{identityScope, "openid " + identityScope} {
		rec := authorize(scope)
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || !strings.Contains(loc, "consent") {
			t.Errorf("authorize %q = %d %s %q", scope, rec.Code, rec.Body.String(), loc)
		}
	}
}

// pkceAuthorizeQuery is an authorization request for the IRI redirect URI,
// with an S256 challenge for iriVerifier.
func pkceAuthorizeQuery(clientID, scope, state string) url.Values {
	sum := sha256.Sum256([]byte(iriVerifier))
	return url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {iriRedirect},
		"scope": {scope}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
}

// whoami answers an identity grant from the grant alone: nothing minted, no
// collector or schedd asked, no credential cached. The same server answering
// a grant with an HTCondor level does all three, which is what shows the
// counters work.
func TestIdentityWhoAmIMintsNothingAndAsksNoSchedd(t *testing.T) {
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
	q := &countingQuery{coll: sharedCollector(t)}
	s.scheddNameQuery = q.query
	s.setupRoutes()

	// The control: a grant with a level is minted for and names the schedd.
	readTok := mintGrantToken(t, s.Handler, "alice", "openid", "mcp:read")
	if got := whoamiBody(t, s, "Bearer "+readTok); !got.Authenticated || got.Schedd != thisAPHost {
		t.Fatalf("mcp:read grant: %+v", got)
	}
	if _, ok := s.tokenCache.Get(readTok); !ok || q.calls == 0 {
		t.Fatalf("control: cached %v, collector calls %d", ok, q.calls)
	}
	calls := q.calls

	// A grant that holds no HTCondor level is answered as an identity
	// grant is.
	openidTok := mintGrantToken(t, s.Handler, "alice", "openid")
	if got := whoamiBody(t, s, "Bearer "+openidTok); !got.Authenticated || got.User != "alice" || got.Schedd != "" || got.Assignment != nil {
		t.Errorf("openid grant: %+v", got)
	}
	if q.calls != calls {
		t.Errorf("whoami for an openid grant asked the collector %d times", q.calls-calls)
	}
	if entry, ok := s.tokenCache.Get(openidTok); ok && entry.CondorCredential != "" {
		t.Error("whoami minted a credential for an openid grant")
	}

	identityTok := mintGrantToken(t, s.Handler, "alice", identityScope)
	got := whoamiBody(t, s, "Bearer "+identityTok)
	if !got.Authenticated || got.User != "alice" || got.Schedd != "" || got.Assignment != nil {
		t.Errorf("identity grant: %+v", got)
	}
	if q.calls != calls {
		t.Errorf("whoami for an identity grant asked the collector %d times", q.calls-calls)
	}
	if _, ok := s.tokenCache.Get(identityTok); ok {
		t.Error("whoami cached the identity bearer with a credential")
	}

	// Nothing to mint with, and the answer is the same.
	s.signingKeyPath = ""
	if got := whoamiBody(t, s, "Bearer "+identityTok); !got.Authenticated || got.User != "alice" {
		t.Errorf("identity grant with no signing key: %+v", got)
	}
	if got := whoamiBody(t, s, "Bearer "+openidTok); !got.Authenticated || got.User != "alice" {
		t.Errorf("openid grant with no signing key: %+v", got)
	}
}

// Every path that mints an HTCondor IDTOKEN refuses an identity grant.
func TestIdentityGrantMintsNoHTCondorToken(t *testing.T) {
	s := identityServer(t)
	s.signingKeyPath = writeTestSigningKey(t)
	s.trustDomain = testTrustDomain
	s.uidDomain = "ap.example"
	for _, scopes := range [][]string{{identityScope}, {"openid", identityScope}, {identityScope, "mcp:write"}} {
		if tok, err := s.generateGrantHTCondorToken("alice", "", scopes); !errors.Is(err, errIdentityGrantConfined) {
			t.Errorf("minted for %v: %q %v", scopes, tok, err)
		}
	}
	// The control: the same server mints for an ordinary grant.
	if _, err := s.generateGrantHTCondorToken("alice", "", []string{"mcp:read"}); err != nil {
		t.Fatalf("control: %v", err)
	}

	// The REST authentication path refuses the bearer outright, before it
	// caches it or tries to mint (a failed mint would be wrapped), and
	// does not cache it.
	access := mintGrantToken(t, s.Handler, "alice", identityScope)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	if _, err := s.createAuthenticatedContext(req); !errors.Is(err, errIdentityGrantConfined) || strings.Contains(err.Error(), "mint") {
		t.Errorf("createAuthenticatedContext: %v", err)
	}
	if _, ok := s.tokenCache.Get(access); ok {
		t.Error("the identity bearer was cached")
	}
}

// A grant that names nobody -- the shape of anything a placement-only session
// could hold -- answers authenticated: false. A placement-only session cannot
// reach the authorization endpoint to make one in the first place.
func TestIdentityGrantNamingNobody(t *testing.T) {
	s := identityServer(t)
	access := mintGrantToken(t, s.Handler, "", identityScope)
	if got := whoamiBody(t, s, "Bearer "+access); got.Authenticated || got.User != "" {
		t.Errorf("a grant naming nobody: %+v", got)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet,
		s.oauth2EndpointPath("authorize")+"?"+pkceAuthorizeQuery("anything", identityScope, "st").Encode(), nil)
	req.AddCookie(s.placementCookie(t, aliceIdentity))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a placement-only session at /authorize: %d %s", rec.Code, rec.Body.String())
	}
}

// The admin scope editor cannot change an identity grant, in either
// direction: dropping the identity scope would free the token from whoami.
func TestIdentityGrantScopesCannotBeChanged(t *testing.T) {
	s := identityServer(t)
	mintGrantToken(t, s.Handler, "alice", "openid", identityScope)
	var sig string
	if err := s.oauth2Provider.GetStorage().GetDB().QueryRowContext(context.Background(),
		"SELECT signature FROM oauth2_access_tokens WHERE subject = 'alice' AND active = 1 LIMIT 1").Scan(&sig); err != nil {
		t.Fatal(err)
	}
	admin := s.userCookie(t, "operator", "", "condor-admins")
	for _, scopes := range [][]string{{"openid"}, {identityScope}, {"openid", identityScope, "mcp:read"}} {
		body, _ := json.Marshal(AdminSetTokenScopesRequest{Kind: "access", Fingerprint: sig[:8], Scopes: scopes})
		rec := s.do(t, admin, http.MethodPost, "/api/v1/admin/oauth2/tokens/scopes", string(body))
		if rec.Code != http.StatusConflict {
			t.Errorf("setting %v: %d %s", scopes, rec.Code, rec.Body.String())
		}
	}
	var granted string
	if err := s.oauth2Provider.GetStorage().GetDB().QueryRowContext(context.Background(),
		"SELECT granted_scopes FROM oauth2_access_tokens WHERE signature = ?", sig).Scan(&granted); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(granted, identityScope) {
		t.Errorf("the grant now holds %s", granted)
	}
}

// Token exchange refuses an identity grant as its subject token.
func TestIdentityGrantCannotBeExchanged(t *testing.T) {
	s := identityServer(t)
	access := mintGrantToken(t, s.Handler, "alice", "openid", identityScope)
	actor := &fosite.DefaultClient{ID: "exchanger", Scopes: []string{"openid", "mcp:read"}}
	if subj, err := s.resolveSubjectToken(context.Background(), access, tokenTypeAccessToken, actor); err == nil ||
		!strings.Contains(err.Error(), identityScope) {
		t.Errorf("resolveSubjectToken = %+v, %v", subj, err)
	}
}

// registerIRIClient registers the htcondor-iri client the way the operator
// docs say to, through the admin API, and returns its id and secret.
func registerIRIClient(t *testing.T, s *onboardingServer, admin *http.Cookie) (string, string) {
	t.Helper()
	rec := s.do(t, admin, http.MethodPost, "/api/v1/admin/oauth2/clients", `{
		"name": "`+iriClientName+`",
		"notes": "htcondor-iri login; identity only",
		"redirect_uris": ["`+iriRedirect+`"],
		"grant_types": ["authorization_code"],
		"response_types": ["code"],
		"scopes": ["`+identityScope+`"]}`)
	var created struct {
		ID     string `json:"id"`
		Secret string `json:"client_secret"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Secret == "" {
		t.Fatalf("create client: %d %s", rec.Code, rec.Body.String())
	}
	rec = s.do(t, admin, http.MethodPatch, "/api/v1/admin/oauth2/clients/"+created.ID, `{"idtoken_allowed": false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("idtoken_allowed off: %d %s", rec.Code, rec.Body.String())
	}
	c, err := s.oauth2Provider.GetStorage().GetClient(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.GetScopes(), []string{identityScope}) || !slices.Equal(c.GetGrantTypes(), []string{"authorization_code"}) || c.IsPublic() {
		t.Fatalf("registered client: scopes %v grants %v public %v", c.GetScopes(), c.GetGrantTypes(), c.IsPublic())
	}
	return created.ID, created.Secret
}

// consentPageFor starts an authorization for the client as the cookie's
// user and returns the consent page and its state.
func consentPageFor(t *testing.T, s *onboardingServer, user *http.Cookie, clientID, scope, state string) (string, string) {
	t.Helper()
	rec := s.do(t, user, http.MethodGet, s.oauth2EndpointPath("authorize")+"?"+pkceAuthorizeQuery(clientID, scope, state).Encode(), "")
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || err != nil || loc.Query().Get("state") == "" {
		t.Fatalf("authorize: %d %s %q", rec.Code, rec.Body.String(), rec.Header().Get("Location"))
	}
	page := s.do(t, user, http.MethodGet, loc.String(), "")
	if page.Code != http.StatusOK {
		t.Fatalf("consent page: %d %s", page.Code, page.Body.String())
	}
	return page.Body.String(), loc.Query().Get("state")
}

// The consent page for the htcondor-iri client: the application's name, the
// fixed identity line with the signed-in account's name and no checkbox, and
// Authorize and Deny. Shown at every login, and Deny sends the browser back
// with access_denied.
func TestIdentityConsentPage(t *testing.T) {
	s := identityServer(t)
	clientID, _ := registerIRIClient(t, s, s.userCookie(t, "operator", "", "condor-admins"))
	alice := s.userCookie(t, "alice", "")

	for login := 1; login <= 2; login++ {
		page, _ := consentPageFor(t, s, alice, clientID, identityScope, fmt.Sprintf("login-state-%d", login))
		for _, want := range []string{
			iriClientName,
			"Requested Permissions",
			"This application is requesting access to:",
			"<strong>Tell this application your account name</strong> <span class=\"required\">(required)</span>",
			"It learns that you are signed in to this access point as <code>alice</code>.",
			"It gets no access to your jobs, files or data, and cannot act for you.",
			`<input type="hidden" name="scope" value="htcondor:identity">`,
			">Authorize</button>", ">Deny</button>",
		} {
			if !strings.Contains(page, want) {
				t.Errorf("login %d: the consent page lacks %q", login, want)
			}
		}
		for _, absent := range []string{`<input type="checkbox"`, "Sign you in", "refresh", "Security Notice", "on your behalf"} {
			if strings.Contains(page, absent) {
				t.Errorf("login %d: the consent page has %q", login, absent)
			}
		}
	}

	// With openid, the sign-in line comes first and nothing else is added.
	page, _ := consentPageFor(t, s, alice, clientID, "openid "+identityScope, "with-openid")
	if strings.Contains(page, "Sign you in") {
		// The client is not registered for openid, so it was filtered.
		t.Errorf("openid shown for a client not registered for it")
	}

	// Deny returns access_denied to htcondor-iri.
	page, state := consentPageFor(t, s, alice, clientID, identityScope, "deny-state")
	m := csrfFieldRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no CSRF field on the consent page")
	}
	rec := s.form(t, alice, s.oauth2EndpointPath("consent"), url.Values{
		"state": {state}, "action": {"deny"}, consentCSRFField: {m[1]}, "consent_form_version": {"1"},
		"scope": {identityScope},
	})
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), iriRedirect) || loc.Query().Get("error") != "access_denied" ||
		loc.Query().Get("state") != "deny-state" {
		t.Errorf("deny: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// With openid requested and allowed, the sign-in line is shown above the
// identity line, and still nothing is a checkbox.
func TestIdentityConsentPageWithOpenID(t *testing.T) {
	s := identityServer(t)
	const clientID = "iri-openid-client"
	if err := s.oauth2Provider.GetStorage().CreateClient(context.Background(), &fosite.DefaultClient{
		ID: clientID, RedirectURIs: []string{iriRedirect}, GrantTypes: []string{"authorization_code"},
		ResponseTypes: []string{"code"}, Scopes: []string{"openid", identityScope}, Public: true,
	}); err != nil {
		t.Fatal(err)
	}
	page, _ := consentPageFor(t, s, s.userCookie(t, "alice", ""), clientID, "openid "+identityScope, "state-openid")
	signIn, identity := strings.Index(page, "Sign you in"), strings.Index(page, identityScopeLabel)
	if signIn < 0 || identity < 0 || signIn > identity {
		t.Errorf("sign-in line at %d, identity line at %d", signIn, identity)
	}
	if strings.Contains(page, `<input type="checkbox"`) || strings.Contains(page, "Security Notice") {
		t.Error("the page offers a choice or claims the application acts for the user")
	}
}

// Another client's consent page is unchanged: a checkbox per scope and the
// security notice.
func TestOtherConsentPagesKeepTheirCheckboxes(t *testing.T) {
	s := identityServer(t)
	const clientID = "ordinary-client"
	if err := s.oauth2Provider.GetStorage().CreateClient(context.Background(), &fosite.DefaultClient{
		ID: clientID, RedirectURIs: []string{iriRedirect}, GrantTypes: []string{"authorization_code"},
		ResponseTypes: []string{"code"}, Scopes: []string{"openid", "mcp:read"}, Public: true,
	}); err != nil {
		t.Fatal(err)
	}
	page, _ := consentPageFor(t, s, s.userCookie(t, "alice", ""), clientID, "openid mcp:read", "state-ordinary")
	if !strings.Contains(page, `type="checkbox" name="scope" value="mcp:read"`) || !strings.Contains(page, "Security Notice") ||
		strings.Contains(page, identityScopeLabel) {
		t.Errorf("ordinary consent page changed:\n%s", page)
	}
}

// iriHTTP is htcondor-iri and a browser talking to a running server.
type iriHTTP struct {
	t            *testing.T
	ts           *httptest.Server
	client       *http.Client
	clientID     string
	clientSecret string
}

// iriReply is a response, read and closed.
type iriReply struct {
	status   int
	location string
	body     string
}

func (c *iriHTTP) send(req *http.Request) iriReply {
	c.t.Helper()
	resp, err := c.client.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	body, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		c.t.Fatalf("%s %s: reading the response: %v", req.Method, req.URL, err)
	}
	return iriReply{status: resp.StatusCode, location: resp.Header.Get("Location"), body: string(body)}
}

// get sends a GET with the cookie and bearer, either of which may be empty.
func (c *iriHTTP) get(target string, cookie *http.Cookie, bearer string) iriReply {
	c.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.ts.URL+target, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return c.send(req)
}

// post sends a form, with the cookie or, when asClient, the client's own
// credentials.
func (c *iriHTTP) post(target string, cookie *http.Cookie, form url.Values, asClient bool) iriReply {
	c.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.ts.URL+target, strings.NewReader(form.Encode()))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if asClient {
		req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))
	}
	return c.send(req)
}

// approve runs the browser's half: authorize, the consent page, Authorize.
// It returns the code handed back to htcondor-iri.
func (c *iriHTTP) approve(s *onboardingServer, user *http.Cookie, state string) string {
	c.t.Helper()
	r := c.get(s.oauth2EndpointPath("authorize")+"?"+pkceAuthorizeQuery(c.clientID, identityScope, state).Encode(), user, "")
	consentURL, err := url.Parse(r.location)
	if r.status != http.StatusFound || err != nil {
		c.t.Fatalf("authorize: %d %q", r.status, r.location)
	}
	page := c.get(consentURL.String(), user, "")
	m := csrfFieldRE.FindStringSubmatch(page.body)
	if page.status != http.StatusOK || m == nil || !strings.Contains(page.body, identityScopeLabel) {
		c.t.Fatalf("consent page: %d %s", page.status, page.body)
	}
	// What the rendered form posts: its hidden fields and the action.
	r = c.post(s.oauth2EndpointPath("consent"), user, url.Values{
		"state": {consentURL.Query().Get("state")}, consentCSRFField: {m[1]}, "consent_form_version": {"1"},
		"scope": {identityScope}, "action": {"approve"},
	}, false)
	callback, err := url.Parse(r.location)
	if err != nil || !strings.HasPrefix(r.location, iriRedirect) || callback.Query().Get("code") == "" ||
		callback.Query().Get("state") != state {
		c.t.Fatalf("consent: %d %q", r.status, r.location)
	}
	return callback.Query().Get("code")
}

// redeem is htcondor-iri redeeming the code with its secret and verifier.
func (c *iriHTTP) redeem(s *onboardingServer, code string) map[string]any {
	c.t.Helper()
	r := c.post(s.oauth2EndpointPath("token"), nil, url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {iriRedirect}, "code_verifier": {iriVerifier},
	}, true)
	var tok map[string]any
	if r.status != http.StatusOK || json.Unmarshal([]byte(r.body), &tok) != nil {
		c.t.Fatalf("token: %d %s", r.status, r.body)
	}
	return tok
}

// whoami is GET /api/v1/whoami with the bearer.
func (c *iriHTTP) whoami(bearer string) WhoAmIResponse {
	c.t.Helper()
	r := c.get("/api/v1/whoami", nil, bearer)
	var who WhoAmIResponse
	if r.status != http.StatusOK || json.Unmarshal([]byte(r.body), &who) != nil {
		c.t.Fatalf("whoami: %d %s", r.status, r.body)
	}
	return who
}

// The whole login htcondor-iri performs, over HTTP against a running server:
// register the client through the admin API, authorization code with PKCE,
// consent, code redemption with the client secret, whoami, and revocation of
// the access token.
func TestIdentityLoginEndToEnd(t *testing.T) {
	s := identityServer(t)
	clientID, secret := registerIRIClient(t, s, s.userCookie(t, "operator", "", "condor-admins"))
	alice := s.userCookie(t, "alice", "")

	ts := httptest.NewServer(s)
	defer ts.Close()
	c := &iriHTTP{t: t, ts: ts, client: ts.Client(), clientID: clientID, clientSecret: secret}
	c.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// 1-2. The browser approves; htcondor-iri redeems the code.
	tok := c.redeem(s, c.approve(s, alice, "iri-state-1"))
	access, _ := tok["access_token"].(string)
	if access == "" || tok["refresh_token"] != nil || tok["id_token"] != nil || tok["scope"] != identityScope {
		t.Fatalf("token response = %v", tok)
	}
	if strings.Count(access, ".") == 2 {
		t.Errorf("the access token is a JWT: %s", access)
	}

	// 3. whoami names alice; nothing else answers the token.
	if who := c.whoami(access); !who.Authenticated || who.User != "alice" {
		t.Fatalf("whoami: %+v", who)
	}
	if r := c.get("/api/v1/jobs", nil, access); r.status != http.StatusForbidden {
		t.Errorf("/api/v1/jobs: %d %s", r.status, r.body)
	}

	// 4. htcondor-iri revokes the token, after which whoami names nobody.
	if r := c.post(s.oauth2EndpointPath("revoke"), nil, url.Values{
		"token": {access}, "token_type_hint": {"access_token"},
	}, true); r.status != http.StatusOK {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if who := c.whoami(access); who.Authenticated || who.User != "" {
		t.Errorf("whoami after revocation: %+v", who)
	}
	if _, err := s.oauth2Provider.IntrospectAccessToken(context.Background(), access); err == nil {
		t.Error("the access token still introspects after revocation")
	}

	// A second login shows the consent page again and works the same way.
	second := c.redeem(s, c.approve(s, alice, "iri-state-2"))
	if who := c.whoami(second["access_token"].(string)); !who.Authenticated || who.User != "alice" {
		t.Errorf("second login whoami: %+v", who)
	}
}

// The identity line is fixed: an approval from the consent form grants the
// identity scope whether or not its hidden input came back, as the sign-in
// line does for openid. Granting nothing would leave a token that whoami
// answers and no gate holds.
func TestIdentityConsentApprovalAlwaysGrantsTheScope(t *testing.T) {
	s := identityServer(t)
	clientID, secret := registerIRIClient(t, s, s.userCookie(t, "operator", "", "condor-admins"))
	alice := s.userCookie(t, "alice", "")
	page, state := consentPageFor(t, s, alice, clientID, identityScope, "state-no-hidden")
	m := csrfFieldRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no CSRF field on the consent page")
	}
	rec := s.form(t, alice, s.oauth2EndpointPath("consent"), url.Values{
		"state": {state}, consentCSRFField: {m[1]}, "consent_form_version": {"1"}, "action": {"approve"},
	})
	callback, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || callback.Query().Get("code") == "" {
		t.Fatalf("consent: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, s.oauth2EndpointPath("token"),
		strings.NewReader(url.Values{
			"grant_type": {"authorization_code"}, "code": {callback.Query().Get("code")},
			"redirect_uri": {iriRedirect}, "code_verifier": {iriVerifier},
		}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, secret)
	tokRec := httptest.NewRecorder()
	s.ServeHTTP(tokRec, req)
	var tok map[string]any
	if tokRec.Code != http.StatusOK || json.Unmarshal(tokRec.Body.Bytes(), &tok) != nil || tok["scope"] != identityScope {
		t.Fatalf("token: %d %s", tokRec.Code, tokRec.Body.String())
	}
	if rec := s.bearer(t, tok["access_token"].(string), http.MethodGet, "/api/v1/templates", ""); rec.Code != http.StatusForbidden {
		t.Errorf("/api/v1/templates: %d %s", rec.Code, rec.Body.String())
	}
}

// Token exchange never yields the identity scope: asking for it is refused,
// alone or mixed, and a ceiling that carries it (an external issuer allowed
// it) does not pass it on. An identity grant comes only from the
// authorization-code flow, with the user's consent.
func TestTokenExchangeNeverGrantsIdentity(t *testing.T) {
	server, _ := newProvenanceServer(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuers, err := parseTrustedIssuers(`[{"issuer":"https://idp.example.org","jwks_uri":"https://idp.example.org/jwks","audience":"htcondor-mcp","identity_domain":"idp.example.org","allowed_scopes":["` + identityScope + `","condor:/READ"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	server.extIssuers = newExtIssuerValidator(issuers, func(context.Context, string) ([]byte, error) { return jwksJSON(t, key), nil })
	secret := insertConfidentialClient(t, server, "gateway", []string{tokenExchangeGrantType}, []string{identityScope, "condor:/READ"})
	extToken := func() string {
		return signedJWT(t, key, map[string]any{
			"iss": "https://idp.example.org", "sub": "bob", "aud": "htcondor-mcp",
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		})
	}
	exchange := func(scope string) *httptest.ResponseRecorder {
		form := url.Values{
			"grant_type": {tokenExchangeGrantType}, "client_id": {"gateway"}, "client_secret": {secret},
			"subject_token": {extToken()}, "subject_token_type": {tokenTypeJWT},
		}
		if scope != "" {
			form.Set("scope", scope)
		}
		return postTokenExchange(t, server, form)
	}

	for scope, refusal := range map[string]string{
		identityScope:                   "not available through token exchange",
		identityScope + " condor:/READ": "can be combined only with openid",
	} {
		if rec := exchange(scope); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), refusal) {
			t.Errorf("exchange for %q: %d %s", scope, rec.Code, rec.Body.String())
		}
	}

	// With no scope named, the ceiling is the issuer's, less the identity scope.
	rec := exchange("")
	var resp struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Scope != "condor:/READ" {
		t.Fatalf("exchange with no scope: %d %s", rec.Code, rec.Body.String())
	}
	if ar, err := server.oauth2Provider.IntrospectAccessToken(context.Background(), resp.AccessToken); err != nil ||
		isIdentityGrant(ar.GetGrantedScopes()) {
		t.Errorf("exchanged token: %v", err)
	}

	// And an identity grant is no subject token.
	subject := mintSubjectToken(t, server, "alice", []string{identityScope})
	rec = postTokenExchange(t, server, url.Values{
		"grant_type": {tokenExchangeGrantType}, "client_id": {"gateway"}, "client_secret": {secret},
		"subject_token": {subject}, "subject_token_type": {tokenTypeAccessToken},
	})
	if rec.Code == http.StatusOK {
		t.Errorf("an identity grant was exchanged: %s", rec.Body.String())
	}
}

// Every introspector but whoami's refuses an identity token, and the paths
// that introspect for themselves do too.
func TestIdentityTokenRefusedByEveryIntrospector(t *testing.T) {
	s := identityServer(t)
	access := mintGrantToken(t, s.Handler, "alice", "openid", identityScope)
	ordinary := mintGrantToken(t, s.Handler, "alice", "openid", "mcp:read")
	ctx := context.Background()

	if _, err := s.oauth2Provider.IntrospectAccessToken(ctx, access); !errors.Is(err, errIdentityGrantConfined) {
		t.Errorf("IntrospectAccessToken: %v", err)
	}
	if _, err := s.oauth2Provider.IntrospectToken(ctx, access); !errors.Is(err, errIdentityGrantConfined) {
		t.Errorf("IntrospectToken: %v", err)
	}
	if ar, err := s.oauth2Provider.IntrospectIdentityToken(ctx, access); err != nil || ar.GetSession().GetSubject() != "alice" {
		t.Errorf("IntrospectIdentityToken: %v", err)
	}
	if _, err := s.oauth2Provider.IntrospectIdentityToken(ctx, ordinary); !errors.Is(err, errNotIdentityToken) {
		t.Errorf("IntrospectIdentityToken of an ordinary token: %v", err)
	}

	// The MCP endpoint's own validation.
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	if _, err := s.validateOAuth2Token(req); !errors.Is(err, errIdentityGrantConfined) {
		t.Errorf("validateOAuth2Token: %v", err)
	}

	// The REST scope gate, behind the bearer gate, sees it as scoped to
	// nothing it admits.
	reached := false
	gated := s.requireCondorScope(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	req = httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	rec := httptest.NewRecorder()
	gated.ServeHTTP(rec, req)
	if reached || rec.Code != http.StatusForbidden {
		t.Errorf("requireCondorScope: reached %v, %d %s", reached, rec.Code, rec.Body.String())
	}
}
