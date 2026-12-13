package httpserver

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ory/fosite"
)

const exchangeDeviceClient = "exchange-device-client"

// deviceGrant runs a device grant for alice of scopes to the token
// endpoint: it records the device code as the device authorization
// endpoint does, approves it as the verification page does, and polls
// once.
func (f *reauthFixture) deviceGrant(t *testing.T, scopes ...string) (int, map[string]any) {
	t.Helper()
	ctx := context.Background()
	storage := f.server.oauth2Provider.GetStorage()
	client, err := storage.GetClient(ctx, exchangeDeviceClient)
	if err != nil {
		if err := storage.CreateClient(ctx, &fosite.DefaultClient{
			ID:         exchangeDeviceClient,
			GrantTypes: []string{deviceCodeGrant, "refresh_token"},
			Scopes:     []string{"openid", "offline_access", "mcp:read", "mcp:write"},
			Public:     true,
		}); err != nil {
			t.Fatalf("CreateClient: %v", err)
		}
		if client, err = storage.GetClient(ctx, exchangeDeviceClient); err != nil {
			t.Fatalf("GetClient: %v", err)
		}
	}
	req := fosite.NewRequest()
	req.ID = "device-" + strings.Join(scopes, "-") + time.Now().Format("150405.000000000")
	req.Client = client
	req.RequestedScope = scopes
	req.GrantedScope = scopes
	deviceCode, userCode := req.ID+"-device", req.ID+"-user"
	if err := storage.CreateDeviceCodeSession(ctx, deviceCode, userCode, req, time.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("CreateDeviceCodeSession: %v", err)
	}
	session := DefaultOpenIDConnectSession("alice")
	session.AuthTime = time.Now().UTC()
	if err := storage.ApproveDeviceCodeSessionWithScopes(ctx, userCode, "alice", session, scopes); err != nil {
		t.Fatalf("ApproveDeviceCodeSessionWithScopes: %v", err)
	}
	form := url.Values{
		"grant_type":  {deviceCodeGrant},
		"device_code": {deviceCode},
	}
	// token adds client_id, and a secret this public client ignores.
	return f.tokenAs(t, exchangeDeviceClient, form)
}

// tokenAs is token for another client than the fixture's own.
func (f *reauthFixture) tokenAs(t *testing.T, clientID string, form url.Values) (int, map[string]any) {
	t.Helper()
	saved := f.clientID
	f.clientID = clientID
	defer func() { f.clientID = saved }()
	return f.token(t, form)
}

// codeExchange runs consent and the code exchange for alice.
func (f *reauthFixture) codeExchange(t *testing.T, scopes string) (int, map[string]any) {
	t.Helper()
	code := f.consent(t, "alice", nil, scopes)
	return f.token(t, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {"http://localhost:8080/callback"},
	})
}

// The user records are consulted when a grant's first tokens are minted,
// not first at its first refresh.
func TestCodeExchangeRevokedByOracle(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})
	oracle := &fakeOracle{
		name:     "fake",
		decision: ReauthDecision{Status: UserStatusRevoked, Reason: "left the lab"},
	}
	f.server.revocationOracles = []RevocationOracle{oracle}

	status, body := f.codeExchange(t, "openid offline_access mcp:read mcp:write")
	if status == http.StatusOK {
		t.Fatalf("oracle said revoked but the code exchange succeeded: %v", body)
	}
	if oracle.calls == 0 {
		t.Errorf("oracle was never consulted")
	}
	if body["error"] != "invalid_grant" {
		t.Errorf("error = %v, want invalid_grant", body["error"])
	}
	if _, ok := body["access_token"]; ok {
		t.Errorf("an access token was issued with the refusal")
	}
}

func TestCodeExchangeNarrowedByOracleDeniedScopes(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})
	f.server.revocationOracles = []RevocationOracle{&fakeOracle{
		name: "fake",
		decision: ReauthDecision{
			Status:       UserStatusActive,
			Reason:       "not in ALLOW_WRITE",
			DeniedScopes: []string{"mcp:write"},
		},
	}}

	status, body := f.codeExchange(t, "openid offline_access mcp:read mcp:write")
	if status != http.StatusOK {
		t.Fatalf("a scope denial should narrow, not fail: %d %v", status, body)
	}
	scope, _ := body["scope"].(string)
	if hasScope(scope, "mcp:write") {
		t.Errorf("denied scope was issued: %q", scope)
	}
	if !hasScope(scope, "mcp:read") {
		t.Errorf("unrelated scopes should survive: %q", scope)
	}
	access, _ := body["access_token"].(string)
	ar, err := f.server.oauth2Provider.IntrospectAccessToken(context.Background(), access)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	if ar.GetGrantedScopes().Has("mcp:write") {
		t.Errorf("the stored grant kept the denied scope: %v", ar.GetGrantedScopes())
	}
	refresh, _ := body["refresh_token"].(string)
	f.server.revocationOracles = nil
	status, body = f.refresh(t, refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %v", status, body)
	}
	if scope, _ := body["scope"].(string); hasScope(scope, "mcp:write") {
		t.Errorf("the refresh restored the denied scope: %q", scope)
	}
}

func TestDeviceCodeExchangeRevokedByOracle(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})

	// Without an oracle the same exchange succeeds, so the refusal
	// below is the oracle's doing.
	if status, body := f.deviceGrant(t, "openid", "offline_access", "mcp:read"); status != http.StatusOK {
		t.Fatalf("device exchange without an oracle: %d %v", status, body)
	}

	oracle := &fakeOracle{
		name:     "fake",
		decision: ReauthDecision{Status: UserStatusRevoked, Reason: "left the lab"},
	}
	f.server.revocationOracles = []RevocationOracle{oracle}
	status, body := f.deviceGrant(t, "openid", "offline_access", "mcp:read")
	if status == http.StatusOK {
		t.Fatalf("oracle said revoked but the device exchange succeeded: %v", body)
	}
	if oracle.calls == 0 {
		t.Errorf("oracle was never consulted")
	}
	if body["error"] != "invalid_grant" {
		t.Errorf("error = %v, want invalid_grant", body["error"])
	}
	if _, ok := body["access_token"]; ok {
		t.Errorf("an access token was issued with the refusal")
	}
}

func TestDeviceCodeExchangeNarrowedByOracleDeniedScopes(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})
	f.server.revocationOracles = []RevocationOracle{&fakeOracle{
		name: "fake",
		decision: ReauthDecision{
			Status:       UserStatusActive,
			DeniedScopes: []string{"mcp:write"},
		},
	}}

	status, body := f.deviceGrant(t, "openid", "offline_access", "mcp:read", "mcp:write")
	if status != http.StatusOK {
		t.Fatalf("a scope denial should narrow, not fail: %d %v", status, body)
	}
	scope, _ := body["scope"].(string)
	if hasScope(scope, "mcp:write") {
		t.Errorf("denied scope was issued: %q", scope)
	}
	if !hasScope(scope, "mcp:read") {
		t.Errorf("unrelated scopes should survive: %q", scope)
	}
	access, _ := body["access_token"].(string)
	ar, err := f.server.oauth2Provider.IntrospectAccessToken(context.Background(), access)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	if ar.GetGrantedScopes().Has("mcp:write") {
		t.Errorf("the stored grant kept the denied scope: %v", ar.GetGrantedScopes())
	}
}

// A grant of openid and htcondor:idtoken holds no HTCondor level, so the
// token endpoint issues it an opaque access token, not an IDTOKEN.
func TestTokenEndpointIssuesOpaqueTokenForGrantWithNoLevel(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		UIDDomain:      "test.domain",
	})
	ctx := context.Background()
	if _, err := f.server.oauth2Provider.GetStorage().GetDB().ExecContext(ctx,
		`UPDATE oauth2_clients SET scopes = ? WHERE id = ?`,
		`["openid","offline_access","mcp:read","mcp:write","`+idTokenScope+`"]`, f.clientID); err != nil {
		t.Fatalf("adding %s to the client: %v", idTokenScope, err)
	}

	// The control: with a level, the same client and flow get an IDTOKEN.
	status, body := f.codeExchange(t, "openid mcp:read "+idTokenScope)
	if status != http.StatusOK {
		t.Fatalf("code exchange with mcp:read: %d %v", status, body)
	}
	if access, _ := body["access_token"].(string); !isAccessIDToken(access) {
		t.Fatalf("access token %.20s... for a grant with a level is not an IDTOKEN; the case below would prove nothing", access)
	}

	status, body = f.codeExchange(t, "openid "+idTokenScope)
	if status != http.StatusOK {
		t.Fatalf("code exchange: %d %v", status, body)
	}
	access, _ := body["access_token"].(string)
	if !strings.HasPrefix(access, "ory_at_") {
		t.Errorf("access token %.20s... for a grant of openid and %s is not opaque", access, idTokenScope)
	}
}
