package httpserver

import (
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// withTracing wraps next in a server span per request when tracing is
// on, and returns next itself when it is off, so a server without
// tracing has no middleware and pays nothing per request.
func (s *Server) withTracing(next http.Handler) http.Handler {
	if !tracing.Enabled() {
		return next
	}
	return tracingMiddleware(next, s.mux, nil)
}

// tracingMiddleware starts a server span for each request, named
// "METHOD /route/pattern" from the ServeMux route that serves it.
//
// The server is reachable from the internet, so an incoming traceparent
// is linked, never adopted as the parent: adopting it would let any
// client force its requests to be sampled. Only TraceContext is read;
// baggage is ignored.
//
// The span is named from mux rather than from the request's own Pattern
// because the request ServeMux matches is not this one: the handlers in
// between replace it with r.WithContext. The lookup runs only for spans
// that are being recorded.
//
// A nil tp means the global TracerProvider.
func tracingMiddleware(next http.Handler, mux *http.ServeMux, tp trace.TracerProvider) http.Handler {
	named := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if span := trace.SpanFromContext(r.Context()); span.IsRecording() && mux != nil {
			if route := routeOf(mux, r); route != "" {
				span.SetName(r.Method + " " + route)
				span.SetAttributes(semconv.HTTPRoute(route))
			}
		}
		next.ServeHTTP(w, r)
	})
	opts := []otelhttp.Option{
		// Every request is treated as public: a new root, with any
		// incoming span context attached as a link.
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }),
		otelhttp.WithPropagators(propagation.TraceContext{}),
		// Until the route is known the span is named by method alone:
		// the raw path would put job ids and tokens in the name.
		// otelhttp renames the span after the handler returns when the
		// request it passed down carries a Pattern; giving it the same
		// name the route lookup would keeps that from undoing ours.
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if route := patternRoute(r.Pattern); route != "" {
				return r.Method + " " + route
			}
			return r.Method
		}),
	}
	if tp != nil {
		opts = append(opts, otelhttp.WithTracerProvider(tp))
	}
	return otelhttp.NewHandler(named, "http.server", opts...)
}

// routeOf returns the path part of the ServeMux pattern that would serve
// r, or "" when none does.
func routeOf(mux *http.ServeMux, r *http.Request) string {
	_, pattern := mux.Handler(r)
	return patternRoute(pattern)
}

// patternRoute strips the method and host from a ServeMux pattern, leaving
// the path: "GET example.com/jobs/{id}" is "/jobs/{id}".
func patternRoute(pattern string) string {
	if i := strings.IndexByte(pattern, '/'); i >= 0 {
		return pattern[i:]
	}
	return ""
}
