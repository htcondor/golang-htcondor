package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/mcpserver"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

const consentTestRedirect = "http://localhost:8080/callback"

var consentTestScopes = []string{"openid", "offline_access", "mcp:read", "mcp:write", "condor:/READ", "condor:/WRITE"}

// consentEnv is limitEnv with a client that holds no project scope, as one
// registered before project scopes existed, and mo signed in to a browser.
type consentEnv struct {
	*limitEnv
	secret  string
	cookie  *http.Cookie
	submits []context.Context
}

func newConsentEnv(t *testing.T) *consentEnv {
	t.Helper()
	e := &consentEnv{limitEnv: newLimitEnv(t)}
	e.secret = insertConfidentialClient(t, e.s, "app",
		[]string{authorizationCodeGrant, "refresh_token", deviceCodeGrant}, append(slices.Clone(consentTestScopes), idTokenScope))
	if _, err := e.s.oauth2Provider.GetStorage().GetDB().ExecContext(context.Background(),
		`UPDATE oauth2_clients SET redirect_uris = ?, response_types = '["code"]' WHERE id = 'app'`,
		`["`+consentTestRedirect+`"]`); err != nil {
		t.Fatal(err)
	}
	sid, _, err := e.s.sessionStore.CreateSession(SessionData{Username: mo})
	if err != nil {
		t.Fatal(err)
	}
	e.cookie = testSessionCookie(sid)
	e.s.submitHook = func(ctx context.Context, _ string) (int, []*classad.ClassAd, error) {
		e.submits = append(e.submits, ctx)
		return 7, nil, nil
	}
	return e
}

// browser sends a request with mo's session; form, when set, is posted.
func (e *consentEnv) browser(t *testing.T, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	method, body := http.MethodGet, ""
	if form != nil {
		method, body = http.MethodPost, form.Encode()
	}
	req := httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(body))
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if e.cookie != nil {
		req.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	return rec
}

// token posts to the token endpoint and returns the status and the answer.
func (e *consentEnv) tokenCall(t *testing.T, form url.Values) (int, map[string]any) {
	t.Helper()
	form.Set("client_id", "app")
	form.Set("client_secret", e.secret)
	rec := postTokenExchange(t, e.s, form)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("token endpoint: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Code, out
}

var (
	formInput   = regexp.MustCompile(`<input type="(?:hidden|checkbox)" name="([^"]+)" value="([^"]*)"`)
	projectOpts = regexp.MustCompile(`<option value="([^"]*)"`)
)

// offeredProjects are the selector's values, or nil when the page has none.
func offeredProjects(page string) []string {
	var out []string
	for _, m := range projectOpts.FindAllStringSubmatch(page, -1) {
		out = append(out, m[1])
	}
	return out
}

// approval is what the page's form submits with every box as rendered and
// project chosen.
func approval(page, project string) url.Values {
	form := url.Values{}
	for _, m := range formInput.FindAllStringSubmatch(page, -1) {
		form.Add(m[1], m[2])
	}
	form.Set("action", "approve")
	if offeredProjects(page) != nil {
		form.Set(consentProjectField, project)
	}
	return form
}

// consentPage starts the code flow and returns the consent page.
func (e *consentEnv) consentPage(t *testing.T, scopes []string) string {
	t.Helper()
	q := url.Values{
		"response_type": {"code"}, "client_id": {"app"}, "redirect_uri": {consentTestRedirect},
		"scope": {strings.Join(scopes, " ")}, "state": {"a-client-state"},
	}
	rec := e.browser(t, "/mcp/oauth2/authorize?"+q.Encode(), nil)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.Contains(loc, "/consent?state=") {
		t.Fatalf("authorize = %d %q %s", rec.Code, loc, rec.Body.String())
	}
	rec = e.browser(t, loc, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("consent page = %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func (e *consentEnv) redeemCode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("consent = %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	status, tok := e.tokenCall(t, url.Values{
		"grant_type": {authorizationCodeGrant}, "code": {loc.Query().Get("code")}, "redirect_uri": {consentTestRedirect},
	})
	if status != http.StatusOK {
		t.Fatalf("code exchange = %d %v", status, tok)
	}
	return tok
}

// devicePage starts the device flow and returns the device code and the
// consent page for it.
func (e *consentEnv) devicePage(t *testing.T) (deviceCode, page string) {
	t.Helper()
	return e.devicePageFor(t, consentTestScopes)
}

// devicePageFor is devicePage asking for scopes.
func (e *consentEnv) devicePageFor(t *testing.T, scopes []string) (deviceCode, page string) {
	t.Helper()
	rec := e.browser(t, "/mcp/oauth2/device/authorize", url.Values{
		"client_id": {"app"}, "client_secret": {e.secret}, "scope": {strings.Join(scopes, " ")},
	})
	var start struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &start) != nil {
		t.Fatalf("device authorization = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.browser(t, "/mcp/oauth2/device/verify?user_code="+url.QueryEscape(start.UserCode), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("device page = %d %s", rec.Code, rec.Body.String())
	}
	return start.DeviceCode, rec.Body.String()
}

// limitOf is the project whoami gives for an access token, and the one a
// submission with it is made for. They must agree.
func (e *consentEnv) limitOf(t *testing.T, tok map[string]any) string {
	t.Helper()
	bearer, _ := tok["access_token"].(string)
	var who WhoAmIResponse
	rec := e.bearer(t, bearer, http.MethodGet, "/api/v1/whoami", "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &who) != nil || who.User != mo {
		t.Fatalf("whoami = %d %s", rec.Code, rec.Body.String())
	}
	before := len(e.submits)
	rec = e.bearer(t, bearer, http.MethodPost, "/api/v1/jobs", `{"submit_file":"executable = /bin/true\nqueue"}`)
	if rec.Code != http.StatusCreated || len(e.submits) != before+1 {
		t.Fatalf("submit = %d %s", rec.Code, rec.Body.String())
	}
	ctx := e.submits[before]
	if read, submit := ownerscope.Project(ctx), htcondor.SubmitProjectFromContext(ctx); read != who.Project || submit != who.Project {
		t.Errorf("whoami says %q; the submission reads %q and submits to %q", who.Project, read, submit)
	}
	return who.Project
}

// The project chosen on either consent page limits the grant, for as long as
// it is refreshed and until the account leaves the project. "No project
// limit" does not.
func TestConsentProjectLimitsTheGrant(t *testing.T) {
	for _, flow := range []string{"browser", "device"} {
		for _, choice := range []string{"", "lab"} {
			t.Run(flow+"/"+choice, func(t *testing.T) {
				e := newConsentEnv(t)
				var tok map[string]any
				var page string
				if flow == "browser" {
					page = e.consentPage(t, consentTestScopes)
					tok = e.redeemCode(t, e.browser(t, "/mcp/oauth2/consent", approval(page, choice)))
				} else {
					var code string
					code, page = e.devicePage(t)
					if rec := e.browser(t, "/mcp/oauth2/device/verify", approval(page, choice)); rec.Code != http.StatusOK {
						t.Fatalf("approval = %d %s", rec.Code, rec.Body.String())
					}
					var status int
					if status, tok = e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {code}}); status != http.StatusOK {
						t.Fatalf("device token = %d %v", status, tok)
					}
				}
				if got := offeredProjects(page); !slices.Equal(got, []string{"", "lab", "second"}) {
					t.Errorf("offered %q", got)
				}
				// The client holds no project scope; the limit is not one.
				if scope, _ := tok["scope"].(string); strings.Contains(scope, projectScopeRoot) {
					t.Errorf("granted %q", scope)
				}
				if got := e.limitOf(t, tok); got != choice {
					t.Errorf("limited to %q, chose %q", got, choice)
				}
				for range 2 {
					status, next := e.tokenCall(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}})
					if status != http.StatusOK {
						t.Fatalf("refresh = %d %v", status, next)
					}
					if tok = next; e.limitOf(t, tok) != choice {
						t.Error("a refresh changed the limit")
					}
				}

				e.recs.set("lab", "_htc_Members", `{}`)
				e.s.projectLimits.mu.Lock()
				e.s.projectLimits.entries = nil // a minute later
				e.s.projectLimits.mu.Unlock()
				want := http.StatusCreated
				if choice != "" {
					want = http.StatusForbidden
				}
				if rec := e.bearer(t, tok["access_token"].(string), http.MethodPost, "/api/v1/jobs",
					`{"submit_file":"executable = /bin/true\nqueue"}`); rec.Code != want {
					t.Errorf("after leaving lab: submit = %d %s, want %d", rec.Code, rec.Body.String(), want)
				}
			})
		}
	}
}

// The tokens minted for a limited grant, by any path, name its project.
func TestConsentProjectInMintedTokens(t *testing.T) {
	e := newConsentEnv(t)
	// The default project is another one, so a limit that was lost shows.
	e.recs.set(mo, "_htc_DefaultProject", `"second"`)
	page := e.consentPage(t, append(slices.Clone(consentTestScopes), idTokenScope))
	if !strings.Contains(page, "can\n               still see and change your other jobs") {
		t.Error("the page does not say what HTCondor's own tools can still do")
	}
	tok := e.redeemCode(t, e.browser(t, "/mcp/oauth2/consent", approval(page, "lab")))
	bearer := tok["access_token"].(string)
	if !isAccessIDToken(bearer) {
		t.Fatal("the access token is not an IDTOKEN")
	}
	if got := mintedClaims(t, bearer)["project"]; got != "lab" {
		t.Errorf("the access token names %v", got)
	}

	ar, err := e.s.oauth2Provider.IntrospectAccessToken(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	minted, err := e.s.generateGrantHTCondorToken(mo, grantIdentity(ar), grantScopes(ar))
	if err != nil || mintedClaims(t, minted)["project"] != "lab" {
		t.Errorf("the schedd credential: %v", err)
	}
	if err := e.s.checkOAuth2Grant(context.Background(), bearer, grantScopes(ar)); err != nil {
		t.Errorf("re-checking the grant: %v", err)
	}
	probe, err := e.s.mintGrantProbeToken(withGrantProjectContext(context.Background(), "lab"), mo, ar.GetGrantedScopes())
	if err != nil || mintedClaims(t, probe)["project"] != "lab" {
		t.Errorf("the probe token: %v", err)
	}
}

// Which projects the page offers.
func TestLimitableProjects(t *testing.T) {
	e := newConsentEnv(t)
	offered := func() []string { return offeredProjects(e.consentPage(t, consentTestScopes)) }

	e.recs.set(mo, "_htc_DefaultProject", `"second"`)
	if got := offered(); !slices.Equal(got, []string{"", "second", "lab"}) {
		t.Errorf("with a default: %q", got)
	}
	// Every project offered is one the approval accepts.
	for _, p := range offered()[1:] {
		if _, err := e.s.consentProject(context.Background(), url.Values{consentProjectField: {p}}, mo, "app", consentTestScopes); err != nil {
			t.Errorf("%s is offered and refused: %v", p, err)
		}
	}
	e.recs.set("second", "Enabled", "false")
	if got := offered(); got != nil {
		t.Errorf("with one project left: %q", got)
	}
	e.recs.set("second", "Enabled", "true")
	e.recs.mu.Lock()
	e.recs.err = errors.New("no schedd")
	e.recs.mu.Unlock()
	if got := offered(); got != nil {
		t.Errorf("with no records to read: %q", got)
	}
}

// A lead may limit a grant to a project it leads and is not listed in.
func TestLimitableProjectsIncludeLedOnes(t *testing.T) {
	e := newProjectsEnv(t)
	e.recs.add(t, `[Name = "also"; _htc_Members = {"lena@ap.example"}; _htc_MembersVersion = 1]`)
	got, err := e.s.limitableProjects(context.Background(), lena)
	if err != nil || !slices.Equal(got, []string{"also", "lab"}) {
		t.Errorf("limitableProjects = %q, %v", got, err)
	}
}

func TestProjectLimitApplies(t *testing.T) {
	for _, c := range []struct {
		client string
		scopes []string
		want   bool
	}{
		{"app", []string{"openid", "mcp:read"}, true},
		{"app", []string{"condor:/READ"}, true},
		{"app", []string{"openid", "profile", "email", "offline_access"}, false},
		{"app", []string{"openid", identityScope}, false},
		{"app", []string{"mcp:read", projectScope("lab")}, false},
		{"app", []string{scopeSCIMRead}, false},
		{sshGatewayClientID, sshGatewayScopes, false},
	} {
		if got := projectLimitApplies(c.client, c.scopes); got != c.want {
			t.Errorf("projectLimitApplies(%s, %v) = %v", c.client, c.scopes, got)
		}
	}
}

// A choice the account may not make is refused on both pages with nothing
// granted, and the same request can then be approved.
func TestConsentProjectRefused(t *testing.T) {
	e := newConsentEnv(t)
	page := e.consentPage(t, consentTestScopes)
	code, devicePage := e.devicePage(t)
	for _, bad := range []string{"other", "nosuch", `x" || true || "`} {
		rec := e.browser(t, "/mcp/oauth2/consent", approval(page, bad))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.Contains(rec.Body.String(), "not one of your projects") {
			t.Errorf("browser, %q: %d %q", bad, rec.Code, rec.Header().Get("Location"))
		}
		if rec := e.browser(t, "/mcp/oauth2/device/verify", approval(devicePage, bad)); rec.Code != http.StatusBadRequest {
			t.Errorf("device, %q: %d", bad, rec.Code)
		}
	}
	if status, body := e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {code}}); body["error"] != "authorization_pending" {
		t.Errorf("after refused approvals the device code answers %d %v", status, body)
	}

	e.recs.mu.Lock()
	e.recs.err = errors.New("no schedd")
	e.recs.mu.Unlock()
	if rec := e.browser(t, "/mcp/oauth2/consent", approval(page, "lab")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("with no records to read: %d", rec.Code)
	}
	e.recs.mu.Lock()
	e.recs.err = nil
	e.recs.mu.Unlock()
	if got := e.limitOf(t, e.redeemCode(t, e.browser(t, "/mcp/oauth2/consent", approval(page, "LAB")))); got != "lab" {
		t.Errorf("approved after refusals: limited to %q", got)
	}

	for _, c := range []struct {
		client string
		scopes []string
		ok     bool
	}{
		{sshGatewayClientID, sshGatewayScopes, false},
		{"app", []string{"mcp:read", projectScope("second")}, false},
		{"app", []string{"mcp:read", projectScope("Lab")}, true},
	} {
		_, err := e.s.consentProject(context.Background(), url.Values{consentProjectField: {"lab"}}, mo, c.client, c.scopes)
		if (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.client, c.scopes, err)
		}
	}
}

// A token exchanged from a grant limited at consent keeps the limit, though
// neither client holds a project scope.
func TestTokenExchangeKeepsTheConsentProject(t *testing.T) {
	server, _ := newProvenanceServer(t)
	secret := insertConfidentialClient(t, server, "gateway", []string{tokenExchangeGrantType}, []string{"condor:/READ"})
	subject := mintSubjectToken(t, server, "alice", []string{"condor:/READ"})
	setSessionProject(t, server, "lab")
	rec := postTokenExchange(t, server, url.Values{
		"grant_type": {tokenExchangeGrantType}, "client_id": {"gateway"}, "client_secret": {secret},
		"subject_token": {subject}, "subject_token_type": {tokenTypeAccessToken},
	})
	var resp struct {
		AccessToken string `json:"access_token"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
		t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
	}
	ar, err := server.oauth2Provider.IntrospectAccessToken(context.Background(), resp.AccessToken)
	if err != nil || grantProjectLimit(ar) != "lab" {
		t.Errorf("the exchanged grant: %v, %v", ar, err)
	}
}

// setSessionProject limits every stored access token's grant to project, as
// consent does.
func setSessionProject(t *testing.T, s *Server, project string) {
	t.Helper()
	if _, err := s.oauth2Provider.GetStorage().GetDB().ExecContext(context.Background(),
		`UPDATE oauth2_access_tokens SET session_data = json_set(session_data, '$.projectLimit', ?)`, project); err != nil {
		t.Fatal(err)
	}
}

// The grant listings name the limit.
func TestGrantListingsNameTheConsentProject(t *testing.T) {
	e := newConsentEnv(t)
	for _, choice := range []string{"lab", ""} {
		e.redeemCode(t, e.browser(t, "/mcp/oauth2/consent", approval(e.consentPage(t, consentTestScopes), choice)))
		var got struct {
			Grants []Grant `json:"grants"`
		}
		rec := e.browser(t, "/api/v1/oauth2/grants", nil)
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got.Grants) != 1 {
			t.Fatalf("grants = %d %s", rec.Code, rec.Body.String())
		}
		if g := got.Grants[0]; !slices.Equal(g.Projects, []string{"lab"}) || g.Unlimited != (choice == "") {
			t.Errorf("after choosing %q: projects %q, unlimited %v", choice, g.Projects, g.Unlimited)
		}
	}

	sid, _, err := e.s.sessionStore.CreateSession(SessionData{Username: "op@ap.example", Groups: []string{"condor-admins"}})
	if err != nil {
		t.Fatal(err)
	}
	e.cookie = testSessionCookie(sid)
	var all struct {
		Tokens []AdminToken `json:"tokens"`
	}
	rec := e.browser(t, "/api/v1/admin/oauth2/tokens", nil)
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &all) != nil {
		t.Fatalf("admin tokens = %d %s", rec.Code, rec.Body.String())
	}
	count := map[string]int{}
	for _, tok := range all.Tokens {
		count[tok.Project]++
	}
	if count["lab"] != 2 || count[""] != 2 {
		t.Errorf("admin listing: %v", count)
	}
}

// The credential the schedd sees names the chosen project on the first
// request, on later ones, and when it is renewed, over REST and MCP.
func TestConsentProjectInScheddCredentials(t *testing.T) {
	e := newConsentEnv(t)
	// The default project is another one, so a limit that was lost shows.
	e.recs.set(mo, "_htc_DefaultProject", `"second"`)
	tok := e.redeemCode(t, e.browser(t, "/mcp/oauth2/consent", approval(e.consentPage(t, consentTestScopes), "lab")))
	bearer := tok["access_token"].(string)
	check := func(what string, ctx context.Context) {
		t.Helper()
		cred, ok := htcondor.CallerCredentialFromContext(ctx)
		if !ok {
			t.Fatalf("%s: no credential", what)
		}
		if got := mintedClaims(t, cred.Token())["project"]; got != "lab" {
			t.Errorf("%s: the credential names %v", what, got)
		}
		fresh, err := cred.Renew(context.Background())
		if err != nil {
			t.Errorf("%s: %v", what, err)
			return
		}
		if got := mintedClaims(t, fresh.Token())["project"]; got != "lab" {
			t.Errorf("%s: the renewed credential names %v", what, got)
		}
	}
	for i, what := range []string{"first REST request", "later REST request"} {
		if rec := e.bearer(t, bearer, http.MethodPost, "/api/v1/jobs", `{"submit_file":"executable = /bin/true\nqueue"}`); rec.Code != http.StatusCreated {
			t.Fatalf("%s = %d %s", what, rec.Code, rec.Body.String())
		}
		check(what, e.submits[i])
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp", nil)
	req.Header.Set("Accept", mcpserver.AcceptHeader)
	req.Header.Set("Authorization", "Bearer "+bearer)
	ctx, _, ok := e.s.mcpAuthContext(httptest.NewRecorder(), req)
	if !ok {
		t.Fatal("mcpAuthContext refused the bearer")
	}
	check("MCP", ctx)
}

// A grant approved with no project limit names no project in any credential
// the schedd sees -- the access token, REST and MCP -- though the records
// account has a default project; the consent page starts at no limit.
func TestNoProjectLimitNamesNoProject(t *testing.T) {
	e := newConsentEnv(t)
	e.s.accountDirectory = AccountDirectoryRecords
	e.recs.set(mo, "_htc_DefaultProject", `"second"`)
	page := e.consentPage(t, append(slices.Clone(consentTestScopes), idTokenScope))
	if !strings.Contains(page, `<option value="" selected>`) || strings.Contains(page, `value="second" selected`) {
		t.Error("the consent page does not start at no project limit")
	}
	tok := e.redeemCode(t, e.browser(t, "/mcp/oauth2/consent", approval(page, "")))
	bearer := tok["access_token"].(string)
	if !isAccessIDToken(bearer) {
		t.Fatal("the access token is not an IDTOKEN")
	}
	if got := mintedClaims(t, bearer)["project"]; got != nil {
		t.Errorf("the access token names %v", got)
	}
	check := func(what string, ctx context.Context) {
		t.Helper()
		cred, ok := htcondor.CallerCredentialFromContext(ctx)
		if !ok {
			t.Fatalf("%s: no credential", what)
		}
		if got := mintedClaims(t, cred.Token())["project"]; got != nil {
			t.Errorf("%s: the credential names %v", what, got)
		}
	}
	if rec := e.bearer(t, bearer, http.MethodPost, "/api/v1/jobs", `{"submit_file":"executable = /bin/true\nqueue"}`); rec.Code != http.StatusCreated {
		t.Fatalf("REST submit = %d %s", rec.Code, rec.Body.String())
	}
	check("REST submit", e.submits[0])
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp", nil)
	req.Header.Set("Accept", mcpserver.AcceptHeader)
	req.Header.Set("Authorization", "Bearer "+bearer)
	ctx, _, ok := e.s.mcpAuthContext(httptest.NewRecorder(), req)
	if !ok {
		t.Fatal("mcpAuthContext refused the bearer")
	}
	check("MCP", ctx)

	// Its refresh names none either.
	code, out := e.tokenCall(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}})
	if code != http.StatusOK || mintedClaims(t, out["access_token"].(string))["project"] != nil {
		t.Fatalf("refresh = %d %v", code, out)
	}
	// Where every token must name a project, the refresh of this grant,
	// which has no project limit, names the account's default.
	e.s.tokenRequireProject = true
	code, out = e.tokenCall(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {out["refresh_token"].(string)}})
	if code != http.StatusOK {
		t.Fatalf("refresh with a project required = %d %v", code, out)
	}
	if got := mintedClaims(t, out["access_token"].(string))["project"]; got != "second" {
		t.Errorf("the refreshed token names %v, want the default", got)
	}
	// With no default and two projects there is none to name: the
	// refresh is refused as invalid_grant, saying why, not as a
	// server_error a client retries.
	e.recs.set(mo, "_htc_DefaultProject", `""`)
	e.s.requiredProjects.forget()
	code, out = e.tokenCall(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {out["refresh_token"].(string)}})
	if code != http.StatusBadRequest || out["error"] != "invalid_grant" ||
		!strings.Contains(fmt.Sprint(out["error_description"]), "HTTP_API_TOKEN_REQUIRE_PROJECT") {
		t.Errorf("refresh with no project to name = %d %v", code, out)
	}
}

// projectOracle records the project each check's tokens would name.
type projectOracle struct{ seen []string }

func (*projectOracle) Name() string { return OracleScheddACL }
func (o *projectOracle) Check(ctx context.Context, _ string, _ []string) (ReauthDecision, error) {
	o.seen = append(o.seen, grantProjectFromContext(ctx))
	return ReauthDecision{Status: UserStatusActive}, nil
}

// The access point is asked what the account may do with the project the
// grant is for, at consent, at the code exchange and at a refresh.
func TestConsentProjectReachesTheACLCheck(t *testing.T) {
	e := newConsentEnv(t)
	oracle := &projectOracle{}
	e.s.revocationOracles = []RevocationOracle{oracle}
	step := func(what string, f func()) {
		t.Helper()
		oracle.seen = nil
		f()
		if len(oracle.seen) == 0 || slices.ContainsFunc(oracle.seen, func(p string) bool { return p != "lab" }) {
			t.Errorf("%s checked for projects %q", what, oracle.seen)
		}
	}
	page := e.consentPage(t, consentTestScopes)
	var rec *httptest.ResponseRecorder
	step("consent", func() { rec = e.browser(t, "/mcp/oauth2/consent", approval(page, "lab")) })
	var tok map[string]any
	step("the code exchange", func() { tok = e.redeemCode(t, rec) })
	step("a refresh", func() {
		if status, out := e.tokenCall(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}}); status != http.StatusOK {
			t.Errorf("refresh = %d %v", status, out)
		}
	})
	code, devicePage := e.devicePage(t)
	step("device approval", func() { e.browser(t, "/mcp/oauth2/device/verify", approval(devicePage, "lab")) })
	step("the device exchange", func() {
		if status, out := e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {code}}); status != http.StatusOK {
			t.Errorf("device token = %d %v", status, out)
		}
	})
}

// Where every token must name a project and the account has none to name
// -- two projects, no default -- the device-code poll is refused as
// access_denied and a token exchange as invalid_grant, saying why, not as a
// server_error a client retries.
func TestRequiredProjectRefusals(t *testing.T) {
	e := newConsentEnv(t)
	device := func() (code string) {
		t.Helper()
		code, page := e.devicePageFor(t, append(slices.Clone(consentTestScopes), idTokenScope))
		if rec := e.browser(t, "/mcp/oauth2/device/verify", approval(page, "")); rec.Code != http.StatusOK {
			t.Fatalf("device approval = %d %s", rec.Code, rec.Body.String())
		}
		return code
	}
	status, tok := e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {device()}})
	if status != http.StatusOK {
		t.Fatalf("device token = %d %v", status, tok)
	}
	pending := device()
	e.s.tokenRequireProject = true
	e.s.requiredProjects.forget()
	refused := func(what string, status int, out map[string]any, want string) {
		t.Helper()
		if status != http.StatusBadRequest || out["error"] != want ||
			!strings.Contains(fmt.Sprint(out["message"]), "HTTP_API_TOKEN_REQUIRE_PROJECT") {
			t.Errorf("%s = %d %v, want 400 %s", what, status, out, want)
		}
	}
	status, out := e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {pending}})
	refused("device poll", status, out, "access_denied")

	secret := insertConfidentialClient(t, e.s, "gateway", []string{tokenExchangeGrantType}, []string{"condor:/READ"})
	rec := postTokenExchange(t, e.s, url.Values{
		"grant_type": {tokenExchangeGrantType}, "client_id": {"gateway"}, "client_secret": {secret},
		"subject_token": {tok["access_token"].(string)}, "subject_token_type": {tokenTypeAccessToken},
	})
	out = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
	}
	refused("token exchange", rec.Code, out, "invalid_grant")

	// With a default to name, both go through.
	e.recs.set(mo, "_htc_DefaultProject", `"second"`)
	e.s.requiredProjects.forget()
	if status, out := e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {device()}}); status != http.StatusOK ||
		mintedClaims(t, out["access_token"].(string))["project"] != "second" {
		t.Errorf("device token with a default = %d %v", status, out)
	}
	rec = postTokenExchange(t, e.s, url.Values{
		"grant_type": {tokenExchangeGrantType}, "client_id": {"gateway"}, "client_secret": {secret},
		"subject_token": {tok["access_token"].(string)}, "subject_token_type": {tokenTypeAccessToken},
	})
	if rec.Code != http.StatusOK {
		t.Errorf("exchange with a default = %d %s", rec.Code, rec.Body.String())
	}
}

// A bearer grant's renewed credential, naming another project than the
// first where one is required and the default moved, takes its own tag,
// not the first token's.
func TestBearerRenewalFollowsTheRequiredProject(t *testing.T) {
	e := newConsentEnv(t)
	code, page := e.devicePage(t)
	if rec := e.browser(t, "/mcp/oauth2/device/verify", approval(page, "")); rec.Code != http.StatusOK {
		t.Fatalf("device approval = %d %s", rec.Code, rec.Body.String())
	}
	status, tok := e.tokenCall(t, url.Values{"grant_type": {deviceCodeGrant}, "device_code": {code}})
	if status != http.StatusOK {
		t.Fatalf("device token = %d %v", status, tok)
	}
	e.s.tokenRequireProject = true
	e.recs.set(mo, "_htc_DefaultProject", `"lab"`)
	e.s.requiredProjects.forget()
	request := func() context.Context {
		t.Helper()
		r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
		r.Header.Set("Authorization", "Bearer "+tok["access_token"].(string))
		ctx, err := e.s.createAuthenticatedContext(r)
		if err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	first := credTestSecConfig(request(), t, "first")
	if got := mintedClaims(t, first.Token)["project"]; got != "lab" {
		t.Fatalf("the first credential names %v, want lab", got)
	}
	e.recs.set(mo, "_htc_DefaultProject", `"second"`)
	e.s.requiredProjects.forget()
	renewed := credTestSecConfig(renewedTo(request(), t, "after the default moved"), t, "renewed")
	if got := mintedClaims(t, renewed.Token)["project"]; got != "second" {
		t.Fatalf("the renewed credential names %v, want second", got)
	}
	if renewed.SecurityTag == first.SecurityTag || renewed.SecurityTag != sessionTagFor("", renewed.Token) {
		t.Errorf("the renewal for second is tagged %q; the first credential's is %q", renewed.SecurityTag, first.SecurityTag)
	}
}
