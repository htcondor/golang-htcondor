package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ory/fosite"
)

// templatesAs requests GET /api/v1/templates with the bearer, under ctx.
func templatesAs(ctx context.Context, s http.Handler, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/templates", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// gateUnavailable reports whether rec is the gate's 503 and nothing else: no
// handler ran after it and wrote to the response too.
func gateUnavailable(rec *httptest.ResponseRecorder) bool {
	var body struct {
		Message string `json:"message"`
	}
	return rec.Code == http.StatusServiceUnavailable &&
		json.Unmarshal(rec.Body.Bytes(), &body) == nil &&
		body.Message == "This token could not be checked right now; try again."
}

// A lookup that failed is told apart from a token that is not live,
// however the failure is wrapped.
func TestUnreadable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fosite.ErrRequestUnauthorized.WithWrap(context.Canceled), true},
		{fosite.ErrRequestUnauthorized.WithWrap(context.DeadlineExceeded), true},
		{fosite.ErrRequestUnauthorized.WithWrap(fmt.Errorf("%w: disk I/O error", errTokenStorage)), true},
		{fosite.ErrRequestUnauthorized.WithWrap(fosite.ErrNotFound), false},
		{fosite.ErrRequestUnauthorized.WithWrap(fosite.ErrInactiveToken), false},
		{fosite.ErrTokenExpired, false},
		{errors.New("illegal base64 data"), false},
	} {
		if got := unreadable(tc.err); got != tc.want {
			t.Errorf("unreadable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// When the grant behind a bearer cannot be read, the gate refuses the request
// and caches nothing, so the next request, with the grant readable again, is
// still held to the bearer's confined scope.
func TestConfinedGateRefusesWhenTheGrantCannotBeRead(t *testing.T) {
	t.Run("cancelled request", func(t *testing.T) {
		s := identityServer(t)
		access := mintGrantToken(t, s.Handler, "alice", identityScope)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if rec := templatesAs(ctx, s, access); !gateUnavailable(rec) {
			t.Errorf("cancelled request: %d %s, want the gate's 503 alone", rec.Code, rec.Body.String())
		}
		if rec := templatesAs(context.Background(), s, access); rec.Code != http.StatusForbidden ||
			!strings.Contains(rec.Body.String(), identityDenyText) {
			t.Errorf("next request: %d %s, want the gate's 403", rec.Code, rec.Body.String())
		}
	})

	t.Run("storage error", func(t *testing.T) {
		s := identityServer(t)
		access := mintGrantToken(t, s.Handler, "alice", identityScope)
		db := s.oauth2Provider.GetStorage().GetDB()
		if _, err := db.ExecContext(context.Background(), `ALTER TABLE oauth2_access_tokens RENAME TO oauth2_access_tokens_away`); err != nil {
			t.Fatal(err)
		}
		rec := templatesAs(context.Background(), s, access)
		if _, err := db.ExecContext(context.Background(), `ALTER TABLE oauth2_access_tokens_away RENAME TO oauth2_access_tokens`); err != nil {
			t.Fatal(err)
		}
		if !gateUnavailable(rec) {
			t.Errorf("unreadable grant: %d %s, want the gate's 503 alone", rec.Code, rec.Body.String())
		}
		if rec := templatesAs(context.Background(), s, access); rec.Code != http.StatusForbidden ||
			!strings.Contains(rec.Body.String(), identityDenyText) {
			t.Errorf("next request: %d %s, want the gate's 403", rec.Code, rec.Body.String())
		}
	})

	// A token that is definitely not live is no reason to refuse: the
	// request goes on to its handler, which decides.
	t.Run("unknown token", func(t *testing.T) {
		s := identityServer(t)
		if rec := templatesAs(context.Background(), s, "ory_at_not.ours"); rec.Code == http.StatusServiceUnavailable ||
			strings.Contains(rec.Body.String(), identityDenyText) {
			t.Errorf("unknown token: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// The introspection endpoint takes its caller's credential from the
// access_token form value as well as the Authorization header. An identity
// token is refused there in either place, under both spellings of the path,
// while an ordinary token still works as the credential.
func TestIdentityTokenCannotIntrospect(t *testing.T) {
	s := identityServer(t)
	identity := mintGrantToken(t, s.Handler, "alice", identityScope)
	ordinary := mintGrantToken(t, s.Handler, "alice", "openid", "mcp:read")
	target := mintGrantToken(t, s.Handler, "bob", "mcp:read")

	introspect := func(path string, form url.Values, query string) *httptest.ResponseRecorder {
		target := path
		if query != "" {
			target += "?" + query
		}
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	paths := []string{oauth2EndpointPathFor(true, "introspect"), oauth2EndpointPathFor(false, "introspect")}
	for _, path := range paths {
		rec := introspect(path, url.Values{"token": {target}, "access_token": {identity}}, "")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), identityDenyText) {
			t.Errorf("%s with an identity access_token in the body: %d %s", path, rec.Code, rec.Body.String())
		}
		rec = introspect(path, url.Values{"token": {target}}, url.Values{"access_token": {identity}}.Encode())
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), identityDenyText) {
			t.Errorf("%s with an identity access_token in the query: %d %s", path, rec.Code, rec.Body.String())
		}

		// The control: the same request with an ordinary token as the
		// credential is answered, so the gate's reading of the form
		// leaves it for fosite.
		rec = introspect(path, url.Values{"token": {target}, "access_token": {ordinary}}, "")
		var out struct {
			Active bool   `json:"active"`
			Sub    string `json:"sub"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || !out.Active {
			t.Errorf("%s with an ordinary access_token: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}
