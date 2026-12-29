package dbmirror

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// sessionSpan is the span golang-htcondor's hook makes for the DBSession
// command a mirror connection opens with.
const sessionSpan = "cedar.command HTCONDORDB_SESSION"

// globalSpans turns tracing on and installs a recording global provider
// for the test, as tracing.Setup would, sampling everything.
func globalSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	restore := tracing.SetEnabledForTest(true)
	t.Cleanup(func() {
		restore()
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return rec
}

// tokenMirror is a fake htcondordb that accepts tokens signed with a key
// of its own, and a Locator pinned to it whose token source presents the
// same token every time.
func tokenMirror(t *testing.T) (*fakemirror.Mirror, *Locator) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "POOL")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		t.Fatal(err)
	}
	m := fakemirror.Start(t, keyFile, "test.domain")
	now := time.Now().Unix()
	tok, err := security.GenerateJWT(filepath.Dir(keyFile), filepath.Base(keyFile), "condor@test.domain", "test.domain", now, now+600, []string{"READ"})
	if err != nil {
		t.Fatal(err)
	}
	// Discovery asks the collector first; nothing listens on port 1, so it
	// falls back to asking the database at the pinned address.
	l := NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), testConfig(t, ""), Options{
		Address:     m.Addr(),
		TokenSource: func(context.Context) (string, error) { return tok, nil },
	})
	return m, l
}

func spanAttr(s sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

// childrenOf is the spans whose parent is parent, by name.
func childrenOf(spans []sdktrace.ReadOnlySpan, parent trace.SpanID) map[string][]sdktrace.ReadOnlySpan {
	out := map[string][]sdktrace.ReadOnlySpan{}
	for _, s := range spans {
		if s.Parent().SpanID() == parent {
			out[s.Name()] = append(out[s.Name()], s)
		}
	}
	return out
}

// Getting a mirror connection is traced step by step under
// dbmirror.client: discovery (cached or not), minting the token, and, for a
// connection that is dialed, the security config and the CEDAR dial, which
// says where it went and whether the security session was resumed or set up
// by a full handshake. A connection reused from the pool is dialed by
// nobody.
//
//nolint:gocyclo // one trace, many facts about it
func TestClientIsTracedStepByStep(t *testing.T) {
	m, l := tokenMirror(t)
	rec := globalSpans(t)

	ctx, root := otel.Tracer("test").Start(context.Background(), "GET /api/v1/batches/{id}")
	// The first two are held at once, so the pool has nothing to hand the
	// second and both are dialed; the third reuses one of them.
	var closers []func()
	for i := range 2 {
		dbc, closer, _, err := l.Client(ctx)
		if err != nil {
			t.Fatalf("Client: %v", err)
		}
		// Only the first connection is used. The fake mirror runs in this
		// process, and cedar stores a server's sessions in the
		// process-global cache that this client also stores its own entry
		// for the same session in; resuming, the server then reads the
		// client's entry, which names no user, and refuses the session as
		// unauthenticated. Two processes (this daemon and htcondordb) have
		// separate caches and resume fine -- checked with the client given
		// its own cache, where the resumed connection's dbrpc calls work.
		// What is under test here is how the connection was set up.
		if i == 0 {
			if _, err := dbc.Tables(ctx); err != nil {
				t.Fatalf("Tables: %v", err)
			}
		}
		closers = append(closers, closer)
	}
	for _, closer := range closers {
		closer()
	}
	_, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	closer()
	root.End()

	spans := rec.Ended()
	clients := childrenOf(spans, root.SpanContext().SpanID())["dbmirror.client"]
	if len(clients) != 3 {
		t.Fatalf("%d dbmirror.client spans under the request, want 3", len(clients))
	}
	reusedSteps := childrenOf(spans, clients[2].SpanContext().SpanID())
	if v, ok := spanAttr(clients[2], "dbmirror.conn.reused"); !ok || !v.AsBool() {
		t.Errorf("third connection: dbmirror.conn.reused = %v (present %v), want true", v.AsBool(), ok)
	}
	if len(reusedSteps["dbmirror.discover"]) != 1 || len(reusedSteps["dbmirror.mint_token"]) != 1 ||
		len(reusedSteps["dbmirror.security_config"]) != 0 || len(reusedSteps[sessionSpan]) != 0 {
		t.Errorf("reused connection: steps %v, want discover and mint_token only", reusedSteps)
	}
	_, portText, _ := strings.Cut(strings.Trim(m.Addr(), "<>"), ":")
	wantPort, _ := strconv.Atoi(portText)
	for i, c := range clients[:2] {
		if v, ok := spanAttr(c, "dbmirror.conn.reused"); !ok || v.AsBool() {
			t.Errorf("connection %d: dbmirror.conn.reused = %v (present %v), want false: it was dialed", i, v.AsBool(), ok)
		}
		steps := childrenOf(spans, c.SpanContext().SpanID())
		for _, name := range []string{"dbmirror.discover", "dbmirror.mint_token", "dbmirror.security_config", sessionSpan} {
			if len(steps[name]) != 1 {
				t.Fatalf("connection %d: %d %s spans under dbmirror.client, want 1 (have %v)", i, len(steps[name]), name, steps)
			}
		}
		if v, _ := spanAttr(steps["dbmirror.discover"][0], "dbmirror.discover.cached"); v.AsBool() != (i == 1) {
			t.Errorf("connection %d: dbmirror.discover.cached = %v, want %v", i, v.AsBool(), i == 1)
		}
		if v, _ := spanAttr(steps["dbmirror.mint_token"][0], "dbmirror.token"); !v.AsBool() {
			t.Errorf("connection %d: dbmirror.token is not true", i)
		}
		dial := steps[sessionSpan][0]
		if dial.SpanKind() != trace.SpanKindClient {
			t.Errorf("%s is %v, want a client span", sessionSpan, dial.SpanKind())
		}
		// The pooled connection's span ends with the handshake, not
		// when the pool closes the connection, and the connection and
		// the handshake are its children.
		if dial.EndTime().After(clients[i].EndTime()) {
			t.Errorf("connection %d: %s outlives dbmirror.client", i, sessionSpan)
		}
		phases := childrenOf(spans, dial.SpanContext().SpanID())
		if len(phases["cedar.dial"]) != 1 || len(phases["cedar.handshake"]) != 1 {
			t.Errorf("connection %d: children of %s are %v, want cedar.dial and cedar.handshake", i, sessionSpan, phases)
		}
		if v, _ := spanAttr(dial, "cedar.outcome"); v.AsString() != "ok" {
			t.Errorf("connection %d: cedar.outcome = %q, want ok", i, v.AsString())
		}
		if v, _ := spanAttr(dial, "server.address"); v.AsString() != "127.0.0.1" {
			t.Errorf("server.address = %q", v.AsString())
		}
		if v, _ := spanAttr(dial, "server.port"); v.AsInt64() != int64(wantPort) {
			t.Errorf("server.port = %d, want %d", v.AsInt64(), wantPort)
		}
		if v, _ := spanAttr(dial, "cedar.auth.method"); v.AsString() != string(security.AuthToken) {
			t.Errorf("connection %d: cedar.auth.method = %q, want %s", i, v.AsString(), security.AuthToken)
		}
		// The same token both times, so the second dial resumes the
		// session the first one negotiated.
		if v, ok := spanAttr(dial, "cedar.session.resumed"); !ok || v.AsBool() != (i == 1) {
			t.Errorf("connection %d: cedar.session.resumed = %v (present %v), want %v", i, v.AsBool(), ok, i == 1)
		}
	}
}

// Off, getting a connection records nothing, even with a provider
// installed.
func TestClientUntracedWhenTracingOff(t *testing.T) {
	_, l := tokenMirror(t)
	rec := globalSpans(t)
	restore := tracing.SetEnabledForTest(false)
	defer restore()

	dbc, closer, _, err := l.Client(context.Background())
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	if _, err := dbc.Tables(context.Background()); err != nil {
		t.Fatal(err)
	}
	closer()
	if n := len(rec.Ended()) + len(rec.Started()); n != 0 {
		t.Errorf("tracing off: %d spans recorded, want 0", n)
	}
}
