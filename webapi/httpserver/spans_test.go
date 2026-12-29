package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// installSpanRecorder turns tracing on and installs a recording global
// provider that samples everything and redacts as tracing.Setup's does.
// on false installs the provider but leaves tracing off.
func installSpanRecorder(t *testing.T, on bool) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(tracing.NewRedactingProcessor(rec)))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	restore := tracing.SetEnabledForTest(on)
	t.Cleanup(func() {
		restore()
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return rec
}

// mirrorBatchFixture is batchFixture with cluster 700's history in an
// htcondordb mirror rather than in the schedd, and the server routing
// history reads to that mirror, authenticating with its own IDTOKEN as it
// does in production. The mirror's queue is synced and fresh, and holds
// none of these jobs. Its pool holds two connections, for a batch read's
// two reads at once (see warmMirrorPool); a test that traces must turn
// tracing on before calling this, as connections opened with it off
// carry no trace context.
func mirrorBatchFixture(t *testing.T) (*twoOwnerFixture, *fakemirror.Mirror) {
	t.Helper()
	f, m := mirrorFixture(t, fakemirror.Options{})
	m.CreateTable(t, "jobs")
	base := time.Now().Unix() - 10000
	for proc, wall := range []int64{60, 70} {
		m.Put(t, "history", fmt.Sprintf("700.%d", proc), fmt.Sprintf(
			"ClusterId = 700\nProcId = %d\nOwner = \"alice\"\nJobUniverse = 5\nRequestCpus = 1\nRequestMemory = 1024\n"+
				"Cmd = \"/home/alice/one\"\nJobStatus = 4\nExitCode = 0\nTotalSubmitProcs = 2\nNumJobStarts = 1\n"+
				"QDate = %d\nJobStartDate = %d\nCompletionDate = %d\nEnteredHistoryTime = %d\nRemoteWallClockTime = %d.0\nCommittedTime = %d",
			proc, base, base+10, base+10+wall, base+11+wall, wall, wall))
	}
	return f, m
}

// mirrorFixture is twoOwnerScheddServer with an empty htcondordb mirror,
// varied by opts, and the server routing reads to it, its pool holding two
// connections (see warmMirrorPool).
func mirrorFixture(t *testing.T, opts fakemirror.Options) (*twoOwnerFixture, *fakemirror.Mirror) {
	t.Helper()
	f := twoOwnerScheddServer(t)
	m := fakemirror.StartWith(t, f.keyFile, "test.domain", opts)
	loc := dbmirror.NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), config.NewEmpty(), dbmirror.Options{Address: m.Addr()})
	loc.SetTokenSource(f.s.mirrorTokenSource())
	f.s.dbMirror = loc
	warmMirrorPool(t, loc, 2)
	return f, m
}

// getTraced runs GET path behind the tracing middleware, which is there
// only when tracing is on, as the server wires it.
func getTraced(t *testing.T, f *twoOwnerFixture, path string, auth func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	auth(req)
	w := httptest.NewRecorder()
	f.s.withTracing(f.s.Handler).ServeHTTP(w, req)
	return w
}

type spanTree struct {
	spans []sdktrace.ReadOnlySpan
}

// children is the spans directly under parent, by name.
func (st spanTree) children(parent sdktrace.ReadOnlySpan) map[string][]sdktrace.ReadOnlySpan {
	out := map[string][]sdktrace.ReadOnlySpan{}
	for _, s := range st.spans {
		if s.Parent().SpanID() == parent.SpanContext().SpanID() && s.SpanContext().TraceID() == parent.SpanContext().TraceID() {
			out[s.Name()] = append(out[s.Name()], s)
		}
	}
	return out
}

// routed is children(parent) with the children of every
// "htcondordb.route" span under parent beside them: a mirror read's
// discovery, connection and calls are made under its routing decision's
// span (openMirror).
func (st spanTree) routed(parent sdktrace.ReadOnlySpan) map[string][]sdktrace.ReadOnlySpan {
	out := st.children(parent)
	for _, r := range out["htcondordb.route"] {
		for name, ss := range st.children(r) {
			out[name] = append(out[name], ss...)
		}
	}
	return out
}

// routeDecisions is the read, table and decision of each routing span
// directly under parent, as "read table decision reason".
func (st spanTree) routeDecisions(parent sdktrace.ReadOnlySpan) []string {
	var out []string
	for _, r := range st.children(parent)["htcondordb.route"] {
		out = append(out, strings.Join([]string{
			attrOf(r, dbmirror.AttrRouteRead).AsString(), attrOf(r, dbmirror.AttrRouteTable).AsString(),
			attrOf(r, dbmirror.AttrRouteDecision).AsString(), attrOf(r, dbmirror.AttrRouteReason).AsString(),
		}, " "))
	}
	slices.Sort(out)
	return out
}

// one is the single span named name directly under parent.
func (st spanTree) one(t *testing.T, parent sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	got := st.children(parent)[name]
	if len(got) != 1 {
		names := []string{}
		for n, ss := range st.children(parent) {
			names = append(names, fmt.Sprintf("%s x%d", n, len(ss)))
		}
		t.Fatalf("%d %q spans under %q, want 1; children: %v", len(got), name, parent.Name(), names)
	}
	return got[0]
}

func attrOf(s sdktrace.ReadOnlySpan, key string) attribute.Value {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value
		}
	}
	return attribute.Value{}
}

// assertMirrorConnection checks the steps of getting a mirror connection
// are traced under client: discovery and the token always, and the
// security config and the CEDAR dial only for a connection the pool did
// not have.
func assertMirrorConnection(t *testing.T, st spanTree, client sdktrace.ReadOnlySpan, discoverCached, reused bool) {
	t.Helper()
	if v := attrOf(client, "dbmirror.conn.reused"); v.Type() != attribute.BOOL || v.AsBool() != reused {
		t.Errorf("dbmirror.conn.reused = %v, want %v", v, reused)
	}
	if v := attrOf(st.one(t, client, "dbmirror.discover"), "dbmirror.discover.cached"); v.AsBool() != discoverCached {
		t.Errorf("dbmirror.discover.cached = %v, want %v", v.AsBool(), discoverCached)
	}
	if !attrOf(st.one(t, client, "dbmirror.mint_token"), "dbmirror.token").AsBool() {
		t.Error("dbmirror.mint_token: no token minted")
	}
	if reused {
		steps := st.children(client)
		if len(steps["dbmirror.security_config"]) != 0 || len(steps["cedar.command HTCONDORDB_SESSION"]) != 0 {
			t.Errorf("a reused connection was dialed: %v", steps)
		}
		return
	}
	st.one(t, client, "dbmirror.security_config")
	dial := st.one(t, client, "cedar.command HTCONDORDB_SESSION")
	if dial.SpanKind() != trace.SpanKindClient || attrOf(dial, "server.address").AsString() != "127.0.0.1" ||
		attrOf(dial, "server.port").AsInt64() == 0 || attrOf(dial, "cedar.auth.method").AsString() != "TOKEN" {
		t.Errorf("%s = kind %v, attributes %v", dial.Name(), dial.SpanKind(), dial.Attributes())
	}
	st.one(t, dial, "cedar.dial")
	st.one(t, dial, "cedar.handshake")
	if v := attrOf(dial, "cedar.session.resumed"); v.Type() != attribute.BOOL {
		t.Errorf("cedar.session.resumed missing: %v", dial.Attributes())
	}
}

// assertDBRPCCall checks a dbrpc client span and that htcondordb recorded
// its side of the call as that span's child.
func assertDBRPCCall(t *testing.T, call sdktrace.ReadOnlySpan, table string, rows int64, m *fakemirror.Mirror) {
	t.Helper()
	// Every mirror read the batch page makes is a wire-row read.
	const method, op = "QueryRawWireRefs", "QueryRawWireOpts"
	if call.SpanKind() != trace.SpanKindClient {
		t.Errorf("%s is %v, want a client span", call.Name(), call.SpanKind())
	}
	for key, want := range map[string]string{"rpc.system": "dbrpc", "rpc.method": method, "db.collection.name": table} {
		if got := attrOf(call, key).AsString(); got != want {
			t.Errorf("%s: %s = %q, want %q", call.Name(), key, got, want)
		}
	}
	if got := attrOf(call, "db.response.returned_rows").AsInt64(); got != rows {
		t.Errorf("%s: db.response.returned_rows = %d, want %d", call.Name(), got, rows)
	}
	if attrOf(call, "dbrpc.response.bytes").AsInt64() <= 0 || attrOf(call, "dbrpc.projection.count").AsInt64() <= 0 {
		t.Errorf("%s: attributes %v", call.Name(), call.Attributes())
	}
	sc := call.SpanContext()
	for _, req := range m.Traced() {
		if req.Trace.SpanID == [8]byte(sc.SpanID()) {
			if req.Trace.TraceID != [16]byte(sc.TraceID()) || req.Op != op {
				t.Errorf("%s: the server recorded %s in trace %x, want %s in %s", call.Name(), req.Op, req.Trace.TraceID, op, sc.TraceID())
			}
			return
		}
	}
	t.Errorf("%s: the server recorded no request whose parent is span %s; it saw %+v", call.Name(), sc.SpanID(), m.Traced())
}

// A batch read from the mirror breaks down into its steps: authenticating
// the caller, each mirror connection (discovery, the token), each dbrpc
// call -- whose server-side span is recorded under it -- decoding,
// summarizing and writing the answer. The mirror's queue is fresh, so it
// answers the queue reads as well as the history: the schedd is not
// queried. None of it names the batch's constraint or its owner.
//
//nolint:gocyclo // one trace, many facts about it
func TestBatchFromMirrorIsTraced(t *testing.T) {
	rec := installSpanRecorder(t, true)
	f, m := mirrorBatchFixture(t)
	alice := f.bearer(t, "alice")

	w := getTraced(t, f, "/api/v1/batches/700", alice)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/batches/700: %d %s", w.Code, w.Body.String())
	}
	var b BatchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b.ID != 700 || b.Finished.Jobs != 2 {
		t.Fatalf("batch = id %d, %d finished; the mirror did not answer", b.ID, b.Finished.Jobs)
	}

	st := spanTree{spans: rec.Ended()}
	var root sdktrace.ReadOnlySpan
	for _, s := range st.spans {
		if s.SpanKind() == trace.SpanKindServer {
			root = s
		}
	}
	if root == nil || root.Name() != "GET /api/v1/batches/" {
		t.Fatalf("no HTTP server span named for the route; spans: %d", len(st.spans))
	}

	if v := attrOf(st.one(t, root, "http.auth"), "http.auth.method").AsString(); v != "bearer" {
		t.Errorf("http.auth.method = %q, want bearer", v)
	}
	st.one(t, root, "identity.resolve_actor")
	st.one(t, root, "batch.respond")
	// Nothing was asked of the schedd's queue.
	if n := st.count("schedd.find_job", "") + st.count("schedd.query_live", ""); n != 0 {
		t.Errorf("%d schedd queue reads; the mirror's queue is fresh", n)
	}

	// byTable is the dbrpc spans named name under parent, by the table
	// each read.
	byTable := func(parent sdktrace.ReadOnlySpan, name string) map[string]sdktrace.ReadOnlySpan {
		t.Helper()
		out := map[string]sdktrace.ReadOnlySpan{}
		for _, s := range st.routed(parent)[name] {
			out[attrOf(s, "db.collection.name").AsString()] = s
		}
		if len(out) != 2 || out["jobs"] == nil || out["history"] == nil {
			t.Fatalf("%q spans under %q read %v, want jobs and history", name, parent.Name(), out)
		}
		return out
	}
	// assertConnections checks each of the two mirror connections a step
	// took came from the pool (see mirrorBatchFixture).
	assertConnections := func(parent sdktrace.ReadOnlySpan) {
		t.Helper()
		clients := st.routed(parent)["dbmirror.client"]
		if len(clients) != 2 {
			t.Fatalf("%d dbmirror.client spans under %q, want 2", len(clients), parent.Name())
		}
		for _, c := range clients {
			assertMirrorConnection(t, st, c, true, true)
		}
	}

	// Finding the job: the mirror's queue, which does not hold it, and
	// then its history, which does; from the request. Wire rows, as
	// mirrorJob reads every job it finds: its callers evaluate it.
	// Each read is a routing decision, on a span of its own, with the
	// mirror's work under it.
	if got, want := st.routeDecisions(root), []string{
		"batch.find_job history served served", "batch.find_job jobs served served",
	}; !slices.Equal(got, want) {
		t.Errorf("routing decisions under the request = %q, want %q", got, want)
	}
	for _, d := range st.routed(root)["dbmirror.discover"] {
		if !attrOf(d, "dbmirror.discover.cached").AsBool() {
			t.Error("the queue's freshness was not read from the cached discovery")
		}
	}
	assertConnections(root)
	find := byTable(root, "dbrpc.client QueryRawWireRefs")
	assertDBRPCCall(t, find["jobs"], "jobs", 0, m)
	assertDBRPCCall(t, find["history"], "history", 1, m)

	// Reading the batch: a cache miss, so computed. Its queue and its
	// history, both from the mirror, both as wire rows. The span for the
	// wire read is this repo's (dbmirror.StreamEvaluatedWire), not the
	// dbrpc client's: the client traces its unary calls and not its
	// streams, so without that span the reads a batch page is mostly
	// waiting on are the reads the trace does not show.
	compute := st.one(t, root, "batch.compute")
	if got, want := st.routeDecisions(compute), []string{
		"batch.history history served served", "query_live jobs served served",
	}; !slices.Equal(got, want) {
		t.Errorf("routing decisions under batch.compute = %q, want %q", got, want)
	}
	for _, d := range st.routed(compute)["dbmirror.discover"] {
		if !attrOf(d, "dbmirror.discover.cached").AsBool() {
			t.Error("a discovery under batch.compute was not answered from the cache")
		}
	}
	assertConnections(compute)
	read := byTable(compute, "dbrpc.client QueryRawWireRefs")
	assertDBRPCCall(t, read["jobs"], "jobs", 0, m)
	assertDBRPCCall(t, read["history"], "history", 2, m)
	if n := attrOf(st.one(t, compute, "batch.decode"), "batch.records").AsInt64(); n != 2 {
		t.Errorf("batch.decode: %d records, want 2", n)
	}
	st.one(t, compute, "batch.summarize")

	// Nothing a span carries names the constraint, the projection, or the
	// caller.
	for _, s := range st.spans {
		texts := []string{s.Name(), s.Status().Description}
		// Strings only: a port or a byte count may contain "700".
		for _, kv := range s.Attributes() {
			if kv.Value.Type() == attribute.STRING || kv.Value.Type() == attribute.STRINGSLICE {
				texts = append(texts, kv.Value.String())
			}
		}
		for _, ev := range s.Events() {
			texts = append(texts, ev.Name)
			for _, kv := range ev.Attributes {
				texts = append(texts, kv.Value.String())
			}
		}
		for _, text := range texts {
			for _, leak := range []string{"ClusterId", "700", "alice", "Owner", "EnteredHistoryTime", "RemoteWallClockTime", "condor@"} {
				if strings.Contains(text, leak) {
					t.Errorf("span %q carries %q: %q", s.Name(), leak, text)
				}
			}
		}
	}
}

// Off, the same request records nothing, even with a provider installed.
func TestBatchUntracedWhenTracingOff(t *testing.T) {
	f, m := mirrorBatchFixture(t)
	alice := f.bearer(t, "alice")
	rec := installSpanRecorder(t, false)

	w := getTraced(t, f, "/api/v1/batches/700", alice)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/batches/700: %d %s", w.Code, w.Body.String())
	}
	if n := len(rec.Started()); n != 0 {
		t.Errorf("tracing off: %d spans started, want 0", n)
	}
	if n := len(m.Traced()); n != 0 {
		t.Errorf("tracing off: the mirror saw %d traced requests, want 0", n)
	}
}

// The untraced path of a mirror read allocates nothing for tracing.
func TestTracedReadOffAllocatesNothingOfItsOwn(t *testing.T) {
	restore := tracing.SetEnabledForTest(false)
	defer restore()
	ctx := context.Background()
	yield := func(string) bool { return true }
	read := func(_ context.Context, y func(string) bool) error { y("row"); return nil }
	if n := testing.AllocsPerRun(100, func() {
		_ = tracedRead(ctx, "QueryRawProject", "history", nil, yield, read)
	}); n != 0 {
		t.Errorf("tracedRead with tracing off: %v allocations per call, want 0", n)
	}
}
