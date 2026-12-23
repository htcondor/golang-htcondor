package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestClientScopeOptionsCoverSupported: the create form offers every scope a
// client may be registered for, except the ones that follow idtoken_allowed
// and the superseded spellings, each with text of its own, defaults first.
func TestClientScopeOptionsCoverSupported(t *testing.T) {
	t.Parallel()
	opts := clientScopeOptions()

	var got []string
	for _, o := range opts {
		got = append(got, o.Scope)
		if _, ok := clientScopeAdminText[o.Scope]; !ok {
			t.Errorf("%s has no create-form description", o.Scope)
		}
		if o.Description == "" {
			t.Errorf("%s has an empty description", o.Scope)
		}
		if o.Default != slices.Contains(defaultClientScopes, o.Scope) {
			t.Errorf("%s: default = %v", o.Scope, o.Default)
		}
	}

	var want []string
	for scope := range supportedClientScopes {
		if scope == idTokenScope || scope == projectScopeRoot {
			continue
		}
		if _, superseded := supersededScopes[scope]; superseded {
			continue
		}
		want = append(want, scope)
	}
	if !equalStringSets(got, want) {
		t.Errorf("offered %v, want %v", got, want)
	}

	if !slices.Equal(got[:len(defaultClientScopes)], defaultClientScopes) {
		t.Errorf("defaults are not first, in order: %v", got)
	}
	rest := got[len(defaultClientScopes):]
	if !slices.IsSorted(rest) {
		t.Errorf("non-default scopes are not sorted: %v", rest)
	}
	for i := 0; i < 5; i++ {
		var again []string
		for _, o := range clientScopeOptions() {
			again = append(again, o.Scope)
		}
		if !slices.Equal(again, got) {
			t.Fatalf("order changed between calls: %v then %v", got, again)
		}
	}
}

// TestScopeRequestedOnlyWithMatchesMixErrors holds the displayed rule to the
// one the authorization, device and token endpoints enforce.
func TestScopeRequestedOnlyWithMatchesMixErrors(t *testing.T) {
	t.Parallel()
	mixError := func(scopes []string) bool {
		return identityScopeMixError(scopes) || scimScopeMixError(scopes)
	}
	opts := clientScopeOptions()
	for _, o := range opts {
		if mixError(append([]string{o.Scope}, o.OnlyWith...)) {
			t.Errorf("%s with %v is refused, but the form says it is allowed", o.Scope, o.OnlyWith)
		}
		for _, other := range opts {
			if other.Scope == o.Scope || slices.Contains(o.OnlyWith, other.Scope) {
				continue
			}
			refused := mixError([]string{o.Scope, other.Scope})
			restricted := len(o.OnlyWith) > 0 ||
				(len(other.OnlyWith) > 0 && !slices.Contains(other.OnlyWith, o.Scope))
			if refused != restricted {
				t.Errorf("%s with %s: refused = %v, form says restricted = %v",
					o.Scope, other.Scope, refused, restricted)
			}
		}
	}
	if o := findScopeOption(t, opts, identityScope); !slices.Equal(o.OnlyWith, []string{"openid"}) {
		t.Errorf("htcondor:identity only_with = %v, want [openid]", o.OnlyWith)
	}
}

// TestAdminListClientsOffersScopes: the scope options reach the admin page on
// the client list it already loads.
func TestAdminListClientsOffersScopes(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})

	rec := httptest.NewRecorder()
	f.server.handleAdminListClients(rec, adminGetRequest(t, f.server, "/api/v1/admin/oauth2/clients"))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Clients      []AdminClient       `json:"clients"`
		ScopeOptions []clientScopeOption `json:"scope_options"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	if len(resp.Clients) == 0 {
		t.Error("the fixture's client is missing from the list")
	}
	if !slices.EqualFunc(resp.ScopeOptions, clientScopeOptions(), func(a, b clientScopeOption) bool {
		return a.Scope == b.Scope && a.Default == b.Default && a.Description == b.Description &&
			a.Restriction == b.Restriction && slices.Equal(a.OnlyWith, b.OnlyWith)
	}) {
		t.Errorf("scope_options = %+v", resp.ScopeOptions)
	}
	identity := findScopeOption(t, resp.ScopeOptions, identityScope)
	if identity.Default {
		t.Error("htcondor:identity is offered as a default")
	}
	if scim := findScopeOption(t, resp.ScopeOptions, scopeSCIMWrite); scim.Restriction == "" {
		t.Error("scim:write is offered without saying who is granted it")
	}
}

// TestAdminCreateIdentityClient creates the client a relying party that only
// signs users in needs: confidential, authorization_code only, and the
// identity scope alone.
func TestAdminCreateIdentityClient(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})

	rec := httptest.NewRecorder()
	f.server.handleAdminCreateClient(rec, adminPostRequest(t, f.server,
		"/api/v1/admin/oauth2/clients",
		`{"name":"IRI login","redirect_uris":["https://iri.example.edu/login/callback"],`+
			`"grant_types":["authorization_code"],"scopes":["htcondor:identity"],"public":false}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		ID              string   `json:"id"`
		ClientSecret    string   `json:"client_secret"`
		SecretShownOnce bool     `json:"secret_shown_once"`
		Scopes          []string `json:"scopes"`
		GrantTypes      []string `json:"grant_types"`
		Public          bool     `json:"public"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.ClientSecret == "" || !body.SecretShownOnce {
		t.Fatalf("a confidential client came back without its secret: %s", rec.Body.String())
	}
	if body.Public {
		t.Error("response says public")
	}
	if !slices.Equal(body.Scopes, []string{identityScope}) {
		t.Errorf("response scopes = %v", body.Scopes)
	}
	if !slices.Equal(body.GrantTypes, []string{authorizationCodeGrant}) {
		t.Errorf("response grant_types = %v", body.GrantTypes)
	}

	client, err := f.server.oauth2Provider.GetStorage().GetClient(context.Background(), body.ID)
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	if client.IsPublic() {
		t.Error("stored as public")
	}
	if err := bcrypt.CompareHashAndPassword(client.GetHashedSecret(), []byte(body.ClientSecret)); err != nil {
		t.Errorf("returned secret does not match the stored hash: %v", err)
	}
	if !slices.Contains(client.GetScopes(), identityScope) || slices.Contains(client.GetScopes(), "mcp:read") {
		t.Errorf("stored scopes = %v", client.GetScopes())
	}

	listRec := httptest.NewRecorder()
	f.server.handleAdminListClients(listRec, adminGetRequest(t, f.server, "/api/v1/admin/oauth2/clients"))
	var list struct {
		Clients []AdminClient `json:"clients"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	listed := findClient(t, list.Clients, body.ID)
	// The list names htcondor:idtoken while idtoken_allowed is on, which
	// it is for a new client.
	if !slices.Equal(listed.Scopes, []string{identityScope, idTokenScope}) || listed.Public {
		t.Errorf("listed as scopes %v public %v", listed.Scopes, listed.Public)
	}
}

// TestAdminCreateClientReportsDefaults: a creation with no scope or grant
// list reports what the client was stored with.
func TestAdminCreateClientReportsDefaults(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})

	rec := httptest.NewRecorder()
	f.server.handleAdminCreateClient(rec, adminPostRequest(t, f.server,
		"/api/v1/admin/oauth2/clients",
		`{"name":"defaults","redirect_uris":["https://example.org/cb"]}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Scopes     []string `json:"scopes"`
		GrantTypes []string `json:"grant_types"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !slices.Equal(body.Scopes, defaultClientScopes) {
		t.Errorf("scopes = %v, want %v", body.Scopes, defaultClientScopes)
	}
	if !slices.Equal(body.GrantTypes, defaultClientGrantTypes) {
		t.Errorf("grant_types = %v, want %v", body.GrantTypes, defaultClientGrantTypes)
	}
}

// TestAdminCreatePublicClient: a public client gets no secret and is refused
// the confidential-only grants.
func TestAdminCreatePublicClient(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, Config{})

	rec := httptest.NewRecorder()
	f.server.handleAdminCreateClient(rec, adminPostRequest(t, f.server,
		"/api/v1/admin/oauth2/clients",
		`{"name":"cli","public":true,"redirect_uris":["http://127.0.0.1:8111/cb"],`+
			`"grant_types":["authorization_code","refresh_token"],"scopes":["openid","mcp:read"]}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, has := body["client_secret"]; has {
		t.Error("a public client was issued a secret")
	}
	if public, _ := body["public"].(bool); !public {
		t.Error("response does not say public")
	}

	rec = httptest.NewRecorder()
	f.server.handleAdminCreateClient(rec, adminPostRequest(t, f.server,
		"/api/v1/admin/oauth2/clients",
		`{"name":"public exchanger","public":true,`+
			`"grant_types":["urn:ietf:params:oauth:grant-type:token-exchange"]}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("public client with token exchange: status %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// adminGetRequest builds a GET carrying an administrator's web session.
func adminGetRequest(t *testing.T, server *Server, target string) *http.Request {
	t.Helper()
	server.webuiAdminGroups = newGroupSet("condor-admins")
	sid, _, err := server.sessionStore.Create("root", []string{"condor-admins"})
	if err != nil {
		t.Fatalf("session create: %v", err)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	return r
}

func findScopeOption(t *testing.T, opts []clientScopeOption, scope string) clientScopeOption {
	t.Helper()
	for _, o := range opts {
		if o.Scope == scope {
			return o
		}
	}
	t.Fatalf("%s is not offered", scope)
	return clientScopeOption{}
}

func equalStringSets(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
