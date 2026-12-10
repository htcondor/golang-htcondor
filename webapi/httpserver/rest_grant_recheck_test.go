package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func restRequest(token string) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// advanceTokenCache moves the cache's clock d forward.
func advanceTokenCache(h *Handler, d time.Duration) {
	base := h.tokenCache.now
	h.tokenCache.now = func() time.Time { return base().Add(d) }
}

// A cached OAuth2 bearer whose grant is revoked is refused once the
// re-check interval has passed, and dropped from the cache.
func TestRESTRefusesARevokedGrantAfterTheRecheckInterval(t *testing.T) {
	h := newRESTOAuth2Handler(t)
	token := mintRESTAccessToken(t, h, "alice", []string{"condor:/READ"})
	if _, err := h.createAuthenticatedContext(restRequest(token)); err != nil {
		t.Fatalf("first request: %v", err)
	}

	ctx := context.Background()
	ar, err := h.oauth2Provider.IntrospectAccessToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.oauth2Provider.GetStorage().RevokeAccessToken(ctx, ar.GetID()); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	// Within the interval the cached answer stands.
	advanceTokenCache(h, grantRecheckInterval-time.Second)
	if _, err := h.createAuthenticatedContext(restRequest(token)); err != nil {
		t.Fatalf("within the interval: %v", err)
	}

	advanceTokenCache(h, 2*time.Second)
	if _, err := h.createAuthenticatedContext(restRequest(token)); err == nil {
		t.Fatal("a revoked grant was still accepted after the re-check interval")
	}
	if _, ok := h.tokenCache.Get(token); ok {
		t.Error("the revoked bearer is still cached")
	}
}

// A grant still active is re-checked and kept.
func TestRESTKeepsAnActiveGrantAfterTheRecheck(t *testing.T) {
	h := newRESTOAuth2Handler(t)
	token := mintRESTAccessToken(t, h, "alice", []string{"condor:/READ"})
	if _, err := h.createAuthenticatedContext(restRequest(token)); err != nil {
		t.Fatal(err)
	}
	advanceTokenCache(h, grantRecheckInterval+time.Second)
	if _, err := h.createAuthenticatedContext(restRequest(token)); err != nil {
		t.Fatalf("active grant after the interval: %v", err)
	}
	if h.tokenCache.GrantCheckDue(token, grantRecheckInterval) {
		t.Error("the re-check was not recorded")
	}
}

// A cached entry whose scopes no longer match the grant is resolved
// afresh from the grant.
func TestRESTResolvesAChangedGrantAfresh(t *testing.T) {
	h := newRESTOAuth2Handler(t)
	token := mintRESTAccessToken(t, h, "alice", []string{"condor:/READ"})
	if _, err := h.createAuthenticatedContext(restRequest(token)); err != nil {
		t.Fatal(err)
	}
	entry, _ := h.tokenCache.Get(token)
	h.tokenCache.SetCondorCredential(token, entry.CondorCredential, []string{"condor:/READ", "condor:/WRITE"})
	advanceTokenCache(h, grantRecheckInterval+time.Second)

	if _, err := h.createAuthenticatedContext(restRequest(token)); err != nil {
		t.Fatalf("changed grant: %v", err)
	}
	entry, ok := h.tokenCache.Get(token)
	if !ok || !slices.Equal(entry.Scopes, []string{"condor:/READ"}) {
		t.Errorf("cached scopes %v, want the grant's", entry.Scopes)
	}
}

// A forwarded HTCondor IDTOKEN has no grant here and is never re-checked.
func TestGrantCheckDueIgnoresForwardedTokens(t *testing.T) {
	tc := NewTokenCache()
	tc.now = func() time.Time { return time.Now().Add(time.Hour) }
	if tc.GrantCheckDue("not-cached", grantRecheckInterval) {
		t.Error("due for a bearer not in the cache")
	}
	if _, err := tc.AddValidated("tok", "alice", time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if tc.GrantCheckDue("tok", grantRecheckInterval) {
		t.Error("due for a bearer with no grant behind it")
	}
}
