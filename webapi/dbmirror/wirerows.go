package dbmirror

import (
	"context"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
	"github.com/PelicanPlatform/classad/dbrpc"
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
func StreamEvaluatedWire(ctx context.Context, dbc *dbrpc.Client, table, constraint string,
	attrs []string, limit int, yield func(row []byte) bool) error {
	if !dbc.SupportsNewer(dbrpc.FeatRawWireRefs) {
		return dbrpc.ErrRawWireUnsupported
	}
	// Not redacted beyond what the session is entitled to, which is what the
	// text projection this replaces does.
	return dbc.QueryRawWireRefsStream(ctx, table, constraint, attrs, limit, false, yield)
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
