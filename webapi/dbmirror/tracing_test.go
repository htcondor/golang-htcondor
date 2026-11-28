package dbmirror

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// tracedPair is an in-process dbrpc server whose TraceRequest hook records
// what each request arrived with, and a client built with clientOptions
// and the server's own advertisement.
func tracedPair(t *testing.T) (*dbrpc.Client, func() []dbrpc.TracedRequest) {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := dbrpc.NewServerCatalog(cat)
	t.Cleanup(func() { srv.Close(); _ = cat.Close() })

	var mu sync.Mutex
	var got []dbrpc.TracedRequest
	c, s := net.Pipe()
	go func() {
		_ = srv.ServeConnOpts(dbrpc.NewStreamConn(s), dbrpc.ServeOptions{
			TraceRequest: func(_ context.Context, req dbrpc.TracedRequest) func(dbrpc.TraceResult) {
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
				return nil
			},
		})
	}()
	cl := dbrpc.NewClient(dbrpc.NewStreamConn(c), clientOptions(dbrpc.ServerSessionAttrs())...)
	t.Cleanup(func() { _ = cl.Close() })
	return cl, func() []dbrpc.TracedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]dbrpc.TracedRequest(nil), got...)
	}
}

func TestDBRPCCarriesSampledTraceContext(t *testing.T) {
	restore := tracing.SetEnabledForTest(true)
	defer restore()
	cl, received := tracedPair(t)

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	ctx, span := tp.Tracer("test").Start(context.Background(), "GET /api/v1/jobs")
	defer span.End()

	if err := cl.CreateTableInMemory(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	got := received()
	if len(got) != 1 {
		t.Fatalf("server saw %d traced requests, want 1", len(got))
	}
	sc := span.SpanContext()
	if got[0].Trace.TraceID != [16]byte(sc.TraceID()) || got[0].Trace.SpanID != [8]byte(sc.SpanID()) || !got[0].Trace.Sampled() {
		t.Errorf("server received %+v, want trace %s span %s sampled", got[0].Trace, sc.TraceID(), sc.SpanID())
	}

	// Unsampled and span-less requests carry nothing.
	unsampled := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: sc.TraceID(), SpanID: sc.SpanID(),
	}))
	if _, err := cl.Tables(unsampled); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Tables(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(received()); n != 1 {
		t.Errorf("server saw %d traced requests after unsampled calls, want still 1", n)
	}
}

func TestClientOptionsOmitTraceWhenTracingOff(t *testing.T) {
	restore := tracing.SetEnabledForTest(false)
	if n := len(clientOptions(nil)); n != 1 {
		t.Errorf("tracing off: %d client options, want 1 (peer attributes only)", n)
	}
	restore()

	restore = tracing.SetEnabledForTest(true)
	defer restore()
	if n := len(clientOptions(nil)); n != 2 {
		t.Errorf("tracing on: %d client options, want 2", n)
	}

	// Off end to end: a sampled request reaches the server without one.
	restoreOff := tracing.SetEnabledForTest(false)
	defer restoreOff()
	cl, received := tracedPair(t)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	ctx, span := tp.Tracer("test").Start(context.Background(), "x")
	defer span.End()
	if err := cl.CreateTableInMemory(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	if n := len(received()); n != 0 {
		t.Errorf("tracing off: server saw %d traced requests, want 0", n)
	}
}
