package httpserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/PelicanPlatform/classad/dbrpc"
	"go.opentelemetry.io/otel/trace"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// Every read this server makes of the htcondordb mirror goes through
// openMirror, which asks the same questions in the same order for all of
// them, and records the answer once:
//
//  1. Is routing configured? (not in multi-AP mode, whose reads go
//     through the hub, and not without a collector and HTCondor config)
//  2. May the mirror answer for this caller? The mirror is read with this
//     daemon's credential, so it answers only a caller the schedd has
//     accepted at READ (see mirror_authz.go), or work this server does
//     on its own behalf.
//  3. Is a mirror advertising?
//  4. Is it fresh enough for this kind of read? (mirrorFreshness)
//  5. Can it be dialed?
//
// A decline at any step is recorded and returned; the caller falls back
// to the schedd, fails, or does without, as its read requires. Past step
// 5 the read runs, and the lease it was handed records what happened --
// served, or why not -- exactly once. The guard in
// mirror_gate_guard_test.go fails a build that reaches the mirror any
// other way.

// mirrorFreshness is the freshness decision a mirror read takes, by the
// kind of data it reads.
type mirrorFreshness int

const (
	// freshQueue is a read of the live queue: dbmirror.JobsDecision. The
	// mirror's copy must be caught up and inside the job-queue tolerance,
	// since a job missing from a lagging copy reads as one that is gone.
	freshQueue mirrorFreshness = iota + 1
	// freshHistory is a read of the history archive:
	// dbmirror.HistoryDecision, with mirrorRead.History.
	freshHistory
	// freshEpochs is a read of the per-run records (JOB_EPOCH_HISTORY):
	// dbmirror.EpochDecision.
	freshEpochs
	// freshUnchecked takes no freshness decision. Only for a read with no
	// schedd equivalent to be fresher than (the job_metrics samples, the
	// calendar's history aggregates), a stream that follows changes as
	// they happen, or a read whose policy is set elsewhere. Every call
	// site that uses it says why.
	freshUnchecked
)

// callerKind is how a mirror read establishes that the mirror may answer
// for whoever it is made for.
type callerKind int

const (
	// callerRequest asks mirrorReadVerified of the request.
	callerRequest callerKind = iota + 1
	// callerSSH asks mirrorReadVerifiedAsUser: an SSH gateway channel,
	// with no HTTP request behind it.
	callerSSH
	// callerChecked carries the answer a request already got from
	// mirrorAllowed into work it shares -- a cached computation keyed on
	// that answer, which runs under a context of its own.
	callerChecked
	// callerService is a read this server makes on its own behalf, for
	// no one caller: the job-watch evaluator, the idempotency guard, the
	// runtime-estimate refresher, the pool drain estimate. None of them
	// hands a caller rows the caller could not read from the schedd.
	callerService
)

// mirrorCaller is who a mirror read is made for.
type mirrorCaller struct {
	kind     callerKind
	r        *http.Request
	verified bool
}

// consults reports whether the read may consult the mirror at all. The
// zero mirrorCaller does not: a read its caller keeps on the schedd.
func (c mirrorCaller) consults() bool { return c.kind != 0 }

// requestCaller is the caller behind r, verified when the read is made.
// A nil r is never verified.
func requestCaller(r *http.Request) mirrorCaller { return mirrorCaller{kind: callerRequest, r: r} }

// sshCaller is the account an SSH gateway channel runs as.
func sshCaller() mirrorCaller { return mirrorCaller{kind: callerSSH} }

// checkedCaller is a caller whose request has already been asked
// mirrorAllowed; ok is whether it passed.
func checkedCaller(ok bool) mirrorCaller { return mirrorCaller{kind: callerChecked, verified: ok} }

// serviceCaller is this server, reading on its own behalf.
func serviceCaller() mirrorCaller { return mirrorCaller{kind: callerService} }

// mirrorCallerFor verifies r's caller once, for a function that opens
// more than one read for the same request.
func (h *Handler) mirrorCallerFor(ctx context.Context, r *http.Request) mirrorCaller {
	return checkedCaller(r != nil && h.mirrorAllowed(ctx, r) == nil)
}

// mirrorKeySuffix is the part of a shared cache's key that keeps a value
// computed for a caller the mirror may answer apart from one computed for
// a caller it may not: the two can differ, and handing either to the
// other would serve a mirror-read answer to a caller who failed the
// check, or the reverse.
func mirrorKeySuffix(c mirrorCaller) string {
	if c.kind == callerChecked && c.verified {
		return "|mirror"
	}
	return "|schedd-only"
}

// mirrorRead describes one read that may be served from the mirror.
type mirrorRead struct {
	// Name identifies the read: a constant at the call site, such as
	// "jobs.list" or "dashboard.counts". It labels metrics and spans, so
	// it must come from a small fixed set -- never from the request.
	Name string
	// Table is the mirror table read: "jobs", "history",
	// "epoch_history", "job_metrics". It is the table label of
	// htcondor_api_dbmirror_decisions_total.
	Table string
	// Fresh is the freshness decision the read takes.
	Fresh mirrorFreshness
	// History is what a freshHistory read asks of the archive; nil is a
	// newest-first read with no schedd scan semantics.
	History *htcondor.HistoryQueryOptions
	// PageToken is the token a paginated freshQueue read continues.
	PageToken string
	// Caller is who the read is made for.
	Caller mirrorCaller
	// Fallback says a decline sends the read to the schedd. The schedd
	// read is attributed to this one when it is made under the same
	// fallback scope (dbmirror.WithFallbackScope), which the function
	// doing both opens.
	Fallback bool
}

// mirrorLease is a mirror read openMirror let through: a connection to
// read with, and the obligation to report the outcome. Exactly one
// outcome is recorded -- served, decline or result, whichever comes
// first -- and it closes the connection and ends the span. A function
// that holds a lease defers release, which reports a read that returned
// without saying how it went as a failure.
type mirrorLease struct {
	h    *Handler
	read mirrorRead
	// ctx carries the "htcondordb.route" span; reads made under it are
	// its children.
	ctx  context.Context
	span trace.Span
	// DB is the connection to read with, Info the mirror's ad, and Note
	// the freshness decision's prose, for a response's provenance.
	DB   *dbrpc.Client
	Info *dbmirror.Info
	Note string

	closer func()
	done   bool
	final  dbmirror.Decision
}

// openMirror decides whether rd may be served from the mirror. It returns
// a lease to read with, or nil and the decline, which it has recorded.
func (h *Handler) openMirror(ctx context.Context, rd mirrorRead) (*mirrorLease, dbmirror.Decision) {
	if d, off := h.routingOff(); off {
		return nil, h.countRoutingOff(ctx, rd, d)
	}
	ctx, span := startSpan(ctx, "htcondordb.route")
	m := &mirrorLease{h: h, read: rd, ctx: ctx, span: span}
	declined := func(r dbmirror.Reason, note string) (*mirrorLease, dbmirror.Decision) {
		return nil, m.finish(dbmirror.Decision{Reason: r, Note: note})
	}
	if !h.mirrorCallerVerified(ctx, rd.Caller) {
		return declined(dbmirror.ReasonNoOwnerScope, errMirrorNotVerified.Error())
	}
	info, err := h.dbMirror.Discover(ctx)
	if err != nil {
		return nil, m.finish(dbmirror.Decision{Reason: dbmirror.ReasonNoMirror, Note: err.Error(), Err: err})
	}
	d := mirrorFreshnessDecision(info, rd)
	if !d.Use {
		return nil, m.finish(d)
	}
	dbc, closer, _, err := h.dbMirror.Client(ctx)
	if err != nil {
		return declined(dbmirror.ReasonDialFailed, err.Error())
	}
	m.DB, m.Info, m.Note, m.closer = dbc, info, d.Note, closer
	return m, d
}

// routingOff reports whether routing is not configured -- multi-AP mode,
// whose reads go through the hub, or no mirror -- and the decline that is.
func (h *Handler) routingOff() (dbmirror.Decision, bool) {
	switch {
	case h.multi != nil:
		return dbmirror.Decision{Reason: dbmirror.ReasonNotConfigured, Note: "multi-AP mode reads through the hub"}, true
	case h.dbMirror == nil || !h.dbMirror.Enabled():
		return dbmirror.Decision{Reason: dbmirror.ReasonNotConfigured, Note: "no htcondordb mirror is configured"}, true
	}
	return dbmirror.Decision{}, false
}

// countRoutingOff records a read that routing was off for: counted as
// not_configured, as the jobs and archive reads always were, so a decline
// is never indistinguishable from a read nothing asked about. No span and
// no fallback attribution: with routing off no read consults the mirror,
// and its schedd reads are unrouted.
func (h *Handler) countRoutingOff(ctx context.Context, rd mirrorRead, d dbmirror.Decision) dbmirror.Decision {
	h.countMirrorOutcome(ctx, rd.Name, rd.Table, d)
	return d
}

// mirrorFreshnessDecision is step 4 of openMirror.
func mirrorFreshnessDecision(info *dbmirror.Info, rd mirrorRead) dbmirror.Decision {
	switch rd.Fresh {
	case freshQueue:
		return dbmirror.JobsDecision(info, rd.PageToken)
	case freshHistory:
		opts := rd.History
		if opts == nil {
			opts = &htcondor.HistoryQueryOptions{Backwards: true}
		}
		return dbmirror.HistoryDecision(info, opts)
	case freshEpochs:
		return dbmirror.EpochDecision(info)
	case freshUnchecked:
		if info == nil || info.Address == "" {
			return dbmirror.Decision{Reason: dbmirror.ReasonNoMirror, Note: "no htcondordb mirror is advertising"}
		}
		return dbmirror.Decision{Use: true, Reason: dbmirror.ReasonServed, Note: "served from the htcondordb mirror"}
	}
	return dbmirror.Decision{Reason: dbmirror.ReasonUnsupportedQuery, Note: "the read names no freshness rule"}
}

// mirrorCallerVerified is step 2 of openMirror.
func (h *Handler) mirrorCallerVerified(ctx context.Context, c mirrorCaller) bool {
	switch c.kind {
	case callerRequest:
		return c.r != nil && h.mirrorReadVerified(ctx, c.r)
	case callerSSH:
		return h.mirrorReadVerifiedAsUser(ctx)
	case callerChecked:
		return c.verified
	case callerService:
		return true
	}
	return false
}

// skipMirror records a decline decided before openMirror is asked: a
// query shape the mirror cannot serve (unsupported_query), found by the
// caller. With routing off it is that instead (countRoutingOff), whatever
// the shape. It records on an "htcondordb.route" span of its own.
func (h *Handler) skipMirror(ctx context.Context, rd mirrorRead, note string) dbmirror.Decision {
	if d, off := h.routingOff(); off {
		return h.countRoutingOff(ctx, rd, d)
	}
	ctx, span := startSpan(ctx, "htcondordb.route")
	defer span.End()
	return h.recordMirrorRead(ctx, rd, dbmirror.Decision{Reason: dbmirror.ReasonUnsupportedQuery, Note: note})
}

// Ctx is the context to read under, which places the read's spans under
// the routing decision's.
func (m *mirrorLease) Ctx() context.Context { return m.ctx }

// served records that the mirror answered.
func (m *mirrorLease) served() {
	m.finish(dbmirror.Decision{Use: true, Reason: dbmirror.ReasonServed, Note: m.Note})
}

// decline records that the read could not be answered from the mirror
// after all, and why.
func (m *mirrorLease) decline(reason dbmirror.Reason, note string) dbmirror.Decision {
	return m.finish(dbmirror.Decision{Reason: reason, Note: note})
}

// result records err's outcome -- served for nil, else query_failed, or
// bad_row for errMirrorBadRow -- and returns err.
func (m *mirrorLease) result(err error) error {
	switch {
	case err == nil:
		m.served()
	case errors.Is(err, errMirrorBadRow):
		m.decline(dbmirror.ReasonBadRow, err.Error())
	default:
		m.decline(dbmirror.ReasonQueryFailed, err.Error())
	}
	return err
}

// servedFollow records that the mirror answered a read that stays open
// -- a change stream -- and hands the connection to the caller, who
// closes it with the function returned when the stream ends.
func (m *mirrorLease) servedFollow() (closer func()) {
	closer = m.closer
	m.closer = nil
	m.served()
	if closer == nil {
		closer = func() {}
	}
	return closer
}

// release reports a read that ended without an outcome as a failure.
// Deferred by every holder of a lease, so the connection is never kept.
func (m *mirrorLease) release() {
	if !m.done {
		m.decline(dbmirror.ReasonQueryFailed, "the read ended without reporting an outcome")
	}
}

// finish records d, once.
func (m *mirrorLease) finish(d dbmirror.Decision) dbmirror.Decision {
	if m.done {
		return m.final
	}
	m.done, m.final = true, d
	if m.closer != nil {
		m.closer()
	}
	m.h.recordMirrorRead(m.ctx, m.read, d)
	m.span.End()
	return d
}

// errMirrorBadRow marks a read that failed on a row the mirror returned
// but this server could not use.
var errMirrorBadRow = errors.New("unusable row from the htcondordb mirror")

// recordMirrorRead records one outcome of rd: on the span ctx carries, on
// htcondor_api_dbmirror_decisions_total (by table) and
// htcondor_api_dbmirror_read_decisions_total (by read), as a read the
// mirror answered when served, and -- for a read that falls back to the
// schedd -- in ctx's fallback scope (dbmirror.NoteOutcome).
func (h *Handler) recordMirrorRead(ctx context.Context, rd mirrorRead, d dbmirror.Decision) dbmirror.Decision {
	dbmirror.SetSpanDecision(trace.SpanFromContext(ctx), rd.Name, rd.Table, d)
	dbmirror.NoteOutcome(ctx, rd.Name, d, rd.Fallback)
	h.countMirrorOutcome(ctx, rd.Name, rd.Table, d)
	return d
}

// countMirrorOutcome is recordMirrorRead's counting, shared with the MCP
// server's reads through the Locator (see NewHandler).
func (h *Handler) countMirrorOutcome(ctx context.Context, read, table string, d dbmirror.Decision) {
	if h == nil || h.httpMetricsState == nil {
		return
	}
	m := h.httpMetricsState
	m.recordMirrorDecision(table, d)
	m.recordReadDecision(read, d)
	if d.Use {
		m.recordStoreRead(readStateFrom(ctx).routeLabel(), read, storeMirror)
	}
}

// mirrorOwnerScope is the constraint confining a mirror read to owner's
// jobs, or every job when ownedByMe is false.
func mirrorOwnerScope(ctx context.Context, owner string, ownedByMe bool) string {
	if ownedByMe {
		return ownerKeyClause(ctx, owner)
	}
	return "true"
}
