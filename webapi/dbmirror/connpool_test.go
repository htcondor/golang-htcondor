package dbmirror

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/dbrpc"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// fakeMirror is an in-process htcondordb: each dial is a net.Pipe served by
// one dbrpc server. Each connection's server side is told the identity its
// token asserted, as htcondordb would learn it from the handshake, and
// records it against every query the connection serves.
type fakeMirror struct {
	t   *testing.T
	srv *dbrpc.Server

	dials atomic.Int32

	mu      sync.Mutex
	served  []string   // identity of the connection, per query served
	traced  [][8]byte  // span id per traced request
	servers []net.Conn // server ends, in dial order
	addrs   []string   // address dialled, in dial order
	tokens  []string   // token presented, in dial order
}

func newFakeMirror(t *testing.T) *fakeMirror {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := dbrpc.NewServerCatalog(cat)
	t.Cleanup(func() { srv.Close(); _ = cat.Close() })
	m := &fakeMirror{t: t, srv: srv}

	// A table to query, made over a connection of its own.
	c, s := net.Pipe()
	go func() { _ = srv.ServeConnOpts(dbrpc.NewStreamConn(s), dbrpc.ServeOptions{}) }()
	setup := dbrpc.NewClient(dbrpc.NewStreamConn(c))
	if err := setup.CreateTableInMemory(context.Background(), "jobs"); err != nil {
		t.Fatal(err)
	}
	_ = setup.Close()
	return m
}

// subjectOf is the identity a test token asserts.
func subjectOf(token string) string {
	if token == "" {
		return "ambient"
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	parts := splitToken(token)
	b, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(b, &claims)
	return claims.Sub
}

func splitToken(tok string) []string {
	var out []string
	start := 0
	for i := 0; i < len(tok); i++ {
		if tok[i] == '.' {
			out = append(out, tok[start:i])
			start = i + 1
		}
	}
	return append(out, tok[start:])
}

// testToken is an IDTOKEN-shaped JWT for sub, minted at iat. Unsigned: the
// fake mirror does not verify it, and the pool never does.
func testToken(sub string, iat int64) string {
	enc := base64.RawURLEncoding.EncodeToString
	hdr, _ := json.Marshal(map[string]any{"alg": "HS256", "kid": "POOL", "typ": "JWT"})
	body, _ := json.Marshal(map[string]any{"sub": sub, "iss": "pool.test", "scope": "condor:/READ",
		"iat": iat, "exp": iat + 600, "jti": sub + "-" + time.Unix(iat, 0).String()})
	return enc(hdr) + "." + enc(body) + ".c2ln"
}

func (m *fakeMirror) dial(ctx, connCtx context.Context, address, token string) (dbrpc.MsgConn, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	m.dials.Add(1)
	identity := subjectOf(token)
	c, s := net.Pipe()
	// As cedar does: the connection's I/O context ending closes the socket.
	// A pool that handed the request's context here would have its
	// connections torn down by the first request to finish.
	context.AfterFunc(connCtx, func() { _ = c.Close() })
	m.mu.Lock()
	m.servers = append(m.servers, s)
	m.addrs = append(m.addrs, address)
	m.tokens = append(m.tokens, token)
	m.mu.Unlock()
	go func() {
		_ = m.srv.ServeConnOpts(dbrpc.NewStreamConn(s), dbrpc.ServeOptions{
			Peer: identity,
			QueryLog: func(dbrpc.QueryLog) {
				m.mu.Lock()
				m.served = append(m.served, identity)
				m.mu.Unlock()
			},
			TraceRequest: func(_ context.Context, req dbrpc.TracedRequest) func(dbrpc.TraceResult) {
				m.mu.Lock()
				m.traced = append(m.traced, req.Trace.SpanID)
				m.mu.Unlock()
				return nil
			},
		})
	}()
	return dbrpc.NewStreamConn(c), dbrpc.ServerSessionAttrs(), nil
}

// servedNth waits for the server to log its nth query (from 1) and returns
// the identity of the connection that served it. The server logs a query
// after it has answered, so the client can get there first.
func (m *fakeMirror) servedNth(t *testing.T, n int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		if len(m.served) >= n {
			got := m.served[n-1]
			m.mu.Unlock()
			return got
		}
		m.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("the server never logged query %d", n)
		}
		time.Sleep(time.Millisecond)
	}
}

// pooledLocator is a Locator whose discovered mirror is m.
func pooledLocator(t *testing.T, m *fakeMirror) *Locator {
	t.Helper()
	l := NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), testConfig(t, ""), Options{})
	l.info, l.infoAt = &Info{Name: "db@test", Address: testnet.HangUpSinful(t)}, time.Now()
	l.dialHook = m.dial
	t.Cleanup(l.Close)
	return l
}

// read checks out a client, runs one query on it, and releases it.
func read(ctx context.Context, t *testing.T, l *Locator) *dbrpc.Client {
	t.Helper()
	c, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer closer()
	if _, err := c.QueryTable(ctx, "jobs", "true", 10); err != nil {
		t.Fatalf("query: %v", err)
	}
	return c
}

func TestSequentialReadsShareOneConnection(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	ctx := context.Background()

	first := read(ctx, t, l)
	for i := 0; i < 9; i++ {
		if c := read(ctx, t, l); c != first {
			t.Fatalf("read %d got a different client", i+2)
		}
	}
	if n := m.dials.Load(); n != 1 {
		t.Errorf("10 sequential reads dialled %d times, want 1", n)
	}
	s := l.ConnStats()
	if s.Dialed != 1 || s.Reused != 9 || s.Idle != 1 {
		t.Errorf("stats = %+v, want 1 dial, 9 reuses, 1 idle", s)
	}
	if h := l.Health(); h.LastDialSuccess.IsZero() || h.LastDialError != "" {
		t.Errorf("the dial was not recorded: %+v", h)
	}
}

// Concurrent requests each hold a connection of their own, and come back
// to the pool; a second burst no larger than ConnMaxIdle dials nothing, and
// the pool keeps no more than its bound.
func TestConcurrentReadsAreExclusiveAndBounded(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	l.conns.maxIdle = 4
	ctx := context.Background()

	burst := func(n int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		clients := make([]*dbrpc.Client, 0, n)
		closers := make([]func(), 0, n)
		for i := 0; i < n; i++ {
			c, closer, _, err := l.Client(ctx)
			if err != nil {
				t.Fatalf("Client: %v", err)
			}
			clients, closers = append(clients, c), append(closers, closer)
		}
		// All n are held at once; use them concurrently.
		for i := range clients {
			wg.Add(1)
			go func(c *dbrpc.Client) {
				defer wg.Done()
				if _, err := c.QueryTable(ctx, "jobs", "true", 10); err != nil {
					mu.Lock()
					t.Errorf("query: %v", err)
					mu.Unlock()
				}
			}(clients[i])
		}
		wg.Wait()
		seen := map[*dbrpc.Client]bool{}
		for _, c := range clients {
			if seen[c] {
				t.Fatal("two requests held the same connection at once")
			}
			seen[c] = true
		}
		for _, c := range closers {
			c()
		}
	}

	burst(4)
	if n := m.dials.Load(); n != 4 {
		t.Fatalf("4 concurrent reads dialled %d times, want 4", n)
	}
	burst(4)
	if n := m.dials.Load(); n != 4 {
		t.Errorf("a second burst of 4 dialled again: %d dials, want 4", n)
	}
	burst(6)
	if n := m.dials.Load(); n != 6 {
		t.Errorf("a burst of 6 over 4 idle: %d dials, want 6", n)
	}
	s := l.ConnStats()
	if s.Idle != 4 || s.Discarded[DiscardFull] != 2 {
		t.Errorf("stats = %+v, want 4 idle and 2 discarded as full", s)
	}
}

// waitFailed waits for the read loop of every idle connection to notice
// its transport has gone.
func waitFailed(t *testing.T, l *Locator) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		l.conns.mu.Lock()
		all := true
		for _, list := range l.conns.idle {
			for _, pc := range list {
				all = all && pc.conn.failed.Load()
			}
		}
		l.conns.mu.Unlock()
		if all {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the read loop never noticed the connection closed")
}

func TestBrokenConnectionIsDiscarded(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	ctx := context.Background()

	first := read(ctx, t, l)
	// The mirror restarts: the idle connection's peer goes away.
	m.mu.Lock()
	_ = m.servers[0].Close()
	m.mu.Unlock()
	waitFailed(t, l)

	if c := read(ctx, t, l); c == first {
		t.Fatal("a broken connection was handed out again")
	}
	if n := m.dials.Load(); n != 2 {
		t.Errorf("dials = %d, want 2 (the redial after the break)", n)
	}
	if n := l.ConnStats().Discarded[DiscardBroken]; n != 1 {
		t.Errorf("broken discards = %d, want 1", n)
	}

	// Broken while checked out: the call fails, and the connection is not
	// returned to the pool.
	c, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_ = m.servers[1].Close()
	m.mu.Unlock()
	if _, err := c.QueryTable(ctx, "jobs", "true", 10); err == nil {
		t.Fatal("a query on a closed connection succeeded")
	}
	closer()
	if s := l.ConnStats(); s.Idle != 0 || s.Discarded[DiscardBroken] != 2 {
		t.Errorf("stats after a break in use = %+v, want 0 idle and 2 broken", s)
	}
	read(ctx, t, l)
	if n := m.dials.Load(); n != 3 {
		t.Errorf("dials = %d, want 3", n)
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestIdleTimeoutAndMaxAge(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	l.conns.now = clock.Now
	l.conns.idleTimeout = time.Minute
	l.conns.maxAge = 5 * time.Minute
	ctx := context.Background()

	read(ctx, t, l)
	clock.Advance(59 * time.Second)
	read(ctx, t, l)
	if n := m.dials.Load(); n != 1 {
		t.Fatalf("a connection idle under the timeout was not reused: %d dials", n)
	}

	clock.Advance(61 * time.Second)
	read(ctx, t, l)
	if n := m.dials.Load(); n != 2 {
		t.Fatalf("a connection idle past the timeout was reused: %d dials, want 2", n)
	}
	if n := l.ConnStats().Discarded[DiscardIdle]; n != 1 {
		t.Errorf("idle discards = %d, want 1", n)
	}

	// Busy, but old: kept in use every 30s, it is still retired at max age.
	for i := 0; i < 9; i++ {
		clock.Advance(30 * time.Second)
		read(ctx, t, l)
	}
	if n := m.dials.Load(); n != 2 {
		t.Fatalf("dials = %d before max age, want 2", n)
	}
	clock.Advance(30 * time.Second) // 5m since the second dial
	read(ctx, t, l)
	if n := m.dials.Load(); n != 3 {
		t.Errorf("a connection at max age was reused: %d dials, want 3", n)
	}
	if n := l.ConnStats().Discarded[DiscardMaxAge]; n != 1 {
		t.Errorf("max-age discards = %d, want 1", n)
	}

	// With no request to notice, the reaper closes an expired connection.
	clock.Advance(2 * time.Minute)
	l.conns.reap()
	if s := l.ConnStats(); s.Idle != 0 || s.Discarded[DiscardIdle] != 2 {
		t.Errorf("after reaping: %+v, want 0 idle and 2 idle discards", s)
	}
}

// Requests that would authenticate as different identities never share a
// connection; the same identity with a freshly minted token does.
func TestIdentitiesNeverShareConnections(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	type userKey struct{}
	var minted atomic.Int64
	l.SetTokenSource(func(ctx context.Context) (string, error) {
		user, _ := ctx.Value(userKey{}).(string)
		if user == "" {
			return "", errors.New("no user")
		}
		return testToken(user, 1_700_000_000+minted.Add(1)), nil
	})
	as := func(user string) context.Context {
		return context.WithValue(context.Background(), userKey{}, user)
	}

	alice := read(as("alice@test"), t, l)
	if got := m.servedNth(t, 1); got != "alice@test" {
		t.Fatalf("alice's read was served as %q", got)
	}
	bob := read(as("bob@test"), t, l)
	if got := m.servedNth(t, 2); got != "bob@test" {
		t.Fatalf("bob's read was served as %q -- on another identity's connection", got)
	}
	if bob == alice {
		t.Fatal("bob was handed alice's connection")
	}
	ambient := read(context.Background(), t, l)
	if got := m.servedNth(t, 3); got != "ambient" {
		t.Fatalf("a request with no token was served as %q", got)
	}
	if ambient == alice || ambient == bob {
		t.Fatal("a tokenless request reused a token-authenticated connection")
	}
	if n := m.dials.Load(); n != 3 {
		t.Fatalf("dials = %d, want one per identity (3)", n)
	}

	// Re-minted tokens differ in iat/exp/jti only: same identity, reused.
	for i, user := range []string{"alice@test", "bob@test", "alice@test"} {
		read(as(user), t, l)
		if got := m.servedNth(t, 4+i); got != user {
			t.Fatalf("%s's read was served as %q", user, got)
		}
	}
	if n := m.dials.Load(); n != 3 {
		t.Errorf("re-minted tokens for the same users dialled again: %d dials, want 3", n)
	}
}

func TestIdentityKey(t *testing.T) {
	a1, a2 := testToken("alice@test", 1), testToken("alice@test", 2)
	if a1 == a2 {
		t.Fatal("test tokens should differ")
	}
	if identityKey(a1) != identityKey(a2) {
		t.Error("two tokens for one identity key differently")
	}
	if identityKey(a1) == identityKey(testToken("bob@test", 1)) {
		t.Error("two identities share a key")
	}
	if identityKey("") != "ambient" || identityKey(a1) == "ambient" {
		t.Error("ambient is not told apart from a token")
	}
	if identityKey("opaque-1") == identityKey("opaque-2") {
		t.Error("two opaque tokens share a key")
	}
}

// Each call on a pooled connection carries its own caller's trace context.
func TestPooledConnectionCarriesEachCallsTrace(t *testing.T) {
	restore := tracing.SetEnabledForTest(true)
	defer restore()
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	var want [][8]byte
	for _, name := range []string{"GET /api/v1/jobs", "GET /api/v1/batches"} {
		ctx, span := tp.Tracer("test").Start(context.Background(), name)
		c, closer, _, err := l.Client(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.QueryTable(ctx, "jobs", "true", 10); err != nil {
			t.Fatal(err)
		}
		closer()
		span.End()
		want = append(want, [8]byte(span.SpanContext().SpanID()))
	}
	if n := m.dials.Load(); n != 1 {
		t.Fatalf("dials = %d, want 1: the second request should reuse the connection", n)
	}
	m.mu.Lock()
	got := append([][8]byte(nil), m.traced...)
	m.mu.Unlock()
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("server saw spans %x, want %x", got, want)
	}
}

// A request's cancellation is its own: it does not close the connection it
// holds (the connection's I/O runs under the pool's context), nor touch any
// other. Its connection is not reused, since what it left in flight is
// unknown. Close does end the pool's context.
func TestCancellationDoesNotTearDownConnections(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)

	other, otherCloser, _, err := l.Client(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_, _ = c.Tables(ctx) // whatever it returns, it must not break the connection
	// The connection itself survived the cancellation.
	if _, err := c.QueryTable(context.Background(), "jobs", "true", 10); err != nil {
		t.Fatalf("the cancelled request's connection was torn down: %v", err)
	}
	if _, err := other.QueryTable(context.Background(), "jobs", "true", 10); err != nil {
		t.Fatalf("another request's connection was torn down: %v", err)
	}
	closer()
	if s := l.ConnStats(); s.Idle != 0 || s.Discarded[DiscardAbandoned] != 1 {
		t.Errorf("stats = %+v, want the abandoned connection discarded", s)
	}
	otherCloser()
	if s := l.ConnStats(); s.Idle != 1 {
		t.Errorf("idle = %d, want 1", s.Idle)
	}

	// Close: idle connections close, a checked-out one's I/O is cancelled,
	// and later connections are not pooled.
	held, heldCloser, _, err := l.Client(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	// Close cancels the connection's context; the transport tears the socket
	// down when it sees that, which is asynchronous (cedar's stream and the
	// fake here both watch the context). So the connection must stop working
	// soon after Close, not on the instant it returns.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := held.QueryTable(context.Background(), "jobs", "true", 10); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Error("a checked-out connection survived Close")
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	heldCloser()
	read(context.Background(), t, l)
	if s := l.ConnStats(); s.Idle != 0 || s.Discarded[DiscardClosed] < 1 {
		t.Errorf("after Close: %+v, want nothing pooled", s)
	}
}

// When Discover hands back a new address, connections to the old one are
// retired rather than left to idle out.
func TestAddressChangeRetiresOldConnections(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	ctx := context.Background()

	_, idleCloser, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, heldCloser, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idleCloser()
	l.mu.Lock()
	l.info = &Info{Name: "db@test", Address: "<127.0.0.2:9618>"}
	l.mu.Unlock()
	read(ctx, t, l)
	heldCloser()

	m.mu.Lock()
	addrs := append([]string(nil), m.addrs...)
	m.mu.Unlock()
	if len(addrs) != 3 || addrs[2] != "<127.0.0.2:9618>" {
		t.Fatalf("dialled %v, want the new address third", addrs)
	}
	s := l.ConnStats()
	if s.Discarded[DiscardFlushed] != 2 || s.Idle != 1 {
		t.Errorf("stats = %+v, want both old-address connections flushed and 1 idle", s)
	}
}
