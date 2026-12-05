package multiap

import (
	"context"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/htcondor/golang-htcondor/jobid"
	"github.com/htcondor/golang-htcondor/webapi/multiap/multiaptest"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// hubServerSpans is a TraceRequest hook that records each traced request as a server span
// named dbrpc.<Op> under the caller's span, as htcondordb's does, so a test sees the trace
// an API request leaves on both sides of the hub call.
func hubServerSpans(tp trace.TracerProvider) func(context.Context, dbrpc.TracedRequest) func(dbrpc.TraceResult) {
	tracer := tp.Tracer("hub")
	return func(ctx context.Context, req dbrpc.TracedRequest) func(dbrpc.TraceResult) {
		parent := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: req.Trace.TraceID, SpanID: req.Trace.SpanID,
			TraceFlags: trace.TraceFlags(req.Trace.Flags), Remote: true,
		})
		_, span := tracer.Start(trace.ContextWithRemoteSpanContext(ctx, parent), "dbrpc."+req.Op,
			trace.WithSpanKind(trace.SpanKindServer))
		return func(dbrpc.TraceResult) { span.End() }
	}
}

// TestHistoryHubCallsAreTraced: a history page read under a sampled request span leaves a
// client span per hub call -- the TopK that picks the page, the read of its boundary ties and
// the read that fetches its whole ads -- each the parent of the hub's server span for that
// call, in one trace.
func TestHistoryHubCallsAreTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	restore := tracing.SetEnabledForTest(true)
	t.Cleanup(func() { restore(); otel.SetTracerProvider(prev) })

	hub := hubDB(t)
	hub.PutSource("ap1.example.org", StateFresh, 1)
	for c := 1; c <= 12; c++ {
		hub.PutHistory("ap1.example.org", "alice@d", c, 0, int64(1000+c))
	}
	h := NewHub(hub.DialTraced(tracing.DBRPCTraceContext, hubServerSpans(tp)), time.Hour)
	if err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := &Service{Registry: newFakeRegistry("ap1.example.org"), Hub: h, Codec: jobid.Default(), Stale: StaleInclude, UIDDomain: "d"}

	ctx, root := tp.Tracer("test").Start(context.Background(), "GET /api/v1/jobs/archive")
	rows, _, err := s.ListHistory(ctx, ListRequest{User: "alice@d", Limit: 5})
	root.End()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("%d rows, want 5", len(rows))
	}

	// The server ends its span once its last frame is written, which can be after the
	// client's call returns.
	var ended []sdktrace.ReadOnlySpan
	deadline := time.Now().Add(5 * time.Second)
	for {
		ended = rec.Ended()
		servers := 0
		for _, sp := range ended {
			if sp.SpanKind() == trace.SpanKindServer {
				servers++
			}
		}
		if servers >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	byID := map[trace.SpanID]sdktrace.ReadOnlySpan{}
	for _, sp := range ended {
		byID[sp.SpanContext().SpanID()] = sp
		if sp.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("span %s is in trace %s, not the request's", sp.Name(), sp.SpanContext().TraceID())
		}
	}
	attrs := func(sp sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
		m := map[attribute.Key]attribute.Value{}
		for _, kv := range sp.Attributes() {
			m[kv.Key] = kv.Value
		}
		return m
	}
	// Each client span's read, and the server span it must parent: the page is chosen by TopK,
	// the rows tied with its last are read in full, and then the page's whole ads.
	want := map[string]string{"history.page": "dbrpc.TopK", "history.ties": "dbrpc.QueryRawProj", "history.whole_ads": "dbrpc.QueryRawProj"}
	seen := map[string]bool{}
	for _, sp := range ended {
		if sp.SpanKind() != trace.SpanKindServer {
			continue
		}
		client := byID[sp.Parent().SpanID()]
		if client == nil || client.SpanKind() != trace.SpanKindClient {
			t.Errorf("server span %s has no client span parent", sp.Name())
			continue
		}
		if client.Parent().SpanID() != root.SpanContext().SpanID() {
			t.Errorf("client span %s is not a child of the request span", client.Name())
		}
		a := attrs(client)
		read := a["multiap.read"].AsString()
		if want[read] != sp.Name() {
			t.Errorf("client span %s (read %q) parents %s, want %s", client.Name(), read, sp.Name(), want[read])
		}
		seen[read] = true
		if a["db.collection.name"].AsString() != TableHistory || a["rpc.system"].AsString() != "dbrpc" {
			t.Errorf("client span %s attributes %v", client.Name(), a)
		}
		if read == "history.page" {
			if client.Name() != "dbrpc.client TopK" || a["dbrpc.query.order_attr"].AsString() != attrEnteredHistory ||
				a["dbrpc.query.limit"].AsInt64() != 6 || a["db.response.returned_rows"].AsInt64() != 6 {
				t.Errorf("TopK client span %s attributes %v", client.Name(), a)
			}
		}
		if a["dbrpc.response.bytes"].AsInt64() == 0 {
			t.Errorf("client span %s counts no response bytes", client.Name())
		}
	}
	for read := range want {
		if !seen[read] {
			t.Errorf("no traced hub call for %s", read)
		}
	}
}

// Off, a hub call starts no span and allocates nothing for one.
func TestHubSpanOffAllocatesNothing(t *testing.T) {
	restore := tracing.SetEnabledForTest(false)
	t.Cleanup(restore)
	ctx := context.Background()
	yield := func(string) bool { return true }
	allocs := testing.AllocsPerRun(100, func() {
		c, h := startHubSpan(ctx, "QueryRawProject", "history.page", TableHistory, nil)
		y := h.count(yield)
		_ = y("row")
		h.setRows(1)
		h.end(nil)
		_ = c
	})
	if allocs != 0 {
		t.Errorf("an untraced hub span costs %v allocations", allocs)
	}
}

// BenchmarkHubTopK is one TopK against an in-process hub, with tracing off and with a
// sampled request span, so the client span's cost can be read beside the call's.
func BenchmarkHubTopK(b *testing.B) {
	hub := multiaptest.NewHub(b)
	for c := 1; c <= 2000; c++ {
		hub.PutHistory("ap1.example.org", "alice@d", c, 0, int64(1000+c))
	}
	dbc, closer, err := hub.DialTraced(tracing.DBRPCTraceContext, nil)(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(closer)
	proj := []string{attrEnteredHistory, "ClusterId", "ProcId", AttrScheddName}
	run := func(b *testing.B, ctx context.Context) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := hubTopK(ctx, dbc, "history.page", TableHistory, `User == "alice@d"`, proj, attrEnteredHistory, true, 51); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("off", func(b *testing.B) {
		restore := tracing.SetEnabledForTest(false)
		defer restore()
		run(b, context.Background())
	})
	b.Run("sampled", func(b *testing.B) {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
		defer func() { _ = tp.Shutdown(context.Background()) }()
		prev := otel.GetTracerProvider()
		otel.SetTracerProvider(tp)
		restore := tracing.SetEnabledForTest(true)
		defer func() { restore(); otel.SetTracerProvider(prev) }()
		ctx, root := tp.Tracer("bench").Start(context.Background(), "request")
		defer root.End()
		run(b, ctx)
	})
}
