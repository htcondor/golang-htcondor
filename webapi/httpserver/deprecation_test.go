package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestDeprecatedSuccessor(t *testing.T) {
	cases := map[string]string{
		"/api/v1/placement/me/request":                   "/api/v1/me/access",
		"/api/v1/placement/me/project":                   "/api/v1/me/project",
		"/api/v1/placement/admin/requests":               "/api/v1/admin/access-requests",
		"/api/v1/placement/admin/requests/7/approve":     "/api/v1/admin/access-requests/7/approve",
		"/api/v1/placement/records/accounts/a@b":         "/api/v1/admin/users/a@b",
		"/api/v1/placement/records/accounts/a@b/suspend": "/api/v1/admin/users/a@b/suspend",
		"/api/v1/placement/records/projects":             "/api/v1/projects",
		"/api/v1/placement/records/projects/lab":         "/api/v1/projects/lab",
		"/api/v1/placement/admin/projects/x":             "/api/v1/projects/x",
	}
	for old, want := range cases {
		got, _, ok := deprecatedSuccessor(old)
		if !ok || got != want {
			t.Errorf("%s: %q, %v; want %q", old, got, ok, want)
		}
	}
	// Placement-token issuance and the placementd's own directory are not
	// deprecated.
	for _, keep := range []string{
		"/api/v1/placement/me", "/api/v1/placement/me/token", "/api/v1/placement/me/device/ABCD-EFGH",
		"/api/v1/placement/status", "/api/v1/placement/users", "/api/v1/placement/tokens",
		"/api/v1/placement/admin/identities", "/api/v1/placement/admin/accounts/x", "/api/v1/placement/admin/batch",
		"/api/v1/placement/me/requestx", "/api/v1/placement/admin/requestsx",
	} {
		if _, _, ok := deprecatedSuccessor(keep); ok {
			t.Errorf("%s is marked deprecated", keep)
		}
	}
}

// An old path answers as before, with Deprecation and a Link to its
// successor; the successor answers the same with neither.
func TestDeprecatedPathsAreMarkedAliases(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	get := func(path string) *httptest.ResponseRecorder {
		sid := e.session(t, SessionData{Username: "root", Groups: []string{"condor-admins"}})
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("User-Agent", "site-script/1")
		rec := httptest.NewRecorder()
		e.s.ServeHTTP(rec, req)
		return rec
	}
	e.request(t, "q@uni.example")
	old := get("/api/v1/placement/admin/requests")
	succ := get("/api/v1/admin/access-requests")
	if old.Code != http.StatusOK || succ.Code != http.StatusOK || old.Body.String() != succ.Body.String() {
		t.Fatalf("old %d %s / successor %d %s", old.Code, old.Body.String(), succ.Code, succ.Body.String())
	}
	if got := old.Header().Get("Deprecation"); got != "@1797206400" {
		t.Errorf("Deprecation = %q", got)
	}
	if got := old.Header().Get("Link"); got != `</api/v1/admin/access-requests>; rel="successor-version"` {
		t.Errorf("Link = %q", got)
	}
	if old.Header().Get("Sunset") != "" {
		t.Error("a Sunset header was sent")
	}
	if succ.Header().Get("Deprecation") != "" || succ.Header().Get("Link") != "" {
		t.Errorf("the successor is marked: %v", succ.Header())
	}
	// The placement token paths are not marked.
	if rec := get("/api/v1/placement/status"); rec.Header().Get("Deprecation") != "" {
		t.Error("/api/v1/placement/status is marked deprecated")
	}
	// Counted.
	get("/api/v1/placement/admin/requests")
	if n := testutil.ToFloat64(e.s.httpMetricsState.deprecated.WithLabelValues(
		"/api/v1/placement/admin/requests[...]", "/api/v1/admin/access-requests")); n != 2 {
		t.Errorf("counted %v uses, want 2", n)
	}
}

func TestDeprecationLogIsHourly(t *testing.T) {
	var l deprecationLog
	now := time.Unix(1_900_000_000, 0)
	if !l.due("a|c1", now) || l.due("a|c1", now.Add(time.Minute)) {
		t.Error("the same path and client was logged twice within the hour")
	}
	if !l.due("a|c2", now) || !l.due("b|c1", now) {
		t.Error("another client or path was not logged")
	}
	if !l.due("a|c1", now.Add(deprecatedLogEvery)) {
		t.Error("not logged again after the hour")
	}
}

// The successors of the user-facing paths reach the same handlers; an
// onboarding session may use /api/v1/me/access and lands on /access.
func TestOnboardingSuccessorPaths(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.s.placementd = nil
	sid := e.session(t, SessionData{PlacementIdentity: "o@uni.example", Scope: sessionScopePlacement})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("X-Requested-With", "test")
		rec := httptest.NewRecorder()
		e.s.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodPost, "/api/v1/me/access", `{"projects":["lab"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("file through the successor = %d %s", rec.Code, rec.Body.String())
	}
	rec := do(http.MethodGet, "/api/v1/placement/me/request", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pending"`) || rec.Header().Get("Deprecation") == "" {
		t.Errorf("the old path = %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	if rec := do(http.MethodGet, "/jobs", ""); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/access" {
		t.Errorf("an onboarding session's page = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := do(http.MethodGet, "/api/v1/jobs", ""); rec.Code != http.StatusForbidden {
		t.Errorf("an onboarding session's API call = %d", rec.Code)
	}
}

// /api/v1/admin/users lists and suspends users on the records.
func TestAdminUsersOnRecords(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	e.recs.add(t, `[User = "u@ap.example"; OsUser = "gen01"; _htc_SignInIdentities = {"u@uni.example"}]`)
	rec := e.do(t, http.MethodGet, "/api/v1/admin/users", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"u@ap.example"`) || !strings.Contains(rec.Body.String(), `"generic":true`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/admin/users/u@ap.example/suspend", ""); rec.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(t, http.MethodGet, "/api/v1/admin/users/u@ap.example", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Errorf("after suspend = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/admin/users/root@ap.example/suspend", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("suspending root = %d", rec.Code)
	}
}
