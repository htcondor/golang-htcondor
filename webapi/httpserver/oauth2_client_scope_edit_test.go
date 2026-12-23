package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ory/fosite"

	"github.com/htcondor/golang-htcondor/audit"
)

func TestPlanClientScopeEdit(t *testing.T) {
	current := clientScopePolicy{
		Stored:       []string{"openid", identityScope, "condor:/ADVERTISE_STARTD"},
		AllowIDToken: true,
	}
	refused := func(t *testing.T, id string, requested []string, idt *bool, status int, contains ...string) {
		t.Helper()
		_, err := planClientScopeEdit(id, current, requested, idt)
		var e *errClientScopeEdit
		if !errors.As(err, &e) {
			t.Fatalf("plan(%v) = %v, want a refusal", requested, err)
		}
		if e.status != status {
			t.Errorf("plan(%v): status %d, want %d", requested, e.status, status)
		}
		for _, c := range contains {
			if !strings.Contains(e.msg, c) {
				t.Errorf("plan(%v): %q does not name %q", requested, e.msg, c)
			}
		}
	}

	t.Run("every unsupported scope is named", func(t *testing.T) {
		refused(t, "c", []string{"openid", "bogus:a", "mcp:read", "bogus:b"}, nil, http.StatusBadRequest, "bogus:a", "bogus:b")
	})
	t.Run("a condor level creation refuses is refused", func(t *testing.T) {
		refused(t, "c", []string{"openid", "condor:/ADMINISTRATOR"}, nil, http.StatusBadRequest, "condor:/ADMINISTRATOR")
	})
	t.Run("duplicate", func(t *testing.T) {
		refused(t, "c", []string{"openid", "openid"}, nil, http.StatusBadRequest, "openid")
	})
	t.Run("empty", func(t *testing.T) {
		refused(t, "c", []string{}, nil, http.StatusBadRequest)
	})
	t.Run("placement client", func(t *testing.T) {
		refused(t, placementClientID, []string{"openid"}, nil, http.StatusConflict)
	})
	t.Run("idtoken_allowed disagreeing with the list", func(t *testing.T) {
		on, off := true, false
		refused(t, "c", []string{"openid"}, &on, http.StatusBadRequest, "idtoken_allowed")
		refused(t, "c", []string{"openid", idTokenScope}, &off, http.StatusBadRequest, "idtoken_allowed")
	})

	t.Run("a held scope that is no longer offered may stay", func(t *testing.T) {
		edit, err := planClientScopeEdit("c", current, []string{"openid", "condor:/ADVERTISE_STARTD"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"openid", "condor:/ADVERTISE_STARTD"}; !slices.Equal(edit.Stored, want) {
			t.Errorf("Stored = %v, want %v", edit.Stored, want)
		}
	})

	t.Run("idtoken is stored as the flag", func(t *testing.T) {
		on := true
		edit, err := planClientScopeEdit("c", current,
			[]string{"openid", "offline_access", condorScopeRead, condorScopeWrite, idTokenScope, projectScopeRoot}, &on)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"openid", "offline_access", condorScopeRead, condorScopeWrite}; !slices.Equal(edit.Stored, want) {
			t.Errorf("Stored = %v, want %v", edit.Stored, want)
		}
		if !edit.AllowIDToken {
			t.Error("AllowIDToken = false, want true")
		}
		if want := []string{"openid", identityScope, "condor:/ADVERTISE_STARTD", idTokenScope}; !slices.Equal(edit.Was, want) {
			t.Errorf("Was = %v, want %v", edit.Was, want)
		}
		if want := []string{"openid", "offline_access", condorScopeRead, condorScopeWrite, idTokenScope}; !slices.Equal(edit.Now, want) {
			t.Errorf("Now = %v, want %v", edit.Now, want)
		}
	})

	t.Run("an identity client may hold other scopes", func(t *testing.T) {
		// The per-request rule (identityScopeMixError) is not a
		// registration rule, at creation or here.
		if _, err := planClientScopeEdit("c", current, []string{"openid", identityScope, "mcp:read"}, nil); err != nil {
			t.Errorf("plan: %v", err)
		}
	})

	t.Run("every offered scope is accepted", func(t *testing.T) {
		all := []string{idTokenScope}
		for _, o := range clientScopeOptions() {
			all = append(all, o.Scope)
		}
		if _, err := planClientScopeEdit("c", clientScopePolicy{}, all, nil); err != nil {
			t.Errorf("plan(%v): %v", all, err)
		}
	})
}

func insertScopedClient(t *testing.T, db *sql.DB, id, scopes, grants string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO oauth2_clients
		(id, client_secret, redirect_uris, grant_types, response_types, scopes, public)
		VALUES (?, '', '[]', ?, '["code"]', ?, 0)`, id, grants, scopes); err != nil {
		t.Fatalf("insert client %s: %v", id, err)
	}
}

// The IRI web client: registered for the identity scope, then given what it
// needs to act for its users with HTCondor tools.
func TestPatchClientScopes(t *testing.T) {
	server, req := newProvenanceServer(t)
	rec := &fakeAuditRecorder{}
	server.SetAuditRecorder(rec)
	db := server.oauth2Provider.GetStorage().GetDB()
	insertScopedClient(t, db, "iri", `["openid","htcondor:identity"]`, `["authorization_code","refresh_token"]`)
	if _, err := setClientIDTokenAllowed(context.Background(), db, "iri", false); err != nil {
		t.Fatal(err)
	}

	patch := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.handleAdminUpdateClient(w, req("PATCH", "/api/v1/admin/oauth2/clients/iri", body))
		return w
	}

	before := findClient(t, listClients(t, server, req), "iri")
	if want := []string{"openid", identityScope}; !slices.Equal(before.Scopes, want) {
		t.Fatalf("listed scopes = %v, want %v", before.Scopes, want)
	}
	if len(before.RefreshBlockedBy) == 0 {
		t.Fatal("a client without offline_access is not flagged as unable to refresh")
	}

	w := patch(`{"scopes":["openid","offline_access","condor:/READ","condor:/WRITE","htcondor:idtoken"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch: status %d, body %s", w.Code, w.Body.String())
	}
	got := findClient(t, listClients(t, server, req), "iri")
	want := []string{"openid", "offline_access", condorScopeRead, condorScopeWrite, idTokenScope}
	if !slices.Equal(got.Scopes, want) {
		t.Errorf("listed scopes = %v, want %v", got.Scopes, want)
	}
	if !got.IDTokenAllowed {
		t.Error("idtoken_allowed is off after adding htcondor:idtoken to the scopes")
	}
	if len(got.RefreshBlockedBy) != 0 {
		t.Errorf("refresh_blocked_by = %v, want none", got.RefreshBlockedBy)
	}
	client, err := server.oauth2Provider.GetStorage().GetClient(context.Background(), "iri")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range want {
		if !client.GetScopes().Has(s) {
			t.Errorf("client may not request %s: %v", s, client.GetScopes())
		}
	}
	if client.GetScopes().Has(identityScope) {
		t.Errorf("client still holds %s: %v", identityScope, client.GetScopes())
	}

	e := rec.one(t, audit.AppClientChanged)
	checkEvent(t, e, audit.OutcomeSuccess, "root", "", "iri")
	if was, _ := e.Details["WasScopes"].([]string); !slices.Equal(was, []string{"openid", identityScope}) {
		t.Errorf("WasScopes = %v", e.Details["WasScopes"])
	}
	if now, _ := e.Details["NowScopes"].([]string); !slices.Equal(now, want) {
		t.Errorf("NowScopes = %v", e.Details["NowScopes"])
	}
	if _, ok := e.Details["WasGrantTypes"]; ok {
		t.Errorf("grant types reported changed: %v", e.Details)
	}

	// Unsupported scopes are refused by name, and nothing sent with them
	// is written.
	w = patch(`{"scopes":["openid","nope:one","nope:two"],"grant_types":["authorization_code"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unsupported: status %d, want 400", w.Code)
	}
	for _, name := range []string{"nope:one", "nope:two"} {
		if !strings.Contains(w.Body.String(), name) {
			t.Errorf("refusal %s does not name %s", w.Body.String(), name)
		}
	}
	got = findClient(t, listClients(t, server, req), "iri")
	if !slices.Equal(got.Scopes, want) || len(got.GrantTypes) != 2 {
		t.Errorf("a refused edit changed the client: scopes %v, grants %v", got.Scopes, got.GrantTypes)
	}

	// Dropping htcondor:idtoken from the list turns the flag off.
	if w = patch(`{"scopes":["openid","offline_access","condor:/READ","condor:/WRITE"]}`); w.Code != http.StatusOK {
		t.Fatalf("drop idtoken: status %d, body %s", w.Code, w.Body.String())
	}
	if got = findClient(t, listClients(t, server, req), "iri"); got.IDTokenAllowed || slices.Contains(got.Scopes, idTokenScope) {
		t.Errorf("idtoken still on: allowed=%v scopes=%v", got.IDTokenAllowed, got.Scopes)
	}

	// The legacy field still works, and the list follows it.
	if w = patch(`{"idtoken_allowed":true}`); w.Code != http.StatusOK {
		t.Fatalf("idtoken_allowed: status %d", w.Code)
	}
	if got = findClient(t, listClients(t, server, req), "iri"); !got.IDTokenAllowed || !slices.Contains(got.Scopes, idTokenScope) {
		t.Errorf("idtoken_allowed:true: allowed=%v scopes=%v", got.IDTokenAllowed, got.Scopes)
	}
	if n := len(rec.ofType(audit.AppClientChanged)); n != 3 {
		t.Errorf("%d client_changed events after three changes", n)
	}

	// Sending the same set again changes nothing and records nothing.
	if w = patch(`{"scopes":["openid","offline_access","condor:/READ","condor:/WRITE","htcondor:idtoken"]}`); w.Code != http.StatusOK {
		t.Fatalf("no-op: status %d", w.Code)
	}
	if n := len(rec.ofType(audit.AppClientChanged)); n != 3 {
		t.Errorf("a no-op edit was audited (%d events)", n)
	}

	w = httptest.NewRecorder()
	server.handleAdminUpdateClient(w, req("PATCH", "/api/v1/admin/oauth2/clients/nope", `{"scopes":["openid"]}`))
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown client: status %d, want 404", w.Code)
	}
}

// A grant-type change is audited too.
func TestPatchGrantTypesIsAudited(t *testing.T) {
	server, req := newProvenanceServer(t)
	rec := &fakeAuditRecorder{}
	server.SetAuditRecorder(rec)
	insertScopedClient(t, server.oauth2Provider.GetStorage().GetDB(), "app", `["openid"]`, `["authorization_code"]`)

	w := httptest.NewRecorder()
	server.handleAdminUpdateClient(w, req("PATCH", "/api/v1/admin/oauth2/clients/app",
		`{"grant_types":["authorization_code","refresh_token"]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("patch: status %d, body %s", w.Code, w.Body.String())
	}
	e := rec.one(t, audit.AppClientChanged)
	if was, _ := e.Details["WasGrantTypes"].([]string); !slices.Equal(was, []string{"authorization_code"}) {
		t.Errorf("WasGrantTypes = %v", e.Details["WasGrantTypes"])
	}
	if now, _ := e.Details["NowGrantTypes"].([]string); !slices.Equal(now, []string{"authorization_code", "refresh_token"}) {
		t.Errorf("NowGrantTypes = %v", e.Details["NowGrantTypes"])
	}
	if _, ok := e.Details["WasScopes"]; ok {
		t.Errorf("scopes reported changed: %v", e.Details)
	}
}

// adminPatchClient sends an administrator's PATCH for a client.
func adminPatchClient(t *testing.T, server *Server, clientID, body string) {
	t.Helper()
	server.webuiAdminGroups = newGroupSet("condor-admins")
	sid, _, err := server.sessionStore.Create("root", []string{"condor-admins"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPatch,
		"/api/v1/admin/oauth2/clients/"+clientID, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	w := httptest.NewRecorder()
	server.handleAdminUpdateClient(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH %s: status %d, body %s", body, w.Code, w.Body.String())
	}
}

// Adding a scope to a client upgrades no grant: an existing grant refreshes
// with what it was authorized with, and a new authorization for the added
// scope goes through the consent page. Removing a scope a grant holds ends
// that grant's refreshes.
func TestClientScopeEditDoesNotUpgradeGrants(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})
	ctx := context.Background()

	adminPatchClient(t, f.server, f.clientID, `{"scopes":["openid","offline_access","mcp:read"]}`)

	code := f.consent(t, "alice", nil, "openid offline_access mcp:read")
	status, body := f.token(t, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {"http://localhost:8080/callback"},
	})
	if status != http.StatusOK {
		t.Fatalf("code exchange: %d %v", status, body)
	}
	refreshToken, _ := body["refresh_token"].(string)
	if refreshToken == "" {
		t.Fatalf("no refresh token: %v", body)
	}

	adminPatchClient(t, f.server, f.clientID, `{"scopes":["openid","offline_access","mcp:read","mcp:write"]}`)

	status, body = f.refresh(t, refreshToken)
	if status != http.StatusOK {
		t.Fatalf("refresh after adding a scope: %d %v", status, body)
	}
	if scope, _ := body["scope"].(string); hasScope(scope, "mcp:write") || !hasScope(scope, "mcp:read") {
		t.Errorf("refreshed scope = %q, want mcp:read without mcp:write", scope)
	}
	access, _ := body["access_token"].(string)
	_, ar, err := f.server.oauth2Provider.GetProvider().IntrospectToken(ctx, access, fosite.AccessToken, newEmptySession())
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	if ar.GetGrantedScopes().Has("mcp:write") {
		t.Errorf("refreshed token holds mcp:write: %v", ar.GetGrantedScopes())
	}
	refreshToken, _ = body["refresh_token"].(string)

	// A signed-in user authorizing the client for the added scope is sent
	// to the consent page, not straight back with a code.
	sid, _, err := f.server.sessionStore.Create("alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	authz := httptest.NewRequestWithContext(ctx, http.MethodGet, "/mcp/oauth2/authorize?"+url.Values{
		"response_type": {"code"},
		"client_id":     {f.clientID},
		"redirect_uri":  {"http://localhost:8080/callback"},
		"scope":         {"openid offline_access mcp:read mcp:write"},
		"state":         {"teststate1234567890"},
		"nonce":         {"noncevalue1234567890"},
	}.Encode(), nil)
	authz.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	w := httptest.NewRecorder()
	f.server.handleOAuth2Authorize(w, authz)
	if w.Code != http.StatusFound {
		t.Fatalf("authorize: status %d, body %s", w.Code, w.Body.String())
	}
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != f.server.oauth2EndpointPath("consent") || loc.Query().Get("code") != "" {
		t.Fatalf("authorize redirected to %q, want the consent page", loc)
	}
	page := httptest.NewRecorder()
	f.server.handleOAuth2Consent(page, httptest.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `value="mcp:write"`) {
		t.Errorf("consent page (status %d) does not offer mcp:write", page.Code)
	}

	// Removing a scope the grant holds ends its refreshes.
	adminPatchClient(t, f.server, f.clientID, `{"scopes":["openid","offline_access"]}`)
	status, body = f.refresh(t, refreshToken)
	if status != http.StatusBadRequest || body["error"] != "invalid_scope" {
		t.Errorf("refresh after removing mcp:read: %d %v, want 400 invalid_scope", status, body)
	}
}
