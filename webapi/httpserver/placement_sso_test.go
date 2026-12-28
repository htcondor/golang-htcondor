package httpserver

import (
	"context"
	"encoding/json"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/logging"
)

// placementSSOServer is a server whose SSO goes to a fake provider and
// whose identity mapping finds no local account for the claims it returns.
func placementSSOServer(t *testing.T, claims map[string]any) *onboardingServer {
	t.Helper()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600})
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
		Placementd:     newOnboardFake(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.oauth2Config = &oauth2.Config{ClientID: "c", ClientSecret: "s",
		Endpoint: oauth2.Endpoint{AuthURL: idp.URL + "/auth", TokenURL: idp.URL + "/token"}}
	srv.oauth2UserInfoURL = idp.URL + "/userinfo"
	srv.localIdentity = newLocalIdentity([]idmap.Strategy{idmap.StrategyGecos}, nil, writePasswd(t), time.Minute, false, testLogger(t))
	srv.placementOnboard.identityClaims = []string{"eppn", "sub"}
	srv.setupRoutes()
	return &onboardingServer{Server: srv, fake: srv.placementd.(*onboardFake)}
}

func (s *onboardingServer) ssoCallback(t *testing.T, originalURL string) *httptest.ResponseRecorder {
	t.Helper()
	state, err := s.oauth2StateStore.GenerateState()
	if err != nil {
		t.Fatal(err)
	}
	s.oauth2StateStore.StoreForBrowser(state, nil, originalURL, "binding-nonce")
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, webUICallbackPath+"?state="+state+"&code=c", nil)
	req.AddCookie(&http.Cookie{Name: loginBindingCookieName, Value: "binding-nonce"}) //nolint:gosec // G124: a request cookie in a test
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func sessionCookieFrom(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.Value != "" {
			return c
		}
	}
	return nil
}

// Somebody the provider vouches for but who has no local account gets a
// placement-only session, keyed on the configured claim, and is sent to
// the placement page.
func TestUnmappedLoginGetsAPlacementOnlySession(t *testing.T) {
	srv := placementSSOServer(t, map[string]any{
		"sub": "http://cilogon.org/serverA/users/99", "eppn": "zoe@uni.example", "name": "Zoe Q",
	})
	rec := srv.ssoCallback(t, "/placement/device?user_code=BCDF-GHJK")
	c := sessionCookieFrom(rec)
	if c == nil {
		t.Fatalf("no session: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "/placement/device?user_code=BCDF-GHJK") {
		t.Errorf("not sent back to the device page: %s", rec.Body.String())
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.AddCookie(c)
	sess, ok := srv.getAnySessionFromRequest(req)
	if !ok || !sess.IsPlacementOnly() || sess.Username != "" || sess.PlacementIdentity != "zoe@uni.example" || sess.DisplayName != "Zoe Q" {
		t.Errorf("session = %+v", sess)
	}
}

// Elsewhere than the pages it may open, the login lands on /access, as
// the web UI sends an onboarding session there; on its way to /placement
// or /access it goes there.
func TestUnmappedLoginLandsOnAccess(t *testing.T) {
	for from, want := range map[string]string{"/jobs": `"/access"`, "/placement": `"/placement"`, "/access": `"/access"`} {
		srv := placementSSOServer(t, map[string]any{"sub": "nobody-here"})
		rec := srv.ssoCallback(t, from)
		if sessionCookieFrom(rec) == nil || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("from %s: %d %s", from, rec.Code, rec.Body.String())
		}
	}
}

// An invite link, /access?project=..., keeps its query through the whole
// sign-in: /login, the provider, and the callback.
func TestInviteLinkQuerySurvivesLogin(t *testing.T) {
	srv := placementSSOServer(t, map[string]any{"sub": "nobody-here"})
	invite := "/access?project=cs101&project=ml-lab"

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/login?return_to="+url.QueryEscape(invite), nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("/login: %d %s", rec.Code, rec.Body.String())
	}
	authURL, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := authURL.Query().Get("state")
	var binding *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == loginBindingCookieName {
			binding = c
		}
	}
	if state == "" || binding == nil {
		t.Fatalf("no state or binding: %q %v", authURL, binding)
	}

	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, webUICallbackPath+"?state="+url.QueryEscape(state)+"&code=c", nil)
	req.AddCookie(binding)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if sessionCookieFrom(rec) == nil || !strings.Contains(rec.Body.String(), html.EscapeString(invite)) {
		t.Errorf("not sent back to %s: %d %s", invite, rec.Code, rec.Body.String())
	}
}

// Somebody who has an account comes back to the same invite link, whose
// page then offers to ask to join instead.
func TestInviteLinkSurvivesAnAccountsLogin(t *testing.T) {
	invite := "/access?project=cs.101"
	srv := placementSSOServer(t, map[string]any{"sub": "tatannen"})
	rec := srv.ssoCallback(t, invite)
	c := sessionCookieFrom(rec)
	if c == nil || !strings.Contains(rec.Body.String(), html.EscapeString(invite)) {
		t.Fatalf("not sent back to %s: %d %s", invite, rec.Code, rec.Body.String())
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.AddCookie(c)
	if sess, ok := srv.getSessionFromRequest(req); !ok || sess.IsPlacementOnly() || sess.Username == "" {
		t.Errorf("not a full session: %+v", sess)
	}
}

// With no placementd the refusal is what it always was.
func TestUnmappedLoginRefusedWithoutAPlacementd(t *testing.T) {
	srv := placementSSOServer(t, map[string]any{"sub": "nobody-here"})
	srv.placementd = nil
	srv.placementdAvailable.Store(false)
	rec := srv.ssoCallback(t, "/")
	if rec.Code != http.StatusForbidden || sessionCookieFrom(rec) != nil {
		t.Errorf("%d cookie=%v", rec.Code, sessionCookieFrom(rec))
	}
}

// bufferedHTTPLog replaces the handler's logger with one whose http
// destination is at Info -- the level the placement-only line is logged
// at -- and returns the buffer it writes to.
func bufferedHTTPLog(t *testing.T, srv *onboardingServer) *logging.Buffer {
	t.Helper()
	buf := logging.NewBuffer(64, slog.LevelDebug)
	logger, err := logging.New(&logging.Config{
		OutputPath:   "stderr",
		DefaultLevel: logging.VerbosityInfo,
		DestinationLevels: map[logging.Destination]logging.Verbosity{
			logging.DestinationHTTP: logging.VerbosityInfo,
		},
	})
	if err != nil {
		t.Fatalf("logging.New: %v", err)
	}
	logging.AttachBuffer(logger, buf)
	srv.Handler.logger = logger
	return buf
}

// The placement-only line used to say only "an identity with no local
// account", dropping the error that said WHICH failure it was. A GECOS
// that matched nothing, an ambiguous one, and a group lookup whose every
// source was unavailable all arrive here and need different fixes, and
// the only person who can tell them apart is reading this line.
func TestPlacementOnlySessionLogsWhyTheLoginWasNotMapped(t *testing.T) {
	srv := placementSSOServer(t, map[string]any{
		"sub": "http://cilogon.org/serverA/users/99", "eppn": "zoe@uni.example", "name": "Zoe Q",
	})
	buf := bufferedHTTPLog(t, srv)

	if rec := srv.ssoCallback(t, "/"); sessionCookieFrom(rec) == nil {
		t.Fatalf("no placement-only session was created: %d %s", rec.Code, rec.Body.String())
	}

	var entry logging.BufferEntry
	for _, e := range buf.Entries(64) {
		if strings.Contains(e.Message, "Created a placement-only session") {
			entry = e
		}
	}
	if entry.Message == "" {
		t.Fatal("the placement-only session was not logged at all")
	}
	reason := entry.Fields["reason"]
	if reason == "" {
		t.Fatal("the placement-only line carries no reason field")
	}
	if reason == "unstated" {
		t.Error(`reason = "unstated": the mapping error reached this line as nil and was dropped`)
	}
	// The identity is what an operator greps for; keep it beside the reason.
	if got := entry.Fields["identity"]; got != "zoe@uni.example" {
		t.Errorf("identity = %q, want the placement identity", got)
	}
}
