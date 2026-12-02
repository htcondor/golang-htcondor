package httpserver

import (
	"context"

	"github.com/PelicanPlatform/classad/dbrpc"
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

// startLinkedRootSpan starts a span named name as the root of a trace of
// its own, linked to link: work a request set off but did not wait for,
// such as a background refresh, which outlives the request's trace.
func startLinkedRootSpan(ctx context.Context, name string, link trace.SpanContext) (context.Context, trace.Span) {
	opts := []trace.SpanStartOption{trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindInternal)}
	if link.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: link}))
	}
	return tracing.StartWith(ctx, tracerScope, name, opts...)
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

// rowTally counts what a dbrpc read returned: the rows it handed the
// caller and their bytes, and what the response cost on the connection.
//
// The two byte counts differ. recv is the response frames as they came
// off the connection, the figure a slow or large read is explained by;
// rowBytes is the rows as the caller saw them. A wire-row stream sends
// attribute names once per stream and the client re-inlines them into
// every row, so its rows are larger than what crossed the wire.
type rowTally struct {
	rows     int
	rowBytes int
	recv     dbrpc.RecvStats
}

// countRecv returns ctx with the response byte count of the dbrpc call
// made under it attached, and the tally that count goes into, when span
// is recording. Otherwise it returns ctx itself and nil, and allocates
// nothing.
func countRecv(ctx context.Context, span trace.Span) (context.Context, *rowTally) {
	if !span.IsRecording() {
		return ctx, nil
	}
	t := &rowTally{}
	return dbrpc.WithRecvStats(ctx, &t.recv), t
}

// tallyRows wraps yield to count the rows a read hands it and their
// bytes, and counts the response's bytes on the connection, when span is
// recording. The returned context is the one the read must be made with.
// When span is not recording it returns ctx and yield themselves and nil,
// and allocates nothing.
func tallyRows(ctx context.Context, span trace.Span, yield func(string) bool) (context.Context, func(string) bool, *rowTally) {
	ctx, t := countRecv(ctx, span)
	if t == nil {
		return ctx, yield, nil
	}
	return ctx, func(row string) bool {
		t.rows++
		t.rowBytes += len(row)
		return yield(row)
	}, t
}

// endDBRPCSpan records what the call returned and ends span.
func endDBRPCSpan(span trace.Span, t *rowTally, err error) {
	if t != nil {
		span.SetAttributes(
			attribute.Int("db.response.returned_rows", t.rows),
			attribute.Int64("dbrpc.response.bytes", t.recv.Bytes()),
			attribute.Int64("dbrpc.response.frames", t.recv.Frames()),
			attribute.Int("dbrpc.response.row_bytes", t.rowBytes),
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
	ctx, y, t := tallyRows(ctx, span, yield)
	err := read(ctx, y)
	endDBRPCSpan(span, t, err)
	return err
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
