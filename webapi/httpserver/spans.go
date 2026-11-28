package httpserver

import (
	"context"

	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Child spans under the HTTP server span, for breaking a slow request
// down: authentication, the mirror reads, and the batch handler's steps.
//
// Every span here goes through tracing.Start, which costs nothing when
// tracing is off, and builds its attributes only when the span records.
// None carries a constraint, a projection's names, a user's identity or
// any credential: a constraint can name private attributes and their
// values, and spans are exported to wherever traces go.

// tracerScope names this package's spans.
const tracerScope = "github.com/htcondor/golang-htcondor/webapi/httpserver"

// startSpan starts an internal span named name.
func startSpan(ctx context.Context, name string) (context.Context, trace.Span) {
	return tracing.Start(ctx, tracerScope, name, trace.SpanKindInternal)
}

// startDBRPCSpan starts the client span for one dbrpc call: kind Client,
// named "dbrpc.client <method>". The context it returns carries the
// span, and is the one the call must be made with: dbrpc sends the trace
// context of the ctx it is given, so htcondordb records its side of the
// call as this span's child.
//
// projection is counted, never listed.
func startDBRPCSpan(ctx context.Context, method, table string, projection []string) (context.Context, trace.Span) {
	name := "dbrpc.client"
	if tracing.Enabled() {
		name += " " + method
	}
	ctx, span := tracing.Start(ctx, tracerScope, name, trace.SpanKindClient)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("rpc.system", "dbrpc"),
			attribute.String("rpc.method", method),
			attribute.String("db.collection.name", table),
			attribute.Int("dbrpc.projection.count", len(projection)),
		)
	}
	return ctx, span
}

// rowTally counts what a dbrpc read returned.
type rowTally struct {
	rows  int
	bytes int
}

// tallyRows wraps yield to count the rows a read hands it and their
// bytes, when span is recording. Otherwise it returns yield itself and
// nil, and allocates nothing.
func tallyRows(span trace.Span, yield func(string) bool) (func(string) bool, *rowTally) {
	if !span.IsRecording() {
		return yield, nil
	}
	t := &rowTally{}
	return func(row string) bool {
		t.rows++
		t.bytes += len(row)
		return yield(row)
	}, t
}

// endDBRPCSpan records what the call returned and ends span.
func endDBRPCSpan(span trace.Span, t *rowTally, err error) {
	if t != nil {
		span.SetAttributes(
			attribute.Int("db.response.returned_rows", t.rows),
			attribute.Int("dbrpc.response.bytes", t.bytes),
		)
	}
	tracing.SetError(span, err)
	span.End()
}

// tracedRead runs one streaming dbrpc read under its client span. read
// is the call, made with the context and yield it is passed.
func tracedRead(ctx context.Context, method, table string, projection []string, yield func(string) bool,
	read func(context.Context, func(string) bool) error) error {
	ctx, span := startDBRPCSpan(ctx, method, table, projection)
	y, t := tallyRows(span, yield)
	err := read(ctx, y)
	endDBRPCSpan(span, t, err)
	return err
}

// tallyOf counts rows a non-streaming read returned, when span is
// recording.
func tallyOf(span trace.Span, rows []string) *rowTally {
	if !span.IsRecording() {
		return nil
	}
	t := &rowTally{rows: len(rows)}
	for _, r := range rows {
		t.bytes += len(r)
	}
	return t
}

// startScheddSpan starts the client span for one schedd query made on a
// request's behalf. limit is the query's row limit.
func startScheddSpan(ctx context.Context, name string, limit int) (context.Context, trace.Span) {
	ctx, span := tracing.Start(ctx, tracerScope, name, trace.SpanKindClient)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("rpc.system", "cedar"),
			attribute.Int("htcondor.query.limit", limit),
		)
	}
	return ctx, span
}

// endCountSpan records how many rows or records a step produced, and its
// error, and ends span.
func endCountSpan(span trace.Span, n int, err error) {
	if span.IsRecording() {
		span.SetAttributes(attribute.Int("db.response.returned_rows", n))
		tracing.SetError(span, err)
	}
	span.End()
}
