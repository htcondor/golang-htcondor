package httpserver

import (
	"context"
	"errors"
	"net/http"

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
// may be answered from it (mirrorAllowed; r is the request, and a nil r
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
	if r != nil && s.multi == nil && s.mirrorAllowed(ctx, r) == nil {
		ads, err := s.mirrorHistory(ctx, scope, opts)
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

// mirrorHistory is readHistory's mirror read. A non-nil error says why
// the mirror did not answer.
func (s *Handler) mirrorHistory(ctx context.Context, scope string, opts htcondor.HistoryQueryOptions) ([]*classad.ClassAd, error) {
	if opts.Source != htcondor.HistorySourceJobHistory {
		return nil, errors.New("only job history is read from the mirror")
	}
	if opts.Limit <= 0 || opts.Limit > dbmirror.MaxLimit {
		return nil, errors.New("an unlimited read, or one above the mirror's ceiling, stays on the schedd")
	}
	info, err := s.dbMirror.Discover(ctx)
	if err != nil {
		return nil, err
	}
	// The scan budget is the schedd's; the rest of opts is what the mirror
	// must be able to reproduce.
	gate := opts
	gate.ScanLimit = 0
	if d := dbmirror.HistoryDecision(info, &gate); !d.Use {
		s.recordMirror("history", d)
		return nil, errors.New(d.Note)
	}
	dbc, closer, _, err := s.dbMirror.Client(ctx)
	if err != nil {
		s.recordMirror("history", dbmirror.Decision{Reason: dbmirror.ReasonDialFailed, Note: err.Error()})
		return nil, err
	}
	defer closer()
	ads, _, d := dbmirror.ReadNewestHistory(ctx, dbc, scope, normalizeMirrorProjection(opts.Projection), opts.Limit)
	s.recordMirror("history", d)
	if !d.Use {
		return nil, errors.New(d.Note)
	}
	return ads, nil
}
