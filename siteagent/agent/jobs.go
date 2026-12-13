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

// Remote jobs: the job tasks, and tracking the batch jobs they make.
//
// The agent keeps no state the server cannot give back. What it tracks
// in memory it learns again on start from the server's list of the
// cluster's active jobs and from each job's directory, so an agent on
// another login node takes over where the last one stopped.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// maxJobWorkers is how many job tasks run at once. Submits are bounded
// further by the Limiter.
const maxJobWorkers = 8

// sacctTries is how many sacct calls may find no record of a job that
// left the queue before the agent decides from the job's directory
// alone: a site may not keep accounting.
const sacctTries = 3

// tracked is one batch job the agent watches.
type tracked struct {
	key             string
	batchID         string
	generation      int
	inputs          []string
	outputs         siteagent.OutputSpec
	walltime        int
	memoryMB        int64
	cancelRequested bool
	// credential is the file the job's credential is kept in; empty
	// when it has none. credentialAfter is when it may next be asked
	// for after a refusal. credentialGone is set once the job's end
	// has removed it, under the job's lock: no renewal writes it back.
	credential      string
	credentialAfter time.Time
	credentialGone  bool

	// The batch job's state as squeue last showed it.
	state      string
	holdReason string
	node       string
	maxRSS     int64
	// holdCode and holdSubCode are the hold's HTCondor codes, where the
	// batch system gives them (an HTCondor pool).
	holdCode, holdSubCode int
	// leftAt is when squeue stopped showing the job; misses counts the
	// sacct calls that had no record of it. queueEnd is the end state
	// squeue showed before the job left (COMPLETED, TIMEOUT, ...), which
	// is all a site without accounting says of it.
	leftAt   time.Time
	misses   int
	queueEnd string
	// final is the update for a job that has ended; sent is the last
	// update the server accepted.
	final *siteagent.AgentJobUpdate
	sent  *siteagent.AgentJobUpdate
	// waitingSince is when the server first held back the end of a job
	// whose pod lists its outputs, for want of the list. markedAt is
	// when the job's end was marked on its pod; zero until it is.
	waitingSince, markedAt time.Time
	// serving is a finished job whose end the server has, and whose pod
	// holds its outputs until they are fetched: it is watched until its
	// clean-up, so a pod that goes first is reported.
	serving bool
}

// update is what the agent says of the job now.
func (t *tracked) update() siteagent.AgentJobUpdate {
	if t.final != nil {
		return *t.final
	}
	u := siteagent.AgentJobUpdate{Key: t.key, Generation: t.generation, State: t.state}
	u.Ad.BatchJobID = t.batchID
	switch t.state {
	case siteagent.BatchRunning:
		u.Ad.JobStatus = siteagent.StatusRunning
		u.Ad.WorkerNode = t.node
	case siteagent.BatchHeld:
		u.Ad.JobStatus = siteagent.StatusHeld
		u.Ad.HoldReason = t.holdReason
		u.Ad.HoldReasonCode, u.Ad.HoldReasonSubCode = t.holdCode, t.holdSubCode
	default:
		u.State = siteagent.BatchQueued
		u.Ad.JobStatus = siteagent.StatusIdle
	}
	if t.maxRSS > 0 {
		u.Ad.ResidentSetSize = kib(t.maxRSS)
		u.Ad.ImageSize = u.Ad.ResidentSetSize
	}
	return u
}

// keyLock serializes the tasks of one job: submit, cancel, hold,
// release and cleanup take it alone, output sends share it. cancel
// stops a submit under way.
type keyLock struct {
	mu     sync.RWMutex
	refs   int
	cancel context.CancelFunc
}

// jobManager does the job tasks and tracks the batch jobs.
type jobManager struct {
	log       *slog.Logger
	cl        *siteagent.Client
	sessionID string
	slurm     *Slurm
	// batch is the batch system jobs go to: Slurm (slurm) unless
	// useBatchSystem says otherwise.
	batch   batchBackend
	dirs    jobDirs
	limiter *Limiter
	// cache keeps inputs for the next job that has them; nil keeps
	// none. urls fetches URL inputs; nil refuses them.
	cache *Cache
	urls  *URLFetcher
	// memoryUnrecorded reports whether the probe found the queue's
	// nodes recorded with 1 MB of memory.
	memoryUnrecorded func(queue string) bool

	// local is the local batch system, shared by the process's runners;
	// nil where none was made.
	local *localHost
	// kube is the Kubernetes batch system; nil where the agent does not
	// run jobs as pods.
	kube *kubeBackend

	// noAccounting is set once sacct says the site keeps no
	// accounting, so it is not asked again.
	noAccounting atomic.Bool

	mu    sync.Mutex
	jobs  map[string]*tracked
	locks map[string]*keyLock

	// nudge wakes the status loop when a job starts being tracked.
	nudge chan struct{}
	// queue, when set, shares squeue with the process's other runners;
	// queueSeen is the last of its answers this one took.
	queue     *queueShare
	queueSeen int
	// workers counts tasks under way, so Run waits for them.
	workers sync.WaitGroup

	// sessionUp is closed, and replaced, each time the runner opens
	// its session, so a send refused while the session had lapsed can
	// wait for it to be back. sessionLapseWait bounds that wait.
	sessionMu        sync.Mutex
	sessionUp        chan struct{}
	sessionLapseWait time.Duration
}

// sessionLapseWait is how long a send waits for a lapsed session to
// be opened again: as long as the server waits for a sender.
const sessionLapseWait = 2 * time.Minute

// sessionOpened wakes the sends waiting for the session.
func (m *jobManager) sessionOpened() {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	close(m.sessionUp)
	m.sessionUp = make(chan struct{})
}

// nextSession is closed when the session is next opened.
func (m *jobManager) nextSession() <-chan struct{} {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	return m.sessionUp
}

func newJobManager(log *slog.Logger, cl *siteagent.Client, sessionID string, runner Runner, limiter *Limiter,
	base string, memoryUnrecorded func(string) bool) *jobManager {
	m := &jobManager{
		log:              log,
		cl:               cl,
		sessionID:        sessionID,
		slurm:            &Slurm{Runner: runner, Limiter: limiter},
		dirs:             jobDirs{base: base},
		limiter:          limiter,
		memoryUnrecorded: memoryUnrecorded,
		jobs:             map[string]*tracked{},
		locks:            map[string]*keyLock{},
		nudge:            make(chan struct{}, 1),
		sessionUp:        make(chan struct{}),
		sessionLapseWait: sessionLapseWait,
	}
	m.useBatchSystem(siteagent.BatchSystemSlurm)
	return m
}

func (m *jobManager) poke() {
	select {
	case m.nudge <- struct{}{}:
	default:
	}
}

// lockKey takes the job's lock, alone or shared, and returns its
// release. A submit registers its cancel there.
func (m *jobManager) lockKey(key string, shared bool) (*keyLock, func()) {
	m.mu.Lock()
	kl := m.locks[key]
	if kl == nil {
		kl = &keyLock{}
		m.locks[key] = kl
	}
	kl.refs++
	m.mu.Unlock()
	if shared {
		kl.mu.RLock()
	} else {
		kl.mu.Lock()
	}
	return kl, func() {
		if shared {
			kl.mu.RUnlock()
		} else {
			kl.mu.Unlock()
		}
		m.mu.Lock()
		kl.refs--
		if kl.refs == 0 {
			delete(m.locks, key)
		}
		m.mu.Unlock()
	}
}

// stopSubmit cancels a submit of key under way, so a cancel or cleanup
// does not wait for its inputs.
func (m *jobManager) stopSubmit(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if kl := m.locks[key]; kl != nil && kl.cancel != nil {
		kl.cancel()
	}
}

func (m *jobManager) track(t *tracked) {
	m.mu.Lock()
	if old := m.jobs[t.key]; old != nil && old.generation == t.generation && old.batchID == t.batchID {
		old.cancelRequested = old.cancelRequested || t.cancelRequested
		m.mu.Unlock()
		return
	}
	m.jobs[t.key] = t
	m.mu.Unlock()
	m.poke()
}

func (m *jobManager) untrack(key string) {
	m.mu.Lock()
	m.dropLocked(key)
	m.mu.Unlock()
}

// dropLocked stops tracking the job of key, and the batch system's
// record of its end with it. m.mu is held.
func (m *jobManager) dropLocked(key string) {
	if t := m.jobs[key]; t != nil {
		m.batch.takeEnded(t.batchID)
	}
	delete(m.jobs, key)
}

// resume reads the cluster's active jobs from the server and tracks
// those with a batch job, from the job's directory when the server
// does not know the batch id yet.
func (m *jobManager) resume(ctx context.Context) error {
	after := ""
	n := 0
	for {
		list, err := m.cl.ListJobs(ctx, after)
		if siteagent.StatusOf(err) == http.StatusNotFound {
			return nil // a server without remote jobs
		}
		if err != nil {
			return fmt.Errorf("reading the cluster's jobs: %w", err)
		}
		for _, j := range list.Jobs {
			if m.adopt(j) {
				n++
			}
		}
		if list.Next == "" || len(list.Jobs) == 0 {
			break
		}
		after = list.Next
	}
	if pb := m.pods(); pb != nil {
		n += m.resumeServing(ctx, pb)
	}
	if n > 0 {
		m.log.Info("tracking the cluster's jobs", "jobs", n)
	}
	return nil
}

func (m *jobManager) adopt(j siteagent.AgentJob) bool {
	if !siteagent.ValidJobKey(j.Key) {
		return false
	}
	t := &tracked{
		key: j.Key, batchID: j.BatchJobID, generation: j.Generation,
		inputs: j.Inputs, outputs: j.Outputs, walltime: j.WalltimeMinutes, memoryMB: j.MemoryMB,
		cancelRequested: j.CancelRequested, credential: j.Credential,
	}
	if t.batchID == "" {
		// The last agent may have submitted it and stopped before it
		// could say so.
		if root, err := m.dirs.open(j.Key, false); err == nil {
			if mk, ok := readMarker(root); ok && mk.Generation == j.Generation {
				t.batchID = mk.BatchJobID
			}
			_ = root.Close()
		}
	}
	if !m.batch.validID(t.batchID) {
		// A pod whose submit did not say so is found by the submit,
		// which the server gives again.
		return false
	}
	m.track(t)
	return true
}

// taskContext bounds a task by its lease, less a minute to report.
func taskContext(ctx context.Context, t siteagent.Task) (context.Context, context.CancelFunc) {
	if t.LeaseExpires.IsZero() {
		return context.WithCancel(ctx)
	}
	deadline := t.LeaseExpires.Add(-time.Minute)
	if floor := time.Now().Add(30 * time.Second); deadline.Before(floor) {
		deadline = floor
	}
	return context.WithDeadline(ctx, deadline)
}

// handle does one job task and returns its result.
func (m *jobManager) handle(ctx context.Context, t siteagent.Task) siteagent.TaskResult {
	ctx, cancel := taskContext(ctx, t)
	defer cancel()
	switch t.Kind {
	case siteagent.TaskJobSubmit:
		return m.submit(ctx, t)
	case siteagent.TaskJobCancel:
		return m.control(ctx, t, ctlCancel)
	case siteagent.TaskJobHold:
		return m.control(ctx, t, ctlHold)
	case siteagent.TaskJobRelease:
		return m.control(ctx, t, ctlRelease)
	case siteagent.TaskJobSendOutput:
		return m.sendOutput(ctx, t)
	case siteagent.TaskJobCleanup:
		return m.cleanup(ctx, t)
	}
	return siteagent.TaskResult{Error: fmt.Sprintf("this agent (version %s) does not do %q tasks", ReportedVersion(), t.Kind)}
}

func failed(format string, args ...any) siteagent.TaskResult {
	return siteagent.TaskResult{Error: fmt.Sprintf(format, args...)}
}

func okResult(data any) siteagent.TaskResult {
	res := siteagent.TaskResult{OK: true}
	if data != nil {
		res.Data, _ = json.Marshal(data)
	}
	return res
}

// submit makes the job's directory, brings its inputs, writes its
// wrapper and submits it. A submit repeated for a generation already
// submitted returns the batch id recorded in the directory.
func (m *jobManager) submit(ctx context.Context, t siteagent.Task) siteagent.TaskResult {
	var p siteagent.JobSubmitTask
	if err := json.Unmarshal(t.Payload, &p); err != nil {
		return failed("the submit task's payload is not valid: %v", err)
	}
	if !siteagent.ValidJobKey(p.Key) || p.Generation < 1 {
		return failed("the submit task names no valid job")
	}
	// Checked here too: the server is not trusted with the paths and
	// arguments that reach the login node.
	if err := p.Description.Validate(); err != nil {
		return failed("the job description is not valid: %v", err)
	}
	d := &p.Description

	kl, unlock := m.lockKey(p.Key, false)
	defer unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.mu.Lock()
	kl.cancel = cancel
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		kl.cancel = nil
		m.mu.Unlock()
	}()
	if pb := m.pods(); pb != nil {
		return m.submitPod(ctx, p, pb)
	}

	root, err := m.dirs.open(p.Key, true)
	if err != nil {
		return failed("%v", err)
	}
	defer func() { _ = root.Close() }()
	inputs := make([]string, 0, len(d.Inputs))
	for _, in := range d.Inputs {
		inputs = append(inputs, in.Name)
	}
	tr := &tracked{
		key: p.Key, generation: p.Generation, inputs: inputs, outputs: d.Outputs,
		walltime: d.Batch.WalltimeMinutes, memoryMB: d.Batch.MemoryMB,
	}
	if d.Credential != nil {
		tr.credential = d.Credential.Name
	}
	if mk, ok := readMarker(root); ok && mk.Generation >= p.Generation {
		tr.batchID, tr.generation = mk.BatchJobID, mk.Generation
		m.track(tr)
		m.log.Info("job already submitted", "job", p.Key, "batch_job_id", mk.BatchJobID)
		return okResult(siteagent.JobSubmitResult{BatchJobID: mk.BatchJobID, Generation: mk.Generation})
	}

	for i, in := range d.Inputs {
		var err error
		if in.URL != "" {
			err = m.fetchURL(ctx, root, i, in)
		} else {
			err = m.fetchInput(ctx, root, p.Key, i, in)
		}
		if err != nil {
			res := failed("%v", err)
			if errors.Is(err, errInputChanged) || errors.Is(err, errURLFetch) {
				res.Data, _ = json.Marshal(siteagent.JobSubmitResult{HoldReasonCode: siteagent.HoldCodeTransferInputError})
			}
			return res
		}
	}
	if err := writeRootFile(root, siteagent.WrapperName, []byte(d.Wrapper), 0o700); err != nil {
		return failed("writing the job's wrapper: %v", err)
	}
	if d.Credential != nil {
		if err := m.fetchCredential(ctx, root, p.Key, d.Credential.Name, p.Generation); err != nil {
			return failed("obtaining the job's credential from the server: %v", err)
		}
	}
	if err := m.limiter.WaitUnpaused(ctx); err != nil {
		return failed("%s was paused, and the submit's time ran out waiting: %v", m.batch.name(), err)
	}
	sub, err := m.batch.prepare(ctx, root, m.dirs.path(p.Key), p.Key, p.Generation, d)
	if err != nil {
		return failed("%v", err)
	}
	if err := writeRecord(root, jobRecord{Key: p.Key, Generation: p.Generation, Inputs: inputs, Outputs: d.Outputs,
		WalltimeMinutes: d.Batch.WalltimeMinutes, MemoryMB: d.Batch.MemoryMB,
		SubmitCommand: sub.command}); err != nil {
		return failed("writing the job's record: %v", err)
	}
	for _, stale := range sub.stale {
		_ = root.Remove(stale)
	}
	id, err := m.batch.submit(ctx, sub)
	if err != nil {
		m.log.Warn("submit failed", "job", p.Key, "error", err)
		return failed("%v", err)
	}
	if err := writeMarker(root, marker{BatchJobID: id, Generation: p.Generation, SubmittedAt: time.Now().UTC()}); err != nil {
		// The batch job exists; not recording it only costs a repeated
		// submit's idempotency, so say so and go on.
		m.log.Warn("could not record the batch id in the job's directory", "job", p.Key, "error", err)
	}
	tr.batchID = id
	m.track(tr)
	m.log.Info("job submitted", "job", p.Key, "batch_job_id", id, "generation", p.Generation)
	return okResult(siteagent.JobSubmitResult{BatchJobID: id, Generation: p.Generation})
}

// fetchURL fetches a URL input itself. URL inputs are fetched again
// for each submission: a URL names no fixed bytes, so neither the job's
// directory nor the cache can stand in for it.
func (m *jobManager) fetchURL(ctx context.Context, root *os.Root, n int, in siteagent.InputFile) error {
	if m.urls == nil {
		return fmt.Errorf("%w: input %q comes from a URL (%s), and this agent fetches no URL inputs", errURLFetch, in.Name, in.URL)
	}
	if err := m.urls.Fetch(ctx, root, n, in); err != nil {
		return err
	}
	m.log.Info("URL input fetched", "input", in.Name)
	return nil
}

// fetchInput brings one input into the job's directory, unless it is
// there already: from the cache, or from the server, which relays it
// from the access point. When the access point is slow to answer, it
// is asked again until the task's time runs out. An input that came
// from the server is added to the cache.
func (m *jobManager) fetchInput(ctx context.Context, root *os.Root, key string, n int, in siteagent.InputFile) (err error) {
	if inputMatches(root, in) {
		return nil
	}
	if m.cache != nil {
		if m.cache.Get(root, n, in) {
			m.log.Info("input taken from the cache", "job", key, "input", in.Name)
			return nil
		}
		defer func() {
			if err == nil {
				m.cache.Put(root, in)
			}
		}()
	}
	bo := backoff{max: 30 * time.Second}
	var last error
	for attempt := 1; ; attempt++ {
		ferr := m.whileSessionHeld(ctx, func() error { return m.fetchInputOnce(ctx, root, key, n, in) },
			"the session lapsed while receiving an input; asking again when the session is back", "job", key, "input", in.Name)
		if ferr == nil {
			return nil
		}
		if errors.Is(ferr, errInputChanged) || ctx.Err() != nil {
			if ctx.Err() != nil && last != nil {
				return fmt.Errorf("input %q did not arrive: %w", in.Name, last)
			}
			return ferr
		}
		last = ferr
		st := siteagent.StatusOf(ferr)
		if st >= 400 && st < 500 && st != http.StatusRequestTimeout && st != http.StatusTooManyRequests {
			return fmt.Errorf("input %q: %w", in.Name, ferr)
		}
		wait := bo.next()
		if ra := siteagent.RetryAfterOf(ferr); ra > wait {
			wait = ra
		}
		m.log.Info("input not received; asking again", "job", key, "input", in.Name, "attempt", attempt,
			"error", ferr, "retry_in", wait.Round(time.Millisecond))
		if siteagent.Sleep(ctx, wait) != nil {
			return fmt.Errorf("input %q did not arrive before the submit's time ran out: %w", in.Name, last)
		}
	}
}

func (m *jobManager) fetchInputOnce(ctx context.Context, root *os.Root, key string, n int, in siteagent.InputFile) error {
	body, size, err := m.cl.FetchInput(ctx, m.sessionID, key, n)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if size >= 0 && size != in.Size {
		return fmt.Errorf("%w: input %q should be %d bytes, and the server is sending %d. "+
			"Submit the job again with the file as it is now", errInputChanged, in.Name, in.Size, size)
	}
	return writeInput(root, n, in, body)
}

// control cancels, holds or releases the job's batch job. Cancels,
// holds and releases from many tasks go to Slurm together.
func (m *jobManager) control(ctx context.Context, t siteagent.Task, op string) siteagent.TaskResult {
	var p siteagent.JobTask
	if err := json.Unmarshal(t.Payload, &p); err != nil || !siteagent.ValidJobKey(p.Key) {
		return failed("the task names no valid job")
	}
	if op == ctlCancel {
		m.stopSubmit(p.Key)
	}
	_, unlock := m.lockKey(p.Key, false)
	defer unlock()
	id := p.BatchJobID
	m.mu.Lock()
	if tr := m.jobs[p.Key]; tr != nil {
		if id == "" {
			id = tr.batchID
		}
		if op == ctlCancel {
			tr.cancelRequested = true
		}
	}
	m.mu.Unlock()
	if id == "" {
		if root, err := m.dirs.open(p.Key, false); err == nil {
			if mk, ok := readMarker(root); ok {
				id = mk.BatchJobID
			}
			_ = root.Close()
		}
	}
	if id == "" && op == ctlCancel && m.pods() != nil {
		// A submit may have made the pod without saying so.
		if err := m.pods().removeOther(ctx, p.Key, 0); err != nil {
			return failed("removing the job's pods: %v", err)
		}
		m.untrack(p.Key)
		return okResult(nil)
	}
	if id == "" {
		if op == ctlCancel {
			return okResult(nil) // never submitted: nothing to cancel
		}
		return failed("the job has no batch job to %s", op)
	}
	if err := m.batch.control(ctx, op, id); err != nil {
		return failed("%v", err)
	}
	m.log.Info("batch job "+op+" done", "job", p.Key, "batch_job_id", id)
	if op == ctlCancel {
		m.untrack(p.Key)
	}
	return okResult(nil)
}

// sendOutput streams one output of a finished job to the server.
func (m *jobManager) sendOutput(ctx context.Context, t siteagent.Task) siteagent.TaskResult {
	var p siteagent.JobSendOutputTask
	if err := json.Unmarshal(t.Payload, &p); err != nil || !siteagent.ValidJobKey(p.Key) {
		return failed("the task names no valid job")
	}
	if err := checkJobPath(p.Output.Name); err != nil {
		return failed("%v", err)
	}
	_, unlock := m.lockKey(p.Key, true)
	defer unlock()
	root, err := m.dirs.open(p.Key, false)
	if err != nil {
		return failed("%v", err)
	}
	defer func() { _ = root.Close() }()
	err = m.sendOutputOnce(ctx, p, root)
	if err != nil {
		return failed("sending output %q: %v", p.Output.Name, err)
	}
	return okResult(nil)
}

// sendOutputOnce sends the output, again after a lapsed session.
func (m *jobManager) sendOutputOnce(ctx context.Context, p siteagent.JobSendOutputTask, root *os.Root) error {
	return m.whileSessionHeld(ctx, func() error {
		return m.cl.SendOutput(ctx, m.sessionID, p, func() (io.ReadCloser, error) { return openOutput(root, p.Output) })
	}, "the session lapsed while sending an output; sending it again when the session is back",
		"job", p.Key, "output", p.Output.Name)
}

// whileSessionHeld runs call, a transfer under this runner's session.
// A refusal for a session not holding the cluster is a moment's lapse
// -- its lease ran out before a renewal got through -- and the runner opens it
// again under the same ID while the server still waits for the file,
// so call waits for that and goes again, up to sessionLapseWait. msg
// and args are logged at each lapse.
func (m *jobManager) whileSessionHeld(ctx context.Context, call func() error, msg string, args ...any) error {
	deadline := time.NewTimer(m.sessionLapseWait)
	defer deadline.Stop()
	for {
		up := m.nextSession()
		err := call()
		if !siteagent.SessionNotHeld(err) {
			return err
		}
		m.log.Info(msg, args...)
		select {
		case <-up:
		case <-deadline.C:
			return err
		case <-ctx.Done():
			return err
		}
	}
}

// cleanup removes the job's directory, or its pods and Secrets, and
// stops tracking it.
func (m *jobManager) cleanup(ctx context.Context, t siteagent.Task) siteagent.TaskResult {
	var p siteagent.JobTask
	if err := json.Unmarshal(t.Payload, &p); err != nil || !siteagent.ValidJobKey(p.Key) {
		return failed("the task names no valid job")
	}
	m.stopSubmit(p.Key)
	_, unlock := m.lockKey(p.Key, false)
	defer unlock()
	m.untrack(p.Key)
	if pb := m.pods(); pb != nil {
		if err := pb.removeOther(ctx, p.Key, 0); err != nil {
			return failed("removing the job's pods and Secrets: %v", err)
		}
		m.log.Info("job's pods and Secrets removed", "job", p.Key)
		return okResult(nil)
	}
	if err := m.dirs.remove(p.Key); err != nil {
		return failed("removing the job's directory: %v", err)
	}
	m.log.Info("job directory removed", "job", p.Key)
	return okResult(nil)
}

// statusLoop runs the status cycles until ctx is done: one squeue for
// all tracked jobs at most every SqueueInterval, sacct for the ones
// that left the queue, sstat for running ones' memory, and one report
// of what changed.
func (m *jobManager) statusLoop(ctx context.Context) {
	if m.queue != nil {
		defer m.queue.forget(m)
	}
	for {
		wait := m.limiter.Wait(OpSqueue)
		if p := m.limiter.Paused(); p > wait {
			wait = p
		}
		if !m.busy() {
			// Nothing to watch: wait for a job, then for squeue's turn.
			select {
			case <-ctx.Done():
				return
			case <-m.nudge:
			case <-time.After(time.Minute):
			}
			continue
		}
		if siteagent.Sleep(ctx, wait) != nil {
			return
		}
		m.cycle(ctx)
		// Updates that did not reach the server are sent again in the
		// next cycle; nothing else waits here.
		if siteagent.Sleep(ctx, min(m.limiter.Limits().SqueueInterval, time.Second)) != nil {
			return
		}
	}
}

// busy reports whether any tracked job needs a cycle.
func (m *jobManager) busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.jobs {
		if t.final == nil || t.serving || !reflect.DeepEqual(t.final, t.sent) {
			return true
		}
	}
	return false
}

// cycle is one status cycle.
func (m *jobManager) cycle(ctx context.Context) {
	lim := m.limiter.Limits()
	m.mu.Lock()
	var active []*tracked
	for _, t := range m.jobs {
		if t.final == nil {
			active = append(active, t)
		}
	}
	m.mu.Unlock()
	sort.Slice(active, func(i, j int) bool { return active[i].key < active[j].key })

	if len(active) > 0 {
		ids := make([]string, 0, len(active))
		for _, t := range active {
			ids = append(ids, t.batchID)
		}
		if q, ok := m.queueStatus(ctx, ids); ok {
			m.queueCycle(ctx, active, q, lim)
		}
	} else if m.queue != nil {
		m.queue.forget(m)
	}
	if pb := m.pods(); pb != nil {
		m.podMaintenance(ctx, pb, len(active) > 0)
	}
	m.report(ctx)
}

func (m *jobManager) queueCycle(ctx context.Context, active []*tracked, q map[string]QueueEntry, lim Limits) {
	now := time.Now()
	var left, running []*tracked
	m.mu.Lock()
	for _, t := range active {
		e, in := q[t.batchID]
		st, why := "", ""
		if in {
			st, why = m.batch.queueState(e)
			if st == "" {
				t.queueEnd = firstWord(e.State)
			}
			if e.RSS > t.maxRSS {
				t.maxRSS = e.RSS
			}
		}
		if st == "" {
			if t.leftAt.IsZero() {
				t.leftAt = now
			}
			left = append(left, t)
			continue
		}
		t.leftAt, t.state, t.holdReason, t.node = time.Time{}, st, why, e.Nodes
		t.holdCode, t.holdSubCode = e.HoldCode, e.HoldSubCode
		if st == siteagent.BatchRunning {
			running = append(running, t)
		}
	}
	m.mu.Unlock()

	switch {
	case len(left) > 0 && m.noAccounting.Load():
		// sacct has said it will never know: decide from what squeue
		// showed and the jobs' directories.
		m.decideWithout(left)
	case len(left) > 0 && m.limiter.Paused() == 0:
		sort.Slice(left, func(i, j int) bool { return left[i].leftAt.Before(left[j].leftAt) })
		if len(left) > lim.SacctMaxJobs {
			left = left[:lim.SacctMaxJobs]
		}
		if ok, _ := m.limiter.Allow(OpSacct); ok {
			m.accountCycle(ctx, left)
		}
	}
	if len(running) > 0 && m.limiter.Paused() == 0 {
		if len(running) > lim.SstatMaxJobs {
			running = running[:lim.SstatMaxJobs]
		}
		if ok, _ := m.limiter.Allow(OpSstat); ok {
			ids := make([]string, 0, len(running))
			for _, t := range running {
				ids = append(ids, t.batchID)
			}
			usage, err := m.batch.usage(ctx, ids)
			if err != nil {
				m.log.Info("the memory query failed; running jobs' memory waits for the next try",
					"batch_system", m.batch.name(), "error", err)
			}
			m.mu.Lock()
			for _, t := range running {
				if r := usage[t.batchID]; r > t.maxRSS {
					t.maxRSS = r
				}
			}
			m.mu.Unlock()
		}
	}
}

// accountCycle asks sacct how the jobs that left the queue ended.
func (m *jobManager) accountCycle(ctx context.Context, left []*tracked) {
	ids := make([]string, 0, len(left))
	for _, t := range left {
		ids = append(ids, t.batchID)
	}
	acct, err := m.batch.accounting(ctx, ids)
	if errors.Is(err, errNoAccounting) {
		if !m.noAccounting.Swap(true) {
			m.log.Info("the batch system keeps no accounting; jobs that leave the queue are judged by the queue and their directories",
				"batch_system", m.batch.name(), "error", err)
		}
		m.decideWithout(left)
		return
	}
	if err != nil {
		m.log.Warn("the accounting query failed; finished jobs wait for the next try", "batch_system", m.batch.name(),
			"error", err)
		return
	}
	for _, t := range left {
		a, ok := acct[t.batchID]
		if ok && !m.batch.endedState(a.State) {
			continue // sacct has not caught up with squeue
		}
		m.mu.Lock()
		if !ok {
			t.misses++
		}
		give := ok || t.misses >= sacctTries
		m.mu.Unlock()
		if !give {
			continue
		}
		var rec *Accounting
		if ok {
			if a.MaxRSS < t.maxRSS {
				a.MaxRSS = t.maxRSS
			}
			rec = &a
		}
		m.decide(t, rec)
	}
}

// decideWithout decides the end of jobs that left the queue with no
// accounting record to go on.
func (m *jobManager) decideWithout(left []*tracked) {
	for _, t := range left {
		m.decide(t, nil)
	}
}

// decide records a job's end from sacct's record (nil when there is
// none), what squeue last showed, and its directory.
func (m *jobManager) decide(t *tracked, rec *Accounting) {
	// What the queue showed of the job's end stands in for a record.
	if a, ok := m.batch.takeEnded(t.batchID); ok && rec == nil {
		rec = &a
	}
	m.mu.Lock()
	if rec != nil && rec.MaxRSS < t.maxRSS {
		rec.MaxRSS = t.maxRSS
	}
	f := EndFacts{Acct: rec, QueueState: t.queueEnd, CancelRequested: t.cancelRequested,
		WalltimeMinutes: t.walltime, MemoryMB: t.memoryMB}
	m.mu.Unlock()
	u := m.finish(t, f)
	m.mu.Lock()
	t.final = &u
	m.mu.Unlock()
	slurmState := t.queueEnd
	if rec != nil {
		slurmState = rec.State
	}
	m.log.Info("batch job ended", "job", t.key, "batch_job_id", t.batchID, "state", u.State,
		"batch_state", slurmState, "hold_reason", u.Ad.HoldReason)
}

// endedState reports whether sacct's state is a batch job's end.
func endedState(s string) bool {
	switch s {
	case "PENDING", "RUNNING", "REQUEUED", "RESIZING", "SUSPENDED", "COMPLETING", "CONFIGURING", "":
		return false
	}
	return true
}

// finish works out a job's end from what sacct said and its directory:
// its exit status and its outputs.
func (m *jobManager) finish(t *tracked, f EndFacts) siteagent.AgentJobUpdate {
	if pb := m.pods(); pb != nil {
		return m.finishPod(t, f, pb)
	}
	root, err := m.dirs.open(t.key, false)
	if err == nil {
		defer func() { _ = root.Close() }()
		f.ExitStatus = readExitStatus(root)
		if t.credential != "" {
			m.removeCredential(root, t)
		}
	}
	state, ad := m.batch.classifyEnd(f)
	ad.BatchJobID = t.batchID
	u := siteagent.AgentJobUpdate{Key: t.key, Generation: t.generation, State: state, Ad: ad}
	if state != siteagent.BatchFinished {
		return u
	}
	if err != nil {
		u.State = siteagent.BatchStopped
		u.Ad.JobStatus = siteagent.StatusHeld
		u.Ad.HoldReason = fmt.Sprintf("The job finished, but its directory on the cluster is gone (%v).", err)
		u.Ad.HoldReasonCode = siteagent.HoldCodeTransferOutputError
		return u
	}
	skip := t.inputs
	if t.credential != "" {
		skip = append(skip[:len(skip):len(skip)], t.credential)
	}
	outs, missing, unreadable, lerr := listOutputs(root, t.outputs, skip)
	if lerr != nil {
		u.State = siteagent.BatchStopped
		u.Ad.JobStatus = siteagent.StatusHeld
		u.Ad.HoldReason = fmt.Sprintf("The job finished, but its outputs could not be listed: %v", lerr)
		u.Ad.HoldReasonCode = siteagent.HoldCodeTransferOutputError
		return u
	}
	if why := outputTrouble(missing, unreadable, "on the cluster"); why != "" {
		u.State = siteagent.BatchStopped
		u.Ad.JobStatus = siteagent.StatusHeld
		u.Ad.HoldReason = why
		u.Ad.HoldReasonCode = siteagent.HoldCodeTransferOutputError
		return u
	}
	u.Outputs = outs
	return u
}

// outputTrouble is the hold reason of a finished job whose declared
// outputs are missing, or whose outputs could not be read, where; ""
// when there are none.
func outputTrouble(missing, unreadable []string, where string) string {
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "these output files are missing "+where+": "+strings.Join(missing, ", "))
	}
	if len(unreadable) > 0 {
		parts = append(parts, "these outputs could not be read "+where+": "+strings.Join(unreadable, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return "The job finished, but " + strings.Join(parts, "; and ") + "."
}

// removeCredential removes an ended job's credential, which never comes
// back as an output. It takes the job's lock alone, so a renewal under
// way writes first and none writes after.
func (m *jobManager) removeCredential(root *os.Root, t *tracked) {
	_, unlock := m.lockKey(t.key, false)
	defer unlock()
	m.mu.Lock()
	t.credentialGone = true
	m.mu.Unlock()
	if err := root.Remove(t.credential); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Warn("removing an ended job's credential failed", "job", t.key, "error", err)
	}
}

// report sends every update the server does not have, in calls of up
// to MaxBulkStatus, and forgets the jobs the server says to.
func (m *jobManager) report(ctx context.Context) {
	m.mu.Lock()
	var updates []siteagent.AgentJobUpdate
	pb, now := m.pods(), time.Now()
	for _, t := range m.jobs {
		if pb != nil {
			m.podWaitedOut(t, pb, now)
		}
		u := t.update()
		if t.sent == nil || !reflect.DeepEqual(*t.sent, u) {
			updates = append(updates, u)
		}
	}
	m.mu.Unlock()
	sort.Slice(updates, func(i, j int) bool { return updates[i].Key < updates[j].Key })
	for len(updates) > 0 {
		batch := updates[:min(len(updates), siteagent.MaxBulkStatus)]
		updates = updates[len(batch):]
		resp, err := m.cl.ReportJobs(ctx, siteagent.JobStatusReport{SessionID: m.sessionID, Jobs: batch})
		if err != nil {
			m.log.Warn("could not report the jobs' status; trying again next cycle", "error", err)
			return
		}
		m.mu.Lock()
		for i := range batch {
			u := batch[i]
			t := m.jobs[u.Key]
			if t == nil {
				continue
			}
			if slices.Contains(resp.Waiting, u.Key) {
				// Sent again next cycle, until the pod's list is in.
				if t.waitingSince.IsZero() {
					t.waitingSince = now
				}
				continue
			}
			t.sent = &u
			if u.State == siteagent.BatchFinished && u.OutputsFromPod {
				// Its pod serves the outputs: watched until clean-up.
				t.serving = true
				continue
			}
			if u.State != siteagent.BatchQueued && u.State != siteagent.BatchRunning && u.State != siteagent.BatchHeld {
				// The server has the end; the job's directory serves its
				// outputs from here.
				m.dropLocked(u.Key)
			}
		}
		for _, k := range resp.Forget {
			m.dropLocked(k)
		}
		m.mu.Unlock()
	}
}

// trackedKeys lists the tracked jobs, for tests and logs.
func (m *jobManager) trackedKeys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.jobs))
	for k := range m.jobs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
