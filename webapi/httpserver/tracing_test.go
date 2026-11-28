package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type ctxKey struct{}

// tracedMux is a mux behind tracingMiddleware, with a handler in between
// that replaces the request as the server's own middleware does, so the
// route has to come from the lookup and not from the request otelhttp
// passed down.
func tracedMux(t *testing.T, sawSpan *trace.SpanContext) (http.Handler, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(tracing.NewRedactingProcessor(rec)),
	)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) {
		if sawSpan != nil {
			*sawSpan = trace.SpanContextFromContext(r.Context())
		}
		w.WriteHeader(http.StatusOK)
	}
	mux.HandleFunc("/api/v1/jobs/", ok)
	mux.HandleFunc("/idp/authorize", ok)
	mux.HandleFunc("/healthz", ok)
	mux.HandleFunc("/readyz", ok)
	between := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, 1)))
	})
	return tracingMiddleware(between, mux, tp), rec
}

func TestTracingSpanNamedByRouteWithoutQuery(t *testing.T) {
	var saw trace.SpanContext
	h, rec := tracedMux(t, &saw)

	for _, tc := range []struct{ target, wantName string }{
		{"/api/v1/jobs/123.0?code=secret-code&access_token=secret-tok", "GET /api/v1/jobs/"},
		{"/idp/authorize?code=secret-code&state=secret-state", "GET /idp/authorize"},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example"+tc.target, nil)
		req.Header.Set("Authorization", "Bearer secret-bearer")
		req.Header.Set("Cookie", "session=secret-cookie")
		h.ServeHTTP(httptest.NewRecorder(), req)

		spans := rec.Ended()
		span := spans[len(spans)-1]
		if span.Name() != tc.wantName {
			t.Errorf("%s: span name %q, want %q", tc.target, span.Name(), tc.wantName)
		}
		if span.SpanKind() != trace.SpanKindServer {
			t.Errorf("%s: span kind %v, want server", tc.target, span.SpanKind())
		}
		var route string
		for _, kv := range span.Attributes() {
			v := kv.Value.String()
			if strings.Contains(v, "secret") || strings.Contains(v, "?") || strings.Contains(v, "123.0") {
				t.Errorf("%s: attribute %s=%q carries the request's values", tc.target, kv.Key, v)
			}
			if kv.Key == "http.route" {
				route = v
			}
		}
		if want := strings.TrimPrefix(tc.wantName, "GET "); route != want {
			t.Errorf("%s: http.route = %q, want %q", tc.target, route, want)
		}
		if saw.SpanID() != span.SpanContext().SpanID() {
			t.Errorf("%s: the handler's context does not carry the server span", tc.target)
		}
	}
}

func TestTracingIgnoresIncomingTraceparentAsParent(t *testing.T) {
	h, rec := tracedMux(t, nil)
	const (
		incomingTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
		incomingSpan  = "00f067aa0ba902b7"
	)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example/api/v1/jobs/1.0", nil)
	req.Header.Set("traceparent", "00-"+incomingTrace+"-"+incomingSpan+"-01")
	h.ServeHTTP(httptest.NewRecorder(), req)

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	span := spans[0]
	if span.Parent().IsValid() {
		t.Errorf("span has parent %v; an incoming traceparent must not become the parent", span.Parent())
	}
	if span.SpanContext().TraceID().String() == incomingTrace {
		t.Error("span joined the caller's trace")
	}
	linked := false
	for _, l := range span.Links() {
		if l.SpanContext.TraceID().String() == incomingTrace && l.SpanContext.SpanID().String() == incomingSpan {
			linked = true
		}
	}
	if !linked {
		t.Errorf("incoming span context is not linked; links = %v", span.Links())
	}
}

type markerHandler struct{}

func (*markerHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

func TestTracingOffInstallsNoMiddleware(t *testing.T) {
	restore := tracing.SetEnabledForTest(false)
	defer restore()

	// A live SDK provider as the global, so a middleware that slipped in
	// would record something.
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) }()

	s := &Server{Handler: &Handler{mux: http.NewServeMux()}}
	next := &markerHandler{}
	if got := s.withTracing(next); got != http.Handler(next) {
		t.Fatalf("withTracing with tracing off returned %T, want the handler itself", got)
	}

	restoreOn := tracing.SetEnabledForTest(true)
	defer restoreOn()
	wrapped := s.withTracing(next)
	if wrapped == http.Handler(next) {
		t.Fatal("withTracing with tracing on installed nothing")
	}
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil))
	if n := len(rec.Ended()); n != 1 {
		t.Errorf("tracing on recorded %d spans, want 1", n)
	}
}

// Health probes get no span; every other request still does, including paths
// that merely start with a probe's name.
func TestTracingSkipsHealthProbes(t *testing.T) {
	h, rec := tracedMux(t, nil)
	for _, target := range []string{"/healthz", "/readyz", "/healthz?verbose=1"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example"+target, nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("health probes produced %d spans, want 0", n)
	}
	for _, target := range []string{"/api/v1/jobs/1.0", "/healthzz", "/readyz/extra"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example"+target, nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	if n := len(rec.Ended()); n != 3 {
		t.Fatalf("non-probe requests produced %d spans, want 3", n)
	}
}
