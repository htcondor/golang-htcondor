package tracing

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// NewRedactingProcessor returns a SpanProcessor that removes attributes
// which can carry secrets from each finished span before handing it to
// next.
//
// Removed:
//
//   - url.path, url.query, url.full, and their older spellings http.url
//     and http.target. Query strings carry OAuth2 codes and tokens, and
//     some paths carry a share or session token (/api/v1/watches/...,
//     /picker/...). The route pattern (http.route) and the span name say
//     which endpoint ran without the values.
//   - http.request.header.* and http.response.header.*: Authorization and
//     Cookie, should anything be configured to capture headers.
//   - error, error.reason, error.debug and error.details.*, which
//     ory/x/otelx sets on fosite's spans from the error's text. Those
//     strings echo values from the request and from storage errors. The
//     span keeps error.id (the OAuth2 error code) and its error status,
//     and the status description is replaced by error.id.
//
// A span with none of these is passed through untouched.
func NewRedactingProcessor(next sdktrace.SpanProcessor) sdktrace.SpanProcessor {
	return redactingProcessor{next: next}
}

type redactingProcessor struct {
	next sdktrace.SpanProcessor
}

func (p redactingProcessor) OnStart(ctx context.Context, s sdktrace.ReadWriteSpan) {
	p.next.OnStart(ctx, s)
}

func (p redactingProcessor) OnEnd(s sdktrace.ReadOnlySpan) { p.next.OnEnd(redact(s)) }

func (p redactingProcessor) Shutdown(ctx context.Context) error { return p.next.Shutdown(ctx) }

func (p redactingProcessor) ForceFlush(ctx context.Context) error { return p.next.ForceFlush(ctx) }

// redactedKey reports whether an attribute must not be exported.
func redactedKey(k attribute.Key) bool {
	switch k {
	case "url.path", "url.query", "url.full", "http.url", "http.target",
		"error", "error.reason", "error.debug":
		return true
	}
	ks := string(k)
	return strings.HasPrefix(ks, "error.details.") ||
		strings.HasPrefix(ks, "http.request.header.") ||
		strings.HasPrefix(ks, "http.response.header.")
}

func redact(s sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	attrs := s.Attributes()
	status := s.Status()
	dirty := status.Description != ""
	for _, kv := range attrs {
		if redactedKey(kv.Key) {
			dirty = true
			break
		}
	}
	if !dirty {
		return s
	}
	kept := make([]attribute.KeyValue, 0, len(attrs))
	errorID := ""
	for _, kv := range attrs {
		if kv.Key == "error.id" {
			errorID = kv.Value.String()
		}
		if !redactedKey(kv.Key) {
			kept = append(kept, kv)
		}
	}
	if status.Code == codes.Error {
		status.Description = errorID
	} else {
		status.Description = ""
	}
	return redactedSpan{ReadOnlySpan: s, attrs: kept, status: status}
}

// redactedSpan is s with its attributes and status replaced.
type redactedSpan struct {
	sdktrace.ReadOnlySpan
	attrs  []attribute.KeyValue
	status sdktrace.Status
}

func (r redactedSpan) Attributes() []attribute.KeyValue { return r.attrs }

func (r redactedSpan) Status() sdktrace.Status { return r.status }
