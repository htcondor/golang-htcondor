package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/PelicanPlatform/classad/dbrpc"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// The REST job and history reads are the two heaviest things this API
// asks of a schedd: condor_history scans the on-disk history file, and a
// broad job query walks the queue — both competing with scheduling and
// negotiation. When a synchronized htcondordb mirror is advertising and
// current, they are served from it instead. The freshness policy lives
// in webapi/dbmirror, shared with the MCP tools so the two surfaces
// cannot drift apart on when routing is allowed.
//
// Every path here is best-effort: any miss (no mirror, stale mirror,
// dial/query/parse error, more rows than the cap) returns ok=false and
// the caller proceeds to the schedd exactly as before.
//
// What a routed read must never do is show a caller something the
// schedd would not have. Two facts settle when that holds. Reading the
// queue and the history are both READ-level commands on the schedd
// (QUERY_JOB_ADS, QUERY_SCHEDD_HISTORY), and neither applies an
// owner filter of its own — the schedd narrows a query to one owner
// only when the CLIENT asks it to, via the MyJobs flag this daemon sets
// for a scoped request. So any caller the schedd authenticates can
// already read every job ad; there is no per-caller ACL on reads for a
// mirror read to be missing.
//
// The one thing the mirror path does bypass is the schedd handshake
// itself, and that is the invariant these functions enforce: a read is
// routed only when the schedd has accepted the caller's credential at
// READ, the level of the query the mirror is standing in for
// (mirrorReadVerified). Being identified is not enough -- a credential
// can authenticate to the schedd and still be refused every READ
// command, and an opaque access token verified by this server's own
// authorization server (tokenCache.AddValidated) has not been shown to
// the schedd at all. Without that check, a caller the schedd would have
// refused could read the queue out of the mirror instead. A request that
// cannot be verified therefore falls back to the schedd, which is
// exactly where it gets refused.
//
// Scoping is a separate matter and rides along: when the request was
// confined to one owner, the mirror read is confined the same way.

// jobsFromMirror tries to serve a live job listing from the mirror's
// "jobs" table (the mirrored job_queue.log), writing the response
// itself. owner is the identity the schedd attributes to this caller,
// scoped says whether the listing is confined to their own jobs, and r
// is the request, whose credential must pass mirrorReadVerified (see the
// package comment).
//
// Returns handled=false only while nothing has been written, so the
// caller can still fall back to the schedd; the returned Decision says
// why, which is what the caller needs to fail the request instead when
// the mirror is mandatory. Once the first row is on the wire the
// mirror owns the response, and a failure after that is reported the
// way the schedd path reports one: the JSON footer carries an "error"
// field and the array stops there. Buffering a whole result to preserve
// a fallback that a half-written response has already forfeited buys
// nothing.
//
// A paginated request is served here too, which is the point: paging a
// queue walk is the case the schedd likes least, because it re-walks
// from the top on every page. The mirror instead resumes its own scan
// from the sequence cursor the previous page returned, so page N costs
// a resume rather than another full walk, and the whole walk sees one
// consistent snapshot. Only a token the mirror itself issued is
// accepted (JobsDecision); a schedd-issued one belongs to the schedd's
// walk and is left to it.
func (s *Handler) jobsFromMirror(ctx context.Context, w http.ResponseWriter, r *http.Request, constraint string, projection []string, limit int, pageToken, owner string, scoped bool) (bool, dbmirror.Decision) {
	rd := mirrorRead{Name: "jobs.list", Table: "jobs", Fresh: freshQueue, PageToken: pageToken,
		Caller: requestCaller(r), Fallback: true}
	if owner == "" {
		// The schedd attributes this request to no one.
		rd.Caller = checkedCaller(false)
	}
	// The gate's approval is only a permission to try: the read below can
	// still fail to query. Counting it as "served" at this point made a
	// mirror that never once answered look like it was answering
	// everything. streamMirrorRows records the outcome that happened.
	m, d := s.openMirror(ctx, rd)
	if m == nil {
		return false, d
	}
	defer m.release()

	// Confine to the caller's own jobs when the request was confined.
	// scopeToOwner re-serializes the caller's constraint so it cannot
	// escape the enclosing AND; an unparseable one falls back to the
	// schedd rather than being widened. A whole-queue listing is passed
	// through as-is, which is what the schedd would have returned.
	mirrorConstraint := constraint
	if scoped {
		var err error
		if mirrorConstraint, err = scopeToActor(ctx, owner, constraint); err != nil {
			return false, m.decline(dbmirror.ReasonUnsupportedQuery,
				fmt.Sprintf("constraint cannot be owner-scoped for the mirror: %v", err))
		}
	}

	// A mirror-issued token resumes its scan; a first page starts at the
	// beginning. JobsDecision has already refused a schedd-issued one.
	var cursor dbrpc.SeqCursor
	if pageToken != "" {
		c, err := dbmirror.DecodeCursor(pageToken)
		if err != nil {
			// The token says it is ours and is not readable. Restarting
			// silently would repeat rows the caller already has, so let the
			// schedd path report it as the bad request it is.
			s.logger.Warn(logging.DestinationHTTP, "unreadable htcondordb page token", "error", err)
			return false, m.decline(dbmirror.ReasonPageToken,
				fmt.Sprintf("the mirror's page token is unreadable: %v", err))
		}
		cursor = c
	}

	return s.streamMirrorRows(w, m, mirrorConstraint, projection, limit,
		"jobs", dbmirror.Provenance(m.Info, d.Note), &cursor)
}

// historyFromMirror tries to serve a completed-job listing from the
// mirror's "history" archive, writing the response itself. constraint
// arrives already confined if the request was confined; actor is the
// identity the schedd attributes to this caller. An empty one, or a
// request whose credential fails mirrorReadVerified, keeps the read on
// the schedd (see the package comment).
//
// The archive returns matches newest first with the limit pushed down
// (ArchiveTable.QueryRawProjected), which is exactly condor_history's
// "last K" contract — so this path neither sorts nor over-fetches, and
// the keyset cursor the endpoint already accepts (before_cluster /
// before_proc) rides in the constraint. A paginated archive request is
// therefore one the mirror serves rather than declines.
func (s *Handler) historyFromMirror(ctx context.Context, w http.ResponseWriter, r *http.Request, constraint string, opts *htcondor.HistoryQueryOptions, actor string) (bool, dbmirror.Decision) {
	rd := mirrorRead{Name: "jobs.archive", Table: "history", Fresh: freshHistory, History: opts,
		Caller: requestCaller(r), Fallback: true}
	if actor == "" {
		// The schedd attributes this request to no one.
		rd.Caller = checkedCaller(false)
	}
	// A decline is final; an approval is not. See jobsFromMirror.
	m, d := s.openMirror(ctx, rd)
	if m == nil {
		return false, d
	}
	defer m.release()

	// No cursor: an archive answers "the newest K" in one shot, and the
	// endpoint's own before_cluster/before_proc cursor rides in the
	// constraint. A window on QDate or another job time is restated on
	// EnteredHistoryTime, which the archive can prune on.
	return s.streamMirrorRows(w, m, dbmirror.WithHistoryFloor(constraint), opts.Projection, opts.Limit,
		"ads", dbmirror.Provenance(m.Info, d.Note), nil)
}

// epochTable is the mirror's per-run-instance archive: every record of
// the schedd's JOB_EPOCH_HISTORY file, of every kind, in the order the
// schedd wrote them.
const epochTable = "epoch_history"

// epochRecordTypes is the EpochAdType values a read of source selects,
// as the schedd selects them from its epoch file: run instances (EPOCH)
// for the epoch source, whatever the condor_history helper defaults to
// with no -type; the transfer records for the transfer source, all three
// unless transferTypes names some. The schedd selects by the record's
// banner; it also writes the banner's name into the record as
// EpochAdType, which is what the mirror can select on.
func epochRecordTypes(source htcondor.HistoryRecordSource, transferTypes []htcondor.TransferType) []string {
	if source != htcondor.HistorySourceTransfer {
		return []string{"EPOCH"}
	}
	if len(transferTypes) == 0 {
		return []string{"INPUT", "OUTPUT", "CHECKPOINT"}
	}
	out := make([]string, 0, len(transferTypes))
	for _, t := range transferTypes {
		out = append(out, string(t))
	}
	return out
}

// epochTypeClause is the constraint selecting records of types.
func epochTypeClause(types []string) string {
	terms := make([]string, 0, len(types))
	for _, t := range types {
		terms = append(terms, "EpochAdType == "+classadStringLit(t))
	}
	return strings.Join(terms, " || ")
}

// epochsFromMirror tries to serve a run-instance or transfer listing
// (GET /api/v1/jobs/epochs, /jobs/transfers) from the mirror's
// epoch_history archive, writing the response itself. constraint arrives
// confined if the request was confined; actor is the identity the schedd
// attributes to the caller, and the request must pass the gate's
// read-verification, as for historyFromMirror.
//
// The archive streams newest first, the order of the schedd's backwards
// scan of its epoch file, with the limit pushed down; the
// before_cluster/before_proc cursor rides in the constraint. Anything the
// archive cannot reproduce stays on the schedd, as a query-shape decline:
// a 'since' stop-scan, an explicit scan_limit, a forward scan, and a
// limit the mirror would cap -- unlimited, or above its ceiling.
func (s *Handler) epochsFromMirror(ctx context.Context, w http.ResponseWriter, r *http.Request, constraint string,
	opts *htcondor.HistoryQueryOptions, scanLimitExplicit bool, actor string) (bool, dbmirror.Decision) {
	rd := mirrorRead{Name: "jobs.epochs", Table: epochTable, Fresh: freshEpochs, Caller: requestCaller(r), Fallback: true}
	if opts.Source == htcondor.HistorySourceTransfer {
		rd.Name = "jobs.transfers"
	}
	if actor == "" {
		// The schedd attributes this request to no one.
		rd.Caller = checkedCaller(false)
	}
	effLimit := dbmirror.ClampLimit(opts.Limit, dbmirror.Projected(normalizeMirrorProjection(opts.Projection)))
	shape := ""
	switch {
	case opts.Since != "":
		shape = "query uses a 'since' stop-scan the mirror cannot reproduce"
	case scanLimitExplicit && opts.ScanLimit > 0:
		shape = "query sets scan_limit (a schedd scan budget)"
	case !opts.Backwards:
		shape = "query requests a forward scan; the mirror serves newest first only"
	case opts.Limit <= 0 || opts.Limit > effLimit:
		shape = fmt.Sprintf("the mirror answers at most %d records; a larger or unlimited read stays on the schedd", effLimit)
	}
	if shape != "" {
		return false, s.skipMirror(ctx, rd, shape)
	}
	// Balanced, so the caller's constraint cannot escape the type clause
	// ANDed beside it.
	typed, err := andScope(epochTypeClause(epochRecordTypes(opts.Source, opts.TransferTypes)), constraint)
	if err != nil {
		return false, s.skipMirror(ctx, rd, fmt.Sprintf("constraint cannot be read by the mirror: %v", err))
	}
	m, d := s.openMirror(ctx, rd)
	if m == nil {
		return false, d
	}
	defer m.release()
	return s.streamMirrorRows(w, m, typed, opts.Projection, opts.Limit,
		"ads", dbmirror.Provenance(m.Info, d.Note), nil)
}

// streamMirrorRows runs one bounded read against a mirror table and
// writes the rows out as they arrive, under the JSON key the endpoint
// uses ("jobs" or "ads").
//
// It returns false only if it gave up before writing anything, which is
// the caller's signal to use the schedd. After the first row it always
// returns true: the response is committed, and any later failure is
// reported inside it.
func (s *Handler) streamMirrorRows(w http.ResponseWriter, m *mirrorLease, constraint string, projection []string, limit int, key, note string, cursor *dbrpc.SeqCursor) (bool, dbmirror.Decision) {
	ctx, dbc, table := m.Ctx(), m.DB, m.read.Table
	// The frontend's projection=* -- and the schedd's history protocol -- use "*"
	// to mean "every attribute". The mirror's raw-projection layer signals that
	// with an EMPTY projection and treats "*" as a literal attribute name, which
	// no ad carries: a "*" projection streams ads stripped to their type fields,
	// so e.g. the archive detail page (/archive/<id>, projection=*) renders
	// nothing. Translate the wildcard to the empty (all-attributes) projection so
	// the mirror answers the same ad the schedd would.
	projection = normalizeMirrorProjection(projection)
	effLimit := dbmirror.ClampLimit(limit, dbmirror.Projected(projection))

	// The rows are encoded and written to the response as they arrive, so
	// the dbrpc client span below covers that writing as well as the read.
	rows := &mirrorRowStream{h: s, w: w, table: table, key: key, limit: effLimit, note: note,
		// After normalizing, an empty projection is every attribute.
		wholeAd: len(projection) == 0}

	var err error
	if cursor != nil {
		// The paginated read: the server resumes its own ordered scan and
		// hands back where to continue, so a page costs a resume rather
		// than a re-scan and page two sees the queue as page one did.
		var page *dbrpc.SeqPage
		err = tracedRead(ctx, "QueryRawProjectedFromSeq", table, projection, rows.write, func(ctx context.Context, yield func(string) bool) error {
			var perr error
			page, perr = dbc.QueryRawProjectedFromSeqStream(ctx, table, constraint, projection, *cursor, effLimit, yield)
			return perr
		})
		switch {
		case errors.Is(err, dbrpc.ErrPaginationUnsupported):
			// A mirror too old for the opcode. Nothing has been written
			// yet on a first page, so the schedd can still answer.
			s.logger.Debug(logging.DestinationHTTP, "htcondordb mirror does not support cursor pagination; using the schedd")
			if !rows.streamed {
				return false, m.decline(dbmirror.ReasonNoPagination, "the htcondordb mirror is too old to resume a cursor")
			}
		case err == nil && page != nil:
			rows.hasMore = page.More
			if page.More {
				rows.nextToken = dbmirror.EncodeCursor(page.Next)
			}
		}
	} else {
		// One past the limit, so a full page can report whether more
		// matched without a second round trip. The extra row is not written.
		err = tracedRead(ctx, "QueryRawProject", table, projection, rows.write, func(ctx context.Context, yield func(string) bool) error {
			return dbc.QueryRawProjectStream(ctx, table, constraint, projection, effLimit+1, yield)
		})
	}

	if declined := rows.readFailed(err); declined != nil {
		return false, m.finish(*declined)
	}
	rows.finish(err)
	// The one place "served" is counted, because it is the only place it
	// is true: rows are on the wire.
	return true, m.finish(dbmirror.Decision{Use: true, Reason: dbmirror.ReasonServed, Note: note})
}

// normalizeMirrorProjection converts a wildcard projection to the empty
// projection the mirror reads as "all attributes". A projection containing "*"
// is HTCondor's "give me everything"; the mirror's raw-projection layer instead
// takes an empty list as "everything" and would treat "*" as a literal (absent)
// attribute name. Any explicit "*" therefore collapses to nil -- mixing "*"
// with named attributes is meaningless, and "all" subsumes the names anyway.
func normalizeMirrorProjection(projection []string) []string {
	for _, a := range projection {
		if a == "*" {
			return nil
		}
	}
	return projection
}

// mirrorRequiredError answers a request that the mirror declined while
// HTTP_API_DBMIRROR_REQUIRED is set. The operator asked for the load to
// stay off the access point even at the cost of availability, so the
// request fails with the reason rather than quietly becoming schedd
// load. Returns true when it wrote a response.
//
// The status separates the two kinds of decline: a query the mirror
// structurally cannot serve is the caller's to change (400), while an
// absent or lagging mirror is the deployment's problem and worth
// retrying (503).
func (s *Handler) mirrorRequiredError(w http.ResponseWriter, d dbmirror.Decision) bool {
	if d.Use || !s.dbMirror.Required() {
		return false
	}
	s.logger.Warn(logging.DestinationHTTP, "htcondordb mirror is required and declined the query",
		"reason", string(d.Reason), "detail", d.Note)
	s.writeError(w, d.Status(), fmt.Sprintf(
		"This query must be served from the htcondordb mirror (HTTP_API_DBMIRROR_REQUIRED is set) and could not be: %s", d.Note))
	return true
}

// mirrorRowStream writes one mirror result out as the rows arrive. It
// exists so streamMirrorRows can stay about *which* read to run while
// this stays about writing a response that may already be half sent.
//
// The state it carries is what makes the fallback rule decidable:
// `streamed` is the point of no return. Before the first row nothing is
// on the wire and the schedd can still answer; after it, this response
// is committed and a later failure is reported inside it, the way the
// schedd path reports one.
type mirrorRowStream struct {
	h     *Handler
	w     http.ResponseWriter
	table string
	key   string
	limit int
	note  string
	// wholeAd: rows carry every attribute, so their requests can be
	// evaluated (see annotateEvaluatedRequests).
	wholeAd bool

	written   int
	streamed  bool
	hasMore   bool
	failure   string
	nextToken string
}

// write emits one row, returning false to stop the read.
func (m *mirrorRowStream) write(row string) bool {
	if m.written >= m.limit {
		m.hasMore = true
		return false
	}
	ad, perr := classad.ParseOld(row)
	if perr != nil {
		m.failure = "unparseable row from the htcondordb mirror"
		m.h.logger.Warn(logging.DestinationHTTP, m.failure, "table", m.table, "error", perr)
		return false
	}
	// The same treatment the schedd-served rows get.
	evaluateUsageAttrs(ad)
	if m.wholeAd {
		annotateEvaluatedRequests(ad)
	}
	adJSON, jerr := json.Marshal(ad)
	if jerr != nil {
		m.failure = "could not encode a row from the htcondordb mirror"
		m.h.logger.Error(logging.DestinationHTTP, m.failure, "table", m.table, "error", jerr)
		return false
	}

	if !m.streamed {
		if !m.begin() {
			return false
		}
	} else if _, werr := m.w.Write([]byte(",")); werr != nil {
		m.failure = "write failed"
		return false
	}
	if _, werr := m.w.Write(adJSON); werr != nil {
		m.failure = "write failed"
		return false
	}
	m.written++
	if flusher, ok := m.w.(http.Flusher); ok {
		flusher.Flush()
	}
	return true
}

// begin writes the response header and opens the array. After this the
// mirror owns the response.
func (m *mirrorRowStream) begin() bool {
	m.streamed = true
	m.w.Header().Set("Content-Type", "application/json")
	m.w.WriteHeader(http.StatusOK)
	if _, werr := fmt.Fprintf(m.w, `{%q:[`, m.key); werr != nil {
		m.failure = "write failed"
		return false
	}
	return true
}

// readFailed reports the decline to return when the read failed before
// anything was written, and nil when the caller should finish the
// response. An empty result is not a failure: a complete, empty answer
// is still an answer.
func (m *mirrorRowStream) readFailed(err error) *dbmirror.Decision {
	if m.streamed || (err == nil && m.failure == "") {
		return nil
	}
	m.h.logger.Debug(logging.DestinationHTTP, "htcondordb mirror query failed before any row; using the schedd",
		"table", m.table, "error", err, "failure", m.failure)
	note, reason := m.failure, dbmirror.ReasonBadRow
	switch {
	case dbmirror.CursorExpired(err):
		// Not a failing mirror: the page token outlived the walk it continues.
		// Retrying it fails the same way, so it is the caller's to restart.
		note, reason = "the page token has expired; retry the query without a page token", dbmirror.ReasonPageTokenExpired
	case err != nil:
		note, reason = err.Error(), dbmirror.ReasonQueryFailed
	}
	return &dbmirror.Decision{Reason: reason, Note: note}
}

// finish closes the array and writes the metadata footer.
func (m *mirrorRowStream) finish(err error) {
	if !m.streamed && !m.begin() {
		m.h.logger.Error(logging.DestinationHTTP, "failed to write the mirror response header")
		return
	}
	if err != nil && m.failure == "" {
		m.failure = err.Error()
	}
	// Build the footer through the JSON encoder rather than by
	// formatting strings: the provenance note and any failure text come
	// from the mirror, and hand-quoting values into a response body is
	// how escaping bugs start. Marshal an object, then splice it in
	// after the array by dropping its opening brace.
	tail := map[string]interface{}{
		"total_returned": m.written,
		"has_more":       m.hasMore,
		"source":         "htcondordb",
		"source_note":    m.note,
	}
	if m.failure != "" {
		tail["error"] = m.failure
	}
	if m.nextToken != "" {
		tail["next_page_token"] = m.nextToken
	}
	tailJSON, mErr := json.Marshal(tail)
	if mErr != nil || len(tailJSON) < 2 {
		m.h.logger.Error(logging.DestinationHTTP, "failed to encode the mirror response footer", "error", mErr)
		tailJSON = []byte(`{"source":"htcondordb"}`)
	}
	if _, werr := m.w.Write(append([]byte("],"), tailJSON[1:]...)); werr != nil {
		m.h.logger.Error(logging.DestinationHTTP, "failed to write the mirror response footer", "error", werr)
	}
}
