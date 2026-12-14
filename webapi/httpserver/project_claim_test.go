package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/ory/fosite"
)

// A token names the project asked for, else the account's default, and
// only while the account is an enabled member (or lead) of an enabled
// project; with none known it names none, unless every token must.
func TestTokenProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newProjectsEnv(t)
	check := func(account, asked, want string, wantErr error) {
		t.Helper()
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

	e.recs.set(mo, "_htc_DefaultProject", `"lab"`)
	check(mo, "", "lab", nil)
	e.recs.set(mo, "_htc_DefaultProject", `"other"`)
	check(mo, "", "", errProjectRefused)
	e.recs.set(mo, "_htc_DefaultProject", `""`)

	e.s.tokenRequireProject = true
	check(mo, "", "", errProjectRequired)
	check(mo, "lab", "lab", nil)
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
// checked at the mint; a project the account may not use refuses it.
func TestGrantTokenProjectClaim(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	mint := func(scopes ...string) (map[string]any, error) {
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
	e.s.tokenRequireProject = true
	if _, err := mint(); !errors.Is(err, errProjectRequired) {
		t.Errorf("none, required: %v", err)
	}
	e.recs.set(mo, "_htc_DefaultProject", `"lab"`)
	if c, err := mint(); err != nil || c["project"] != "lab" {
		t.Errorf("default, required: %v %v", c, err)
	}
}

func TestProjectScopeError(t *testing.T) {
	t.Parallel()
	for scopes, bad := range map[string]bool{
		"htcondor:project.lab":                      false,
		"htcondor:project":                          true,
		"htcondor:project.":                         true,
		"htcondor:project.a:b":                      true,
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

// A records account's placement token is held to the same rule: a default
// project the account is no longer in refuses it, and with every token
// required to name a project, none known refuses it too.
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
	// Out of both projects; the default still names lab.
	recs.set("lab", "_htc_Members", `{}`)
	recs.set("other", "_htc_Members", `{"x@ap.example"}`)
	if code := mint(); code != http.StatusForbidden {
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
