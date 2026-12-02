package dbmirror

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// The span attributes a routing decision is recorded under, so a trace
// says why a read went where it did and not only that it did. Every value
// is from a closed set: the read's name (a constant at its call site), the
// table, the decision and the Reason. A Decision's Note is never one of
// them -- it interpolates numbers and errors.
const (
	// AttrRouteRead names the read: a stable constant per call site,
	// such as "jobs.list" or "dashboard.counts".
	AttrRouteRead = "htcondordb.route.read"
	// AttrRouteTable is the mirror table the read is of.
	AttrRouteTable = "htcondordb.route.table"
	// AttrRouteDecision is "served" or "declined" (DecisionLabel).
	AttrRouteDecision = "htcondordb.route.decision"
	// AttrRouteReason is the Decision's Reason.
	AttrRouteReason = "htcondordb.route.reason"
	// AttrRouteStore is the store that answered: "mirror" or "schedd".
	AttrRouteStore = "htcondordb.route.store"
	// AttrRouteConsulted, on a schedd read, says whether routing was
	// consulted for it: false for a read made by a path that never asks
	// the mirror, true for a read the mirror declined.
	AttrRouteConsulted = "htcondordb.route.consulted"
)

// DecisionLabel is the decision label for d: "served" or "declined".
func DecisionLabel(d Decision) string {
	if d.Use {
		return "served"
	}
	return "declined"
}

// SetSpanDecision records d for the read named read, of table, on span.
func SetSpanDecision(span trace.Span, read, table string, d Decision) {
	if span == nil || !span.IsRecording() {
		return
	}
	store := "schedd"
	if d.Use {
		store = "mirror"
	}
	span.SetAttributes(
		attribute.String(AttrRouteRead, read),
		attribute.String(AttrRouteTable, table),
		attribute.String(AttrRouteDecision, DecisionLabel(d)),
		attribute.String(AttrRouteReason, string(d.Reason)),
		attribute.String(AttrRouteStore, store),
	)
}

// Recorder is told about each routing decision made through Record.
type Recorder func(ctx context.Context, read, table string, d Decision)

// SetRecorder sets the function Record reports decisions to. The HTTP API
// server sets it, so that a surface sharing its Locator -- the MCP server
// it builds -- counts its reads on the same metrics.
func (l *Locator) SetRecorder(r Recorder) {
	if r == nil {
		l.recorder.Store(nil)
		return
	}
	l.recorder.Store(&r)
}

// Record records the outcome of one read that could have been served from
// the mirror: on the span ctx carries, in its fallback scope when the read
// falls back to the schedd (fallback; see NoteOutcome), and to the
// Recorder, if one is set. d is the decline, or the outcome once the read
// ran -- a permission to try is not an outcome. It returns d, so a call
// site can write `return l.Record(ctx, ...)`.
func (l *Locator) Record(ctx context.Context, read, table string, d Decision, fallback bool) Decision {
	SetSpanDecision(trace.SpanFromContext(ctx), read, table, d)
	NoteOutcome(ctx, read, d, fallback)
	if l != nil {
		if r := l.recorder.Load(); r != nil {
			(*r)(ctx, read, table, d)
		}
	}
	return d
}
