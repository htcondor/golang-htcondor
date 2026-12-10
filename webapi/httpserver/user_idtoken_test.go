package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

func TestUserIDTokenDefaults(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	subject, scopes, lifetime, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
	if refusal != nil {
		t.Fatalf("refused: %s", refusal.msg)
	}
	if subject != "alice@"+pilotTestUIDDomain {
		t.Errorf("subject = %q", subject)
	}
	// READ and WRITE, not every level the operator allows: the
	// ADVERTISE_* levels are for pilots, and are had by asking.
	if !slices.Equal(scopes, []string{"READ", "WRITE"}) {
		t.Errorf("scopes = %v, want [READ WRITE]", scopes)
	}
	if lifetime != DefaultUserIDTokenLifetime {
		t.Errorf("lifetime = %v, want %v", lifetime, DefaultUserIDTokenLifetime)
	}

	// A cap below the default shortens the default rather than refusing it.
	h.jobIDTokenMaxLifetime = time.Hour
	_, _, lifetime, refusal = h.planUserIDToken(ctx, r, userIDTokenRequest{})
	if refusal != nil || lifetime != time.Hour {
		t.Errorf("under a 1h cap: lifetime %v, refusal %v", lifetime, refusal)
	}
	// An explicit lifetime over the cap is refused, as for a job's.
	_, _, _, refusal = h.planUserIDToken(ctx, r, userIDTokenRequest{Lifetime: 3601})
	wantRefusal(t, refusal, http.StatusBadRequest, "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME")
	_, _, _, refusal = h.planUserIDToken(ctx, r, userIDTokenRequest{Lifetime: -1})
	wantRefusal(t, refusal, http.StatusBadRequest, "")
}

func TestUserIDTokenBoundedByTheCredential(t *testing.T) {
	h, _ := idTokenTestHandler(t)

	// What `token fetch --scopes openid,READ` holds.
	ctx, r := sessionCaller(t)
	r.Header.Set("Authorization", "Bearer opaque-oauth2-access-token")
	ctx = withAPIKeyScopes(ctx, []string{"openid", "condor:/READ"})
	_, scopes, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
	if refusal != nil || !slices.Equal(scopes, []string{"READ"}) {
		t.Fatalf("a READ grant: scopes %v, refusal %v", scopes, refusal)
	}
	_, _, _, refusal = h.planUserIDToken(ctx, r, userIDTokenRequest{Scopes: []string{"WRITE"}})
	wantRefusal(t, refusal, http.StatusForbidden, "WRITE")

	// A grant for nothing HTCondor gets nothing, and says why.
	ctx = withAPIKeyScopes(ctx, []string{"openid"})
	_, _, _, refusal = h.planUserIDToken(ctx, r, userIDTokenRequest{})
	wantRefusal(t, refusal, http.StatusForbidden, "no HTCondor authorization")
}

// An HTCondor token is not exchanged for a fresh one: that would renew
// it indefinitely, with neither the refresh token nor a sign-in.
func TestUserIDTokenRefusesAnHTCondorToken(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	now := time.Now()
	tok, err := generateMCPAccessJWT(filepath.Dir(h.signingKeyPath), "POOL", "alice@"+pilotTestUIDDomain,
		pilotTestTrustDomain, now.Unix(), now.Add(time.Hour).Unix(), []string{"READ", "WRITE"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, r := sessionCaller(t)
	r.Header.Set("Authorization", "Bearer "+tok)
	_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
	wantRefusal(t, refusal, http.StatusForbidden, "cannot be exchanged")
}

func TestUserIDTokenPolicy(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		h, _ := idTokenTestHandler(t)
		h.jobIDTokenScopes = nil
		ctx, r := sessionCaller(t)
		_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
		wantRefusal(t, refusal, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_SCOPES")
		if !strings.Contains(refusal.msg, userIDTokenFeature) {
			t.Errorf("refusal %q does not say what was refused", refusal.msg)
		}
	})
	t.Run("nobody", func(t *testing.T) {
		h, _ := idTokenTestHandler(t)
		h.jobIDTokenGroups = nil
		ctx, r := sessionCaller(t)
		_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
		wantRefusal(t, refusal, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_GROUPS")
	})
	t.Run("only pilot levels allowed", func(t *testing.T) {
		h, _ := idTokenTestHandler(t)
		h.jobIDTokenScopes = []string{"ADVERTISE_STARTD"}
		ctx, r := sessionCaller(t)
		_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
		wantRefusal(t, refusal, http.StatusForbidden, "ADVERTISE_STARTD")
		_, scopes, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{Scopes: []string{"advertise_startd"}})
		if refusal != nil || !slices.Equal(scopes, []string{"ADVERTISE_STARTD"}) {
			t.Errorf("asking by name: scopes %v, refusal %v", scopes, refusal)
		}
	})
	t.Run("a level never granted", func(t *testing.T) {
		h, _ := idTokenTestHandler(t)
		ctx, r := sessionCaller(t)
		_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{Scopes: []string{"ADMINISTRATOR"}})
		wantRefusal(t, refusal, http.StatusForbidden, "ADMINISTRATOR")
	})
	t.Run("multi-AP", func(t *testing.T) {
		h, _ := idTokenTestHandler(t)
		h.multi = &multiAPMode{}
		ctx, r := sessionCaller(t)
		_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
		wantRefusal(t, refusal, http.StatusNotImplemented, "multi-AP")
	})
	t.Run("placementd account", func(t *testing.T) {
		h, _ := idTokenTestHandler(t)
		ctx, r := sessionCaller(t)
		ctx = ownerscope.WithUserScope(ctx)
		_, _, _, refusal := h.planUserIDToken(ctx, r, userIDTokenRequest{})
		wantRefusal(t, refusal, http.StatusForbidden, "placementd")
	})
}

// TestUserIDTokenHandler drives the endpoint over HTTP, as a caller the
// server trusts by header, and reads back the token it returns.
func TestUserIDTokenHandler(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	h.userHeader = "X-Test-User"
	h.userHeaderUnsafeAllowAll = true

	post := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, userIDTokenPath, strings.NewReader(body))
		r.Header.Set("X-Test-User", "alice")
		w := httptest.NewRecorder()
		h.handleUserIDToken(w, r)
		return w
	}

	w := post(`{"scopes":["READ"],"lifetime":600}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var got userIDTokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.TrustDomain != pilotTestTrustDomain || got.Subject != "alice@"+pilotTestUIDDomain ||
		!slices.Equal(got.Scopes, []string{"READ"}) {
		t.Errorf("response = %+v", got)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(got.Token, claims); err != nil {
		t.Fatal(err)
	}
	if claims["iss"] != pilotTestTrustDomain || claims["sub"] != "alice@"+pilotTestUIDDomain ||
		claims["scope"] != "condor:/READ" {
		t.Errorf("claims = %v", claims)
	}
	exp, _ := claims.GetExpirationTime()
	if exp == nil || time.Until(exp.Time) > 10*time.Minute || time.Until(exp.Time) < 9*time.Minute {
		t.Errorf("exp = %v, want about 10 minutes from now", exp)
	}

	// An empty body takes the defaults.
	if w := post(""); w.Code != http.StatusOK {
		t.Errorf("empty body: status %d: %s", w.Code, w.Body)
	}
	if w := post(`{"subject":"bob"}`); w.Code != http.StatusBadRequest {
		t.Errorf("unknown field: status %d, want 400", w.Code)
	}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, userIDTokenPath, nil)
	r = r.WithContext(htcondor.WithAuthenticatedUser(r.Context(), "alice"))
	w = httptest.NewRecorder()
	h.handleUserIDToken(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d, want 405", w.Code)
	}
}
