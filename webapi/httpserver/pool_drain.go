package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/dbrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/drainest"
	"github.com/htcondor/golang-htcondor/webapi/runtimeest"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
)

// GET /api/v1/pool/drain-estimates: for every execute node, when it
// would be empty if drained now. What the answer means lives in
// webapi/drainest; this file is where the slots and jobs come from.
//
// The answer covers every user's jobs, and any signed-in caller may
// read it, so neither read is the caller's: both run as this daemon, in
// one computation shared by everyone. The request path never reaches the
// collector or the schedd itself -- it is served the shared answer, or
// waits for one -- so there is no request whose own missing credential
// could fall back to the daemon's.
//
// The answer is refreshed ahead of need: a request finds the last answer
// and is served it at once, and one older than poolDrainSoftAge also
// starts a refresh in the background for the requests after it. Only a
// request with no answer to serve waits for a computation: the first, and
// any after the answer has passed poolDrainMaxAge (see get).
//
// Two reads per computation: the claimed slots from the collector (one
// per running job in the pool), and this access point's running jobs,
// for the runtime estimates. The jobs are read in one query rather than
// looked up by id: a schedd walks its whole queue for every query,
// whatever the constraint, so one "JobStatus == 2" walk is cheaper than
// any number of narrower ones.

const (
	// poolDrainSoftAge is the age past which a request starts a
	// background refresh. The page refreshes every 30 seconds, so a
	// viewer is served answers no older than about a minute -- this plus
	// one poll, the TTL this replaced -- without ever waiting, and an
	// open page costs at most one computation per 30 seconds. Nothing is
	// refreshed while nobody asks.
	poolDrainSoftAge = 30 * time.Second
	// poolDrainMaxAge bounds what is served as current. Past it a request
	// waits for a computation, as the first one does; one that fails
	// leaves the old answer, which the endpoint marks stale with the
	// failure (lastFailure).
	poolDrainMaxAge = 5 * time.Minute
	// poolDrainTimeout bounds one computation.
	poolDrainTimeout = 2 * time.Minute
	// poolDrainJobLimit caps the running-job read. Past it the jobs
	// left out simply have no estimate.
	poolDrainJobLimit = 200_000
)

// drainSlotSource reads slot ads from the collector.
type drainSlotSource interface {
	Slots(ctx context.Context, yield func(*classad.ClassAd)) error
}

// drainJobSource reads this access point's running jobs.
type drainJobSource interface {
	// RunningJobs yields up to limit running jobs with attrs projected,
	// and says whether there were more.
	RunningJobs(ctx context.Context, attrs []string, limit int, yield func(*classad.ClassAd)) (truncated bool, err error)
}

type collectorDrainSlots struct{ c *htcondor.Collector }

func (s collectorDrainSlots) Slots(ctx context.Context, yield func(*classad.ClassAd)) error {
	results, err := s.c.QueryAdsStream(ctx, "StartdAd", drainest.SlotConstraint, drainest.SlotProjection, 0, &htcondor.StreamOptions{})
	if err != nil {
		return err
	}
	var readErr error
	for res := range results {
		if res.Err != nil {
			readErr = res.Err
			continue
		}
		yield(res.Ad)
	}
	return readErr
}

// handlerDrainJobs reads the running jobs from the htcondordb mirror
// when it may answer, and from the schedd otherwise -- the same order
// the job-watch evaluator's queue reads use.
type handlerDrainJobs struct{ h *Handler }

func (s handlerDrainJobs) RunningJobs(ctx context.Context, attrs []string, limit int, yield func(*classad.ClassAd)) (bool, error) {
	ctx = dbmirror.WithFallbackScope(ctx)
	const constraint = "JobStatus == 2"
	seen := 0
	count := func(ad *classad.ClassAd) {
		seen++
		if seen <= limit {
			yield(ad)
		}
	}
	// Restarting is harmless: the caller keys jobs by GlobalJobId.
	restart := func() { seen = 0 }
	err := s.mirrorRunningJobs(ctx, constraint, attrs, limit+1, restart, count)
	if err == nil {
		return seen > limit, nil
	}
	if s.h.dbMirror.Enabled() {
		s.h.logger.Debug(logging.DestinationHTTP,
			"pool drain estimates: mirror unavailable for the queue, using the schedd", "error", err)
	}
	restart()
	ads, _, err := s.h.getSchedd().QueryWithOptions(ctx, constraint, &htcondor.QueryOptions{
		Limit:      limit + 1,
		Projection: attrs,
		FetchOpts:  htcondor.FetchNormal,
	})
	if err != nil {
		return false, fmt.Errorf("reading running jobs from the schedd: %w", err)
	}
	for _, ad := range ads {
		count(ad)
	}
	return seen > limit, nil
}

// mirrorRunningJobs reads the mirror's running jobs, a live-queue read
// made on this server's behalf for every user's jobs: as wire-form rows
// with the projection's closure where the mirror serves them, which the
// estimator evaluates, and as text otherwise. A row that will not decode
// fails the read, as on the schedd, rather than dropping a running job
// from the answer. restart discards what yield was handed before a retry
// on the text read.
func (s handlerDrainJobs) mirrorRunningJobs(ctx context.Context, constraint string, attrs []string, limit int,
	restart func(), yield func(*classad.ClassAd)) error {
	m, d := s.h.openMirror(ctx, mirrorRead{Name: "pool_drain.running", Table: "jobs", Fresh: freshQueue,
		Caller: serviceCaller(), Fallback: true})
	if m == nil {
		return errors.New(d.Note)
	}
	defer m.release()
	attrs = normalizeMirrorProjection(attrs)
	var badRow error
	err := dbmirror.StreamEvaluatedWire(m.Ctx(), m.DB, "jobs", constraint, attrs, limit, func(row []byte) bool {
		ad, derr := dbmirror.DecodeWireRow(row)
		if derr != nil {
			badRow = fmt.Errorf("decoding a row from the mirror's jobs table: %w: %w", errMirrorBadRow, derr)
			return false
		}
		yield(ad)
		return true
	})
	if errors.Is(err, dbrpc.ErrRawWireUnsupported) {
		restart()
		err = streamEvaluatedRows(m.Ctx(), m.DB, "jobs", constraint, attrs, limit, restart, func(row string) bool {
			ad, perr := classad.ParseOld(row)
			if perr != nil {
				badRow = fmt.Errorf("parsing a row from the mirror's jobs table: %w: %w", errMirrorBadRow, perr)
				return false
			}
			yield(ad)
			return true
		})
	}
	if err == nil {
		err = badRow
	}
	return m.result(err)
}

// poolDrain computes and caches the answer.
type poolDrain struct {
	slots drainSlotSource
	// jobs and est are nil when this access point does not estimate
	// runtimes; the answer then carries the retirement bounds alone.
	jobs drainJobSource
	est  *runtimeest.Estimator
	// accessPoint is the configured schedd name. When empty it is
	// learned from the running jobs' GlobalJobIds.
	accessPoint string
	// base is the context every computation runs under: the handler's
	// lifetime, never a request's. A background refresh ends with it.
	base func() context.Context
	// spawn runs a background refresh; the handler's tracks it, so
	// shutdown waits for it.
	spawn  func(func())
	now    func() time.Time
	logger *logging.Logger

	mu sync.Mutex
	// resp is the last answer computed, at at; nil before the first.
	resp *drainest.Response
	at   time.Time
	// inflight is closed when the computation running now ends; nil when
	// none is. There is never more than one.
	inflight  chan struct{}
	lastErr   error
	lastErrAt time.Time
	// respSpan is the span of the computation that produced resp, which
	// a request served resp without running it links to.
	respSpan trace.SpanContext
}

func newPoolDrain(slots drainSlotSource, jobs drainJobSource, est *runtimeest.Estimator, accessPoint string, logger *logging.Logger) *poolDrain {
	if est == nil {
		jobs = nil
	}
	return &poolDrain{
		slots:       slots,
		jobs:        jobs,
		est:         est,
		accessPoint: accessPoint,
		base:        context.Background,
		spawn:       func(f func()) { go f() },
		now:         time.Now,
		logger:      logger,
	}
}

// Values of pool_drain.cache on a request's pool_drain.get span.
const (
	// drainHit is an answer served as it was.
	drainHit = "hit"
	// drainRefreshing is an answer served as it was that also started a
	// background refresh.
	drainRefreshing = "refreshing"
	// drainWaited is a wait on a computation another request started.
	drainWaited = "waited"
	// drainComputed is a computation this request ran, and waited for.
	drainComputed = "computed"
)

// get returns the answer: the last one at once while it is younger than
// poolDrainMaxAge -- starting a background refresh when it is older than
// poolDrainSoftAge and none is running -- and otherwise the outcome of a
// computation, this request's own or the one already running. A
// computation that fails leaves the last answer in place, so a request
// that waited for one is served that, which the endpoint marks stale;
// only with no answer at all is the error returned. ctx bounds only the
// wait.
//
// The request's trace says which it was, as pool_drain.cache on a
// pool_drain.get span (drainHit, drainRefreshing, drainWaited,
// drainComputed). A computation this request waits for is a
// pool_drain.compute span under it, with the collector's and the mirror's
// reads under that; a background refresh is a pool_drain.compute span of
// its own trace, since the request that started it has been answered by
// then, and each links to the other. A request served an answer it did
// not compute links to the computation that produced it.
func (p *poolDrain) get(ctx context.Context) (*drainest.Response, error) {
	served, err := p.serve(ctx)
	return served.resp, err
}

// drainServed is an answer, and the computation failure that was the
// latest when it was taken, read under the same lock: a refresh that
// fails after the answer is taken is not this answer's to report.
type drainServed struct {
	resp     *drainest.Response
	failedAt time.Time
	failure  error
}

// serve is get, with the failure that goes with the answer.
func (p *poolDrain) serve(ctx context.Context) (drainServed, error) {
	ctx, span := startSpan(ctx, "pool_drain.get")
	defer span.End()
	outcome, served, link, err := p.answer(ctx)
	if span.IsRecording() {
		span.SetAttributes(attribute.String("pool_drain.cache", outcome))
		if link.IsValid() {
			span.AddLink(trace.Link{SpanContext: link})
		}
	}
	tracing.SetError(span, err)
	return served, err
}

// answer is serve without its span: the outcome, the answer, and the
// computation to link to.
func (p *poolDrain) answer(ctx context.Context) (string, drainServed, trace.SpanContext, error) {
	p.mu.Lock()
	if p.resp != nil && p.now().Sub(p.at) < poolDrainMaxAge {
		served, link := p.servedLocked(), p.respSpan
		if p.inflight != nil || p.now().Sub(p.at) < poolDrainSoftAge || p.base().Err() != nil {
			p.mu.Unlock()
			return drainHit, served, link, nil
		}
		run, started := p.beginLocked(ctx, true)
		p.mu.Unlock()
		p.spawn(run)
		return drainRefreshing, served, started, nil
	}
	if ch := p.inflight; ch != nil {
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return drainWaited, drainServed{}, trace.SpanContext{}, ctx.Err()
		}
		served, link, err := p.result()
		return drainWaited, served, link, err
	}
	run, _ := p.beginLocked(ctx, false)
	p.mu.Unlock()
	run()
	served, _, err := p.result()
	return drainComputed, served, trace.SpanContext{}, err
}

// servedLocked is the last answer and the latest failure. p.mu is held.
func (p *poolDrain) servedLocked() drainServed {
	return drainServed{resp: p.resp, failedAt: p.lastErrAt, failure: p.lastErr}
}

// result is the answer after a computation, and the span of the one that
// produced it: the last good answer, else the error that left none.
func (p *poolDrain) result() (drainServed, trace.SpanContext, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resp != nil {
		return p.servedLocked(), p.respSpan, nil
	}
	if p.lastErr != nil {
		return drainServed{}, trace.SpanContext{}, p.lastErr
	}
	return drainServed{}, trace.SpanContext{}, errors.New("the pool drain computation ended without an answer")
}

// beginLocked marks a computation in flight and returns the function that
// runs it, and its span. p.mu is held, and no computation is in flight.
//
// The computation runs as this daemon, under the handler's lifetime and
// poolDrainTimeout, and takes nothing from trigger but its span: a request
// that waits for it is its parent; a background refresh is a new trace
// linked to the request that started it.
func (p *poolDrain) beginLocked(trigger context.Context, background bool) (func(), trace.SpanContext) {
	done := make(chan struct{})
	p.inflight = done
	base := htcondor.WithDaemonCredential(p.base(), "pool drain estimates (shared by every caller)")
	cctx, cancel := context.WithTimeout(base, poolDrainTimeout)
	var span trace.Span
	if background {
		cctx, span = startLinkedRootSpan(cctx, "pool_drain.compute", trace.SpanContextFromContext(trigger))
	} else {
		cctx = trace.ContextWithSpanContext(cctx, trace.SpanContextFromContext(trigger))
		cctx, span = startSpan(cctx, "pool_drain.compute")
	}
	sc := span.SpanContext()
	return func() {
		defer close(done)
		defer cancel()
		defer span.End()
		resp, err := p.compute(cctx)
		tracing.SetError(span, err)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.inflight = nil
		if err != nil {
			p.lastErr, p.lastErrAt = err, p.now()
			if p.logger != nil {
				p.logger.Warn(logging.DestinationHTTP, "Pool drain estimates could not be computed", "error", err)
			}
			return
		}
		p.resp, p.at, p.respSpan, p.lastErr = resp, p.now(), sc, nil
	}, sc
}

// lastFailure is the most recent computation's error, if it failed.
func (p *poolDrain) lastFailure() (time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErrAt, p.lastErr
}

func (p *poolDrain) compute(ctx context.Context) (*drainest.Response, error) {
	now := p.now()
	var slots []drainest.Slot
	if err := p.slots.Slots(ctx, func(ad *classad.ClassAd) {
		slots = append(slots, drainest.SlotFromAd(ad))
	}); err != nil {
		return nil, fmt.Errorf("reading slots from the collector: %w", err)
	}

	in := drainest.Input{Now: now, Slots: slots, AccessPoint: p.accessPoint}
	var jobErr error
	if p.jobs != nil {
		jobs := make(map[string]*classad.ClassAd)
		learned := ""
		attrs := slices.Concat(runtimeest.QueryAttrs, []string{"GlobalJobId"})
		truncated, err := p.jobs.RunningJobs(ctx, attrs, poolDrainJobLimit, func(ad *classad.ClassAd) {
			gid, _ := ad.EvaluateAttrString("GlobalJobId")
			if gid == "" {
				return
			}
			jobs[gid] = ad
			if learned == "" {
				learned, _, _, _ = drainest.ParseGlobalJobID(gid)
			}
		})
		switch {
		case err != nil:
			jobErr = err
		default:
			if truncated && p.logger != nil {
				p.logger.Warn(logging.DestinationHTTP,
					"Pool drain estimates: the running-job read hit its cap; jobs past it have no estimate",
					"cap", poolDrainJobLimit)
			}
			if in.AccessPoint == "" {
				in.AccessPoint = learned
			}
			in.Estimate = func(gid string) (runtimeest.Result, bool) {
				ad, ok := jobs[gid]
				if !ok {
					return runtimeest.Result{}, false
				}
				return p.est.Estimate(runtimeest.QueryFromAd(ad, now)), true
			}
		}
	}
	resp := drainest.Compute(in)
	if jobErr != nil {
		// The retirement bounds stand without the estimates, so answer
		// with those rather than fail the whole page.
		resp.Error = "Running jobs could not be read, so there are no runtime estimates: " + jobErr.Error()
		if p.logger != nil {
			p.logger.Warn(logging.DestinationHTTP, "Pool drain estimates: running jobs could not be read", "error", jobErr)
		}
	}
	return resp, nil
}

// poolDrainService returns the shared computation, or nil when there is
// no pool to describe.
func (h *Handler) poolDrainService() *poolDrain {
	h.poolDrainOnce.Do(func() {
		if h.poolDrainVal != nil || h.collector == nil || h.multi != nil {
			return
		}
		var jobs drainJobSource = handlerDrainJobs{h: h}
		name := h.scheddName
		if s := h.getSchedd(); name == "" && s != nil {
			name = s.Name()
		}
		h.poolDrainVal = newPoolDrain(collectorDrainSlots{c: h.collector}, jobs, h.runtimeEst, name, h.logger)
		h.poolDrainVal.base = func() context.Context {
			if h.ctx != nil {
				return h.ctx
			}
			return context.Background()
		}
		h.poolDrainVal.spawn = func(f func()) {
			h.wg.Add(1)
			go func() {
				defer h.wg.Done()
				f()
			}()
		}
	})
	return h.poolDrainVal
}

// handlePoolDrainEstimates serves GET /api/v1/pool/drain-estimates.
//
// Without parameters it answers for every node, without per-job detail;
// ?machine=NAME answers for one node, with a row per running job.
func (h *Handler) handlePoolDrainEstimates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if _, needsRedirect, err := h.requireAuthentication(r); err != nil {
		if needsRedirect {
			h.redirectToLogin(w, r)
			return
		}
		h.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	if h.multi != nil {
		h.writeError(w, http.StatusNotImplemented, "Drain estimates are not available in multi-AP mode")
		return
	}
	pd := h.poolDrainService()
	if pd == nil {
		h.writeError(w, http.StatusNotImplemented, "Collector not configured")
		return
	}

	// The request's context bounds only how long this caller waits.
	served, err := pd.serve(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			h.writeError(w, http.StatusGatewayTimeout, "Drain estimates did not finish in time; try again shortly")
			return
		}
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Drain estimates could not be computed: %v", err))
		return
	}

	var out *drainest.Response
	if m := strings.TrimSpace(r.URL.Query().Get("machine")); m != "" {
		out = served.resp.ForMachine(m)
	} else {
		out = served.resp.WithoutSlots()
	}
	now := pd.now()
	out.AgeSeconds = max(0, now.Sub(out.GeneratedAt).Truncate(time.Second).Seconds())
	if served.failure != nil && served.failedAt.After(out.GeneratedAt) {
		out.Stale = true
		out.Error = "The latest refresh failed; this answer is from the last one that worked: " + served.failure.Error()
	}
	h.writeJSON(w, http.StatusOK, out)
}
