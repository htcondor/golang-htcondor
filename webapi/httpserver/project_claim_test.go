package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/ory/fosite"
)

// A token names the project asked for, and only while the account is an
// enabled member (or lead) of an enabled project. With none asked for it
// names none, whatever the account's default -- unless every token must:
// then the default, else the only project, else the mint is refused.
func TestTokenProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newProjectsEnv(t)
	check := func(account, asked, want string, wantErr error) {
		t.Helper()
		e.s.requiredProjects.forget() // the records change between checks
		got, err := e.s.tokenProject(ctx, account, asked)
		if !errors.Is(err, wantErr) || (wantErr == nil && err != nil) || got != want {
			t.Errorf("tokenProject(%s, %q) = %q, %v; want %q, %v", account, asked, got, err, want, wantErr)
		}
	}
	check(mo, "", "", nil)
	check(mo, "LAB", "lab", nil)
	check(mo, "other", "", errProjectRefused)
	check(mo, "nosuch", "", errProjectRefused)
	check(lena, "lab", "lab", nil) // a lead, not listed

	// The default project is never put in a token, with either directory.
	e.recs.set(mo, "_htc_DefaultProject", `"lab"`)
	for _, dir := range []string{AccountDirectoryRecords, AccountDirectoryPlacementd} {
		e.s.accountDirectory = dir
		check(mo, "", "", nil)
	}
	e.s.accountDirectory = AccountDirectoryRecords
	e.recs.set(mo, "_htc_DefaultProject", `"other"`)
	check(mo, "", "", nil)

	// Every token must name one: none asked for takes the default, else
	// the only project; with neither it is refused.
	e.s.tokenRequireProject = true
	e.recs.set(mo, "_htc_DefaultProject", `""`)
	check(mo, "", "lab", nil) // the only one
	check(lena, "", "", errProjectRequired)
	e.recs.set("other", "_htc_Members", `{"nia@ap.example", "mo@ap.example"}`)
	check(mo, "", "", errProjectRequired) // two, no default
	e.recs.set(mo, "_htc_DefaultProject", `"other"`)
	check(mo, "", "other", nil)
	e.recs.set(mo, "_htc_DefaultProject", `"gone"`)
	check(mo, "", "", errProjectRequired) // a stale default, two projects
	check(mo, "lab", "lab", nil)
	e.recs.set("other", "_htc_Members", `{"nia@ap.example"}`)
	e.recs.set(mo, "_htc_DefaultProject", `""`)
	e.s.tokenRequireProject = false

	// An expired membership.
	if err := e.s.setMemberMeta(ctx, "lab", mo, projectRoleMember, e.clock.Now().Add(time.Hour), "root"); err != nil {
		t.Fatal(err)
	}
	check(mo, "lab", "lab", nil)
	e.clock.advance(2 * time.Hour)
	check(mo, "lab", "", errProjectRefused)
	if err := e.s.setMemberMeta(ctx, "lab", mo, projectRoleMember, time.Time{}, "root"); err != nil {
		t.Fatal(err)
	}
	check(mo, "lab", "lab", nil)

	// A disabled project, a disabled account.
	e.recs.set("lab", "Enabled", "0")
	check(mo, "lab", "", errProjectRefused)
	e.recs.set("lab", "Enabled", "1")
	e.recs.set(mo, "Enabled", "0")
	check(mo, "lab", "", errProjectRefused)
}

// An htcondor:idtoken grant's token carries the project its scope names,
// checked at the mint; a project the account may not use refuses it. A
// grant with no project scope names none, though the account has a default,
// unless every token must name one: then its default or only project.
func TestGrantTokenProjectClaim(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	mint := func(scopes ...string) (map[string]any, error) {
		e.s.requiredProjects.forget() // the records change between mints
		tok, _, err := e.s.mintGrantIDToken(grantIDTokenRequest{username: mo, scopes: append([]string{"mcp:read"}, scopes...),
			issuedAt: time.Now(), expiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			return nil, err
		}
		return mintedClaims(t, tok), nil
	}
	c, err := mint(projectScope("lab"))
	if err != nil || c["project"] != "lab" {
		t.Errorf("project scope: %v %v", c, err)
	}
	if c, err := mint(); err != nil || c["project"] != nil {
		t.Errorf("no project: %v %v", c, err)
	}
	if _, err := mint(projectScope("other")); !errors.Is(err, errProjectRefused) {
		t.Errorf("another project: %v", err)
	}
	e.s.accountDirectory = AccountDirectoryRecords
	e.recs.set(mo, "_htc_DefaultProject", `"lab"`)
	if c, err := mint(); err != nil || c["project"] != nil {
		t.Errorf("a default project, no project scope: %v %v", c, err)
	}
	if c, err := mint(projectScope("lab")); err != nil || c["project"] != "lab" {
		t.Errorf("a default project, project scope: %v %v", c, err)
	}
	e.s.tokenRequireProject = true
	if c, err := mint(); err != nil || c["project"] != "lab" {
		t.Errorf("a default project, none asked for, one required: %v %v", c, err)
	}
	if c, err := mint(projectScope("lab")); err != nil || c["project"] != "lab" {
		t.Errorf("project scope, one required: %v %v", c, err)
	}
	// A single-project account with no default: its only project.
	e.recs.set(mo, "_htc_DefaultProject", `""`)
	if c, err := mint(); err != nil || c["project"] != "lab" {
		t.Errorf("the only project, one required: %v %v", c, err)
	}
	e.recs.set("lab", "_htc_Members", `{}`)
	if _, err := mint(); !errors.Is(err, errProjectRequired) {
		t.Errorf("no project, one required: %v", err)
	}
}

// An SSH gateway login can name no project limit. It carries none, or
// where every token must name one, the account's only project.
func TestSSHLoginProject(t *testing.T) {
	t.Parallel()
	for _, required := range []bool{false, true} {
		e := newProjectsEnv(t)
		e.s.tokenRequireProject = required
		ctx, err := e.s.sshGatewayCredential(context.Background(), mo, sshGatewayScopes)
		if err != nil {
			t.Fatalf("required=%v: %v", required, err)
		}
		sc, ok := htcondor.GetSecurityConfigFromContext(ctx)
		if !ok {
			t.Fatal("no security config")
		}
		want := map[bool]any{false: nil, true: "lab"}[required]
		if got := mintedClaims(t, sc.Token)["project"]; got != want {
			t.Errorf("required=%v: the SSH login's token names %v, want %v", required, got, want)
		}
	}
}

// The refusal says how to name a project, and no longer points at the
// account's default project.
func TestProjectRequiredText(t *testing.T) {
	t.Parallel()
	msg := errProjectRequired.Error()
	if strings.Contains(msg, "default project") || !strings.Contains(msg, "HTTP_API_TOKEN_REQUIRE_PROJECT") {
		t.Errorf("errProjectRequired = %q", msg)
	}
}

func TestProjectScopeError(t *testing.T) {
	t.Parallel()
	for scopes, bad := range map[string]bool{
		"htcondor:project.lab":                      false,
		"htcondor:project":                          true,
		"htcondor:project.":                         true,
		"htcondor:project.a:b":                      true,
		"htcondor:project.cs.101":                   false,
		"htcondor:project..x":                       true,
		"htcondor:project.lab htcondor:project.oth": true,
	} {
		if err := projectScopeError(strings.Fields(scopes)); (err != nil) != bad {
			t.Errorf("%q: %v", scopes, err)
		}
	}
}

// With every token required to name a project, a grant whose token can
// name none is refused at the token endpoint, not handed an opaque token.
func TestGrantRefusedWithoutARequiredProject(t *testing.T) {
	h := newIDTokenHandler(t)
	h.tokenRequireProject = true
	ctx := context.Background()
	client, err := h.oauth2Provider.GetStorage().GetClient(ctx, idTokenTestClient)
	if err != nil {
		t.Fatal(err)
	}
	session := DefaultOpenIDConnectSession("alice")
	ar := fosite.NewAccessRequest(session)
	ar.Client = client
	ar.GrantScope("mcp:read")
	ar.GrantScope(idTokenScope)
	setStandardTokenExpiries(ctx, h.oauth2Provider.config, session)
	_, _, err = h.oauth2Provider.GetStrategy().GenerateAccessToken(ctx, ar)
	if !errors.Is(err, fosite.ErrAccessDenied) {
		t.Errorf("GenerateAccessToken = %v, want access denied", err)
	}
}

// A records account's placement token is held to the same rule: it names
// the project chosen, never the account's default, and with every token
// required to name a project, none chosen refuses it.
func TestPlacementTokenProjectRule(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil
	s.accountDirectory = AccountDirectoryRecords
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
	mint := func() int {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/placement/me/token",
			strings.NewReader(`{"authorizations":["READ"]}`))
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("X-Requested-With", "test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	// Out of both projects; the default still names lab, which is not
	// read.
	recs.set("lab", "_htc_Members", `{}`)
	recs.set("other", "_htc_Members", `{"x@ap.example"}`)
	if code := mint(); code != http.StatusCreated {
		t.Errorf("a stale default project = %d", code)
	}
	recs.set(recAcct, "_htc_DefaultProject", `""`)
	if code := mint(); code != http.StatusCreated {
		t.Errorf("no project known = %d", code)
	}
	s.tokenRequireProject = true
	if code := mint(); code != http.StatusForbidden {
		t.Errorf("no project known, one required = %d", code)
	}
}

// With every token required to name a project, the per-request tokens of
// a session do too: a records session whose account has no project, and a
// local account in none, get none; others carry the default or only one.
func TestR2RequireProjectSessionToken(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil
	s.accountDirectory = AccountDirectoryRecords
	s.tokenRequireProject = true
	recs.set(recAcct, "_htc_DefaultProject", `""`)
	recs.set("lab", "_htc_Members", `{}`)
	recs.set("other", "_htc_Members", `{}`)
	sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
	if _, _, err := s.mintPlacementSessionToken(context.Background(), sid, sd); !errors.Is(err, errProjectRequired) {
		t.Errorf("records session with no project = %v", err)
	}

	e := newProjectsEnv(t)
	e.s.tokenRequireProject = true
	e.s.requiredProjects.forget()
	if _, _, err := e.s.mintRequestToken(context.Background(), "lena", "session"); !errors.Is(err, errProjectRequired) {
		t.Errorf("request token with no project = %v", err)
	}
	tok, _, err := e.s.mintRequestToken(context.Background(), "nia", "session")
	if err != nil || mintedClaims(t, tok)["project"] != "other" {
		t.Errorf("request token, the only project = %v", err)
	}
	e.recs.set(mo, "_htc_DefaultProject", `"lab"`)
	e.s.requiredProjects.forget()
	for _, dir := range []string{AccountDirectoryRecords, AccountDirectoryPlacementd} {
		e.s.accountDirectory = dir
		tok, _, err := e.s.mintRequestToken(context.Background(), "mo", "session")
		if err != nil || mintedClaims(t, tok)["project"] != "lab" || mintedClaims(t, tok)["sub"] != mo {
			t.Errorf("request token with a default project, %s directory = %v", dir, err)
		}
	}
	e.s.accountDirectory = AccountDirectoryRecords
	e.s.tokenRequireProject = false
	for _, user := range []string{"nia", "mo"} {
		tok, _, err := e.s.mintRequestToken(context.Background(), user, "session")
		if err != nil || mintedClaims(t, tok)["project"] != nil {
			t.Errorf("request token for %s, project not required = %v", user, err)
		}
	}
}

// A lead named in UID_DOMAIN does not make the same local part in another
// domain a lead.
func TestR2LeadLocalPartOtherDomain(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.recs.add(t, `[User = "lena@other.example"]`)
	if got, err := e.s.checkTokenProject(context.Background(), "lena@other.example", "lab"); !errors.Is(err, errProjectRefused) {
		t.Errorf("lena@other.example carries %q, %v", got, err)
	}
	if got, err := e.s.checkTokenProject(context.Background(), lena, "lab"); err != nil || got != "lab" {
		t.Errorf("lena@ap.example, the lead: %q, %v", got, err)
	}
}

// Owner names are exact at the schedd: Mo@ap.example is not the listed
// member mo@ap.example.
func TestR2CaseVariantAccountMembership(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.recs.add(t, `[User = "Mo@ap.example"]`)
	if got, err := e.s.checkTokenProject(context.Background(), "Mo@ap.example", "lab"); !errors.Is(err, errProjectRefused) {
		t.Errorf("Mo@ap.example carries %q, %v", got, err)
	}
}

// An htcondor:idtoken grant limited to a project the account left is
// refused at the token endpoint, not handed an opaque token.
func TestGrantRefusedAfterProjectMembershipChanged(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil
	sessionOf(t, s, s.ssoCallback(t, "/")) // records the grant bound
	recs.set("lab", "_htc_Members", `{}`)
	ctx := context.Background()
	session := DefaultOpenIDConnectSession(recAcct)
	session.PlacementIdentity = recIdentity
	ar := fosite.NewAccessRequest(session)
	ar.Client = &fosite.DefaultClient{ID: "c", Scopes: []string{"mcp:read", idTokenScope}}
	ar.GrantScope("mcp:read")
	ar.GrantScope(idTokenScope)
	ar.GrantScope(projectScope("lab"))
	setStandardTokenExpiries(ctx, s.oauth2Provider.config, session)
	if _, _, err := s.oauth2Provider.GetStrategy().GenerateAccessToken(ctx, ar); !errors.Is(err, fosite.ErrAccessDenied) {
		t.Errorf("GenerateAccessToken = %v, want access denied", err)
	}
}

// Which project to fall back on is remembered briefly; membership is not:
// an account removed from that project gets no token naming it at the
// next mint.
func TestRequiredProjectCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newProjectsEnv(t)
	e.s.tokenRequireProject = true
	if got, err := e.s.tokenProject(ctx, mo, ""); err != nil || got != "lab" {
		t.Fatalf("the only project = %q, %v", got, err)
	}
	e.recs.set("other", "_htc_Members", `{"nia@ap.example", "mo@ap.example"}`)
	e.recs.set(mo, "_htc_DefaultProject", `"other"`)
	if got, err := e.s.tokenProject(ctx, mo, ""); err != nil || got != "lab" {
		t.Errorf("within the cache's life = %q, %v; want the remembered lab", got, err)
	}
	e.recs.set("lab", "_htc_Members", `{}`)
	if got, err := e.s.tokenProject(ctx, mo, ""); !errors.Is(err, errProjectRefused) {
		t.Errorf("removed from the remembered project = %q, %v; want refused", got, err)
	}
	e.s.requiredProjects.forget()
	if got, err := e.s.tokenProject(ctx, mo, ""); err != nil || got != "other" {
		t.Errorf("after the cache's life = %q, %v", got, err)
	}
}

// renewedTo renews the credential ctx carries and returns the security
// config of the renewal.
func renewedTo(ctx context.Context, t *testing.T, what string) context.Context {
	t.Helper()
	cred, ok := htcondor.CallerCredentialFromContext(ctx)
	if !ok || !cred.Renewable() {
		t.Fatalf("%s: no renewable credential", what)
	}
	fresh, err := cred.Renew(context.Background())
	if err != nil {
		t.Fatalf("%s: renew: %v", what, err)
	}
	return fresh.Attach(context.Background())
}

// moMovesToOther makes other mo's default project, where tokens must name
// one, and forgets the remembered fallback as its lifetime would.
func moMovesToOther(e *projectsEnv) {
	e.recs.set("other", "_htc_Members", `{"nia@ap.example", "mo@ap.example"}`)
	e.recs.set(mo, "_htc_DefaultProject", `"other"`)
	e.s.requiredProjects.forget()
}

// A renewed credential whose token names another project than the first --
// the default changed where one is required -- takes the session cache and
// tag of what it now authorizes, the ones a new request gets, not the
// first token's: the SSH gateway's and a user-header request's alike.
func TestRenewalFollowsTheRequiredProject(t *testing.T) {
	t.Parallel()
	t.Run("SSH gateway", func(t *testing.T) {
		t.Parallel()
		e := newProjectsEnv(t)
		e.s.tokenRequireProject = true
		login := func() context.Context {
			t.Helper()
			ctx, err := e.s.sshGatewayCredential(context.Background(), mo, sshGatewayScopes)
			if err != nil {
				t.Fatal(err)
			}
			return ctx
		}
		first := login()
		credTestSame(t, "an SSH credential and its renewal in one project",
			credTestSecConfig(first, t, "first"), credTestSecConfig(renewedTo(first, t, "same project"), t, "renewed"))
		moMovesToOther(e)
		renewed := renewedTo(first, t, "after the default moved")
		cfg := credTestSecConfig(renewed, t, "renewed")
		if got := mintedClaims(t, cfg.Token)["project"]; got != "other" {
			t.Fatalf("the renewed token names %v, want other", got)
		}
		credTestDistinct(t, "an SSH credential for lab and its renewal for other", credTestSecConfig(first, t, "first"), cfg)
		credTestSame(t, "a renewal for other and a new SSH credential for other", cfg, credTestSecConfig(login(), t, "new"))
	})
	t.Run("user header", func(t *testing.T) {
		t.Parallel()
		e := newProjectsEnv(t)
		e.s.tokenRequireProject = true
		e.s.userHeader = "X-Test-User"
		e.s.userHeaderUnsafeAllowAll = true
		request := func() context.Context {
			t.Helper()
			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
			r.Header.Set("X-Test-User", "mo")
			ctx, err := e.s.createAuthenticatedContext(r)
			if err != nil {
				t.Fatal(err)
			}
			return ctx
		}
		first := request()
		if got := mintedClaims(t, credTestSecConfig(first, t, "first").Token)["project"]; got != "lab" {
			t.Fatalf("the first token names %v, want lab", got)
		}
		moMovesToOther(e)
		cfg := credTestSecConfig(renewedTo(first, t, "after the default moved"), t, "renewed")
		if got := mintedClaims(t, cfg.Token)["project"]; got != "other" {
			t.Fatalf("the renewed token names %v, want other", got)
		}
		credTestDistinct(t, "a user-header request for lab and its renewal for other", credTestSecConfig(first, t, "first"), cfg)
		credTestSame(t, "a renewal for other and a new request for other", cfg, credTestSecConfig(request(), t, "new"))
	})
}

// A local session with no project to name, where one is required, is
// answered 409 project_required; one with a project to fall back on is not.
func TestProjectRequiredLocalSession(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.s.tokenRequireProject = true
	if rec := e.as(t, "lena", false, http.MethodGet, "/api/v1/jobs", ""); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), `"project_required"`) {
		t.Errorf("lena, no project: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.as(t, "lena", false, http.MethodGet, "/api/v1/auth/me", ""); rec.Code != http.StatusOK {
		t.Errorf("lena's auth/me: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.as(t, "mo", false, http.MethodGet, "/api/v1/jobs", ""); rec.Code == http.StatusConflict {
		t.Errorf("mo, whose only project is lab: %d %s", rec.Code, rec.Body.String())
	}
}

// The fallback a changed default replaces is remembered for
// requiredProjectTTL and no longer.
func TestRequiredProjectCacheExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newProjectsEnv(t)
	e.s.tokenRequireProject = true
	clock := time.Unix(1_000_000, 0)
	e.s.requiredProjects.now = func() time.Time { return clock }
	if got, err := e.s.tokenProject(ctx, mo, ""); err != nil || got != "lab" {
		t.Fatalf("the only project = %q, %v", got, err)
	}
	e.recs.set("other", "_htc_Members", `{"nia@ap.example", "mo@ap.example"}`)
	e.recs.set(mo, "_htc_DefaultProject", `"other"`)
	clock = clock.Add(requiredProjectTTL - time.Millisecond)
	if got, err := e.s.tokenProject(ctx, mo, ""); err != nil || got != "lab" {
		t.Errorf("just inside the cache's life = %q, %v; want the remembered lab", got, err)
	}
	clock = clock.Add(time.Millisecond)
	if got, err := e.s.tokenProject(ctx, mo, ""); err != nil || got != "other" {
		t.Errorf("at the end of the cache's life = %q, %v; want the new default", got, err)
	}
}

// A request that presents a bearer is not a browser session's, whatever
// cookie comes with it: the gate leaves it to the bearer.
func TestProjectRequiredGateSkipsBearers(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.s.tokenRequireProject = true
	sid := e.session(t, SessionData{Username: "lena", Groups: []string{"ap-login"}})
	send := func(bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
		req.AddCookie(testSessionCookie(sid))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		e.s.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(""); rec.Code != http.StatusConflict {
		t.Fatalf("lena's session alone: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send("not-a-token"); rec.Code == http.StatusConflict || strings.Contains(rec.Body.String(), projectRequiredErrorCode) {
		t.Errorf("a bearer with lena's cookie: %d %s", rec.Code, rec.Body.String())
	}
}

// A share link carries its own authority, so it works from a browser
// whose session has no project to name.
func TestShareLinkFromASessionWithNoProject(t *testing.T) {
	t.Parallel()
	server, _ := newDataServer(t)
	recs := newRecordsFake()
	server.placementOnboard.records = recs
	server.accountDirectory = AccountDirectoryRecords
	server.tokenRequireProject = true
	recs.add(t, `[User = "carol@test.domain"]`)
	recs.add(t, `[Name = "p1"; _htc_Members = {"carol@test.domain"}; _htc_MembersVersion = 1]`)
	recs.add(t, `[Name = "p2"; _htc_Members = {"carol@test.domain"}; _htc_MembersVersion = 1]`)
	sid, _, err := server.sessionStore.CreateSession(SessionData{Username: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	send := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
		req.AddCookie(testSessionCookie(sid))
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	if rec := send("/api/v1/jobs"); rec.Code != http.StatusConflict {
		t.Fatalf("carol's session has a project to name: /api/v1/jobs = %d %s", rec.Code, rec.Body.String())
	}
	tok := dataShareToken(t, server, "osdf", "/pub/data/a.txt", "")
	if rec := send("/api/v1/share/data?t=" + tok); rec.Code != http.StatusOK || rec.Body.String() != "alpha\n" {
		t.Errorf("share link from carol's session: %d %s", rec.Code, rec.Body.String())
	}
}
