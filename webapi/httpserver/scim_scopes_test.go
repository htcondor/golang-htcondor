package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// No discovery document lists a SCIM scope. Some command-line OAuth2
// clients request every scope a server advertises; advertising scim:* would
// put the access point's directory on every user's consent page.
func TestSCIMScopesAreNeverAdvertised(t *testing.T) {
	for _, s := range []string{scopeSCIMRead, scopeSCIMWrite} {
		if slices.Contains(oauth2AdvertisedScopes, s) {
			t.Errorf("oauth2AdvertisedScopes lists %s", s)
		}
	}
	srv := routedServerForContract(t)
	checked := 0
	for _, p := range srv.routePatterns {
		if !strings.Contains(p, ".well-known") || strings.HasSuffix(p, "/") || strings.Contains(p, "jwks") {
			continue
		}
		path := p
		if i := strings.Index(path, "/"); i > 0 {
			path = path[i:] // drop a METHOD or host prefix
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			continue
		}
		checked++
		if strings.Contains(rec.Body.String(), "scim:") {
			t.Errorf("%s lists a SCIM scope: %s", path, rec.Body.String())
		}
	}
	// The authorization-server, protected-resource and /idp/ documents at
	// least; a walk that found none would prove nothing.
	if checked < 3 {
		t.Fatalf("checked %d discovery documents", checked)
	}
	t.Logf("checked %d discovery documents", checked)
	for _, s := range srv.advertisedScopes() {
		if strings.HasPrefix(s, "scim:") {
			t.Errorf("advertisedScopes() offers %s", s)
		}
	}
}

// A CIMD client's requestable set is the advertised, deprecated and
// superseded scopes, so a SCIM scope is never among them, even declared.
func TestCIMDClientCannotRequestSCIM(t *testing.T) {
	got := cimdClientScopes("openid " + scopeSCIMRead + " " + scopeSCIMWrite)
	if slices.Contains(got, scopeSCIMRead) || slices.Contains(got, scopeSCIMWrite) {
		t.Errorf("a CIMD client may request %v", got)
	}
}

// Dynamic registration refuses SCIM scopes; an administrator's client may
// carry them.
func TestDynamicRegistrationRefusesSCIM(t *testing.T) {
	srv := routedServerForContract(t)
	for _, s := range []string{scopeSCIMRead, scopeSCIMWrite} {
		body, _ := json.Marshal(map[string]any{
			"redirect_uris": []string{"https://client.example/cb"}, "client_name": "x", "scope": "openid " + s,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp/oauth2/register", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handleOAuth2Register(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("registering for %s: %d %s", s, rec.Code, rec.Body.String())
		}
	}
	if err := validateClientScopes([]string{scopeSCIMRead, scopeSCIMWrite}); err != nil {
		t.Errorf("an administrator's client cannot be registered for SCIM: %v", err)
	}
	if _, ok := validScopes[scopeSCIMWrite]; !ok {
		t.Error("an API key cannot be minted with scim:write")
	}
	if !privilegedScopes[scopeSCIMRead] || !privilegedScopes[scopeSCIMWrite] {
		t.Error("the consent page would offer SCIM as an ordinary scope")
	}
}

// Granted to administrators only; with no administrator group, to nobody.
func TestSCIMScopeGrantedToAdministratorsOnly(t *testing.T) {
	h := &Handler{webuiAdminGroups: newGroupSet("condor-admins"),
		anyUserRead: &principalSet{}, anyUserWrite: &principalSet{}}
	req := []string{scopeSCIMRead, scopeSCIMWrite}
	if got := h.getScopesForGroups("root", []string{"condor-admins"}, req); !slices.Contains(got, scopeSCIMRead) || !slices.Contains(got, scopeSCIMWrite) {
		t.Errorf("an administrator was granted %v", got)
	}
	if got := h.getScopesForGroups("alice", []string{"users"}, req); len(got) != 0 {
		t.Errorf("a non-administrator was granted %v", got)
	}
	h.webuiAdminGroups = newGroupSet("")
	if got := h.getScopesForGroups("root", []string{"condor-admins"}, req); len(got) != 0 {
		t.Errorf("with no administrator group, %v was granted", got)
	}
}
