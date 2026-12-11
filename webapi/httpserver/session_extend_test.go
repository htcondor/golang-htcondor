package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// sessionClock is a settable clock for a SessionStore.
type sessionClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *sessionClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *sessionClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newSlidingHandler is a handler whose browser sessions idle out after an
// hour and end three hours after sign-in, on a clock the test moves. It
// consults only the oracles given.
func newSlidingHandler(t *testing.T, cfg HandlerConfig, oracles ...RevocationOracle) (*Handler, *sessionClock) {
	t.Helper()
	cfg.SessionTTL = time.Hour
	cfg.SessionMaxLifetime = 3 * time.Hour
	h := newClaimTestHandler(t, cfg)
	clock := &sessionClock{t: time.Now()}
	h.sessionStore.now = clock.now
	h.revocationOracles = oracles
	return h, clock
}

// browse makes one request carrying the session cookie and reports
// whether the session admitted it.
func browse(t *testing.T, h *Handler, sessionID string) (*SessionData, bool) {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionID}) //nolint:gosec // client side of a test request
	return h.getSessionFromRequest(req)
}

func TestSessionSlidesWhileUsed(t *testing.T) {
	h, clock := newSlidingHandler(t, HandlerConfig{})
	id, _, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}

	// Used every 50 minutes, the session outlives its first hour. (The
	// cap, three hours, is TestSessionStopsSlidingAtTheCap's.)
	for i := 1; i <= 2; i++ {
		clock.advance(50 * time.Minute)
		sd, ok := browse(t, h, id)
		if !ok {
			t.Fatalf("request %d, %v after sign-in: session ended while in use", i, time.Duration(i)*50*time.Minute)
		}
		if want := clock.now().Add(time.Hour); !sd.ExpiresAt.Equal(want) {
			t.Errorf("request %d: expiry %v, want an hour from now (%v)", i, sd.ExpiresAt, want)
		}
	}
	stored := h.sessionStore.GetFresh(id)
	if stored == nil || !stored.ExpiresAt.Equal(clock.now().Add(time.Hour)) {
		t.Fatalf("stored session = %+v, want its expiry moved to an hour from now", stored)
	}
}

func TestSessionStopsSlidingAtTheCap(t *testing.T) {
	h, clock := newSlidingHandler(t, HandlerConfig{})
	id, created, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	limit := created.CreatedAt.Add(3 * time.Hour)

	for clock.now().Add(50 * time.Minute).Before(limit) {
		clock.advance(50 * time.Minute)
		sd, ok := browse(t, h, id)
		if !ok {
			t.Fatalf("session ended at %v, before its cap", clock.now().Sub(created.CreatedAt))
		}
		if sd.ExpiresAt.After(limit) {
			t.Fatalf("session extended to %v, past the cap at %v", sd.ExpiresAt, limit)
		}
	}
	clock.advance(limit.Sub(clock.now()) + time.Second)
	if _, ok := browse(t, h, id); ok {
		t.Fatal("session still admitted a request after its lifetime cap")
	}
}

func TestIdleSessionExpires(t *testing.T) {
	h, clock := newSlidingHandler(t, HandlerConfig{})
	id, _, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Hour + time.Second)
	if _, ok := browse(t, h, id); ok {
		t.Fatal("a session unused for longer than its idle timeout still admitted a request")
	}
}

// A session in steady use is re-checked and written once per step, not on
// every request.
func TestSessionExtensionIsRateLimited(t *testing.T) {
	oracle := &fakeOracle{name: "fake", decision: ReauthDecision{Status: UserStatusActive}}
	h, clock := newSlidingHandler(t, HandlerConfig{}, oracle)
	id, _, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	step := h.sessionStore.extensionStep()

	clock.advance(step)
	for range 20 {
		if _, ok := browse(t, h, id); !ok {
			t.Fatal("session refused")
		}
		clock.advance(time.Second)
	}
	if oracle.calls != 1 {
		t.Fatalf("oracle consulted %d times in one step, want 1", oracle.calls)
	}

	// The next step's first request extends again.
	clock.advance(step)
	if _, ok := browse(t, h, id); !ok {
		t.Fatal("session refused")
	}
	if oracle.calls != 2 {
		t.Fatalf("oracle consulted %d times after a second step, want 2", oracle.calls)
	}
}

func TestSessionEndedWhenAnOracleRevokesTheUser(t *testing.T) {
	oracle := &fakeOracle{name: "fake", decision: ReauthDecision{Status: UserStatusRevoked, Reason: "left the lab"}}
	h, clock := newSlidingHandler(t, HandlerConfig{}, oracle)
	id, _, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	if _, ok := browse(t, h, id); ok {
		t.Fatal("session admitted a request although the oracle revoked the user")
	}
	if h.sessionStore.GetFresh(id) != nil {
		t.Fatal("the revoked session is still stored")
	}
}

func TestSessionKeptWhenAnOracleCannotAnswer(t *testing.T) {
	oracle := &fakeOracle{name: "fake", err: context.DeadlineExceeded}
	h, clock := newSlidingHandler(t, HandlerConfig{}, oracle)
	id, _, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	if _, ok := browse(t, h, id); !ok {
		t.Fatal("an oracle that could not answer ended the session")
	}
}

func TestSessionEndedWhenTheWebUIGateNoLongerAdmits(t *testing.T) {
	h, clock := newSlidingHandler(t, HandlerConfig{WebUIAccessGroups: "web-users"})
	id, _, err := h.sessionStore.Create("alice", []string{"web-users"})
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	if _, ok := browse(t, h, id); !ok {
		t.Fatal("a member of the web interface's group was refused")
	}

	// The operator moves the gate to a group alice is not in.
	h.webuiAccessGroups = newOptInPrincipalSet("other-users", "")
	clock.advance(30 * time.Minute)
	if _, ok := browse(t, h, id); ok {
		t.Fatal("session extended although the web interface no longer admits the user")
	}
}

// gateOracle is a membership oracle that applies whichever gate it is
// handed to a fixed group list, and records which entry point was used.
type gateOracle struct {
	groups     []string
	usedGate   bool
	usedCheck  bool
	mcpRefuses func(actor string, groups []string) error
}

func (o *gateOracle) Name() string { return "gate-fake" }

func (o *gateOracle) Check(_ context.Context, username string, _ []string) (ReauthDecision, error) {
	o.usedCheck = true
	if err := o.mcpRefuses(username, o.groups); err != nil {
		return ReauthDecision{Status: UserStatusRevoked, Reason: err.Error()}, nil
	}
	return ReauthDecision{Status: UserStatusActive}, nil
}

func (o *gateOracle) CheckGate(_ context.Context, username string, gate func(actor string, groups []string) error) (ReauthDecision, error) {
	o.usedGate = true
	if err := gate(username, o.groups); err != nil {
		return ReauthDecision{Status: UserStatusRevoked, Reason: err.Error()}, nil
	}
	return ReauthDecision{Status: UserStatusActive}, nil
}

// A user the web interface admits but MCP does not keeps the browser
// session: membership oracles judge it against the web interface's gate.
func TestSessionRecheckJudgesMembershipByTheWebUIGate(t *testing.T) {
	h, clock := newSlidingHandler(t, HandlerConfig{
		WebUIAccessGroups: "web-users",
		MCPAccessGroups:   "mcp-users",
	})
	oracle := &gateOracle{groups: []string{"web-users"}, mcpRefuses: h.validateGroupAccess}
	h.revocationOracles = []RevocationOracle{oracle}

	id, _, err := h.sessionStore.Create("alice", []string{"web-users"})
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	if _, ok := browse(t, h, id); !ok {
		t.Fatal("a web-only user's browser session was ended by the MCP gate")
	}
	if !oracle.usedGate || oracle.usedCheck {
		t.Fatalf("oracle entry points: CheckGate=%v Check=%v, want CheckGate only", oracle.usedGate, oracle.usedCheck)
	}
}

func TestPlacementOnlySessionDoesNotSlide(t *testing.T) {
	h, clock := newSlidingHandler(t, HandlerConfig{})
	id, created, err := h.sessionStore.CreateSession(SessionData{PlacementIdentity: "p@example.org", Scope: sessionScopePlacement})
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id}) //nolint:gosec // client side of a test request
	sd, ok := h.getAnySessionFromRequest(req)
	if !ok {
		t.Fatal("placement-only session refused")
	}
	if !sd.ExpiresAt.Equal(created.ExpiresAt) {
		t.Fatalf("placement-only session expiry moved from %v to %v", created.ExpiresAt, sd.ExpiresAt)
	}
	if got := h.sessionStore.cookieExpiry(sd); !got.Equal(created.ExpiresAt) {
		t.Errorf("placement-only cookie expires %v, want the session's own expiry %v", got, created.ExpiresAt)
	}
}

// The cookie of a sliding session outlives its first idle period: the
// server extends the session without reissuing it.
func TestSlidingSessionCookieLastsToTheCap(t *testing.T) {
	h, _ := newSlidingHandler(t, HandlerConfig{})
	_, sd, err := h.sessionStore.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := h.sessionStore.cookieExpiry(sd), sd.CreatedAt.Add(3*time.Hour); !got.Equal(want) {
		t.Fatalf("cookie expires %v, want the lifetime cap %v", got, want)
	}
}
