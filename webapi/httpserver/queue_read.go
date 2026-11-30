package httpserver

import (
	"context"
	"net/http"
	"slices"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// readQueue reads the jobs in the queue that scope selects, for a page
// that shows them: from the htcondordb mirror's copy of the queue when it
// may answer, else from the schedd. from says which answered (fromMirror,
// fromSchedd).
//
// The mirror answers under the same two conditions lookupJob and the
// batch page apply: the caller may be answered from it (mirrorAllowed,
// which means the schedd has accepted their credential at READ), and its
// copy of the queue is caught up and fresh (mirrorQueueFresh). A read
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
func (s *Handler) readQueue(ctx context.Context, r *http.Request, scope string, opts htcondor.QueryOptions, span string) (ads []*classad.ClassAd, from string, err error) {
	limit := opts.ApplyDefaults().Limit
	if s.multi == nil && limit > 0 && s.mirrorAllowed(ctx, r) == nil && s.mirrorQueueFresh(ctx) {
		projection := opts.Projection
		if slices.Equal(projection, []string{"*"}) {
			projection = nil
		}
		ads, err := s.mirrorEvaluatedRows(ctx, "jobs", scope, projection, limit)
		if err == nil {
			return ads, fromMirror, nil
		}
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
