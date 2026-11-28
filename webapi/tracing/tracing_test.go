package tracing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTracesURL(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://otel-collector:4318", "http://otel-collector:4318/v1/traces"},
		{"http://otel-collector:4318/", "http://otel-collector:4318/v1/traces"},
		{"https://gw.example/otlp", "https://gw.example/otlp/v1/traces"},
		{" https://gw.example/otlp/?x=1 ", "https://gw.example/otlp/v1/traces"},
	} {
		got, err := TracesURL(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("TracesURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"otel-collector:4318", "grpc://c:4317", "http://", "://x"} {
		if got, err := TracesURL(bad); err == nil {
			t.Errorf("TracesURL(%q) = %q, want an error", bad, got)
		}
	}
}

func TestSetupWithoutEndpointInstallsNothing(t *testing.T) {
	restore := SetEnabledForTest(false)
	defer restore()
	shutdown, err := Setup(context.Background(), Config{SampleRatio: 5})
	if err != nil {
		t.Fatalf("Setup with no endpoint: %v", err)
	}
	if Enabled() {
		t.Fatal("Enabled after Setup with no endpoint")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRedactingProcessor(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(NewRedactingProcessor(rec)))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	_, span := tp.Tracer("test").Start(context.Background(), "Fosite.NewAccessRequest")
	span.SetAttributes(
		attribute.String("url.path", "/api/v1/watches/s3cr3t"),
		attribute.String("url.query", "code=s3cr3t"),
		attribute.String("url.full", "https://h/x?code=s3cr3t"),
		attribute.String("http.target", "/x?code=s3cr3t"),
		attribute.String("http.request.header.authorization", "Bearer s3cr3t"),
		attribute.String("error", "token s3cr3t is invalid"),
		attribute.String("error.debug", "s3cr3t"),
		attribute.String("error.reason", "s3cr3t"),
		attribute.String("error.details.token", "s3cr3t"),
		attribute.String("error.id", "invalid_grant"),
		attribute.String("http.route", "/oauth2/token"),
	)
	span.SetStatus(codes.Error, "token s3cr3t is invalid")
	span.End()

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	got := map[attribute.Key]string{}
	for _, kv := range spans[0].Attributes() {
		got[kv.Key] = kv.Value.String()
		if strings.Contains(kv.Value.String(), "s3cr3t") {
			t.Errorf("attribute %s=%q survived redaction", kv.Key, kv.Value.String())
		}
	}
	if got["error.id"] != "invalid_grant" || got["http.route"] != "/oauth2/token" {
		t.Errorf("redaction removed too much: %v", got)
	}
	st := spans[0].Status()
	if st.Code != codes.Error || st.Description != "invalid_grant" {
		t.Errorf("status = %+v, want Error with the error id as description", st)
	}
}

func TestRedactingProcessorPassesCleanSpansThrough(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(NewRedactingProcessor(rec)))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	_, span := tp.Tracer("test").Start(context.Background(), "GET /api/v1/jobs")
	span.SetAttributes(attribute.String("http.route", "/api/v1/jobs"))
	span.End()
	if _, wrapped := rec.Ended()[0].(redactedSpan); wrapped {
		t.Error("a span with nothing to redact was copied")
	}
}

func TestDBRPCTraceContext(t *testing.T) {
	if _, ok := DBRPCTraceContext(context.Background()); ok {
		t.Error("a context with no span reported a trace context")
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanID:     trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: trace.FlagsSampled,
	})
	got, ok := DBRPCTraceContext(trace.ContextWithSpanContext(context.Background(), sc))
	if !ok || got.TraceID != [16]byte(sc.TraceID()) || got.SpanID != [8]byte(sc.SpanID()) || !got.Sampled() {
		t.Errorf("DBRPCTraceContext = %+v, %v; want %v sampled", got, ok, sc)
	}
}

// Off, Start hands back the caller's context and a span that records
// nothing, and allocates nothing doing it.
func TestStartOffIsFree(t *testing.T) {
	restore := SetEnabledForTest(false)
	defer restore()
	ctx := context.Background()
	got, span := Start(ctx, "scope", "name", trace.SpanKindClient)
	if got != ctx || span.IsRecording() {
		t.Errorf("Start with tracing off changed the context or recorded")
	}
	if n := testing.AllocsPerRun(100, func() {
		_, s := Start(ctx, "scope", "name", trace.SpanKindInternal)
		SetError(s, context.Canceled)
		s.End()
	}); n != 0 {
		t.Errorf("Start with tracing off: %v allocations, want 0", n)
	}
}

// SetError marks the span failed with a coarse class, and never exports
// the error's text.
func TestSetErrorKeepsTheTextOut(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New(`parse error near Owner == "secret"`), "error"},
		{fmt.Errorf("query: %w", context.DeadlineExceeded), "deadline_exceeded"},
		{context.Canceled, "canceled"},
	} {
		_, span := tp.Tracer("t").Start(context.Background(), "x")
		SetError(span, tc.err)
		span.End()
		got := rec.Ended()[len(rec.Ended())-1]
		if got.Status().Code != codes.Error || got.Status().Description != "" || len(got.Events()) != 0 {
			t.Errorf("%v: status %+v, %d events", tc.err, got.Status(), len(got.Events()))
		}
		var class string
		for _, kv := range got.Attributes() {
			if kv.Key == "error.type" {
				class = kv.Value.AsString()
			}
			if strings.Contains(kv.Value.String(), "secret") {
				t.Errorf("attribute %s carries the error text", kv.Key)
			}
		}
		if class != tc.want {
			t.Errorf("%v: error.type = %q, want %q", tc.err, class, tc.want)
		}
	}
}
