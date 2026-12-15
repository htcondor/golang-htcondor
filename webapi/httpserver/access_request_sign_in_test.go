package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/idmap"
)

// Only the listed identity claims are kept, as text: no token, no group
// list, nothing else the provider sent.
func TestSignInClaimsAreAllowlisted(t *testing.T) {
	t.Parallel()
	got := signInClaims(map[string]any{
		"sub":            "http://cilogon.org/serverA/users/148061",
		"iss":            "https://cilogon.org",
		"eppn":           "bbockelm@wisc.edu",
		"idp_name":       "University of Wisconsin-Madison",
		"email":          "bbockelm@example.edu",
		"email_verified": false,
		"affiliation":    []any{"faculty@wisc.edu", "member@wisc.edu", 7},
		"given_name":     "Bri\u202ean\x07",
		"family_name":    "",
		"ou":             12.0,
		"access_token":   "secret-access",
		"refresh_token":  "secret-refresh",
		"id_token":       "secret-id",
		"groups":         []any{"admins"},
		"isMemberOf":     "CO:admins",
	})
	want := map[string]string{
		"sub":            "http://cilogon.org/serverA/users/148061",
		"iss":            "https://cilogon.org",
		"eppn":           "bbockelm@wisc.edu",
		"idp_name":       "University of Wisconsin-Madison",
		"email":          "bbockelm@example.edu",
		"email_verified": "false",
		"affiliation":    "faculty@wisc.edu; member@wisc.edu",
		"given_name":     "Brian",
	}
	if !maps.Equal(got, want) {
		t.Errorf("signInClaims = %v\nwant %v", got, want)
	}
	if got := signInClaims(map[string]any{"access_token": "x", "groups": []any{"a"}}); got != nil {
		t.Errorf("no listed claims = %v, want nil", got)
	}
}

// The claims go from the sign-in onto the session and from there onto the
// request it files; administrators see them in the list. The email shows
// there unverified, while the request's verified email stays empty.
func TestSignInClaimsGoFromSignInToTheRequest(t *testing.T) {
	t.Parallel()
	s, newbie := newbieServer(t, map[string]any{
		"sub": newbieSubject, "eppn": newbieIdentity, "name": "Newbie",
		"idp_name": "Example University", "email": "newbie@example.edu",
		"refresh_token": "never-kept",
	})
	sd, ok := s.getAnySessionFromRequest(cookieRequest(newbie))
	if !ok {
		t.Fatal("no session")
	}
	if sd.SignInClaims["eppn"] != newbieIdentity || sd.SignInClaims["idp_name"] != "Example University" ||
		sd.SignInClaims["email"] != "newbie@example.edu" || sd.Email != "" {
		t.Fatalf("session = %+v", sd)
	}
	if _, kept := sd.SignInClaims["refresh_token"]; kept {
		t.Fatal("a token was kept on the session")
	}

	rec := s.do(t, newbie, "POST", "/api/v1/placement/me/request", `{"projects":["physics"]}`)
	mustStatus(t, rec, http.StatusCreated, "request access")
	stored, err := s.placementOnboard.requests.get(context.Background(), decodeMeRequest(t, rec).Request.ID)
	if err != nil || stored.SignInClaims["eppn"] != newbieIdentity {
		t.Fatalf("stored request = %+v, %v", stored, err)
	}

	s.webuiAdminGroups = newGroupSet("condor-admins")
	admin := s.userCookie(t, "root", "", "condor-admins")
	rec = s.do(t, admin, "GET", "/api/v1/admin/access-requests", "")
	mustStatus(t, rec, http.StatusOK, "list")
	var list placementAccessRequestList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Requests) != 1 {
		t.Fatalf("list = %s (%v)", rec.Body.String(), err)
	}
	got := list.Requests[0]
	if got.SignIn["eppn"] != newbieIdentity || got.SignIn["idp_name"] != "Example University" ||
		got.SignIn["email"] != "newbie@example.edu" || got.Email != "" {
		t.Errorf("listed = %+v", got)
	}
	// Not on the records: no proposed account.
	if got.Proposed != nil {
		t.Errorf("proposed on the placementd = %+v", got.Proposed)
	}
}

// A session keeps its claims in the database, not only in memory.
func TestSessionStoresSignInClaims(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	sid := e.session(t, SessionData{
		PlacementIdentity: "x@uni.example", Scope: sessionScopePlacement,
		SignInClaims: map[string]string{"eppn": "x@uni.example", "idp": "https://idp.uni.example"},
	})
	sd := e.s.sessionStore.GetFresh(sid)
	if sd == nil || sd.SignInClaims["eppn"] != "x@uni.example" || sd.SignInClaims["idp"] != "https://idp.uni.example" {
		t.Fatalf("read back = %+v", sd)
	}
	plain := e.session(t, SessionData{Username: "pat"})
	if sd := e.s.sessionStore.GetFresh(plain); sd == nil || sd.SignInClaims != nil {
		t.Errorf("a session without claims = %+v", sd)
	}
}

// On the records, each pending request in the list carries the account
// its approval would create or attach to; decided ones do not.
func TestRecordsListProposesTheAccount(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	e.s.localIdentity = newLocalIdentity([]idmap.Strategy{idmap.StrategyGecos}, nil, writePasswd(t), time.Minute, false, testLogger(t))
	e.s.placementOnboard.prefillDomains = map[string]bool{"uni.example": true}
	e.recs.add(t, `[User = "known@ap.example"]`)
	ctx := context.Background()
	create := func(identity, subject string) int64 {
		req, err := e.s.placementOnboard.requests.create(ctx, placementAccessRequest{Identity: identity, IDPSubject: subject})
		if err != nil {
			t.Fatal(err)
		}
		return req.ID
	}
	site := create("tt@uni.example", "tatannen")
	known := create("known@uni.example", "nobody-here")
	fresh := create("fresh@uni.example", "nobody-here")
	opaque := create("opaque-123", "nobody-here")
	denied := create("gone@uni.example", "nobody-here")
	if _, err := e.s.placementOnboard.requests.decide(ctx, denied, placementAccessDecision{Status: accessRequestDenied, By: "root"}); err != nil {
		t.Fatal(err)
	}

	rec := e.do(t, http.MethodGet, "/api/v1/admin/access-requests?status=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var list placementAccessRequestList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	byID := map[int64]*accessRequestProposed{}
	for _, r := range list.Requests {
		byID[r.ID] = r.Proposed
	}
	check := func(id int64, want accessRequestProposed) {
		t.Helper()
		if got := byID[id]; got == nil || *got != want {
			t.Errorf("request %d proposed = %+v, want %+v", id, got, want)
		}
	}
	check(site, accessRequestProposed{Account: "tannenba@ap.example", OsUser: "tannenba", SiteAccount: "tannenba"})
	check(known, accessRequestProposed{Account: "known@ap.example", OsUser: OsUserPoolValue, ExistingAccount: true})
	check(fresh, accessRequestProposed{Account: "fresh@ap.example", OsUser: OsUserPoolValue})
	check(opaque, accessRequestProposed{OsUser: OsUserPoolValue})
	if byID[denied] != nil {
		t.Errorf("a denied request has a proposal: %+v", byID[denied])
	}
	if _, listed := byID[denied]; !listed {
		t.Errorf("the denied request is not listed: %s", rec.Body.String())
	}

	// The approval form's proposal agrees with the list.
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/access-requests/%d/proposal", known), "")
	var p recordsProposal
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Account != "known@ap.example" || !p.ExistingAccount ||
		p.OsUser != OsUserPoolValue || p.Pool == nil {
		t.Errorf("proposal = %+v (%v) %s", p, err, rec.Body.String())
	}
}

// Without a generic account pool and no site account, nobody is proposed
// as the OS account: the approver names one.
func TestRecordsListProposesNoOSAccountWithoutAPool(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.s.placementOnboard.prefillDomains = map[string]bool{"uni.example": true}
	req, err := e.s.placementOnboard.requests.create(context.Background(), placementAccessRequest{Identity: "fresh@uni.example"})
	if err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, http.MethodGet, "/api/v1/admin/access-requests", "")
	var list placementAccessRequestList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Requests) != 1 || list.Requests[0].ID != req.ID {
		t.Fatalf("list = %s (%v)", rec.Body.String(), err)
	}
	if got := list.Requests[0].Proposed; got == nil || *got != (accessRequestProposed{Account: "fresh@ap.example"}) {
		t.Errorf("proposed = %+v", got)
	}
}
