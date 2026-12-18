package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// testClock is a clock a test moves by hand.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// clockedSessionStore is a test session store whose clock the test moves.
func clockedSessionStore(t *testing.T) (*SessionStore, *testClock) {
	t.Helper()
	store := createTestSessionStore(t, time.Hour)
	clk := &testClock{t: time.Now()}
	store.now = clk.now
	return store, clk
}

// deleteBehindTheStore removes a session's row the way another process
// sharing the database file would: without telling the store.
func deleteBehindTheStore(t *testing.T, store *SessionStore, sessionID string) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(),
		`DELETE FROM http_sessions WHERE session_id = ?`, sessionKey(sessionID)); err != nil {
		t.Fatal(err)
	}
}

// A lookup within the TTL is answered from memory -- which is the point --
// and a row removed behind the store's back stops being served once the
// TTL has run, not later.
func TestSessionCacheServesWithinTTLAndNoLonger(t *testing.T) {
	store, clk := clockedSessionStore(t)
	sid, _, err := store.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	if store.Get(sid) == nil {
		t.Fatal("new session not found")
	}

	deleteBehindTheStore(t, store, sid)
	clk.advance(sessionCacheTTL - time.Millisecond)
	if sd := store.Get(sid); sd == nil || sd.Username != "alice" {
		t.Fatalf("within the TTL the cached session was not served: %+v", sd)
	}

	clk.advance(time.Millisecond)
	if sd := store.Get(sid); sd != nil {
		t.Fatalf("a session deleted behind the store was still served %v after it was read", sessionCacheTTL)
	}
}

// Signing out goes through the store, so it takes effect at once, not
// after the TTL.
func TestSessionCacheDeleteIsImmediate(t *testing.T) {
	store, _ := clockedSessionStore(t)
	sid, _, err := store.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	if store.Get(sid) == nil {
		t.Fatal("new session not found")
	}
	store.Delete(sid)
	if sd := store.Get(sid); sd != nil {
		t.Fatalf("a signed-out session was served from the cache: %+v", sd)
	}
}

// A cached session ends at its expiry, however recently it was read.
func TestSessionCacheHonoursExpiry(t *testing.T) {
	store, clk := clockedSessionStore(t)
	sid, _, err := store.CreateSession(SessionData{Username: "alice", ExpiresAt: clk.now().Add(2 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if store.Get(sid) == nil {
		t.Fatal("new session not found")
	}
	clk.advance(2 * time.Second)
	if sd := store.Get(sid); sd != nil {
		t.Fatalf("an expired session was served from the cache: expires %v, now %v", sd.ExpiresAt, clk.now())
	}
}

// A placementd account re-read and stored is what the next lookup sees.
func TestSessionCacheUpdatePlacementIsImmediate(t *testing.T) {
	store, clk := clockedSessionStore(t)
	acct := &PlacementAccountInfo{Account: "alice@ap.example", Authorizations: []string{"READ", "WRITE"}, Projects: []string{"p1"}}
	sid, _, err := store.CreateSession(SessionData{Username: acct.Account, IdentitySource: identitySourcePlacementd, Placement: acct})
	if err != nil {
		t.Fatal(err)
	}
	before := store.Get(sid)
	if before == nil || !before.IsDirectoryMapped() {
		t.Fatal("placementd session not found")
	}

	narrowed := &PlacementAccountInfo{Account: acct.Account, Authorizations: []string{"READ"}, Projects: []string{"p1"}}
	expires := clk.now().Add(time.Minute)
	if err := store.UpdatePlacement(sid, narrowed, expires); err != nil {
		t.Fatal(err)
	}
	after := store.Get(sid)
	if after == nil {
		t.Fatal("session gone after UpdatePlacement")
	}
	if got := strings.Join(after.Placement.Authorizations, ","); got != "READ" {
		t.Errorf("authorizations after the update = %q, want READ: the cached account outlived the update", got)
	}
	if !after.ExpiresAt.Equal(expires) {
		t.Errorf("expiry after the update = %v, want %v", after.ExpiresAt, expires)
	}
}

// A rotated placement-only session's old id stops working at once.
func TestSessionCacheRotateIsImmediate(t *testing.T) {
	store, _ := clockedSessionStore(t)
	oldID, _, err := store.CreateSession(SessionData{Scope: sessionScopePlacement, PlacementIdentity: "alice@idp"})
	if err != nil {
		t.Fatal(err)
	}
	if store.Get(oldID) == nil {
		t.Fatal("placement-only session not found")
	}
	newID, _, err := store.Rotate(oldID, SessionData{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if sd := store.Get(oldID); sd != nil {
		t.Fatalf("the rotated-away session was served from the cache: %+v", sd)
	}
	if sd := store.Get(newID); sd == nil || sd.Username != "alice" {
		t.Fatalf("the new session = %+v", sd)
	}
}

// A sign-out that lands while a lookup is between its database read and
// its cache store must not be undone by the store.
func TestSessionCacheSignOutDuringLookupIsNotUndone(t *testing.T) {
	store, _ := clockedSessionStore(t)
	sid, _, err := store.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	once := sync.Once{}
	store.afterRead = func() { once.Do(func() { store.Delete(sid) }) }
	// This lookup read the row before the sign-out, so it may answer
	// with it; what matters is the next one.
	_ = store.Get(sid)
	store.afterRead = nil
	if sd := store.Get(sid); sd != nil {
		t.Fatalf("a sign-out during a lookup was undone by the lookup's cache store: %+v", sd)
	}
}

// GetFresh reads the database even when the cache holds the session, and
// what it finds gone stops being served by Get too.
func TestSessionCacheGetFreshBypassesTheCache(t *testing.T) {
	store, _ := clockedSessionStore(t)
	sid, _, err := store.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	if store.Get(sid) == nil {
		t.Fatal("new session not found")
	}
	deleteBehindTheStore(t, store, sid)
	if sd := store.GetFresh(sid); sd != nil {
		t.Fatalf("GetFresh answered from the cache: %+v", sd)
	}
	if sd := store.Get(sid); sd != nil {
		t.Fatalf("Get still served a session GetFresh found gone: %+v", sd)
	}
}

// What Get returns is the caller's own copy.
func TestSessionCacheReturnsCopies(t *testing.T) {
	store, _ := clockedSessionStore(t)
	acct := &PlacementAccountInfo{Account: "alice@ap.example", Authorizations: []string{"READ"}, Projects: []string{"p1"}}
	sid, _, err := store.CreateSession(SessionData{Username: acct.Account, Groups: []string{"g1"},
		IdentitySource: identitySourcePlacementd, Placement: acct})
	if err != nil {
		t.Fatal(err)
	}
	first := store.Get(sid)
	first.Groups[0] = "admins"
	first.Placement.Authorizations[0] = "ADMINISTRATOR"
	first.Placement.Projects[0] = "other"
	first.Username = "mallory"

	second := store.Get(sid)
	if second.Groups[0] != "g1" || second.Placement.Authorizations[0] != "READ" ||
		second.Placement.Projects[0] != "p1" || second.Username != acct.Account {
		t.Fatalf("a caller's change to its session reached the cache: %+v %+v", second, second.Placement)
	}
}

// Renewing a session-cookie request's credential asks the database, not
// the cache: work under way stops as soon as the session is gone, however
// it went.
func TestSessionRenewalReadsTheSessionFresh(t *testing.T) {
	h := credSessTestHandler(t)
	store, _ := clockedSessionStore(t)
	h.sessionStore = store
	sid, _, err := store.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/jobs", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	remint := h.requestReminter(req, "alice@test.htcondor.org")
	if remint == nil {
		t.Fatal("no reminter for a session-cookie request")
	}
	if _, err := remint(t.Context()); err != nil {
		t.Fatalf("renewal of a live session: %v", err)
	}
	deleteBehindTheStore(t, store, sid)
	if store.Get(sid) == nil {
		t.Fatal("precondition: the cache should still hold the session")
	}
	if _, err := remint(t.Context()); err == nil {
		t.Fatal("a credential was renewed for a session whose row is gone")
	}
}

// The session-mint line is at Info once per issuer and kid, not once per
// request.
func TestSessionMintIsLoggedAtInfoOnce(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "api.log")
	logger, err := logging.New(&logging.Config{
		OutputPath:        logPath,
		DefaultLevel:      logging.VerbosityWarn,
		DestinationLevels: map[logging.Destination]logging.Verbosity{logging.DestinationSecurity: logging.VerbosityInfo},
		SkipGlobalInstall: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := credSessTestHandler(t)
	h.logger = logger
	for range 3 {
		if _, _, err := h.mintRequestToken(context.Background(), "alice", "session"); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(logPath) //nolint:gosec // G304: the test's own log file
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "Minted JWT for session user"); n != 1 {
		t.Fatalf("session mint logged at Info %d times for 3 mints, want 1:\n%s", n, b)
	}
}

// Entries past their TTL are swept once the cache is large, so it holds
// about as many sessions as are in use rather than every one ever seen.
func TestSessionCacheSweepsStaleEntries(t *testing.T) {
	var c sessionCache
	start := time.Now()
	sd := &SessionData{Username: "u", ExpiresAt: start.Add(time.Hour)}
	for i := range sessionCacheSweepAt {
		c.put(strconv.Itoa(i), sd, c.generation(), start)
	}
	if len(c.entries) != sessionCacheSweepAt {
		t.Fatalf("entries = %d, want %d", len(c.entries), sessionCacheSweepAt)
	}
	c.put("fresh", sd, c.generation(), start.Add(sessionCacheTTL))
	if len(c.entries) != 1 {
		t.Fatalf("after a put past the TTL of the rest, entries = %d, want 1", len(c.entries))
	}
}

// A placementd session whose stored account no longer reads back is no
// session, and GetFresh finding that stops Get serving the cached copy.
func TestSessionCacheGetFreshDropsAnUnreadablePlacementdSession(t *testing.T) {
	store, _ := clockedSessionStore(t)
	acct := &PlacementAccountInfo{Account: "alice@ap.example", Authorizations: []string{"READ"}}
	sid, _, err := store.CreateSession(SessionData{Username: acct.Account, IdentitySource: identitySourcePlacementd, Placement: acct})
	if err != nil {
		t.Fatal(err)
	}
	if store.Get(sid) == nil {
		t.Fatal("placementd session not found")
	}
	if _, err := store.db.ExecContext(context.Background(),
		`UPDATE http_sessions SET placement_json = '{"account":"mallory@ap.example"}' WHERE session_id = ?`,
		sessionKey(sid)); err != nil {
		t.Fatal(err)
	}
	if sd := store.GetFresh(sid); sd != nil {
		t.Fatalf("GetFresh accepted a placementd session whose account does not match: %+v", sd)
	}
	if sd := store.Get(sid); sd != nil {
		t.Fatalf("Get still served a session GetFresh rejected: %+v", sd)
	}
}

// The same for a placementd session's renewal, which mints from the
// session it reads.
func TestPlacementdSessionRenewalReadsTheSessionFresh(t *testing.T) {
	h := credSessTestHandler(t)
	store, _ := clockedSessionStore(t)
	h.sessionStore = store
	acct := &PlacementAccountInfo{Account: "alice@ap.example", Authorizations: []string{"READ"}, CheckedAt: time.Now()}
	sid, _, err := store.CreateSession(SessionData{Username: acct.Account, IdentitySource: identitySourcePlacementd, Placement: acct})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/jobs", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	remint := h.requestReminter(req, acct.Account)
	if remint == nil {
		t.Fatal("no reminter for a placementd session")
	}
	if _, err := remint(t.Context()); err != nil {
		t.Fatalf("renewal of a live placementd session: %v", err)
	}
	deleteBehindTheStore(t, store, sid)
	if _, err := remint(t.Context()); !errors.Is(err, errSessionEnded) {
		t.Fatalf("renewal after the row went: err = %v, want errSessionEnded", err)
	}
}
