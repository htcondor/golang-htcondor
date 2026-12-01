// Package fakemirror is an htcondordb for tests: a CEDAR daemon that
// answers the status command with a current, caught-up ad and serves
// dbrpc on the session command, over a catalog in a temporary directory.
// It records the trace context each dbrpc request arrived with, the way
// htcondordb's TraceRequest hook does.
package fakemirror

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
)

// The htcondordb command numbers, and the MyType its ad carries. Repeated
// from dbmirror (SessionCommand, StatusCommand, AdType) rather than
// imported, so dbmirror's own tests can use this package; a drift fails
// every test that dials.
const (
	sessionCommand = 74000
	statusCommand  = 74005
	adType         = "HTCondorDB"
)

// Mirror is a running fake htcondordb.
type Mirror struct {
	addr string
	rpc  *dbrpc.Server
	opts Options

	mu     sync.Mutex
	traced []dbrpc.TracedRequest

	// queueStale makes the status ad say the job queue last synced long
	// ago; see SetJobQueueStale.
	queueStale atomic.Bool
	// historyStale makes the status ad say history last synced long ago.
	historyStale atomic.Bool
	// onTraced, when set, is called with each traced request's opcode
	// before the request is served; see OnTracedRequest.
	onTraced atomic.Pointer[func(op string)]
}

// Options vary the fake from the htcondordb Start runs.
type Options struct {
	// HideFeatures are dbrpc features left out of the advertisement, as a
	// mirror built before them would: dbrpc.FeatRawWireRefs makes a mirror
	// whose callers fall back to the text projection.
	HideFeatures []dbrpc.Feature
	// QueueStale starts the mirror with its job queue stale, as
	// SetJobQueueStale(true) does, before any client has discovered it.
	QueueStale bool
	// HistoryStale starts the mirror with its history an hour behind,
	// outside every history tolerance.
	HistoryStale bool
	// EpochStale has it advertise its epoch history an hour behind,
	// outside the epoch tolerance.
	EpochStale bool
	// WrapConn, when set, wraps the server side of every dbrpc session:
	// a test can watch or hold the requests it reads.
	WrapConn func(dbrpc.MsgConn) dbrpc.MsgConn
}

// Start runs a fake htcondordb for the life of the test. It authenticates
// TOKEN only, verified with the pool signing key keyFile (whose basename
// is the key id) for issuer trustDomain, and advertises the dbrpc
// features of this build, as htcondordb does.
func Start(t testing.TB, keyFile, trustDomain string) *Mirror {
	t.Helper()
	return StartWith(t, keyFile, trustDomain, Options{})
}

// StartWith is Start, varied by opts.
func StartWith(t testing.TB, keyFile, trustDomain string, opts Options) *Mirror {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatalf("opening the catalog: %v", err)
	}
	m := &Mirror{rpc: dbrpc.NewServerCatalog(cat), opts: opts}
	m.queueStale.Store(opts.QueueStale)
	m.historyStale.Store(opts.HistoryStale)
	t.Cleanup(func() { m.rpc.Close(); _ = cat.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	sec := &security.SecurityConfig{
		AuthMethods: []security.AuthMethod{security.AuthToken},
		// OPTIONAL on this side only, as tokenDaemonSecurity's fakes do: the
		// API server still requires it, so every connection authenticates;
		// but cedar's server restores a resumed session without its
		// authenticated flag, and at REQUIRED it refuses the command -- so a
		// second connection, which resumes the first one's session, was
		// closed before its first request was answered.
		Authentication:          security.SecurityOptional,
		CryptoMethods:           []security.CryptoMethod{security.CryptoAES},
		Encryption:              security.SecurityOptional,
		Integrity:               security.SecurityOptional,
		TrustDomain:             trustDomain,
		TokenPoolSigningKeyFile: keyFile,
		SessionCache:            security.NewSessionCache(),
		SessionAttrs:            advertised(opts.HideFeatures),
	}
	srv := cedarserver.New(sec)
	srv.Handle(sessionCommand, m.session, "READ")
	srv.Handle(statusCommand, m.status, "READ")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })
	m.addr = fmt.Sprintf("<%s>", ln.Addr().String())
	return m
}

// Addr is the daemon's sinful string.
func (m *Mirror) Addr() string { return m.addr }

// Traced is every request that arrived with a trace context, in order.
func (m *Mirror) Traced() []dbrpc.TracedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]dbrpc.TracedRequest(nil), m.traced...)
}

// Put stores ad (old ClassAd syntax) under key in table, creating the
// table if it is not there.
func (m *Mirror) Put(t testing.TB, table, key, ad string) {
	t.Helper()
	ctx := context.Background()
	c := m.direct(t)
	defer func() { _ = c.Close() }()
	// Already there is fine; anything else shows up as the begin below
	// failing.
	_ = c.CreateTable(ctx, table)
	tx, err := c.BeginTable(ctx, table)
	if err != nil {
		t.Fatalf("beginning a transaction on %s: %v", table, err)
	}
	if err := tx.NewClassAd(ctx, key, ad); err != nil {
		t.Fatalf("storing %s in %s: %v", key, table, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("committing %s to %s: %v", key, table, err)
	}
}

// Append appends ad (old ClassAd syntax) to the archive table, as the
// mirror's history is kept, creating it -- zoned on EnteredHistoryTime and
// CompletionDate -- if it is not there.
func (m *Mirror) Append(t testing.TB, table, ad string) {
	t.Helper()
	ctx := context.Background()
	c := m.direct(t)
	defer func() { _ = c.Close() }()
	// Already there is fine; anything else shows up as the append failing.
	_ = c.CreateArchiveTable(ctx, table, db.ArchiveConfig{ZoneAttrs: []string{"EnteredHistoryTime", "CompletionDate"}})
	if err := c.ArchiveAppend(ctx, table, ad); err != nil {
		t.Fatalf("appending to %s: %v", table, err)
	}
}

// CreateTable creates table, empty, if it is not there: a mirror whose
// queue has been synced but holds none of the jobs a test reads.
func (m *Mirror) CreateTable(t testing.TB, table string) {
	t.Helper()
	c := m.direct(t)
	defer func() { _ = c.Close() }()
	_ = c.CreateTable(context.Background(), table)
}

// SetJobQueueStale makes the status ad report the job queue as last
// synced an hour ago, which no reader accepts as fresh, or puts it back
// to caught up as of now. A client that caches discovery sees the change
// only when it next asks.
func (m *Mirror) SetJobQueueStale(stale bool) { m.queueStale.Store(stale) }

// OnTracedRequest has f called with the opcode of every request that
// arrives with a trace context, on the connection's goroutine and before
// the request is served, so f can hold a request back: a test that needs
// two reads in flight at once has each wait for the other. nil removes
// it.
func (m *Mirror) OnTracedRequest(f func(op string)) {
	if f == nil {
		m.onTraced.Store(nil)
		return
	}
	m.onTraced.Store(&f)
}

// direct is a client of the same server over an in-process pipe, with no
// CEDAR and no tracing, for seeding.
func (m *Mirror) direct(t testing.TB) *dbrpc.Client {
	t.Helper()
	cc, sc := net.Pipe()
	go func() { _ = m.rpc.ServeConn(dbrpc.NewStreamConn(sc)) }()
	return dbrpc.NewClient(dbrpc.NewStreamConn(cc))
}

// advertised is this build's dbrpc session attributes without hide.
func advertised(hide []dbrpc.Feature) map[string]string {
	attrs := dbrpc.ServerSessionAttrs()
	if len(hide) == 0 {
		return attrs
	}
	var kept []string
	for _, f := range strings.Split(attrs[dbrpc.SessionAttrFeatures], ",") {
		if !slices.Contains(hide, dbrpc.Feature(f)) {
			kept = append(kept, f)
		}
	}
	attrs[dbrpc.SessionAttrFeatures] = strings.Join(kept, ",")
	return attrs
}

func (m *Mirror) session(ctx context.Context, c *cedarserver.Conn) error {
	conn := dbrpc.NewCedarConn(ctx, c.Stream)
	if m.opts.WrapConn != nil {
		conn = m.opts.WrapConn(conn)
	}
	return m.rpc.ServeConnOpts(conn, dbrpc.ServeOptions{
		TraceRequest: func(_ context.Context, req dbrpc.TracedRequest) func(dbrpc.TraceResult) {
			m.mu.Lock()
			m.traced = append(m.traced, req)
			m.mu.Unlock()
			if f := m.onTraced.Load(); f != nil {
				(*f)(req.Op)
			}
			return nil
		},
	})
}

// status answers the status command with an ad saying every source is
// caught up as of now, the job queue excepted when SetJobQueueStale says
// otherwise.
func (m *Mirror) status(ctx context.Context, c *cedarserver.Conn) error {
	if _, err := message.NewMessageFromStream(c.Stream).GetClassAd(ctx); err != nil {
		return err
	}
	now := time.Now().Unix()
	ad := classad.New()
	ad.InsertAttrString("MyType", adType)
	ad.InsertAttrString("Name", "fakemirror@test")
	ad.InsertAttrString("MyAddress", m.addr)
	ad.InsertAttrBool("Ok", true)
	ad.InsertAttrBool("Syncing", true)
	histSync, histBehind := now, int64(0)
	if m.historyStale.Load() {
		histSync, histBehind = now-3600, 3600
	}
	ad.InsertAttrBool("HistoryCaughtUp", true)
	ad.InsertAttr("HistoryLastSyncTime", histSync)
	ad.InsertAttr("HistorySecondsSinceSync", histBehind)
	// It tails JOB_EPOCH_HISTORY too, caught up, as htcondordb advertises
	// a source it follows.
	epochSync, epochBehind := now, int64(0)
	if m.opts.EpochStale {
		epochSync, epochBehind = now-3600, 3600
	}
	ad.InsertAttrBool("EpochCaughtUp", true)
	ad.InsertAttr("EpochLastSyncTime", epochSync)
	ad.InsertAttr("EpochSecondsSinceSync", epochBehind)
	queueSync, queueBehind := now, int64(0)
	if m.queueStale.Load() {
		queueSync, queueBehind = now-3600, 3600
	}
	ad.InsertAttrBool("JobQueueCaughtUp", true)
	ad.InsertAttr("JobQueueLastSyncTime", queueSync)
	ad.InsertAttr("JobQueueSecondsSinceSync", queueBehind)
	out := message.NewMessageForStream(c.Stream)
	if err := out.PutClassAd(ctx, ad); err != nil {
		return err
	}
	return out.FinishMessage(ctx)
}
