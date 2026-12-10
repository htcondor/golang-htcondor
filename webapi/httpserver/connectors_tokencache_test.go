package httpserver

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
)

// rotatingButRefusing answers /token as the OA4MP 5.3 issuer does: each
// renewal returns a new refresh token, and only the grant's original
// one is ever accepted. Its access tokens last expiresIn seconds.
func rotatingButRefusing(tf *testFederation, original string, expiresIn int) func(http.ResponseWriter, *http.Request) {
	var issued atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("refresh_token") != original {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error": "invalid_grant", "error_description": "invalid refresh token"}`)
			return
		}
		_, _ = fmt.Fprintf(w,
			`{"access_token": %q, "token_type": "bearer", "expires_in": %d, "refresh_token": "rotated-%d"}`,
			tf.accessToken, expiresIn, issued.Add(1))
	}
}

func storedRefreshToken(t *testing.T, server *Server, subject string) string {
	t.Helper()
	rt, err := server.connectorStore().RefreshToken(t.Context(), subject, ospoolConnector)
	if err != nil {
		t.Fatalf("read the stored grant: %v", err)
	}
	return string(rt)
}

func listPrivate(t *testing.T, server *Server) int {
	t.Helper()
	status, _ := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", "alice")
	return status
}

// The default follows the provider: the new refresh token replaces the
// old one. Against a provider that then refuses it, the grant dies at
// the second renewal -- which is what KEEP_REFRESH_TOKEN is for.
func TestARotatedRefreshTokenReplacesTheOriginalByDefault(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")
	tf.token = rotatingButRefusing(tf, "refresh-alice@test.domain", 1)

	if status := listPrivate(t, server); status != http.StatusOK {
		t.Fatalf("first listing: status %d", status)
	}
	if rt := storedRefreshToken(t, server, "alice@test.domain"); rt != "rotated-1" {
		t.Errorf("stored refresh token = %q, want the rotated one", rt)
	}
	if status := listPrivate(t, server); status == http.StatusOK {
		t.Error("the second listing succeeded, so this provider stand-in no longer refuses a rotated token")
	}
}

func TestKeepRefreshTokenRenewsWithTheOriginalGrant(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool",
		"HTTP_API_CONNECTOR_SITE_OSPOOL_KEEP_REFRESH_TOKEN = true")
	grantOSPool(t, server, "alice@test.domain")
	// One-second tokens: never reusable, so every listing renews.
	tf.token = rotatingButRefusing(tf, "refresh-alice@test.domain", 1)

	for i := range 3 {
		if status := listPrivate(t, server); status != http.StatusOK {
			t.Fatalf("listing %d: status %d", i+1, status)
		}
	}
	if n := tf.tokenRequests.Load(); n != 3 {
		t.Errorf("%d renewals, want 3", n)
	}
	if rt := storedRefreshToken(t, server, "alice@test.domain"); rt != "refresh-alice@test.domain" {
		t.Errorf("stored refresh token = %q, want the original", rt)
	}
}

// A burst of listings renews once, while the token has time left.
func TestAnAccessTokenIsReusedWhileItLasts(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")

	for i := range 3 {
		if status := listPrivate(t, server); status != http.StatusOK {
			t.Fatalf("listing %d: status %d", i+1, status)
		}
	}
	if n := tf.tokenRequests.Load(); n != 1 {
		t.Errorf("%d renewals for three listings with a ten-minute token, want 1", n)
	}
}

// Connecting again stores a new grant, and the old grant's access token
// is not served for it.
func TestConnectingAgainRenewsForTheNewGrant(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")
	if status := listPrivate(t, server); status != http.StatusOK {
		t.Fatalf("first listing: status %d", status)
	}

	err := server.connectorStore().PutCredential(t.Context(),
		connectors.Credential{Subject: "alice@test.domain", Connector: ospoolConnector, ObtainedAt: time.Now()},
		[]byte("refresh-again"))
	if err != nil {
		t.Fatalf("store the new grant: %v", err)
	}
	if status := listPrivate(t, server); status != http.StatusOK {
		t.Fatalf("listing after reconnecting: status %d", status)
	}
	if n := tf.tokenRequests.Load(); n != 2 {
		t.Errorf("%d renewals, want one per grant (2)", n)
	}
}

func TestATokenNearItsEndIsNotReused(t *testing.T) {
	var c connectorTokenCache
	now := time.Now()
	grant := []byte("rt")
	c.put("alice", ospoolConnector, grant, connectors.AccessToken{Token: "a", Expiry: now.Add(connectorTokenReuseMargin / 2)})
	if _, ok := c.get("alice", ospoolConnector, grant, now); ok {
		t.Error("a token with less than the margin left was reused")
	}
	c.put("alice", ospoolConnector, grant, connectors.AccessToken{Token: "b", Expiry: now.Add(2 * connectorTokenReuseMargin)})
	if tok, ok := c.get("alice", ospoolConnector, grant, now); !ok || tok.Token != "b" {
		t.Errorf("get = %+v, %v; want the fresh token", tok, ok)
	}
	if _, ok := c.get("bob", ospoolConnector, grant, now); ok {
		t.Error("another user was served alice's token")
	}
	c.put("alice", ospoolConnector, grant, connectors.AccessToken{Token: "c"})
	if _, ok := c.get("alice", ospoolConnector, grant, now); ok {
		t.Error("a token with no expiry was cached")
	}
}

// A spool, an output write or the browser's chooser may hold its token
// for minutes, so each renews rather than taking a listing's leftover.
func TestOnlyListingsReuseAToken(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")
	if status := listPrivate(t, server); status != http.StatusOK {
		t.Fatalf("listing: status %d", status)
	}
	def, ok := server.connectorDefinition(ospoolConnector)
	if !ok {
		t.Fatal("site:ospool is not configured")
	}
	if _, err := server.connectorAccessToken(t.Context(), def, "alice@test.domain"); err != nil {
		t.Fatalf("a spool's token: %v", err)
	}
	if n := tf.tokenRequests.Load(); n != 2 {
		t.Errorf("%d renewals, want the spool to renew (2)", n)
	}
}
