package httpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ory/fosite"
)

const idTokenTestClient = "idtoken-cli"

// newIDTokenHandler is newRESTOAuth2Handler with the IDTOKEN hooks
// installed, as NewHandler installs them, and a public device-flow
// client registered for a few scopes but not for idTokenScope.
func newIDTokenHandler(t *testing.T) *Handler {
	t.Helper()
	h := newRESTOAuth2Handler(t)
	h.oauth2Provider.idTokens.setHooks(&grantIDTokenHooks{
		mint:   h.mintAccessIDToken,
		verify: h.verifyAccessIDToken,
	})
	if _, err := h.oauth2Provider.GetStorage().GetDB().ExecContext(context.Background(),
		`INSERT INTO oauth2_clients (id, client_secret, redirect_uris, grant_types, response_types, scopes, public)
		 VALUES (?, '', '[]', '["urn:ietf:params:oauth:grant-type:device_code","refresh_token"]', '[]',
		         '["openid","offline_access","mcp:read","condor:/READ","condor:/WRITE"]', 1)`, idTokenTestClient); err != nil {
		t.Fatalf("seed client: %v", err)
	}
	return h
}

// issueGrant issues an access and a refresh token for alice's grant of
// scopes through idTokenTestClient, as the device flow does.
func issueGrant(t *testing.T, h *Handler, scopes ...string) (access, refresh string) {
	t.Helper()
	ctx := context.Background()
	client, err := h.oauth2Provider.GetStorage().GetClient(ctx, idTokenTestClient)
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	session := DefaultOpenIDConnectSession("alice")
	ar := fosite.NewAccessRequest(session)
	ar.Client = client
	ar.GrantTypes = fosite.Arguments{"urn:ietf:params:oauth:grant-type:device_code"}
	for _, s := range scopes {
		ar.GrantScope(s)
	}
	setStandardTokenExpiries(ctx, h.oauth2Provider.config, session)
	strategy := h.oauth2Provider.GetStrategy()
	access, _, err = strategy.GenerateAccessToken(ctx, ar)
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}
	refresh, _, err = strategy.GenerateRefreshToken(ctx, ar)
	if err != nil {
		t.Fatalf("GenerateRefreshToken: %v", err)
	}
	sig := strategy.AccessTokenSignature(ctx, access)
	storage := h.oauth2Provider.GetStorage()
	if err := storage.CreateAccessTokenSession(ctx, sig, ar); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}
	if err := storage.CreateRefreshTokenSession(ctx, strategy.RefreshTokenSignature(ctx, refresh), sig, ar); err != nil {
		t.Fatalf("CreateRefreshTokenSession: %v", err)
	}
	return access, refresh
}

// verifiedClaims checks token against the handler's pool key and returns
// its claims.
func verifiedClaims(t *testing.T, h *Handler, token string) map[string]any {
	t.Helper()
	claims, err := verifyPoolJWT(filepath.Dir(h.signingKeyPath), filepath.Base(h.signingKeyPath), token)
	if err != nil {
		t.Fatalf("access token is not signed with the pool key: %v (token %.20s...)", err, token)
	}
	return claims
}

func introspect(h *Handler, token string) (fosite.AccessRequester, error) {
	_, ar, err := h.oauth2Provider.GetProvider().IntrospectToken(
		context.Background(), token, fosite.AccessToken, newEmptySession())
	return ar, err
}

// A grant holding the scope gets an IDTOKEN for its user, bounded by its
// levels, expiring with the access token, which fosite then knows as an
// access token like any other.
func TestAccessTokenIsIDTokenWhenGranted(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "openid", "mcp:read", "condor:/READ", "condor:/ADMINISTRATOR", idTokenScope)

	claims := verifiedClaims(t, h, access)
	if claims["iss"] != "pool.example.com" || claims["sub"] != "alice@example.com" {
		t.Errorf("iss %v sub %v; want the trust domain and the qualified user", claims["iss"], claims["sub"])
	}
	// condor:/ADMINISTRATOR maps to nothing, so it must not reach the
	// claim, where HTCondor would read it as a level.
	if got, want := claims["scope"], "condor:/READ openid mcp:read "+idTokenScope; got != want {
		t.Errorf("scope %q, want %q", got, want)
	}

	ar, err := introspect(h, access)
	if err != nil {
		t.Fatalf("fosite does not know its own access token: %v", err)
	}
	exp := ar.GetSession().GetExpiresAt(fosite.AccessToken)
	if got, _ := claims["exp"].(float64); int64(got) != exp.Unix() {
		t.Errorf("token exp %v, access token expiry %v", got, exp.Unix())
	}
	if ar.GetSession().GetSubject() != "alice" {
		t.Errorf("introspection subject %q", ar.GetSession().GetSubject())
	}

	// Stored under its signature segment, as an opaque token is under
	// its HMAC: the table must not hold a token that works.
	var stored int
	if err := h.oauth2Provider.GetStorage().GetDB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM oauth2_access_tokens WHERE signature = ?`, access[strings.LastIndex(access, ".")+1:]).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Errorf("%d access token rows under the signature segment, want 1", stored)
	}
}

func TestAccessTokenIsOpaqueWithoutTheScope(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "openid", "mcp:read")
	if !strings.HasPrefix(access, "ory_at_") {
		t.Fatalf("access token %.20s... is not opaque", access)
	}
	if _, err := introspect(h, access); err != nil {
		t.Fatalf("introspect: %v", err)
	}
}

// Where no level can be mapped, the IDTOKEN would carry none, which
// HTCondor reads as every level. The grant gets an opaque token instead.
func TestAccessTokenIsOpaqueWhenNoLevelMaps(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "condor:/ADMINISTRATOR", idTokenScope)
	if !strings.HasPrefix(access, "ory_at_") {
		t.Fatalf("access token %.20s... is not opaque", access)
	}
}

func TestAccessTokenIsOpaqueWhenClientSwitchedOff(t *testing.T) {
	h := newIDTokenHandler(t)
	if found, err := setClientIDTokenAllowed(context.Background(),
		h.oauth2Provider.GetStorage().GetDB(), idTokenTestClient, false); err != nil || !found {
		t.Fatalf("setClientIDTokenAllowed: %v %v", found, err)
	}
	access, _ := issueGrant(t, h, "mcp:read", idTokenScope)
	if !strings.HasPrefix(access, "ory_at_") {
		t.Fatalf("access token %.20s... is not opaque", access)
	}
}

func TestClientScopesCarryIDTokenUnlessSwitchedOff(t *testing.T) {
	h := newIDTokenHandler(t)
	ctx := context.Background()
	storage := h.oauth2Provider.GetStorage()
	client, err := storage.GetClient(ctx, idTokenTestClient)
	if err != nil {
		t.Fatal(err)
	}
	if !client.GetScopes().Has(idTokenScope) {
		t.Errorf("client scopes %v lack %s by default", client.GetScopes(), idTokenScope)
	}
	if _, err := setClientIDTokenAllowed(ctx, storage.GetDB(), idTokenTestClient, false); err != nil {
		t.Fatal(err)
	}
	// Registered for it explicitly, and still switched off.
	if _, err := storage.GetDB().ExecContext(ctx, `UPDATE oauth2_clients SET scopes = ? WHERE id = ?`,
		`["mcp:read","`+idTokenScope+`"]`, idTokenTestClient); err != nil {
		t.Fatal(err)
	}
	client, err = storage.GetClient(ctx, idTokenTestClient)
	if err != nil {
		t.Fatal(err)
	}
	if client.GetScopes().Has(idTokenScope) {
		t.Errorf("client switched off still has %s: %v", idTokenScope, client.GetScopes())
	}
}

// The token is looked up by its signature segment alone, so a payload
// changed under the same signature finds the grant: the pool-key check
// is what refuses it.
func TestAccessIDTokenWithAlteredPayloadIsRefused(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "mcp:read", "condor:/READ", idTokenScope)
	parts := strings.Split(access, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	claims["scope"] = "condor:/READ condor:/WRITE " + idTokenScope
	altered, _ := json.Marshal(claims)
	forged := parts[0] + "." + base64.RawURLEncoding.EncodeToString(altered) + "." + parts[2]

	if _, err := introspect(h, forged); err == nil {
		t.Fatal("fosite accepted an access token whose payload was changed")
	}
	if _, err := introspect(h, access); err != nil {
		t.Fatalf("the unaltered token stopped working: %v", err)
	}
}

func TestExpiredAccessIDTokenIsRefused(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "mcp:read", idTokenScope)
	ar, err := introspect(h, access)
	if err != nil {
		t.Fatal(err)
	}
	ar.GetSession().SetExpiresAt(fosite.AccessToken, time.Now().Add(-time.Minute))
	err = h.oauth2Provider.idTokens.ValidateAccessToken(context.Background(), ar, access)
	if !errors.Is(err, fosite.ErrTokenExpired) {
		t.Fatalf("ValidateAccessToken on an expired grant: %v", err)
	}
}

// fosite's own refresh grant issues the next IDTOKEN, and the one it
// replaces stops working here.
func TestRefreshIssuesANewAccessIDToken(t *testing.T) {
	h := newIDTokenHandler(t)
	first, refresh := issueGrant(t, h, "offline_access", "mcp:read", "condor:/READ", idTokenScope)

	second, err := refreshIDTokenGrant(h, refresh)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	claims := verifiedClaims(t, h, second)
	if !carriesIDTokenScope(claims) || claims["sub"] != "alice@example.com" {
		t.Errorf("refreshed token claims %v", claims)
	}
	if _, err := introspect(h, second); err != nil {
		t.Fatalf("refreshed token does not introspect: %v", err)
	}
	if _, err := introspect(h, first); err == nil {
		t.Error("the access token the refresh replaced still introspects")
	}
}

// Switching the client off ends its grants that hold the scope at their
// next refresh: fosite re-checks every granted scope against the client.
func TestSwitchingClientOffEndsRefresh(t *testing.T) {
	h := newIDTokenHandler(t)
	_, refresh := issueGrant(t, h, "offline_access", "mcp:read", idTokenScope)
	if _, err := setClientIDTokenAllowed(context.Background(),
		h.oauth2Provider.GetStorage().GetDB(), idTokenTestClient, false); err != nil {
		t.Fatal(err)
	}
	if _, err := refreshIDTokenGrant(h, refresh); !errors.Is(err, fosite.ErrInvalidScope) {
		t.Fatalf("refresh after switching off: %v, want invalid_scope", err)
	}
}

func refreshIDTokenGrant(h *Handler, refresh string) (string, error) {
	ctx := context.Background()
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {idTokenTestClient},
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/oauth2/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	provider := h.oauth2Provider.GetProvider()
	ar, err := provider.NewAccessRequest(ctx, req, newEmptySession())
	if err != nil {
		return "", err
	}
	resp, err := provider.NewAccessResponse(ctx, ar)
	if err != nil {
		return "", err
	}
	return resp.GetAccessToken(), nil
}

// On REST an IDTOKEN access token goes to the authorization server, as an
// opaque one does, rather than into the token cache as a pool token: the
// grant's scopes then bound the request.
func TestRESTSendsAccessIDTokenToTheAuthorizationServer(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "mcp:read", "condor:/READ", idTokenScope)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	ctx, err := h.createAuthenticatedContext(req)
	if err != nil {
		t.Fatalf("createAuthenticatedContext: %v", err)
	}
	scopes, scoped := scopedCredential(ctx)
	_, hasIDToken := scopes[idTokenScope]
	_, hasRead := scopes["condor:/READ"]
	if !scoped || !hasIDToken || !hasRead {
		t.Errorf("request carries scopes %v (scoped %v); want the grant's", scopes, scoped)
	}
	if got := h.tokenCache.ValidatedUsername(access); got != "alice" {
		t.Errorf("token cache user %q, want alice", got)
	}
}

// A revoked grant's IDTOKEN is still signed with the pool key. Neither
// surface may pass it through to the schedd, which would accept it.
func TestRevokedAccessIDTokenIsNotPassedThrough(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "mcp:read", "condor:/READ", idTokenScope)
	if err := h.oauth2Provider.GetProvider().NewRevocationRequest(context.Background(),
		revocationRequest(access)); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := introspect(h, access); err == nil {
		t.Fatal("revoked token still introspects")
	}

	if got := h.classifyUnknownToken(access); got != tokenClassAccessIDToken {
		t.Errorf("MCP classifies the revoked token as %q, want %q", got, tokenClassAccessIDToken)
	}
	mreq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/whoami", nil) // validateOAuth2Token reads only the header
	mreq.Header.Set("Authorization", "Bearer "+access)
	if ar, err := h.validateOAuth2Token(mreq); err == nil {
		t.Errorf("MCP accepted the revoked token (requester %v)", ar)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	if _, err := h.createAuthenticatedContext(req); err == nil {
		t.Error("REST accepted the revoked token")
	}
	if _, ok := h.tokenCache.Get(access); ok {
		t.Error("REST cached the revoked token")
	}
}

func revocationRequest(token string) *http.Request {
	form := url.Values{"token": {token}, "client_id": {idTokenTestClient}}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/oauth2/revoke", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// A pool token from condor_token_fetch shares the trust domain issuer
// but not the scope, and is still forwarded.
func TestPoolTokenIsStillForwarded(t *testing.T) {
	h := newIDTokenHandler(t)
	pool, err := generateMCPAccessJWT(filepath.Dir(h.signingKeyPath), filepath.Base(h.signingKeyPath),
		"bob@example.com", "pool.example.com", time.Now().Unix(), time.Now().Add(time.Hour).Unix(), []string{"READ"})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.classifyUnknownToken(pool); got != tokenClassPoolIDToken {
		t.Errorf("pool token classified %q", got)
	}
	if isAccessIDTokenOfOurs(pool) {
		t.Error("pool token taken for an access token")
	}
}

func TestIDTokenScopeGrantedOnlyWhereSignable(t *testing.T) {
	h := newIDTokenHandler(t)
	if got := h.getScopesForGroups("alice", nil, []string{"mcp:read", idTokenScope}); !slices.Contains(got, idTokenScope) {
		t.Errorf("granted %v; want %s", got, idTokenScope)
	}
	h.multi = &multiAPMode{}
	if got := h.getScopesForGroups("alice", nil, []string{"mcp:read", idTokenScope}); slices.Contains(got, idTokenScope) {
		t.Errorf("multi-AP granted %v", got)
	}
	h.multi = nil
	h.signingKeyPath = ""
	if got := h.getScopesForGroups("alice", nil, []string{idTokenScope}); slices.Contains(got, idTokenScope) {
		t.Errorf("granted %v with no signing key", got)
	}
}

// Agents ask for every advertised scope; this one is for a CLI.
func TestIDTokenScopeIsNotAdvertised(t *testing.T) {
	if slices.Contains(oauth2AdvertisedScopes, idTokenScope) {
		t.Errorf("%s is advertised", idTokenScope)
	}
	if !supportedClientScopes[idTokenScope] {
		t.Errorf("%s cannot be named at registration", idTokenScope)
	}
}

func TestMintPoolJWTRefusesLevelsInExtraScopes(t *testing.T) {
	key := writeSigningKey(t)
	for _, extra := range []string{"condor:/WRITE", "", "a b"} {
		_, _, err := mintPoolJWT(poolJWTRequest{
			keyDir: filepath.Dir(key), keyID: filepath.Base(key), subject: "alice@example.com",
			issuer: "pool.example.com", issuedAt: time.Now().Unix(), expiration: time.Now().Add(time.Hour).Unix(),
			authzLimits: []string{"READ"}, extraScopes: []string{extra},
		})
		if err == nil {
			t.Errorf("minted with extra scope %q", extra)
		}
	}
}

func TestVerifyPoolJWTRefusesAnotherKey(t *testing.T) {
	key := writeSigningKey(t)
	tok, err := generateMCPAccessJWT(filepath.Dir(key), filepath.Base(key), "alice@example.com",
		"pool.example.com", time.Now().Unix(), time.Now().Add(time.Hour).Unix(), []string{"READ"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPoolJWT(filepath.Dir(key), filepath.Base(key), tok); err != nil {
		t.Fatalf("own token: %v", err)
	}
	other := filepath.Join(t.TempDir(), "POOL")
	if err := os.WriteFile(other, []byte("another key entirely"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPoolJWT(filepath.Dir(other), "POOL", tok); !errors.Is(err, errNotPoolJWT) {
		t.Errorf("verified under another key: %v", err)
	}
	if _, err := verifyPoolJWT(filepath.Dir(key), "OTHER", tok); !errors.Is(err, errNotPoolJWT) {
		t.Errorf("verified under another kid: %v", err)
	}
}

func TestAdminSwitchesClientIDTokenOff(t *testing.T) {
	server, req := newProvenanceServer(t)
	db := server.oauth2Provider.GetStorage().GetDB()
	insertClient(t, db, "abc")
	if got := findClient(t, listClients(t, server, req), "abc"); !got.IDTokenAllowed {
		t.Error("a new client is listed with IDTOKENs off")
	}

	rec := httptest.NewRecorder()
	server.handleAdminUpdateClient(rec, req("PATCH", "/api/v1/admin/oauth2/clients/abc", `{"idtoken_allowed":false}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: status %d, body %s", rec.Code, rec.Body.String())
	}
	if got := findClient(t, listClients(t, server, req), "abc"); got.IDTokenAllowed {
		t.Error("still listed with IDTOKENs on")
	}
	client, err := server.oauth2Provider.GetStorage().GetClient(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if client.GetScopes().Has(idTokenScope) {
		t.Errorf("switched-off client has %s", idTokenScope)
	}

	rec = httptest.NewRecorder()
	server.handleAdminUpdateClient(rec, req("PATCH", "/api/v1/admin/oauth2/clients/abc", `{"idtoken_allowed":true}`))
	if rec.Code != http.StatusOK || !findClient(t, listClients(t, server, req), "abc").IDTokenAllowed {
		t.Errorf("switching back on: status %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	server.handleAdminUpdateClient(rec, req("PATCH", "/api/v1/admin/oauth2/clients/nope", `{"idtoken_allowed":false}`))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown client: status %d, want 404", rec.Code)
	}
}

// Where the user header is configured a bearer JWT is forwarded without
// asking the authorization server, so this server's access token is
// refused there.
func TestUserHeaderModeRefusesAccessIDToken(t *testing.T) {
	h := newIDTokenHandler(t)
	access, _ := issueGrant(t, h, "mcp:read", "condor:/READ", idTokenScope)
	h.userHeader = "X-Remote-User"
	h.userHeaderUnsafeAllowAll = true

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	if _, err := h.createAuthenticatedContext(req); !errors.Is(err, errAccessIDTokenNotForwarded) {
		t.Errorf("user header mode: %v, want the access token refused", err)
	}
}
