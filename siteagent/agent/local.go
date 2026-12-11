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

// The local batch system (--batch-system local): no batch system, on a
// host whose owner chose to run jobs on it directly. The agent is the
// batch system. Each job runs as a process of its own, detached from
// the agent so that it outlives the agent's restarts, and jobs start in
// the order they were submitted as the host has the cores, memory and
// GPUs they ask for. A job's time limit is the agent's to enforce: at
// the limit it is sent SIGTERM, and SIGKILL localKillGrace later.
//
// What the agent knows of its jobs is kept in one file in its state
// directory, per host, so a restarted agent finds the jobs it started.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

const (
	// localEndedBy is what ends a local job at its limits, for messages.
	localEndedBy = "the site agent"
	// localKillGrace is how long a job has to stop after SIGTERM.
	localKillGrace = 2 * time.Minute
	// localTick is how often the agent starts waiting jobs and enforces
	// time limits, whether or not anything asks for the queue.
	localTick = 15 * time.Second
	// localKeepEnded is how long an ended job's record is kept.
	localKeepEnded = 14 * 24 * time.Hour
	// localOutName and localErrName are a job's own output and error,
	// beside the wrapper's: what the wrapper itself printed.
	localOutName = ".htcondor_batch.out"
	localErrName = ".htcondor_batch.err"
)

// Local job states, as the registry keeps them.
const (
	localPending = "PENDING"
	localRunning = "RUNNING"
	localEnded   = "ENDED"
)

// localLost is the end of a job whose process is gone with no exit
// status and that nobody stopped: the host restarted, or something
// outside HTCondor killed it.
const localLost = "LOST"

// localCapacity is what the host offers jobs.
type localCapacity struct {
	CPUs     int   `json:"cpus"`
	MemoryMB int64 `json:"memory_mb"`
	GPUs     int   `json:"gpus"`
}

// localJob is one job, as the registry keeps it.
type localJob struct {
	ID         string `json:"id"`
	Key        string `json:"key"`
	Generation int    `json:"generation"`
	Dir        string `json:"dir"`
	State      string `json:"state"`

	CPUs      int   `json:"cpus"`
	MemoryMB  int64 `json:"memory_mb,omitempty"`
	GPUs      int   `json:"gpus,omitempty"`
	WholeNode bool  `json:"whole_node,omitempty"`
	GPUIDs    []int `json:"gpu_ids,omitempty"`
	// WalltimeMinutes is the time limit; zero is none.
	WalltimeMinutes int `json:"walltime_minutes,omitempty"`

	// PID is the job's process, PGID its process group (and session),
	// and StartTicks the process's start time as /proc says, which
	// tells it from a later process given the same pid.
	PID        int    `json:"pid,omitempty"`
	PGID       int    `json:"pgid,omitempty"`
	StartTicks uint64 `json:"start_ticks,omitempty"`

	SubmittedAt time.Time `json:"submitted_at"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	EndedAt     time.Time `json:"ended_at,omitzero"`
	// Stop is why the agent stopped the job (TIMEOUT, CANCELLED) and
	// TermAt when it sent SIGTERM.
	Stop   string    `json:"stop,omitempty"`
	TermAt time.Time `json:"term_at,omitzero"`
	// End is how the job ended, as Slurm would say it: COMPLETED,
	// TIMEOUT, CANCELLED, FAILED, or localLost.
	End string `json:"end,omitempty"`
	// Error is why the job could not be started.
	Error string `json:"error,omitempty"`
	// MaxRSS is the most memory the job's processes were seen using,
	// in bytes.
	MaxRSS int64 `json:"max_rss,omitempty"`
}

// localRegistry is the file.
type localRegistry struct {
	Jobs []*localJob `json:"jobs"`
}

// localProcs are the host's processes, as the local batch system uses
// them; tests replace them.
type localProcs interface {
	// start runs dir's wrapper detached from the agent, in a session of
	// its own, and returns its pid, its process group and its start
	// ticks.
	start(dir string, env []string) (pid, pgid int, ticks uint64, err error)
	// alive reports whether pid is still the process that started at
	// ticks (any process with that pid, when ticks is zero).
	alive(pid int, ticks uint64) bool
	// signal sends sig to process group pgid.
	signal(pgid int, sig syscall.Signal) error
	// rss is the memory in use by the processes of session sid, in
	// bytes; zero when it cannot say.
	rss(sid int) int64
}

// localHost is the local batch system of one agent process: every
// runner, whichever server it serves, shares it, as they share the
// host's cores.
type localHost struct {
	path     string
	host     string
	log      *slog.Logger
	procs    localProcs
	now      func() time.Time
	capacity func() localCapacity
	// environ is the environment jobs start from, before the agent's
	// own additions; os.Environ when nil.
	environ func() []string

	mu     sync.Mutex
	loaded bool
	jobs   map[string]*localJob
	last   uint64
	// cap is the host's capacity, probed once (capOnce), outside mu: a
	// probe that hangs must not hold up the jobs.
	capOnce sync.Once
	cap     localCapacity

	tickOnce sync.Once
}

// newLocalHost returns the local batch system whose registry is in
// stateDir, for host.
func newLocalHost(stateDir, host string, log *slog.Logger, capacity func() localCapacity) *localHost {
	name := "local-batch.json"
	if host != "" {
		name = "local-batch-" + sanitizeHostFile(host) + ".json"
	}
	return &localHost{
		path:     filepath.Join(stateDir, name),
		host:     host,
		log:      log,
		procs:    hostProcs{},
		now:      time.Now,
		capacity: capacity,
		jobs:     map[string]*localJob{},
	}
}

var hostFileUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sanitizeHostFile(host string) string { return hostFileUnsafe.ReplaceAllString(host, "_") }

// run starts the ticker that starts waiting jobs and enforces limits,
// once per process.
func (h *localHost) run() {
	h.tickOnce.Do(func() {
		go func() {
			for {
				time.Sleep(localTick)
				h.lock()
				if err := h.refreshLocked(); err != nil {
					h.log.Warn("cannot follow the local jobs", "error", err)
				}
				h.mu.Unlock()
			}
		}()
	})
}

// hostCapacity is the host's capacity, probed the first time, outside
// mu. Until the first probe ends (each probe has its own timeout), every
// caller waits for it.
func (h *localHost) hostCapacity() localCapacity {
	h.capOnce.Do(func() {
		c := localCapacity{}
		if h.capacity != nil {
			c = h.capacity()
		}
		if c.CPUs < 1 {
			c.CPUs = 1
		}
		h.cap = c
	})
	return h.cap
}

// hostCapacityLocked is hostCapacity, already probed by the caller.
func (h *localHost) hostCapacityLocked() localCapacity { return h.hostCapacity() }

// lock probes the capacity, if not yet, then takes mu.
func (h *localHost) lock() {
	h.hostCapacity()
	h.mu.Lock()
}

// loadLocked reads the registry the first time it is needed. A file
// that cannot be read is an error each time, and nothing is written
// over it; one that is not a registry is set aside, and the agent starts
// a new one.
func (h *localHost) loadLocked() error {
	if h.loaded {
		return nil
	}
	raw, err := os.ReadFile(h.path)
	if errors.Is(err, os.ErrNotExist) {
		h.loaded = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the local jobs' records: %w", err)
	}
	var reg localRegistry
	if err := json.Unmarshal(raw, &reg); err != nil {
		aside := h.path + ".unreadable-" + strconv.FormatInt(h.now().Unix(), 10)
		if rerr := os.Rename(h.path, aside); rerr != nil {
			return fmt.Errorf("the local jobs' records are not readable (%w), and setting them aside failed: %w", err, rerr)
		}
		h.log.Error("the local jobs' records are not readable; set them aside, and jobs started before are not followed",
			"file", aside, "error", err)
		h.loaded = true
		return nil
	}
	h.loaded = true
	for _, j := range reg.Jobs {
		if j == nil || !batchIDPattern.MatchString(j.ID) {
			continue
		}
		h.jobs[j.ID] = j
		if n, err := strconv.ParseUint(j.ID, 10, 64); err == nil && n > h.last {
			h.last = n
		}
	}
	return nil
}

// saveLocked writes the registry, replacing the file whole.
func (h *localHost) saveLocked() {
	reg := localRegistry{Jobs: slices.Collect(maps.Values(h.jobs))}
	sort.Slice(reg.Jobs, func(i, j int) bool { return localBefore(reg.Jobs[i], reg.Jobs[j]) })
	raw, err := json.MarshalIndent(reg, "", "  ")
	if err == nil {
		err = os.MkdirAll(filepath.Dir(h.path), 0o700)
	}
	if err == nil {
		err = writeFileAtomic(h.path, raw, 0o600)
	}
	if err != nil {
		h.log.Warn("could not record the local jobs; a restarted agent would not find them", "file", h.path, "error", err)
	}
}

// localBefore is submit order.
func localBefore(a, b *localJob) bool {
	if !a.SubmittedAt.Equal(b.SubmittedAt) {
		return a.SubmittedAt.Before(b.SubmittedAt)
	}
	return a.ID < b.ID
}

// newIDLocked is a job id no job of this host has had: digits, as a
// Slurm id, rising.
func (h *localHost) newIDLocked() string {
	n := uint64(max(h.now().UnixMilli(), 0))
	if n <= h.last {
		n = h.last + 1
	}
	h.last = n
	return strconv.FormatUint(n, 10)
}

// request is what a job asks for, against what the host has: an error
// when the host could never run it.
func (h *localHost) request(d siteagent.BatchDirectives) (localJob, error) {
	c := h.hostCapacity()
	j := localJob{CPUs: d.CPUsPerNode, MemoryMB: d.MemoryMB, GPUs: d.GPUs, WholeNode: d.WholeNode,
		WalltimeMinutes: d.WalltimeMinutes}
	if d.NTasks > j.CPUs {
		j.CPUs = d.NTasks
	}
	if j.CPUs < 1 {
		j.CPUs = 1
	}
	switch {
	case d.Nodes > 1:
		return j, fmt.Errorf("the job asks for %d nodes, and this host is one: jobs run on it directly, as there is no batch system", d.Nodes)
	case j.WholeNode:
		j.CPUs, j.MemoryMB, j.GPUs = c.CPUs, c.MemoryMB, c.GPUs
	case j.CPUs > c.CPUs:
		return j, fmt.Errorf("the job asks for %d cores, and this host has %d", j.CPUs, c.CPUs)
	case c.MemoryMB > 0 && j.MemoryMB > c.MemoryMB:
		return j, fmt.Errorf("the job asks for %d MB of memory, and this host has %d MB", j.MemoryMB, c.MemoryMB)
	case j.GPUs > c.GPUs:
		return j, fmt.Errorf("the job asks for %d GPUs, and this host has %d", j.GPUs, c.GPUs)
	}
	return j, nil
}

// submit records a job to start, and starts it if the host has room. A
// job already recorded for key and generation, and not ended, is the
// one returned: a submit tried again after a crash makes no second job.
func (h *localHost) submit(j localJob) (string, error) {
	h.lock()
	defer h.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return "", err
	}
	// The same job: key, generation and directory (each server's jobs
	// have their own), ended or not.
	for _, o := range h.jobs {
		if o.Key == j.Key && o.Generation == j.Generation && o.Dir == j.Dir {
			return o.ID, nil
		}
	}
	j.ID = h.newIDLocked()
	j.State = localPending
	j.SubmittedAt = h.now()
	h.jobs[j.ID] = &j
	if err := h.refreshLocked(); err != nil {
		return "", err
	}
	// Kept even when it only waits: a restarted agent must find it.
	h.saveLocked()
	return j.ID, nil
}

// refreshLocked follows the running jobs, stops those past their time
// or cancelled, starts waiting ones the host has room for, and writes
// the registry when anything changed.
func (h *localHost) refreshLocked() error {
	if err := h.loadLocked(); err != nil {
		return err
	}
	now := h.now()
	changed := false
	for _, j := range h.jobs {
		if j.State != localRunning {
			continue
		}
		if !h.procs.alive(j.PID, j.StartTicks) {
			h.endLocked(j, now)
			changed = true
			continue
		}
		if j.Stop == "" && j.WalltimeMinutes > 0 && now.Sub(j.StartedAt) >= time.Duration(j.WalltimeMinutes)*time.Minute {
			j.Stop = "TIMEOUT"
			changed = true
		}
		if j.Stop != "" {
			changed = h.stopLocked(j, now) || changed
		}
	}
	if h.startWaitingLocked(now) {
		changed = true
	}
	for id, j := range h.jobs {
		if j.State == localEnded && now.Sub(j.EndedAt) > localKeepEnded {
			delete(h.jobs, id)
			changed = true
		}
	}
	if changed {
		h.saveLocked()
	}
	return nil
}

// stopLocked sends a job being stopped SIGTERM, then SIGKILL once its
// grace is over. It reports whether the record changed.
func (h *localHost) stopLocked(j *localJob, now time.Time) bool {
	// A process group is signalled only while the job's own process is
	// there: its pid may be another's after it ends.
	if !h.procs.alive(j.PID, j.StartTicks) {
		h.endLocked(j, now)
		return true
	}
	switch {
	case j.TermAt.IsZero():
		if err := h.procs.signal(j.PGID, syscall.SIGTERM); err != nil {
			h.log.Warn("could not signal a local job", "job", j.Key, "batch_job_id", j.ID, "error", err)
		}
		j.TermAt = now
		h.log.Info("stopping a local job", "job", j.Key, "batch_job_id", j.ID, "why", j.Stop)
		return true
	case now.Sub(j.TermAt) >= localKillGrace:
		if err := h.procs.signal(j.PGID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			h.log.Warn("could not kill a local job", "job", j.Key, "batch_job_id", j.ID, "error", err)
		}
	}
	return false
}

// endLocked records the end of a job whose process is gone.
func (h *localHost) endLocked(j *localJob, now time.Time) {
	j.State, j.EndedAt = localEnded, now
	switch {
	case j.Stop != "":
		j.End = j.Stop
	case fileExists(filepath.Join(j.Dir, siteagent.ExitStatusName)):
		j.End = "COMPLETED"
	default:
		j.End = localLost
	}
	h.log.Info("local job ended", "job", j.Key, "batch_job_id", j.ID, "end", j.End)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// startWaitingLocked starts waiting jobs in submit order while the host
// has room for the next one. One that does not fit waits, and so do
// those behind it, so a large job is not passed over forever.
func (h *localHost) startWaitingLocked(now time.Time) bool {
	var waiting []*localJob
	used := localCapacity{}
	usedGPU := map[int]bool{}
	whole := false
	for _, j := range h.jobs {
		switch j.State {
		case localPending:
			waiting = append(waiting, j)
		case localRunning:
			used.CPUs += j.CPUs
			used.MemoryMB += j.MemoryMB
			for _, g := range j.GPUIDs {
				usedGPU[g] = true
			}
			whole = whole || j.WholeNode
		}
	}
	if len(waiting) == 0 {
		return false
	}
	sort.Slice(waiting, func(a, b int) bool { return localBefore(waiting[a], waiting[b]) })
	c := h.hostCapacityLocked()
	changed := false
	for _, j := range waiting {
		running := used.CPUs > 0 || whole
		fits := !whole && used.CPUs+j.CPUs <= c.CPUs &&
			(c.MemoryMB <= 0 || used.MemoryMB+j.MemoryMB <= c.MemoryMB) &&
			len(usedGPU)+j.GPUs <= c.GPUs
		if j.WholeNode {
			fits = !running
		}
		if !fits {
			break
		}
		var gpus []int
		for g := 0; len(gpus) < j.GPUs && g < c.GPUs; g++ {
			if !usedGPU[g] {
				gpus = append(gpus, g)
			}
		}
		h.startLocked(j, gpus, now)
		changed = true
		if j.State != localRunning {
			continue
		}
		used.CPUs += j.CPUs
		used.MemoryMB += j.MemoryMB
		for _, g := range gpus {
			usedGPU[g] = true
		}
		whole = whole || j.WholeNode
	}
	return changed
}

// startLocked starts a job, or ends it as FAILED when it cannot be.
func (h *localHost) startLocked(j *localJob, gpus []int, now time.Time) {
	env := h.jobEnv(j, gpus)
	pid, pgid, ticks, err := h.procs.start(j.Dir, env)
	if err != nil {
		j.State, j.End, j.EndedAt, j.Error = localEnded, "FAILED", now, err.Error()
		h.log.Warn("could not start a local job", "job", j.Key, "batch_job_id", j.ID, "error", err)
		return
	}
	j.State, j.PID, j.PGID, j.StartTicks, j.StartedAt, j.GPUIDs = localRunning, pid, pgid, ticks, now, gpus
	h.log.Info("local job started", "job", j.Key, "batch_job_id", j.ID, "pid", pid, "cpus", j.CPUs, "gpus", gpus)
}

// jobEnv is a job's environment: the agent's, without a batch system's
// variables, with the GPUs it was given and its id.
func (h *localHost) jobEnv(j *localJob, gpus []int) []string {
	environ := os.Environ
	if h.environ != nil {
		environ = h.environ
	}
	var env []string
	for _, kv := range environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "SLURM_") || name == "CUDA_VISIBLE_DEVICES" || name == "ROCR_VISIBLE_DEVICES" {
			continue
		}
		env = append(env, kv)
	}
	ids := make([]string, len(gpus))
	for i, g := range gpus {
		ids[i] = strconv.Itoa(g)
	}
	// A job given no GPUs sees none: HTCondor's GPU discovery offers
	// those CUDA_VISIBLE_DEVICES names, when it is set.
	env = append(env, "CUDA_VISIBLE_DEVICES="+strings.Join(ids, ","),
		"HTCONDOR_SITE_AGENT_JOB_ID="+j.ID)
	return env
}

// cancel stops a job: one waiting ends at once, one running is sent
// SIGTERM, and SIGKILL after its grace. A job ended or unknown is
// already gone.
func (h *localHost) cancel(id string) error {
	h.lock()
	defer h.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return err
	}
	j := h.jobs[id]
	if j == nil {
		return nil
	}
	now := h.now()
	switch j.State {
	case localPending:
		j.State, j.End, j.EndedAt, j.Stop = localEnded, "CANCELLED", now, "CANCELLED"
	case localRunning:
		if j.Stop == "" {
			j.Stop = "CANCELLED"
		}
		h.stopLocked(j, now)
	default:
		return nil
	}
	h.saveLocked()
	return nil
}

// queue is what squeue would say of ids: those waiting or running.
func (h *localHost) queue(ids []string) (map[string]QueueEntry, error) {
	h.lock()
	defer h.mu.Unlock()
	if err := h.refreshLocked(); err != nil {
		return nil, err
	}
	out := map[string]QueueEntry{}
	for _, id := range ids {
		j := h.jobs[id]
		if j == nil {
			continue
		}
		switch j.State {
		case localPending:
			out[id] = QueueEntry{ID: id, State: "PENDING", Reason: "Resources"}
		case localRunning:
			out[id] = QueueEntry{ID: id, State: "RUNNING", Nodes: h.host, RSS: j.MaxRSS}
		}
	}
	return out, nil
}

// accounting is what sacct would say of the ended jobs of ids.
func (h *localHost) accounting(ids []string) (map[string]Accounting, error) {
	h.lock()
	defer h.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	out := map[string]Accounting{}
	for _, id := range ids {
		j := h.jobs[id]
		if j == nil || j.State != localEnded {
			continue
		}
		a := Accounting{ID: id, State: j.End, AllocCPUs: j.CPUs, ReqMemMB: j.MemoryMB, MaxRSS: -1, NodeList: h.host,
			Reason: j.Error}
		if j.MaxRSS > 0 {
			a.MaxRSS = j.MaxRSS
		}
		if !j.StartedAt.IsZero() {
			a.Elapsed = j.EndedAt.Sub(j.StartedAt).Seconds()
		} else {
			a.NodeList = ""
		}
		out[id] = a
	}
	return out, nil
}

// usage is the memory the running jobs of ids use now, in bytes, kept
// as their peak.
func (h *localHost) usage(ids []string) (map[string]int64, error) {
	h.lock()
	defer h.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, id := range ids {
		j := h.jobs[id]
		if j == nil || j.State != localRunning {
			continue
		}
		if r := h.procs.rss(j.PGID); r > j.MaxRSS {
			j.MaxRSS = r
		}
		if j.MaxRSS > 0 {
			out[id] = j.MaxRSS
		}
	}
	return out, nil
}

// localBackend is the local batch system as the job manager uses it.
type localBackend struct{ h *localHost }

func (b localBackend) name() string           { return "the local batch system" }
func (b localBackend) validID(id string) bool { return batchIDPattern.MatchString(id) }

func (b localBackend) prepare(_ context.Context, _ *os.Root, dir, key string, gen int, desc *siteagent.JobDescription) (*submission, error) {
	d := desc.Batch
	if len(d.SubmitLines) > 0 || len(d.ExtraArgs) > 0 {
		return nil, errors.New("this host has no batch system: the agent runs jobs on it directly, " +
			"so batch_extra_submit_args has nothing to pass its options to")
	}
	j, err := b.h.request(d)
	if err != nil {
		return nil, err
	}
	j.Key, j.Generation, j.Dir = key, gen, dir
	return &submission{command: []string{"local", dir + "/" + siteagent.WrapperName},
		stale: []string{siteagent.ExitStatusName, localOutName, localErrName}, local: &j}, nil
}

func (b localBackend) submit(_ context.Context, s *submission) (string, error) {
	if s.local == nil {
		return "", errors.New("the submission was not made for the local batch system")
	}
	return b.h.submit(*s.local)
}

func (b localBackend) control(_ context.Context, op, id string) error {
	if op != ctlCancel {
		return fmt.Errorf("a job that runs directly on this host cannot be %s: there is no batch system to %s it", heldWord(op), op)
	}
	return b.h.cancel(id)
}

func heldWord(op string) string {
	if op == ctlRelease {
		return "released"
	}
	return "held"
}

func (b localBackend) queue(_ context.Context, ids []string) (map[string]QueueEntry, error) {
	return b.h.queue(ids)
}

func (b localBackend) accounting(_ context.Context, ids []string) (map[string]Accounting, error) {
	return b.h.accounting(ids)
}

func (b localBackend) usage(_ context.Context, ids []string) (map[string]int64, error) {
	return b.h.usage(ids)
}

func (b localBackend) queueState(e QueueEntry) (string, string) { return queueState(e) }
func (b localBackend) endedState(s string) bool                 { return endedState(s) }
func (b localBackend) classifyEnd(f EndFacts) (string, siteagent.StatusAd) {
	f.EndedBy = localEndedBy
	if f.Acct != nil && f.Acct.State == "FAILED" && f.Acct.Reason != "" && f.ExitStatus == nil {
		// Never started: say why.
		ad := siteagent.StatusAd{JobStatus: siteagent.StatusHeld,
			HoldReason: "The site agent could not start the job: " + f.Acct.Reason + ". Releasing the job submits it again."}
		return siteagent.BatchStopped, ad
	}
	return classifyEnd(f)
}
func (b localBackend) takeEnded(string) (Accounting, bool) { return Accounting{}, false }

// localHostFor is the host's local batch system when the agent sends
// jobs to it: the one Serve made, shared by every server's runner, or
// a new one.
func (c *Config) localHostFor(ctx context.Context, p siteagent.Platform, log *slog.Logger) *localHost {
	if p.BatchSystem != siteagent.BatchSystemLocal {
		return nil
	}
	if c.local == nil {
		c.local = c.newLocalHost(ctx, p.Host, log)
	}
	return c.local
}

// newLocalHost makes the local batch system for this agent, its
// capacity read from the host's own probes the first time it is needed.
func (c *Config) newLocalHost(ctx context.Context, host string, log *slog.Logger) *localHost {
	prober := c.Prober
	return newLocalHost(c.StateDir, host, log, func() localCapacity {
		return localCapacityOf(prober.Run(context.WithoutCancel(ctx), []string{"cpu", "memory", "gpu.nvidia"}))
	})
}

// localCapacityOf is what a probe report says the host has: its cores,
// its memory, and its NVIDIA GPUs.
func localCapacityOf(r siteagent.ProbeReport) localCapacity {
	var c localCapacity
	var cpu struct {
		NCPU int `json:"ncpu"`
	}
	if p, ok := r.Probes["cpu"]; ok && p.OK && json.Unmarshal(p.Data, &cpu) == nil {
		c.CPUs = cpu.NCPU
	}
	var mem struct {
		TotalKB int64 `json:"total_kb"`
	}
	if p, ok := r.Probes["memory"]; ok && p.OK && json.Unmarshal(p.Data, &mem) == nil {
		c.MemoryMB = mem.TotalKB / 1024
	}
	var gpu struct {
		Devices []json.RawMessage `json:"devices"`
	}
	if p, ok := r.Probes["gpu.nvidia"]; ok && p.OK && json.Unmarshal(p.Data, &gpu) == nil {
		c.GPUs = len(gpu.Devices)
	}
	if c.CPUs < 1 {
		c.CPUs = runtime.NumCPU()
	}
	return c
}
