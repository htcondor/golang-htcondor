package dbmirror

import (
	"context"
	"errors"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
	"github.com/PelicanPlatform/classad/dbrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/htcondor/golang-htcondor/webapi/tracing"
)

// StreamEvaluatedWire streams a projected read whose records the caller is
// going to EVALUATE, as wire-form rows: the projection closed under the
// projected expressions' references (QueryRawWireRefsStream), the same
// attributes QueryRawProjectRefsStream returns.
//
// It is the cheap way to read many records. The text projection renders
// every record to old-ClassAd text on the mirror and the caller parses it
// straight back; a wire row is assembled from the stored bytes and decoded
// without a parser. On ap2001's history (215k rows, 29 attributes) the
// mirror answered the wire read in 3.1-3.7 s against 5.7 s for the text.
//
// It returns dbrpc.ErrRawWireUnsupported, before any row, when this
// mirror or table cannot serve wire rows -- a mirror that does not
// advertise the opcode is not asked -- and the caller then makes the text
// read it always made. The row passed to yield aliases the stream's frame
// buffer and is valid only until yield returns.
// Traced as dbrpc.client QueryRawWireRefs, because the dbrpc client
// instruments its unary calls and not its streams: without this the read
// this function exists to make is the one read a batch page does not
// show. It was untraced for exactly as long as it took one merge --
// the span test asserted dbrpc.client QueryRawProjectRefs under
// batch.compute, which was the primary read until this one replaced it,
// and the assertion failed on a tree with no dbrpc span at all.
//
// The name follows the client's own convention so a reader does not have
// to know which calls the library traces and which this package does.
// rows counts what the stream yielded, which is what makes a slow read
// legible after the fact.
func StreamEvaluatedWire(ctx context.Context, dbc *dbrpc.Client, table, constraint string,
	attrs []string, limit int, yield func(row []byte) bool) error {
	if !dbc.SupportsNewer(dbrpc.FeatRawWireRefs) {
		// No span: nothing was asked of the mirror. The caller falls
		// back to the text read, which the client traces itself.
		return dbrpc.ErrRawWireUnsupported
	}
	ctx, span := tracing.Start(ctx, tracerScope, "dbrpc.client QueryRawWireRefs", trace.SpanKindClient)
	defer span.End()
	var rows, rowBytes int64
	var recv *dbrpc.RecvStats
	if span.IsRecording() {
		recv = new(dbrpc.RecvStats)
		ctx = dbrpc.WithRecvStats(ctx, recv)
	}
	// Not redacted beyond what the session is entitled to, which is what the
	// text projection this replaces does.
	err := dbc.QueryRawWireRefsStream(ctx, table, constraint, attrs, limit, false, func(row []byte) bool {
		rows++
		rowBytes += int64(len(row))
		return yield(row)
	})
	err = ConfirmEmptyStream(ctx, dbc, rows, err)
	if span.IsRecording() {
		// The same attribute vocabulary the dbrpc client puts on the
		// calls it traces itself, so a reader does not have to know
		// which span came from where.
		//
		// dbrpc.response.bytes is what crossed the connection.
		// dbrpc.response.row_bytes is the rows this function handed
		// on: a mirror that sends attribute names once per stream
		// sends less than that, because the client re-inlines the
		// names into every row, so the two side by side show what the
		// name table saved.
		span.SetAttributes(
			attribute.String("rpc.system", "dbrpc"),
			attribute.String("rpc.method", "QueryRawWireRefs"),
			attribute.String("db.collection.name", table),
			attribute.Int64("db.response.returned_rows", rows),
			attribute.Int64("dbrpc.response.bytes", recv.Bytes()),
			attribute.Int64("dbrpc.response.frames", recv.Frames()),
			attribute.Int64("dbrpc.response.row_bytes", rowBytes),
			attribute.Int64("dbrpc.projection.count", int64(len(attrs))),
		)
		tracing.SetError(span, err)
	}
	return err
}

// ConfirmEmptyStream checks a stream read that ended with no rows and no
// error. classad dbrpc through v0.46.1 can report a stream whose connection
// was dropped as soon as the server read the request -- a refusal, a
// mirror shutting down -- as a stream that matched nothing: the client's
// read loop reaps the request before the reader looks it up, and the
// reader then takes the closed channel for the terminator. The page shows
// an empty list instead of an error or a schedd fallback.
//
// When that happened the client has already recorded the dead connection,
// so any further call on it fails at once with dbrpc.ErrConnClosed, without
// touching the network. A live connection answers the probe in one small
// round trip, paid only by reads that came back empty. Any other probe
// failure (an older server, a refused op) says nothing about the stream and
// is ignored.
//
// Remove once go.mod requires a classad dbrpc with the callStream fix
// (PelicanPlatform/classad#755 or later).
func ConfirmEmptyStream(ctx context.Context, dbc *dbrpc.Client, rows int64, err error) error {
	if err != nil || rows > 0 {
		return err
	}
	if _, perr := dbc.Tables(ctx); errors.Is(perr, dbrpc.ErrConnClosed) {
		return perr
	}
	return nil
}

// DecodeWireRow turns one wire-form row from StreamEvaluatedWire into an
// ad. The ad does not alias row.
func DecodeWireRow(row []byte) (*classad.ClassAd, error) {
	a, err := wire.DecodeInline(row)
	if err != nil {
		return nil, err
	}
	return classad.FromAST(a), nil
}
