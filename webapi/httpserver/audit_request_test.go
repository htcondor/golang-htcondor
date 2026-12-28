package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"golang.org/x/oauth2"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

// auditRESTEnv is a server with a session store and a recorder.
func auditRESTEnv(t *testing.T) (*Server, *fakeAuditRecorder) {
	t.Helper()
	srv := ssoErrorPageServer(t)
	rec := &fakeAuditRecorder{}
	srv.SetAuditRecorder(rec)
	return srv, rec
}

// auditSession is a session for alice.
func auditSession(t *testing.T, srv *Server) string {
	t.Helper()
	sid, _, err := srv.sessionStore.CreateSession(SessionData{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

func serveAudited(srv *Server, method, target string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, target, nil)
	req.RemoteAddr = "192.0.2.10:5555"
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// A signed-in request is recorded with its route template, status, how it
// authenticated and the client; a repeat of the same read within the
// interval is held back.
func TestAuditRESTRequestWithSessionCookie(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	sid := auditSession(t, srv)
	for range 3 {
		w := serveAudited(srv, http.MethodGet, "/api/v1/auth/me?token=query-secret", func(r *http.Request) {
			r.AddCookie(testSessionCookie(sid))
		})
		if w.Code != http.StatusOK {
			t.Fatalf("auth/me = %d", w.Code)
		}
	}
	e := rec.one(t, audit.AppAPIRequest)
	checkEvent(t, e, audit.OutcomeSuccess, "alice", "", "")
	if e.Peer != "192.0.2.10" {
		t.Errorf("Peer = %q", e.Peer)
	}
	want := map[string]any{
		"Method": "GET", "Route": "/api/v1/auth/me", "Status": 200,
		"Auth": authViaSessionCookie, "Client": restClientWebUI,
	}
	for k, v := range want {
		if e.Details[k] != v {
			t.Errorf("Details[%s] = %v, want %v", k, e.Details[k], v)
		}
	}
	if _, ok := e.Details["DurationMs"]; !ok {
		t.Error("no DurationMs")
	}
	rec.assertNoSecrets(t, sid, "query-secret")
}

// A job route is recorded by its template, with the job in Subject; a
// state-changing request is recorded every time.
func TestAuditRESTRequestJobRoute(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	sid := auditSession(t, srv)
	for range 2 {
		serveAudited(srv, http.MethodPost, "/api/v1/jobs/12.0/hold", func(r *http.Request) {
			r.AddCookie(testSessionCookie(sid))
		})
	}
	events := rec.ofType(audit.AppAPIRequest)
	if len(events) != 2 {
		t.Fatalf("%d request events, want 2: %+v", len(events), rec.all())
	}
	for _, e := range events {
		if e.Subject != "12.0" || e.Details["Route"] != "/api/v1/jobs/{id}/{action}" || e.Details["Method"] != "POST" {
			t.Errorf("event = %+v", e)
		}
	}
}

// A request that never authenticated is a refusal, recorded once a minute
// per address, and not also as a request. The credential is not recorded.
func TestAuditRESTUnauthenticatedRefusal(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	const bearer = "not-a-real-token-secret"
	for range 3 {
		w := serveAudited(srv, http.MethodGet, "/api/v1/jobs", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+bearer)
		})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	}
	if got := rec.ofType(audit.AppAPIRequest); len(got) != 0 {
		t.Errorf("unauthenticated request recorded as a request: %+v", got)
	}
	e := rec.one(t, audit.AppRequestRefused)
	if e.Reason != "unauthenticated" || e.Actor != "" || e.Outcome != audit.OutcomeDenied {
		t.Errorf("event = %+v", e)
	}
	if e.Details["Route"] != "/api/v1/jobs" || e.Details["Auth"] != authViaHTCondorToken || e.Details["Status"] != 401 {
		t.Errorf("Details = %v", e.Details)
	}
	rec.assertNoSecrets(t, bearer)
}

// A request already refused as cross-site is not recorded a second time.
func TestAuditRESTCrossSiteRecordedOnce(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	sid := auditSession(t, srv)
	w := serveAudited(srv, http.MethodPost, "/api/v1/auth/logout", func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
		r.AddCookie(testSessionCookie(sid))
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
	if got := rec.all(); len(got) != 1 || got[0].Type != audit.AppRequestRefused || got[0].Reason != "cross_site" {
		t.Errorf("events = %+v", got)
	}
	rec.assertNoSecrets(t, sid)
}

// Sign-out records the session's user, and the request that did it.
func TestAuditSignOut(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	sid := auditSession(t, srv)
	w := serveAudited(srv, http.MethodPost, "/api/v1/auth/logout", func(r *http.Request) {
		r.AddCookie(testSessionCookie(sid))
	})
	if w.Code != http.StatusOK {
		t.Fatalf("logout = %d: %s", w.Code, w.Body.String())
	}
	e := rec.one(t, audit.AppSessionSignOut)
	checkEvent(t, e, audit.OutcomeSuccess, "alice", "", "")
	req := rec.one(t, audit.AppAPIRequest)
	if req.Details["Route"] != "/api/v1/auth/logout" || req.Actor != "alice" {
		t.Errorf("request event = %+v", req)
	}
	// No session, nothing signed out.
	serveAudited(srv, http.MethodPost, "/logout", nil)
	if n := len(rec.ofType(audit.AppSessionSignOut)); n != 1 {
		t.Errorf("%d sign-out events", n)
	}
	rec.assertNoSecrets(t, sid)
}

// Paths outside /api/v1 record nothing.
func TestAuditRESTSkipsNonAPIPaths(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	sid := auditSession(t, srv)
	for _, p := range []string{"/healthz", "/metrics", "/", "/_next/static/x.js", "/login"} {
		serveAudited(srv, http.MethodGet, p, func(r *http.Request) { r.AddCookie(testSessionCookie(sid)) })
	}
	if got := rec.ofType(audit.AppAPIRequest); len(got) != 0 {
		t.Errorf("non-API paths recorded: %+v", got)
	}
}

func TestRequestAuthVia(t *testing.T) {
	h := &Handler{userHeader: "X-Remote-User"}
	cases := []struct {
		name   string
		set    func(*http.Request)
		client string
		want   string
	}{
		{"none", func(*http.Request) {}, "", authViaNone},
		{"cookie", func(r *http.Request) { r.AddCookie(testSessionCookie("s")) }, restClientWebUI, authViaSessionCookie},
		{"api key", func(r *http.Request) { r.Header.Set("Authorization", "Bearer htca-v1-abcdefgh_ijklmnop") }, "", authViaAPIKey},
		{"oauth", func(r *http.Request) { r.Header.Set("Authorization", "Bearer opaque") }, restClientOAuthPrefix + "cli", authViaOAuth},
		{"htcondor token", func(r *http.Request) { r.Header.Set("Authorization", "Bearer eyJ.x.y") }, "", authViaHTCondorToken},
		{"user header", func(r *http.Request) { r.Header.Set("X-Remote-User", "alice") }, "", authViaUserHeader},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
			tc.set(r)
			if got := h.requestAuthVia(r, tc.client); got != tc.want {
				t.Errorf("requestAuthVia = %q, want %q", got, tc.want)
			}
		})
	}
}

// The OAuth2 client behind a cached bearer is remembered for the requests
// after the first, which do not introspect the token again.
func TestTokenCacheRemembersClientLabel(t *testing.T) {
	tc := NewTokenCache()
	if _, err := tc.AddValidated("opaque", "alice", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	tc.SetClientLabel("opaque", restClientOAuthPrefix+"cli")
	if got := tc.ClientLabel("opaque"); got != restClientOAuthPrefix+"cli" {
		t.Errorf("ClientLabel = %q", got)
	}
	if got := tc.ClientLabel("other"); got != "" {
		t.Errorf("ClientLabel of an unknown token = %q", got)
	}
}

func TestAuditCoalescerCountsRepeats(t *testing.T) {
	var c auditCoalescer
	now := time.Now()
	if ok, n := c.admit("k", time.Minute, now); !ok || n != 0 {
		t.Fatalf("first: %v %d", ok, n)
	}
	for i := range 3 {
		if ok, _ := c.admit("k", time.Minute, now.Add(time.Duration(i+1)*time.Second)); ok {
			t.Fatal("repeat within the interval admitted")
		}
	}
	if ok, n := c.admit("k", time.Minute, now.Add(time.Minute)); !ok || n != 3 {
		t.Errorf("after the interval: %v, repeats %d, want 3", ok, n)
	}
	for i := range auditThrottleMax + 10 {
		c.admit(string(rune(i))+"x", time.Hour, now)
	}
	if len(c.m) > auditThrottleMax {
		t.Errorf("coalescer holds %d keys", len(c.m))
	}
}

func TestAuditRouteSubject(t *testing.T) {
	cases := map[[2]string]string{
		{"/api/v1/jobs/{id}", "/api/v1/jobs/12.0"}:                              "12.0",
		{"/api/v1/jobs/{id}/files/{name}", "/api/v1/jobs/7.3/files/a/b"}:        "7.3",
		{"/api/v1/utilization/for-job/{id}", "/api/v1/utilization/for-job/9.1"}: "9.1",
		{"/api/v1/templates/{id}", "/api/v1/templates/abc"}:                     "",
	}
	for in, want := range cases {
		if got := auditRouteSubject(in[0], in[1]); got != want {
			t.Errorf("auditRouteSubject(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

// --- sign-in ---------------------------------------------------------------

// auditSSOServer is a server whose SSO goes to a fake provider returning
// claims, with no identity mapping: the provider's subject is the account.
func auditSSOServer(t *testing.T, claims map[string]any) (*Server, *fakeAuditRecorder) {
	t.Helper()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "upstream-access-secret", "token_type": "Bearer", "expires_in": 3600})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(claims)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	srv, err := NewServer(Config{
		Logger:         newTestLogger(t),
		ScheddName:     "ap.example",
		ScheddAddr:     testnet.HangUpAddr(t),
		EnableMCP:      true,
		OAuth2DBPath:   t.TempDir() + "/oauth2.db",
		OAuth2Issuer:   "http://localhost:8080",
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		SessionTTL:     time.Hour,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.oauth2Config = &oauth2.Config{ClientID: "c", ClientSecret: "s",
		Endpoint: oauth2.Endpoint{AuthURL: idp.URL + "/auth", TokenURL: idp.URL + "/token"}}
	srv.oauth2UserInfoURL = idp.URL + "/userinfo"
	srv.setupRoutes()
	rec := &fakeAuditRecorder{}
	srv.SetAuditRecorder(rec)
	return srv, rec
}

func auditSSOCallback(t *testing.T, srv *Server) *httptest.ResponseRecorder {
	t.Helper()
	state, err := srv.oauth2StateStore.GenerateState()
	if err != nil {
		t.Fatal(err)
	}
	srv.oauth2StateStore.StoreForBrowser(state, nil, "/jobs", "binding-nonce")
	return serveAudited(srv, http.MethodGet, webUICallbackPath+"?state="+state+"&code=c", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: loginBindingCookieName, Value: "binding-nonce"}) //nolint:gosec // G124: a request cookie in a test
	})
}

func TestAuditSignInSuccess(t *testing.T) {
	srv, rec := auditSSOServer(t, map[string]any{"sub": "alice", "iss": "https://idp.example"})
	w := auditSSOCallback(t, srv)
	c := sessionCookieFrom(w)
	if c == nil {
		t.Fatalf("no session: %d %s", w.Code, w.Body.String())
	}
	e := rec.one(t, audit.AppSessionSignIn)
	checkEvent(t, e, audit.OutcomeSuccess, "alice", "", "")
	if e.Peer != "192.0.2.10" {
		t.Errorf("Peer = %q", e.Peer)
	}
	for k, v := range map[string]string{
		"Flow": signInBrowser, "Issuer": "https://idp.example", "IdPSubject": "alice", "Session": signInSessionFull,
	} {
		if e.Details[k] != v {
			t.Errorf("Details[%s] = %v, want %q", k, e.Details[k], v)
		}
	}
	rec.assertNoSecrets(t, c.Value, "upstream-access-secret", "binding-nonce")
}

func TestAuditSignInRefusedByRequirements(t *testing.T) {
	srv, rec := auditSSOServer(t, map[string]any{"sub": "alice"})
	expr, err := classad.ParseExpr(`idp == "https://elsewhere.example"`)
	if err != nil {
		t.Fatal(err)
	}
	srv.oauth2Requirements = expr
	if w := auditSSOCallback(t, srv); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
	e := rec.one(t, audit.AppSessionSignIn)
	checkEvent(t, e, audit.OutcomeDenied, "", "", "")
	if e.Reason != signInRequirements || e.Details["IdPSubject"] != "alice" {
		t.Errorf("event = %+v", e)
	}
}

func TestAuditSignInRefusedByGroupPolicy(t *testing.T) {
	srv, rec := auditSSOServer(t, map[string]any{"sub": "alice", "groups": []string{"other"}})
	srv.webuiAccessGroups = newOptInPrincipalSet("ap-users", "")
	if w := auditSSOCallback(t, srv); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
	e := rec.one(t, audit.AppSessionSignIn)
	checkEvent(t, e, audit.OutcomeDenied, "alice", "", "")
	if e.Reason != signInGroupPolicy {
		t.Errorf("Reason = %q", e.Reason)
	}
}

// A callback nobody started is a failure any client can provoke: recorded
// once a minute per address, with no identity.
func TestAuditSignInInvalidStateIsThrottled(t *testing.T) {
	srv, rec := auditSSOServer(t, map[string]any{"sub": "alice"})
	for range 3 {
		serveAudited(srv, http.MethodGet, webUICallbackPath+"?state=forged&code=c", nil)
	}
	e := rec.one(t, audit.AppSessionSignIn)
	checkEvent(t, e, audit.OutcomeFailure, "", "", "")
	if e.Reason != signInInvalidState {
		t.Errorf("Reason = %q", e.Reason)
	}
}

// The provider's error code is kept only in the form of one; its
// description is free text and is not recorded.
func TestAuditSignInIdPRefusal(t *testing.T) {
	srv, rec := auditSSOServer(t, map[string]any{"sub": "alice"})
	serveAudited(srv, http.MethodGet, webUICallbackPath+"?error=access_denied&error_description=hunter2", nil)
	e := rec.one(t, audit.AppSessionSignIn)
	if e.Reason != signInIDPRefused || e.Details["IdPError"] != "access_denied" {
		t.Errorf("event = %+v", e)
	}
	rec.assertNoSecrets(t, "hunter2")
	if got := idpErrorCode("<script>"); got != "other" {
		t.Errorf("idpErrorCode = %q", got)
	}
}

// Nothing a request carries as a credential reaches any event, on any of
// the paths above together.
func TestAuditRecordsNoCredentials(t *testing.T) {
	srv, rec := auditRESTEnv(t)
	sid := auditSession(t, srv)
	const bearer = "eyJhbGciOiJIUzI1NiJ9.secret-payload.sig" //nolint:gosec // G101: a fake credential the test looks for
	serveAudited(srv, http.MethodGet, "/api/v1/auth/me", func(r *http.Request) {
		r.AddCookie(testSessionCookie(sid))
		r.AddCookie(&http.Cookie{Name: "other", Value: "cookie-secret"}) //nolint:gosec // G124: a request cookie in a test
	})
	serveAudited(srv, http.MethodGet, "/api/v1/jobs?access_token=query-secret", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+bearer)
	})
	serveAudited(srv, http.MethodPost, "/api/v1/auth/logout", func(r *http.Request) {
		r.AddCookie(testSessionCookie(sid))
	})
	if len(rec.all()) < 3 {
		t.Fatalf("expected request, refusal and sign-out events: %+v", rec.all())
	}
	rec.assertNoSecrets(t, sid, bearer, "secret-payload", "cookie-secret", "query-secret")
	for _, e := range rec.all() {
		if strings.Contains(audit.AppEventAd(e).String(), "Bearer") {
			t.Errorf("event %s carries an Authorization value", e.Type)
		}
	}
}

// Somebody with no local account gets a placement-only session: signed
// in, with no account as the actor. Without a placementd, refused.
func TestAuditSignInUnmapped(t *testing.T) {
	srv := placementSSOServer(t, map[string]any{"sub": "http://cilogon.org/serverA/users/99", "eppn": "zoe@uni.example"})
	rec := &fakeAuditRecorder{}
	srv.SetAuditRecorder(rec)
	if c := sessionCookieFrom(srv.ssoCallback(t, "/placement")); c == nil {
		t.Fatal("no placement-only session")
	}
	e := rec.one(t, audit.AppSessionSignIn)
	checkEvent(t, e, audit.OutcomeSuccess, "", "", "")
	if e.Details["Session"] != signInSessionPlacement || e.Details["PlacementIdentity"] != "zoe@uni.example" {
		t.Errorf("Details = %v", e.Details)
	}

	srv = placementSSOServer(t, map[string]any{"sub": "nobody-here"})
	srv.placementd = nil
	srv.placementdAvailable.Store(false)
	rec = &fakeAuditRecorder{}
	srv.SetAuditRecorder(rec)
	srv.ssoCallback(t, "/")
	e = rec.one(t, audit.AppSessionSignIn)
	checkEvent(t, e, audit.OutcomeDenied, "", "", "")
	if e.Reason != signInUnmapped || e.Details["IdPSubject"] != "nobody-here" {
		t.Errorf("event = %+v", e)
	}
}
