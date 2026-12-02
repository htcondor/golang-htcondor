// Package tracing sets up OpenTelemetry tracing for the HTTP API server.
//
// Tracing is off unless an OTLP endpoint is configured. Off, nothing is
// installed: no TracerProvider, no HTTP middleware, no dbrpc option, so a
// request pays nothing for the feature existing. Enabled reports which it
// is, and the code that would add per-request work checks it once, when
// it is built, rather than on each request.
//
// On, spans are exported over OTLP/HTTP through a batch processor, and
// every span passes through a redacting processor first (see
// NewRedactingProcessor): the server is internet-facing and its request
// paths and OAuth2 errors can carry values that must not leave it.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/dbrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// ServiceName is the service.name every span from this server carries.
const ServiceName = "htcondor-api"

// DefaultSampleRatio is the fraction of new traces recorded when the
// configuration does not say.
const DefaultSampleRatio = 0.1

// Config is what Setup needs.
type Config struct {
	// Endpoint is the OTLP/HTTP base URL, e.g. http://otel-collector:4318.
	// Empty leaves tracing off.
	Endpoint string
	// SampleRatio is the fraction of new traces recorded, in [0,1]. A
	// request that arrives with a trace context does not inherit its
	// sampling decision: the HTTP server starts its own root (see
	// httpserver), so this is the only thing deciding what is recorded.
	SampleRatio float64
	// ServiceVersion is recorded as service.version when non-empty.
	ServiceVersion string
	// HostName is recorded as host.name. Empty falls back to
	// os.Hostname.
	HostName string
}

var enabled atomic.Bool

// Enabled reports whether Setup installed a TracerProvider. Code that
// would add per-request work for tracing checks this when it is built.
func Enabled() bool { return enabled.Load() }

// SetEnabledForTest sets what Enabled reports and returns a function that
// restores the previous value. Not for production use: Setup sets it.
//
// It installs golang-htcondor's hooks (HTCondorHooks) while on, and
// removes them while off -- keeping a command observer's, if one is set
// (SetCommandObserver) -- as Setup and its shutdown do.
func SetEnabledForTest(on bool) (restore func()) {
	prev := enabled.Swap(on)
	installHooks()
	return func() {
		enabled.Store(prev)
		installHooks()
	}
}

// Setup installs the global TracerProvider and the W3C trace-context
// propagator, and golang-htcondor's hooks (HTCondorHooks) so the CEDAR
// commands a request makes are traced under it, and returns a function that flushes and stops the
// exporter; the caller bounds it with its context.
//
// With an empty Endpoint it installs nothing, leaves Enabled false and
// returns a shutdown that does nothing.
func Setup(ctx context.Context, cfg Config) (shutdown func(context.Context) error, err error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	if cfg.SampleRatio < 0 || cfg.SampleRatio > 1 {
		return nil, fmt.Errorf("sample ratio %v is outside [0,1]", cfg.SampleRatio)
	}
	tracesURL, err := TracesURL(endpoint)
	if err != nil {
		return nil, err
	}
	exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(tracesURL))
	if err != nil {
		return nil, fmt.Errorf("creating the OTLP exporter for %s: %w", tracesURL, err)
	}
	res, err := newResource(cfg)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(NewSampler(cfg.SampleRatio)),
		sdktrace.WithSpanProcessor(NewRedactingProcessor(sdktrace.NewBatchSpanProcessor(exp))),
	)
	otel.SetTracerProvider(tp)
	// TraceContext only: baggage is arbitrary caller-supplied key/value
	// data, and nothing here reads it.
	otel.SetTextMapPropagator(propagation.TraceContext{})
	enabled.Store(true)
	installHooks()
	return func(ctx context.Context) error {
		enabled.Store(false)
		installHooks()
		return tp.Shutdown(ctx)
	}, nil
}

// TracesURL turns an OTLP/HTTP base URL into the URL spans are posted to,
// by appending v1/traces to its path as the OTLP specification does for a
// base endpoint: http://collector:4318 becomes
// http://collector:4318/v1/traces, and https://gw/otlp becomes
// https://gw/otlp/v1/traces. The exporter's own URL option does not append
// it, and would post to the root.
//
// The scheme must be http or https and the host non-empty: the exporter
// otherwise reports a bad URL only to its error handler and sends nowhere.
func TracesURL(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return "", fmt.Errorf("OTLP endpoint %q is not a URL: %w", base, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("OTLP endpoint %q must be an http:// or https:// URL", base)
	}
	if u.Host == "" {
		return "", fmt.Errorf("OTLP endpoint %q names no host", base)
	}
	u.RawQuery, u.Fragment = "", ""
	return u.JoinPath("v1", "traces").String(), nil
}

// NewSampler is the sampler Setup installs: a new trace is recorded with
// probability ratio, and a span with a parent follows the parent.
func NewSampler(ratio float64) sdktrace.Sampler {
	return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
}

func newResource(cfg Config) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{semconv.ServiceName(ServiceName)}
	if v := strings.TrimSpace(cfg.ServiceVersion); v != "" {
		attrs = append(attrs, semconv.ServiceVersion(v))
	}
	host := strings.TrimSpace(cfg.HostName)
	if host == "" {
		host, _ = os.Hostname()
	}
	if host != "" {
		attrs = append(attrs, semconv.HostName(host))
	}
	res, err := resource.Merge(resource.Default(), resource.NewWithAttributes(semconv.SchemaURL, attrs...))
	if err != nil {
		return nil, fmt.Errorf("building the trace resource: %w", err)
	}
	return res, nil
}

// DBRPCTraceContext is the dbrpc.WithTraceContext adapter: it reports the
// span context ctx carries. dbrpc attaches it only when it is valid and
// sampled and the server supports it, so this does not check sampling.
// The OpenTelemetry and dbrpc types share a layout; this copies arrays and
// allocates nothing.
func DBRPCTraceContext(ctx context.Context) (dbrpc.TraceContext, bool) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return dbrpc.TraceContext{}, false
	}
	return dbrpc.TraceContext{
		TraceID: sc.TraceID(),
		SpanID:  sc.SpanID(),
		Flags:   byte(sc.TraceFlags()),
	}, true
}

// noSpan is what Start returns when tracing is off. A package variable so
// returning it converts nothing to an interface.
var noSpan trace.Span = noop.Span{}

// Start starts a span named name, as a child of the span ctx carries,
// from the tracer for scope (the instrumenting package's import path).
//
// Off (Enabled false) it returns ctx itself and a span that records
// nothing, and allocates nothing, so a server without tracing pays one
// atomic load for each span site. On, every call starts a real span,
// recording or not as the sampler decided; a caller builds attributes
// only when the span IsRecording.
//
// The tracer is taken from the global provider on every call rather than
// held in a package variable: a tracer obtained from the global provider
// before one is installed delegates to the FIRST provider ever installed,
// and keeps doing so when another replaces it.
func Start(ctx context.Context, scope, name string, kind trace.SpanKind) (context.Context, trace.Span) {
	if !Enabled() {
		return ctx, noSpan
	}
	return otel.GetTracerProvider().Tracer(scope).Start(ctx, name, trace.WithSpanKind(kind))
}

// StartWith is Start with the span's start options given: a link, a new
// root.
func StartWith(ctx context.Context, scope, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if !Enabled() {
		return ctx, noSpan
	}
	return otel.GetTracerProvider().Tracer(scope).Start(ctx, name, opts...)
}

// SetError marks span as failed by err without exporting err's text: an
// error from a query can echo its constraint, and one from a connection
// its credential's subject. The status carries no description, and
// error.type is a coarse class. A nil err, or a span that is not
// recording, is left alone.
func SetError(span trace.Span, err error) {
	if err == nil || !span.IsRecording() {
		return
	}
	class := "error"
	switch {
	case errors.Is(err, context.Canceled):
		class = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		class = "deadline_exceeded"
	}
	span.SetAttributes(semconv.ErrorTypeKey.String(class))
	span.SetStatus(codes.Error, "")
}
