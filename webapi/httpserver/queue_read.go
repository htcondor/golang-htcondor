package httpserver

import (
	"context"
	"errors"
	"slices"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// readQueue reads the jobs in the queue that scope selects, for a page
// that shows them: from the htcondordb mirror's copy of the queue when it
// may answer, else from the schedd. from says which answered (fromMirror,
// fromSchedd).
//
// The mirror answers when the gate (openMirror) lets a live-queue read
// through: the schedd has accepted the caller's credential at READ, and
// the mirror's copy of the queue is caught up and fresh. A read
// that fails falls back to the schedd whole -- nothing it read is kept --
// and the caller sees no error from it.
//
// Both stores are asked the same constraint, so scope must already be
// confined to what the caller may read; the schedd is asked with opts as
// given, FetchMyJobs and all, and the mirror evaluates scope alone. A
// scope that relied on FetchMyJobs to confine it would be the whole queue
// on the mirror. The mirror's rows carry the closure of the projection
// (mirrorEvaluatedRows), since callers evaluate what they read.
//
// What is left on the schedd:
//
//   - multi-AP mode, where the mirror this server follows is not the AP
//     the request was routed to;
//   - an unlimited read, which the mirror would cap at its own ceiling
//     without saying so;
//   - anything that acts on what it reads rather than showing it, or
//     needs to see a write it has just made. Those call the schedd
//     themselves.
//
// The schedd asked is scheddFor(ctx): the one schedd, or in multi-AP mode
// the AP the request was routed to.
//
// The mirror's reads are traced by the dbrpc client; the schedd's read
// is traced as span, so a trace shows which store answered.
func (s *Handler) readQueue(ctx context.Context, caller mirrorCaller, scope string, opts htcondor.QueryOptions, span string) (ads []*classad.ClassAd, from string, err error) {
	ctx = dbmirror.WithFallbackScope(ctx)
	limit := opts.ApplyDefaults().Limit
	if ads, err := s.mirrorQueue(ctx, caller, scope, opts.Projection, limit, span); err == nil {
		return ads, fromMirror, nil
	} else if s.dbMirror.Enabled() {
		s.logger.Debug(logging.DestinationHTTP, "queue read: the mirror could not answer; asking the schedd",
			"read", span, "error", err)
	}
	qctx, sp := startScheddSpan(ctx, span, limit)
	ads, _, err = s.scheddFor(ctx).QueryWithOptions(qctx, scope, &opts)
	endCountSpan(sp, len(ads), err)
	if err != nil {
		return nil, "", err
	}
	return ads, fromSchedd, nil
}

// mirrorQueue is readQueue's mirror read, named for its schedd span. A
// non-nil error says why the mirror did not answer.
func (s *Handler) mirrorQueue(ctx context.Context, caller mirrorCaller, scope string, projection []string, limit int, span string) ([]*classad.ClassAd, error) {
	rd := mirrorRead{Name: readName(span), Table: "jobs", Fresh: freshQueue, Caller: caller, Fallback: true}
	if !caller.consults() {
		return nil, errors.New("this read stays on the schedd")
	}
	if limit <= 0 {
		return nil, errors.New(s.skipMirror(ctx, rd, "an unlimited read stays on the schedd").Note)
	}
	if slices.Equal(projection, []string{"*"}) {
		projection = nil
	}
	m, d := s.openMirror(ctx, rd)
	if m == nil {
		return nil, errors.New(d.Note)
	}
	defer m.release()
	ads, err := mirrorEvaluatedRows(m.Ctx(), m.DB, "jobs", scope, projection, limit)
	return ads, m.result(err)
}
