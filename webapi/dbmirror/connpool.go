package dbmirror

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/dbrpc"
)

// Reusing mirror connections.
//
// Every mirror read used to dial: a TCP connection and a CEDAR security
// handshake, for one request, then a close. That was most of a fast read's
// latency. The Locator now keeps the connections it has opened and hands
// them out again.
//
// A request CHECKS OUT a connection for its own exclusive use and gives it
// back when it is done, rather than all requests sharing one multiplexed
// dbrpc.Client. dbrpc does multiplex, but its single read loop delivers each
// stream's rows into a bounded buffer and blocks when that stream's consumer
// falls behind -- and the consumers here relay rows to HTTP clients, any of
// which can be slow. On a shared connection one slow browser would stall
// every other request on it. Exclusive checkout keeps the isolation each
// request had when it dialled its own connection, and still saves the dial.
// The number of connections open at once is therefore the number of
// concurrent mirror reads, as before; ConnMaxIdle bounds how many are KEPT.
//
// Who a connection is: htcondordb decides a session's access once, at the
// handshake, from the identity it authenticated (READ, WRITE or DAEMON,
// and with that whether private attributes are visible). So a connection is
// only ever reused for a request that would have authenticated as the same
// identity: the pool key is the address plus the identity the token would
// assert (identityKey), and "ambient" when no token is offered and the
// configuration's own methods are used. The token source in this module mints
// one fixed service identity, so in practice there is one key per address;
// the key is computed from the token anyway, so a TokenSource that varies by
// request still never has its connections cross identities.

const (
	// ConnIdleTimeout is how long an unused mirror connection is kept open.
	ConnIdleTimeout = 90 * time.Second
	// ConnMaxAge is the longest any mirror connection is reused, however
	// busy. It bounds how long a rotated credential, a changed
	// authorization policy or a mirror that moved can go unnoticed. It
	// matches the lifetime of the token the API server authenticates
	// with, so no connection outlives the credential that opened it.
	ConnMaxAge = 10 * time.Minute
	// ConnMaxIdle is how many unused connections are kept per address and
	// identity. More may be open while in use; beyond this many, a
	// returned connection is closed.
	ConnMaxIdle = 16
)

// Reasons a connection is closed instead of reused, as reported by
// ConnStats.Discarded.
const (
	// DiscardBroken: the transport failed (or the client was closed).
	DiscardBroken = "broken"
	// DiscardAbandoned: the request that held it ended by cancellation or
	// deadline, so whatever it left in flight is unknown.
	DiscardAbandoned = "abandoned"
	// DiscardIdle: unused for ConnIdleTimeout.
	DiscardIdle = "idle"
	// DiscardMaxAge: older than ConnMaxAge.
	DiscardMaxAge = "max_age"
	// DiscardFull: ConnMaxIdle connections were already waiting.
	DiscardFull = "full"
	// DiscardFlushed: the mirror's address changed.
	DiscardFlushed = "flushed"
	// DiscardClosed: the Locator was closed.
	DiscardClosed = "closed"
)

var discardReasons = []string{
	DiscardBroken, DiscardAbandoned, DiscardIdle, DiscardMaxAge,
	DiscardFull, DiscardFlushed, DiscardClosed,
}

// ConnStats is what a Locator's connection pool has done since it was made.
type ConnStats struct {
	// Dialed counts connections opened.
	Dialed uint64
	// Reused counts requests served by a connection already open.
	Reused uint64
	// Redialed counts connections dialled again because the mirror
	// rejected the CEDAR session the first dial resumed (see redialConn).
	// Each is also counted in Dialed.
	Redialed uint64
	// Discarded counts connections closed rather than reused, by reason
	// (the Discard* constants).
	Discarded map[string]uint64
	// Idle is how many connections are open and waiting now.
	Idle int
}

// ConnStats reports the connection pool's counters, for metrics. It never
// blocks on I/O.
func (l *Locator) ConnStats() ConnStats {
	if l == nil {
		return ConnStats{Discarded: map[string]uint64{}}
	}
	return l.conns.stats()
}

// Close closes the Locator's pooled connections. Idle ones close now;
// I/O on any still checked out is cancelled, and they are closed when their
// callers release them. The Locator still works afterwards, but nothing
// more is pooled: each connection is closed when it is released.
func (l *Locator) Close() {
	if l == nil {
		return
	}
	l.conns.close()
}

// connKey is what a pooled connection may be reused for: the same address,
// authenticated as the same identity.
type connKey struct {
	address  string
	identity string
}

// identityKey names the identity a connection presenting token
// authenticates as, for the pool key. "" (no token: the configuration's own
// methods, which identify this process) is "ambient".
//
// A freshly minted token differs from the last only in its timestamps and
// id, so those are dropped and the rest -- the header (which key signed it)
// and every other claim (subject, issuer, scopes) -- is kept. A token that
// is not a JWT is keyed by its whole text, which is never wrong, only less
// reusable. The result is hashed so no token material sits in the map.
func identityKey(token string) string {
	if token == "" {
		return "ambient"
	}
	id := token
	if parts := strings.Split(token, "."); len(parts) == 3 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims map[string]any
			if json.Unmarshal(payload, &claims) == nil {
				for _, k := range []string{"iat", "nbf", "exp", "jti"} {
					delete(claims, k)
				}
				// json.Marshal writes map keys sorted, so equal claims
				// give equal text.
				if canon, err := json.Marshal(claims); err == nil {
					id = parts[0] + "." + string(canon)
				}
			}
		}
	}
	sum := sha256.Sum256([]byte(id))
	return "token:" + hex.EncodeToString(sum[:])
}

// dialFunc opens one authenticated session. ctx bounds the dial itself;
// connCtx is the connection's own, and the returned MsgConn must use it --
// not ctx -- for its I/O, since the connection outlives the request.
type dialFunc func(ctx, connCtx context.Context) (conn dbrpc.MsgConn, peer map[string]string, err error)

// trackedConn notes any transport failure on the connection under a
// dbrpc.Client. The client's read loop exits on the first read error and
// fails everything after, but says so only to the calls it fails; this is
// how the pool learns a connection is dead without making a call on it.
type trackedConn struct {
	dbrpc.MsgConn
	failed atomic.Bool
}

func (t *trackedConn) ReadMsg() ([]byte, error) {
	b, err := t.MsgConn.ReadMsg()
	if err != nil {
		t.failed.Store(true)
	}
	return b, err
}

func (t *trackedConn) WriteMsg(b []byte) error {
	err := t.MsgConn.WriteMsg(b)
	if err != nil {
		t.failed.Store(true)
	}
	return err
}

func (t *trackedConn) Close() error {
	t.failed.Store(true)
	return t.MsgConn.Close()
}

type pooledConn struct {
	key     connKey
	conn    *trackedConn
	client  *dbrpc.Client
	gen     uint64 // the address's generation when dialled; see flushAddress
	created time.Time
	idleAt  time.Time
}

// connPool holds a Locator's idle connections. The zero value is ready.
type connPool struct {
	mu      sync.Mutex
	idle    map[connKey][]*pooledConn
	gens    map[string]uint64
	primary string // the address Client last dialled; see noteAddress
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	timer   *time.Timer

	// Test seams; zero means the defaults.
	now         func() time.Time
	idleTimeout time.Duration
	maxAge      time.Duration
	maxIdle     int

	dialed   atomic.Uint64
	reused   atomic.Uint64
	redialed atomic.Uint64
	discards sync.Map // reason -> *atomic.Uint64
}

func (p *connPool) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *connPool) limits() (idle, age time.Duration, maxIdle int) {
	idle, age, maxIdle = ConnIdleTimeout, ConnMaxAge, ConnMaxIdle
	if p.idleTimeout > 0 {
		idle = p.idleTimeout
	}
	if p.maxAge > 0 {
		age = p.maxAge
	}
	if p.maxIdle > 0 {
		maxIdle = p.maxIdle
	}
	return idle, age, maxIdle
}

// initLocked makes the maps and the pool's context. p.mu must be held.
func (p *connPool) initLocked() {
	if p.idle == nil {
		p.idle = map[connKey][]*pooledConn{}
		p.gens = map[string]uint64{}
	}
	if p.ctx == nil {
		// The connections' own context: it ends only when the pool is
		// closed. A request's context must never be used here -- a
		// connection that outlives its first request would be torn down
		// when that request finished -- and cedar closes the socket when
		// the context of an in-progress read is cancelled.
		p.ctx, p.cancel = context.WithCancel(context.Background())
	}
}

func (p *connPool) discard(reason string, pc *pooledConn) {
	v, _ := p.discards.LoadOrStore(reason, new(atomic.Uint64))
	v.(*atomic.Uint64).Add(1)
	_ = pc.client.Close()
}

// get checks out a connection for key, dialling one with dial when none is
// usable. The returned release gives it back; it is safe to call more than
// once. ctx is the request's: it bounds the dial and decides, at release,
// whether the connection is fit to reuse. reused reports whether no dial
// was needed.
func (p *connPool) get(ctx context.Context, key connKey, dial dialFunc) (c *dbrpc.Client, release func(), reused bool, err error) {
	if pc := p.take(key); pc != nil {
		p.reused.Add(1)
		return pc.client, p.releaser(ctx, pc), true, nil
	}

	p.mu.Lock()
	p.initLocked()
	connCtx, gen, pooled := p.ctx, p.gens[key.address], !p.closed
	if !pooled {
		connCtx = context.Background()
	}
	p.mu.Unlock()

	mc, peer, err := dial(ctx, connCtx)
	if err != nil {
		return nil, nil, false, err
	}
	p.dialed.Add(1)
	tc := &trackedConn{MsgConn: newRedialConn(connCtx, mc, func(ctx context.Context) (dbrpc.MsgConn, error) {
		mc, _, err := dial(ctx, connCtx)
		if err == nil {
			p.dialed.Add(1)
			p.redialed.Add(1)
		}
		return mc, err
	})}
	pc := &pooledConn{
		key:     key,
		conn:    tc,
		client:  dbrpc.NewClient(tc, clientOptions(peer)...),
		gen:     gen,
		created: p.clock(),
	}
	if !pooled {
		var once sync.Once
		return pc.client, func() { once.Do(func() { p.discard(DiscardClosed, pc) }) }, false, nil
	}
	return pc.client, p.releaser(ctx, pc), false, nil
}

// take pops the most recently used usable connection for key, closing any
// it passes over that are no longer fit.
func (p *connPool) take(key connKey) *pooledConn {
	var stale []*pooledConn
	var reasons []string
	defer func() {
		for i, pc := range stale {
			p.discard(reasons[i], pc)
		}
	}()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.idle == nil {
		return nil
	}
	now := p.clock()
	list := p.idle[key]
	for len(list) > 0 {
		pc := list[len(list)-1]
		list = list[:len(list)-1]
		if reason := p.unfitLocked(pc, now); reason != "" {
			stale, reasons = append(stale, pc), append(reasons, reason)
			continue
		}
		p.setIdleLocked(key, list)
		return pc
	}
	p.setIdleLocked(key, list)
	return nil
}

func (p *connPool) setIdleLocked(key connKey, list []*pooledConn) {
	if len(list) == 0 {
		delete(p.idle, key)
		return
	}
	p.idle[key] = list
}

// unfitLocked says why pc may not be reused, or "" if it may.
func (p *connPool) unfitLocked(pc *pooledConn, now time.Time) string {
	idle, age, _ := p.limits()
	switch {
	case pc.conn.failed.Load():
		return DiscardBroken
	case pc.gen != p.gens[pc.key.address]:
		return DiscardFlushed
	case now.Sub(pc.created) >= age:
		return DiscardMaxAge
	case !pc.idleAt.IsZero() && now.Sub(pc.idleAt) >= idle:
		return DiscardIdle
	}
	return ""
}

func (p *connPool) releaser(ctx context.Context, pc *pooledConn) func() {
	var once sync.Once
	return func() { once.Do(func() { p.put(ctx, pc) }) }
}

// put returns a checked-out connection, keeping it if it is fit to reuse.
func (p *connPool) put(ctx context.Context, pc *pooledConn) {
	reason := p.putLocked(ctx, pc)
	if reason != "" {
		p.discard(reason, pc)
	}
}

func (p *connPool) putLocked(ctx context.Context, pc *pooledConn) string {
	// A request that ended by cancellation or deadline may have left the
	// connection mid-stream, or stopped waiting on a server that has
	// stopped answering. Neither is worth handing to the next request.
	if ctx.Err() != nil && !pc.conn.failed.Load() {
		return DiscardAbandoned
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return DiscardClosed
	}
	p.initLocked()
	now := p.clock()
	if reason := p.unfitLocked(pc, now); reason != "" {
		return reason
	}
	_, _, maxIdle := p.limits()
	if len(p.idle[pc.key]) >= maxIdle {
		return DiscardFull
	}
	pc.idleAt = now
	p.idle[pc.key] = append(p.idle[pc.key], pc)
	p.scheduleReapLocked(now)
	return ""
}

// scheduleReapLocked arms the timer for the earliest moment an idle
// connection expires, so idle connections are closed even when no request
// comes along to notice. No timer runs while nothing is idle.
func (p *connPool) scheduleReapLocked(now time.Time) {
	idle, age, _ := p.limits()
	var next time.Time
	for _, list := range p.idle {
		for _, pc := range list {
			t := pc.idleAt.Add(idle)
			if a := pc.created.Add(age); a.Before(t) {
				t = a
			}
			if next.IsZero() || t.Before(next) {
				next = t
			}
		}
	}
	if next.IsZero() {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		return
	}
	d := next.Sub(now)
	if d < time.Second {
		d = time.Second
	}
	if p.timer == nil {
		p.timer = time.AfterFunc(d, p.reap)
		return
	}
	p.timer.Reset(d)
}

// reap closes idle connections that have expired or failed.
func (p *connPool) reap() {
	var stale []*pooledConn
	var reasons []string
	p.mu.Lock()
	if p.closed || p.idle == nil {
		p.mu.Unlock()
		return
	}
	now := p.clock()
	for key, list := range p.idle {
		keep := list[:0]
		for _, pc := range list {
			if reason := p.unfitLocked(pc, now); reason != "" {
				stale, reasons = append(stale, pc), append(reasons, reason)
				continue
			}
			keep = append(keep, pc)
		}
		p.setIdleLocked(key, keep)
	}
	p.timer = nil
	p.scheduleReapLocked(now)
	p.mu.Unlock()
	for i, pc := range stale {
		p.discard(reasons[i], pc)
	}
}

// noteAddress records the address Client is about to use. When it differs
// from the last one, the mirror has moved (or Discover chose another), and
// connections to the old address are retired: idle ones close now, checked
// out ones when they are released. Connections are keyed by address in any
// case, so this only stops the old ones lingering until they idle out.
func (p *connPool) noteAddress(address string) {
	var stale []*pooledConn
	p.mu.Lock()
	p.initLocked()
	if p.primary == address {
		p.mu.Unlock()
		return
	}
	old := p.primary
	p.primary = address
	if old != "" {
		p.gens[old]++
		for key, list := range p.idle {
			if key.address == old {
				stale = append(stale, list...)
				delete(p.idle, key)
			}
		}
	}
	p.mu.Unlock()
	for _, pc := range stale {
		p.discard(DiscardFlushed, pc)
	}
}

func (p *connPool) close() {
	var stale []*pooledConn
	p.mu.Lock()
	p.closed = true
	for _, list := range p.idle {
		stale = append(stale, list...)
	}
	p.idle = nil
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if p.cancel != nil {
		p.cancel()
	}
	p.mu.Unlock()
	for _, pc := range stale {
		p.discard(DiscardClosed, pc)
	}
}

func (p *connPool) stats() ConnStats {
	s := ConnStats{Dialed: p.dialed.Load(), Reused: p.reused.Load(), Redialed: p.redialed.Load(), Discarded: map[string]uint64{}}
	for _, r := range discardReasons {
		if v, ok := p.discards.Load(r); ok {
			s.Discarded[r] = v.(*atomic.Uint64).Load()
		}
	}
	p.mu.Lock()
	for _, list := range p.idle {
		s.Idle += len(list)
	}
	p.mu.Unlock()
	return s
}

// dialError marks a failure to connect, as opposed to one building the
// security configuration first. Only the former is recorded as a dial
// failure and sends Discover back to the collector.
type dialError struct{ err error }

func (e *dialError) Error() string { return e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

func isDialError(err error) bool {
	var de *dialError
	return errors.As(err, &de)
}
