package multiap

import (
	"context"

	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Client spans for the reads this package makes of the federation hub.
//
// Each hub call runs under a span of kind Client named "dbrpc.client
// <method>", with the attribute vocabulary httpserver and dbmirror put
// on their own dbrpc calls. The call is made with the context the span
// returns: dbrpc sends that context's trace context with the request, so
// the hub records its side of the call (dbrpc.<method>, with its passes
// and phases) as this span's child.
//
// multiap.read names what the read is for, so the two or three reads one
// history page makes can be told apart.
//
// Every span goes through tracing.Start, which costs one atomic load
// when tracing is off, and its attributes are built only when it records.
// None carries a constraint, a projection's names or the caller's
// identity: a constraint can name private attributes and their values,
// and spans are exported to wherever traces go.

// tracerScope names this package's spans.
const tracerScope = "github.com/htcondor/golang-htcondor/webapi/multiap"

// hubSpan is one hub call's client span and, while it records, the
// tally of what the call returned. A value, so a call that is not
// recorded allocates nothing for it.
type hubSpan struct {
	span trace.Span
	// tally is nil unless the span records.
	tally *hubTally
}

type hubTally struct {
	rows int
	recv dbrpc.RecvStats
}

// startHubSpan starts the client span for one hub call. The returned
// context is the one the call must be made with.
func startHubSpan(ctx context.Context, method, read, table string, projection []string) (context.Context, hubSpan) {
	name := "dbrpc.client"
	if tracing.Enabled() {
		name += " " + method
	}
	ctx, span := tracing.Start(ctx, tracerScope, name, trace.SpanKindClient)
	hs := hubSpan{span: span}
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("rpc.system", "dbrpc"),
			attribute.String("rpc.method", method),
			attribute.String("db.collection.name", table),
			attribute.Int("dbrpc.projection.count", len(projection)),
			attribute.String("multiap.read", read),
		)
		hs.tally = new(hubTally)
		ctx = dbrpc.WithRecvStats(ctx, &hs.tally.recv)
	}
	return ctx, hs
}

// recording reports whether the span records, and so whether attributes
// are worth building.
func (h hubSpan) recording() bool { return h.tally != nil }

// count wraps yield to count the rows the call hands it, while the span
// records; otherwise it is yield itself.
func (h hubSpan) count(yield func(string) bool) func(string) bool {
	if h.tally == nil {
		return yield
	}
	t := h.tally
	return func(row string) bool {
		t.rows++
		return yield(row)
	}
}

// setRows records how many rows a call that returns them at once
// returned.
func (h hubSpan) setRows(n int) {
	if h.tally != nil {
		h.tally.rows = n
	}
}

// end records what the call returned and its error, and ends the span.
func (h hubSpan) end(err error) {
	if t := h.tally; t != nil {
		h.span.SetAttributes(
			attribute.Int("db.response.returned_rows", t.rows),
			attribute.Int64("dbrpc.response.bytes", t.recv.Bytes()),
			attribute.Int64("dbrpc.response.frames", t.recv.Frames()),
		)
		tracing.SetError(h.span, err)
	}
	h.span.End()
}

// hubTopK is dbc.TopK under its client span. The span carries k and the
// order attribute, an attribute name the caller chose, never a value.
func hubTopK(ctx context.Context, dbc *dbrpc.Client, read, table, constraint string, proj []string,
	orderAttr string, desc bool, k int) ([]string, error) {
	ctx, h := startHubSpan(ctx, "TopK", read, table, proj)
	if h.recording() {
		h.span.SetAttributes(
			attribute.Int("dbrpc.query.limit", k),
			attribute.String("dbrpc.query.order_attr", orderAttr),
			attribute.Bool("dbrpc.query.order_desc", desc),
		)
	}
	rows, err := dbc.TopK(ctx, table, constraint, proj, orderAttr, desc, k)
	h.setRows(len(rows))
	h.end(err)
	return rows, err
}

// hubProject is dbc.QueryRawProjectStream under its client span.
func hubProject(ctx context.Context, dbc *dbrpc.Client, read, table, constraint string, proj []string, limit int,
	yield func(string) bool) error {
	ctx, h := startHubSpan(ctx, "QueryRawProject", read, table, proj)
	if h.recording() {
		h.span.SetAttributes(attribute.Int("dbrpc.query.limit", limit))
	}
	err := dbc.QueryRawProjectStream(ctx, table, constraint, proj, limit, h.count(yield))
	h.end(err)
	return err
}

// hubProjectFromSeq is dbc.QueryRawProjectedFromSeqStream under its
// client span.
func hubProjectFromSeq(ctx context.Context, dbc *dbrpc.Client, read, table, constraint string, proj []string,
	cursor dbrpc.SeqCursor, limit int, yield func(string) bool) (*dbrpc.SeqPage, error) {
	ctx, h := startHubSpan(ctx, "QueryRawProjectedFromSeq", read, table, proj)
	if h.recording() {
		h.span.SetAttributes(attribute.Int("dbrpc.query.limit", limit))
	}
	page, err := dbc.QueryRawProjectedFromSeqStream(ctx, table, constraint, proj, cursor, limit, h.count(yield))
	h.end(err)
	return page, err
}

// hubAggregate runs one aggregate call under its client span: method
// names it, and call makes it with the context it is passed.
func hubAggregate(ctx context.Context, method, read, table string, groupBy []string,
	call func(context.Context) ([]dbrpc.AggRow, error)) ([]dbrpc.AggRow, error) {
	ctx, h := startHubSpan(ctx, method, read, table, nil)
	if h.recording() {
		h.span.SetAttributes(attribute.Int("dbrpc.aggregate.group_by.count", len(groupBy)))
	}
	rows, err := call(ctx)
	h.setRows(len(rows))
	h.end(err)
	return rows, err
}
