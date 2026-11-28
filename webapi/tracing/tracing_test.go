package tracing

import (
	"context"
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
