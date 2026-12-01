package httpserver

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// readHistory reads the newest opts.Limit job-history records that scope
// selects, newest first, for a page or a tool that shows them: from the
// htcondordb mirror's history archive when it may answer, else from the
// schedd. from says which answered (fromMirror, fromSchedd).
//
// It is readQueue for completed jobs. The mirror answers when the caller
// may be answered from it (the gate's caller check; r is the request, and a nil r
// keeps the read on the schedd) and HistoryDecision finds its history
// gap-free and inside the staleness tolerance. The read is
// dbmirror.ReadNewestHistory, the same one MCP's query_job_archive makes:
// when more records match than the limit it picks the newest by
// server-side ordering, and declines when it cannot. Any decline or error
// falls back to the schedd whole, asked with opts as given, and the
// caller sees no error from the mirror.
//
// Both stores are asked the same constraint, so scope must already be
// confined to what the caller may read.
//
// opts.ScanLimit bounds the schedd's backwards walk of its history file;
// the archive has no such walk, so it is not a reason to stay on the
// schedd. A caller that lets a user set one explicitly decides for itself
// whether to call this.
//
// What is left on the schedd:
//
//   - multi-AP mode, where the mirror this server follows is not the AP
//     the request was routed to;
//   - a source other than job history (epochs, transfers): the mirror
//     keeps every epoch-file record kind in one table, and the schedd's
//     per-source record selection is not reproduced here;
//   - a 'since' stop-scan or a forward scan, which the mirror cannot
//     reproduce (HistoryDecision);
//   - an unlimited read, or one above dbmirror.MaxLimit, which the
//     mirror would cap at its own ceiling without saying so.
//
// The mirror's rows carry the projection and not its closure, as on
// query_job_archive, so a caller that evaluates a projected expression
// over an attribute it did not project wants mirrorJob instead.
func (s *Handler) readHistory(ctx context.Context, r *http.Request, scope string, opts htcondor.HistoryQueryOptions, span string) (ads []*classad.ClassAd, from string, err error) {
	if r != nil {
		ads, err := s.mirrorHistory(ctx, r, scope, opts, span)
		if err == nil {
			return ads, fromMirror, nil
		}
		s.logger.Debug(logging.DestinationHTTP, "history read: the mirror could not answer; asking the schedd",
			"read", span, "error", err)
	}
	hctx, sp := startScheddSpan(ctx, span, opts.Limit)
	ads, err = s.scheddFor(ctx).QueryHistoryWithOptions(hctx, scope, &opts)
	endCountSpan(sp, len(ads), err)
	if err != nil {
		return nil, "", err
	}
	return ads, fromSchedd, nil
}

// mirrorHistory is readHistory's mirror read, named for its schedd span.
// A non-nil error says why the mirror did not answer.
func (s *Handler) mirrorHistory(ctx context.Context, r *http.Request, scope string, opts htcondor.HistoryQueryOptions, span string) ([]*classad.ClassAd, error) {
	// The scan budget is the schedd's; the rest of opts is what the mirror
	// must be able to reproduce.
	gate := opts
	gate.ScanLimit = 0
	rd := mirrorRead{Name: readName(span), Table: "history", Fresh: freshHistory, History: &gate,
		Caller: requestCaller(r), Fallback: true}
	if opts.Source != htcondor.HistorySourceJobHistory {
		return nil, errors.New(s.skipMirror(ctx, rd, dbmirror.ReasonUnsupportedQuery,
			"only job history is read from the mirror").Note)
	}
	if opts.Limit <= 0 || opts.Limit > dbmirror.MaxLimit {
		return nil, errors.New(s.skipMirror(ctx, rd, dbmirror.ReasonUnsupportedQuery,
			"an unlimited read, or one above the mirror's ceiling, stays on the schedd").Note)
	}
	m, d := s.openMirror(ctx, rd)
	if m == nil {
		return nil, errors.New(d.Note)
	}
	defer m.release()
	ads, _, d := dbmirror.ReadNewestHistory(m.Ctx(), m.DB, scope, normalizeMirrorProjection(opts.Projection), opts.Limit)
	m.finish(d)
	if !d.Use {
		return nil, errors.New(d.Note)
	}
	return ads, nil
}

// readName is the read name for a read whose schedd span is span:
// "schedd.query_apps" is "query_apps". The span names are constants at
// their call sites, so the read names are too.
func readName(span string) string {
	return strings.TrimPrefix(span, "schedd.")
}
