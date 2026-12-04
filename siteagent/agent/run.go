// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Reconnect backoff: full jitter, from 1 s up to 5 min, so agents do
// not all return at once when the server restarts.
const (
	backoffBase = time.Second
	backoffMax  = 5 * time.Minute
)

// Claim long-poll bounds, whatever the server's settings say.
const (
	defaultClaimWait = 30
	maxClaimWait     = 60
	// minClaimSpacing is the least time between two claims that came
	// back empty, so a server answering at once cannot make the agent
	// spin.
	minClaimSpacing = time.Second
)

// ProbeTaskData is the Data of a probe task's result. The report
// itself goes to PathAgentProbe, whose limit is larger than a task
// result's.
type ProbeTaskData struct {
	GeneratedAt time.Time `json:"generated_at"`
	// Fresh is false when the probes ran too recently to run again
	// and the last report was sent instead.
	Fresh bool   `json:"fresh"`
	Note  string `json:"note,omitempty"`
}

// backoff is exponential backoff with full jitter.
type backoff struct {
	n   int
	max time.Duration
}

func (b *backoff) next() time.Duration {
	ceil := b.max
	if ceil <= 0 {
		ceil = backoffMax
	}
	if b.n < 30 {
		if d := backoffBase << b.n; d < ceil {
			ceil = d
		}
	}
	b.n++
	return time.Duration(rand.Int64N(int64(ceil)) + 1) //nolint:gosec // jitter, not a secret
}

func (b *backoff) reset() { b.n = 0 }

type runner struct {
	cfg       Config
	log       *slog.Logger
	cl        *siteagent.Client
	sessionID string
	platform  siteagent.Platform

	// mu guards claimWait and platform, which the session's renewals
	// and the probes change.
	mu        sync.Mutex
	claimWait int

	// probeMu serializes probe runs; last is the newest report and
	// lastPosted whether the server has it.
	probeMu     sync.Mutex
	last        *siteagent.ProbeReport
	lastPosted  bool
	probeWanted chan struct{}
}

// Run is the agent's main loop. It opens a session, renews it, and
// claims and does tasks, reconnecting with backoff when the server is
// away, until ctx is done (nil) or the agent must stop: another agent
// holds the cluster (*ConflictError), or the server no longer accepts
// the agent (siteagent.ErrReauthRequired, ErrNotEnrolled,
// ErrCredentialsReplaced). sessionID continues a session enroll
// opened; empty starts a new one.
func Run(ctx context.Context, cfg Config, sessionID string) error {
	cfg.defaults()
	entry, err := cfg.Store.Load(cfg.Server)
	if err != nil {
		return err
	}
	if entry == nil {
		return fmt.Errorf("%w (%s); run: %s enroll --server %s", ErrNotEnrolled, cfg.Server, commandName, cfg.Server)
	}
	if sessionID == "" {
		sessionID = NewSessionID()
	}
	r := &runner{
		cfg:         cfg,
		log:         cfg.Logger,
		cl:          cfg.client(),
		sessionID:   sessionID,
		claimWait:   defaultClaimWait,
		probeWanted: make(chan struct{}, 1),
	}
	r.cl.Tokens = cfg.tokenSource(r.cl, nil, siteagent.Token{RefreshToken: entry.RefreshToken})
	r.platform = cfg.Prober.Platform(ctx)
	if last := cfg.loadProbeReport(); last != nil {
		r.last = last
		r.lastPosted = true
		cfg.Limiter.Record(OpProbe, last.GeneratedAt)
	}
	r.log.Info("agent starting", "server", cfg.Server, "cluster", entry.Cluster,
		"version", ReportedVersion(), "host", r.platform.Host, "batch_system", r.platform.BatchSystem)

	// The worker stops with Run, whichever way Run ends.
	wctx, stopWorker := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.probeWorker(wctx)
	}()
	defer wg.Wait()
	defer stopWorker()

	bo := backoff{max: cfg.backoffMax}
	for {
		opened, err := r.connect(ctx)
		if ctx.Err() != nil {
			r.log.Info("agent stopping")
			return nil
		}
		if fatal(err) {
			return err
		}
		if opened {
			bo.reset()
		}
		wait := bo.next()
		if ra := siteagent.RetryAfterOf(err); ra > wait {
			wait = ra
		}
		r.log.Warn("lost the connection to the server; trying again", "error", err, "retry_in", wait.Round(time.Millisecond))
		if siteagent.Sleep(ctx, wait) != nil {
			r.log.Info("agent stopping")
			return nil
		}
	}
}

func (r *runner) sessionRequest() siteagent.SessionRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return siteagent.SessionRequest{SessionID: r.sessionID, Platform: r.platform}
}

// connect opens the session and serves it until it breaks. opened
// says whether the session was opened, which resets the backoff.
func (r *runner) connect(ctx context.Context) (opened bool, err error) {
	sr, err := r.cl.Session(ctx, r.sessionRequest())
	if err != nil {
		return false, classify(err)
	}
	r.log.Info("session open", "cluster", sr.Cluster, "owner", sr.Owner,
		"lease_seconds", sr.LeaseSeconds, "session", r.sessionID)
	if err := r.cfg.Store.SetIdentity(r.cfg.Server, sr.Cluster, sr.Owner); err != nil {
		r.log.Warn("could not record the cluster name with the credentials", "error", err)
	}
	r.applySettings(sr.Settings)

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- r.renewLoop(cctx, sr) }()
	go func() { errc <- r.claimLoop(cctx) }()
	err = <-errc
	cancel()
	<-errc
	return true, classify(err)
}

func (r *runner) applySettings(s siteagent.Settings) {
	w := s.ClaimWaitSeconds
	if w <= 0 {
		w = defaultClaimWait
	}
	if w > maxClaimWait {
		w = maxClaimWait
	}
	r.mu.Lock()
	r.claimWait = w
	r.mu.Unlock()
	if s.ProbeRequested {
		select {
		case r.probeWanted <- struct{}{}:
		default: // one is already pending
		}
	}
}

func renewInterval(sr *siteagent.SessionResponse) time.Duration {
	d := time.Duration(sr.RenewSeconds) * time.Second
	if d <= 0 {
		d = time.Duration(sr.LeaseSeconds) * time.Second / 3
	}
	if d <= 0 {
		d = 30 * time.Second
	}
	if d < time.Second {
		d = time.Second
	}
	return d
}

func (r *runner) renewLoop(ctx context.Context, sr *siteagent.SessionResponse) error {
	interval := renewInterval(sr)
	for {
		if err := siteagent.Sleep(ctx, interval); err != nil {
			return err
		}
		next, err := r.cl.Session(ctx, r.sessionRequest())
		if err != nil {
			return fmt.Errorf("renewing the session: %w", err)
		}
		r.log.Debug("session renewed", "lease_seconds", next.LeaseSeconds)
		r.applySettings(next.Settings)
		interval = renewInterval(next)
	}
}

func (r *runner) claimLoop(ctx context.Context) error {
	for {
		r.mu.Lock()
		wait := r.claimWait
		r.mu.Unlock()
		start := time.Now()
		cctx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second+30*time.Second)
		resp, err := r.cl.Claim(cctx, siteagent.ClaimRequest{
			SessionID:   r.sessionID,
			Kinds:       []string{siteagent.TaskProbe},
			Max:         1,
			WaitSeconds: wait,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("claiming tasks: %w", err)
		}
		for _, t := range resp.Tasks {
			if err := r.handle(ctx, t); err != nil {
				return err
			}
		}
		if len(resp.Tasks) == 0 {
			if err := siteagent.Sleep(ctx, minClaimSpacing-time.Since(start)); err != nil {
				return err
			}
		}
	}
}

// handle does one task and posts its result. The error is one that
// ends the connection; a task that fails is reported in its result.
func (r *runner) handle(ctx context.Context, t siteagent.Task) error {
	log := r.log.With("task", t.ID, "kind", t.Kind, "attempt", t.Attempt)
	log.Info("task claimed")
	var res siteagent.TaskResult
	switch t.Kind {
	case siteagent.TaskProbe:
		var err error
		res, err = r.probeTask(ctx, t)
		if err != nil {
			return err
		}
	default:
		res = siteagent.TaskResult{Error: fmt.Sprintf("this agent (version %s) does not do %q tasks", ReportedVersion(), t.Kind)}
	}
	res.SessionID = r.sessionID
	if err := r.postResult(ctx, t.ID, res); err != nil {
		return err
	}
	log.Info("task done", "ok", res.OK, "error", res.Error)
	return nil
}

// postResult sends a result until the server takes it. A refusal
// other than a transient one (the task is no longer this session's,
// say) drops it: sending it again would not change the answer.
func (r *runner) postResult(ctx context.Context, id string, res siteagent.TaskResult) error {
	bo := backoff{max: r.cfg.backoffMax}
	for {
		err := r.cl.PostResult(ctx, id, res)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if fatal(classify(err)) || errors.Is(err, siteagent.ErrReauthRequired) {
			return err
		}
		st := siteagent.StatusOf(err)
		if st >= 400 && st < 500 && st != http.StatusRequestTimeout && st != http.StatusTooManyRequests {
			r.log.Warn("the server refused a task result; dropping it", "task", id, "error", err)
			return nil
		}
		wait := bo.next()
		if ra := siteagent.RetryAfterOf(err); ra > wait {
			wait = ra
		}
		r.log.Warn("could not send a task result; trying again", "task", id, "error", err, "retry_in", wait.Round(time.Millisecond))
		if err := siteagent.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// probeTask runs the probes, within the probe limit, and sends the
// report. The error is one that ends the connection.
func (r *runner) probeTask(ctx context.Context, t siteagent.Task) (siteagent.TaskResult, error) {
	var pt siteagent.ProbeTask
	if len(t.Payload) > 0 && string(t.Payload) != "null" {
		if err := json.Unmarshal(t.Payload, &pt); err != nil {
			return siteagent.TaskResult{Error: "the probe task's payload is not valid: " + err.Error()}, nil
		}
	}
	report, fresh := r.probe(ctx, pt.Names)
	if report == nil {
		return siteagent.TaskResult{Error: "the probes are running already; ask again in a few minutes"}, nil
	}
	data := ProbeTaskData{GeneratedAt: report.GeneratedAt, Fresh: fresh}
	if !fresh {
		data.Note = fmt.Sprintf("The probes ran at %s, and this agent runs them at most every %s, so this is that report.",
			report.GeneratedAt.UTC().Format(time.RFC3339), ProbeInterval)
	}
	if err := r.postProbe(ctx, report); err != nil {
		if fatal(classify(err)) {
			return siteagent.TaskResult{}, err
		}
		return siteagent.TaskResult{Error: "sending the probe report: " + err.Error()}, nil
	}
	b, _ := json.Marshal(data)
	return siteagent.TaskResult{OK: true, Data: b}, nil
}

// probe runs the named probes if the probe limit allows, and returns
// the report and whether it is new. Otherwise it returns the last
// report, which is nil only while the first run is still going.
func (r *runner) probe(ctx context.Context, names []string) (*siteagent.ProbeReport, bool) {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if ok, wait := r.cfg.Limiter.Allow(OpProbe); !ok {
		r.log.Info("probes ran recently; sending the last report", "next_allowed_in", wait.Round(time.Second))
		return r.last, false
	}
	r.log.Info("running probes", "names", names)
	rep := r.cfg.Prober.Run(ctx, names)
	if len(names) > 0 && r.last != nil {
		// Keep the probes not asked for, so the server's copy of the
		// report does not lose them.
		merged := *r.last
		merged.Probes = map[string]siteagent.ProbeResult{}
		for k, v := range r.last.Probes {
			merged.Probes[k] = v
		}
		for k, v := range rep.Probes {
			merged.Probes[k] = v
		}
		merged.GeneratedAt, merged.Platform = rep.GeneratedAt, rep.Platform
		fitReport(&merged)
		rep = merged
	}
	r.mu.Lock()
	r.platform = rep.Platform
	r.mu.Unlock()
	r.last = &rep
	r.lastPosted = false
	r.cfg.saveProbeReport(rep)
	return r.last, true
}

func (r *runner) postProbe(ctx context.Context, rep *siteagent.ProbeReport) error {
	if err := r.cl.PostProbe(ctx, *rep); err != nil {
		return err
	}
	r.probeMu.Lock()
	if r.last == rep {
		r.lastPosted = true
	}
	r.probeMu.Unlock()
	return nil
}

// probeWorker sends a fresh probe report when the server's settings ask
// for one, waiting out the probe limit if it must. Requests that come
// while one is pending are the same request.
func (r *runner) probeWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.probeWanted:
		}
		for {
			r.probeMu.Lock()
			wait := r.cfg.Limiter.Wait(OpProbe)
			last, posted := r.last, r.lastPosted
			r.probeMu.Unlock()
			if wait <= 0 {
				break
			}
			if last != nil && !posted {
				if err := r.postProbe(ctx, last); err != nil {
					r.log.Warn("could not send the probe report", "error", err)
				}
			}
			r.log.Info("the server asked for a fresh probe report; the probes ran recently, so they run again later",
				"in", wait.Round(time.Second))
			if siteagent.Sleep(ctx, wait) != nil {
				return
			}
		}
		rep, fresh := r.probe(ctx, nil)
		if rep == nil || ctx.Err() != nil {
			continue
		}
		if err := r.postProbe(ctx, rep); err != nil {
			r.log.Warn("could not send the probe report", "error", err)
		} else {
			r.log.Info("probe report sent", "fresh", fresh)
		}
	}
}
