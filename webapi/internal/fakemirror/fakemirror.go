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
}

// Options vary the fake from the htcondordb Start runs.
type Options struct {
	// HideFeatures are dbrpc features left out of the advertisement, as a
	// mirror built before them would: dbrpc.FeatRawWireRefs makes a mirror
	// whose callers fall back to the text projection.
	HideFeatures []dbrpc.Feature
	// QueueStale makes the status ad say the job queue is not caught up,
	// so the mirror's copy of the queue may not answer for it.
	QueueStale bool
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
	var conn dbrpc.MsgConn = dbrpc.NewCedarConn(ctx, c.Stream)
	if m.opts.WrapConn != nil {
		conn = m.opts.WrapConn(conn)
	}
	return m.rpc.ServeConnOpts(conn, dbrpc.ServeOptions{
		TraceRequest: func(_ context.Context, req dbrpc.TracedRequest) func(dbrpc.TraceResult) {
			m.mu.Lock()
			m.traced = append(m.traced, req)
			m.mu.Unlock()
			return nil
		},
	})
}

// status answers the status command with an ad saying every source is
// caught up as of now.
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
	ad.InsertAttrBool("HistoryCaughtUp", true)
	ad.InsertAttr("HistoryLastSyncTime", now)
	ad.InsertAttr("HistorySecondsSinceSync", int64(0))
	ad.InsertAttrBool("JobQueueCaughtUp", !m.opts.QueueStale)
	ad.InsertAttr("JobQueueLastSyncTime", now)
	ad.InsertAttr("JobQueueSecondsSinceSync", int64(0))
	out := message.NewMessageForStream(c.Stream)
	if err := out.PutClassAd(ctx, ad); err != nil {
		return err
	}
	return out.FinishMessage(ctx)
}
