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
	"path/filepath"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// The agent's own limits on what it does to the site, whatever the
// server asks (design_notes/SITE_AGENT.md, "Being a good citizen of the
// site"). They bound what a fault, or a compromised server, can make
// one agent do to a site's scheduler. Nothing the server sends raises
// them.
const (
	// ProbeInterval is the least time between two probe runs.
	ProbeInterval = 10 * time.Minute

	// SlurmCommandTimeout is how long any Slurm command may run.
	SlurmCommandTimeout = 60 * time.Second
)

// Operations the Limiter spaces out.
const (
	OpProbe  = "probe"
	OpSqueue = "squeue"
	OpSacct  = "sacct"
	OpSstat  = "sstat"
	// OpControl is scancel and scontrol, which share one budget.
	OpControl = "control"
)

// Limits are the agent's limits on the site. A site's guidance can make
// them stricter (Limiter.Restrict); nothing makes them looser.
type Limits struct {
	ProbeInterval time.Duration
	// Submits: one per SubmitInterval, bursts of SubmitBurst, at most
	// SubmitConcurrent at once.
	SubmitInterval   time.Duration
	SubmitBurst      int
	SubmitConcurrent int
	// SqueueInterval is the least time between status cycles, each one
	// squeue for all of the agent's jobs.
	SqueueInterval time.Duration
	// SacctInterval and SacctMaxJobs bound sacct, for jobs that left
	// the queue.
	SacctInterval time.Duration
	SacctMaxJobs  int
	// SstatInterval and SstatMaxJobs bound sstat, for running jobs'
	// memory.
	SstatInterval time.Duration
	SstatMaxJobs  int
	// ControlInterval spaces scancel and scontrol calls; each call
	// takes many job ids.
	ControlInterval time.Duration
	// CommandTimeout bounds every Slurm command.
	CommandTimeout time.Duration
	// PauseMin and PauseMax bound the pause of every Slurm command
	// after one timed out or Slurm said it was busy; the pause doubles
	// from PauseMin with each such failure.
	PauseMin time.Duration
	PauseMax time.Duration
}

// DefaultLimits are the agent's limits as shipped.
func DefaultLimits() Limits {
	return Limits{
		ProbeInterval:    ProbeInterval,
		SubmitInterval:   2 * time.Second,
		SubmitBurst:      5,
		SubmitConcurrent: 2,
		SqueueInterval:   time.Minute,
		SacctInterval:    2 * time.Minute,
		SacctMaxJobs:     100,
		SstatInterval:    10 * time.Minute,
		SstatMaxJobs:     100,
		ControlInterval:  time.Second,
		CommandTimeout:   SlurmCommandTimeout,
		PauseMin:         30 * time.Second,
		PauseMax:         10 * time.Minute,
	}
}

// stricter returns l with each limit o sets made stricter where o is:
// longer intervals and pauses, smaller bursts, counts and timeouts.
// Zero fields of o change nothing.
func (l Limits) stricter(o Limits) Limits {
	longer := func(a *time.Duration, b time.Duration) {
		if b > *a {
			*a = b
		}
	}
	shorter := func(a *time.Duration, b time.Duration) {
		if b > 0 && b < *a {
			*a = b
		}
	}
	fewer := func(a *int, b int) {
		if b > 0 && b < *a {
			*a = b
		}
	}
	longer(&l.ProbeInterval, o.ProbeInterval)
	longer(&l.SubmitInterval, o.SubmitInterval)
	fewer(&l.SubmitBurst, o.SubmitBurst)
	fewer(&l.SubmitConcurrent, o.SubmitConcurrent)
	longer(&l.SqueueInterval, o.SqueueInterval)
	longer(&l.SacctInterval, o.SacctInterval)
	fewer(&l.SacctMaxJobs, o.SacctMaxJobs)
	longer(&l.SstatInterval, o.SstatInterval)
	fewer(&l.SstatMaxJobs, o.SstatMaxJobs)
	longer(&l.ControlInterval, o.ControlInterval)
	shorter(&l.CommandTimeout, o.CommandTimeout)
	longer(&l.PauseMin, o.PauseMin)
	longer(&l.PauseMax, o.PauseMax)
	return l
}

// slurmCommands are the Slurm client commands. Each one talks to
// slurmctld or slurmdbd, which every user of the cluster shares.
var slurmCommands = map[string]bool{
	"sinfo": true, "sacctmgr": true, "squeue": true, "sacct": true,
	"sbatch": true, "scancel": true, "scontrol": true, "sstat": true,
	"sshare": true, "sprio": true,
}

// commandTimeout is the limit on one run of the command named name,
// or 0 when only the caller's deadline applies.
func commandTimeout(name string) time.Duration {
	if base := filepath.Base(name); slurmCommands[base] || condorCommands[base] {
		return SlurmCommandTimeout
	}
	return 0
}

// Limiter spaces out operations that load the site: each operation
// runs at most once per its interval, submits take tokens from a
// bucket and a slot from a semaphore, and a Slurm that times out or
// says it is busy pauses every Slurm command.
type Limiter struct {
	mu     sync.Mutex
	now    func() time.Time
	limits Limits
	last   map[string]time.Time

	// The submit bucket: tokens, as of tokensAt.
	tokens   float64
	tokensAt time.Time
	// running counts submits under way; slotFree is closed and replaced
	// when one ends, to wake waiters.
	running  int
	slotFree chan struct{}

	// pausedUntil is when Slurm commands may run again; pause is the
	// length of the last pause, which the next one doubles.
	pausedUntil time.Time
	pause       time.Duration
}

// NewLimiter returns a limiter with the agent's default limits.
func NewLimiter() *Limiter { return newLimiter(DefaultLimits()) }

// NewTestingLimiter returns a limiter with l as given, looser than the
// defaults included. Only tests use it, so a job's life fits in a test.
func NewTestingLimiter(l Limits) *Limiter { return newLimiter(l) }

func newLimiter(l Limits) *Limiter {
	return &Limiter{
		now:      time.Now,
		limits:   l,
		last:     map[string]time.Time{},
		tokens:   float64(l.SubmitBurst),
		slotFree: make(chan struct{}),
	}
}

// Restrict makes the limits stricter where o says so, never looser.
func (l *Limiter) Restrict(o Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limits = l.limits.stricter(o)
	if burst := float64(l.limits.SubmitBurst); l.tokens > burst {
		l.tokens = burst
	}
}

// Limits returns the limits in force.
func (l *Limiter) Limits() Limits {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limits
}

func (l *Limiter) intervalLocked(op string) time.Duration {
	switch op {
	case OpProbe:
		return l.limits.ProbeInterval
	case OpSqueue:
		return l.limits.SqueueInterval
	case OpSacct:
		return l.limits.SacctInterval
	case OpSstat:
		return l.limits.SstatInterval
	case OpControl:
		return l.limits.ControlInterval
	}
	return 0
}

// Allow reports whether op may run now, and if so records that it
// did. When it may not, wait is how long until it may.
func (l *Limiter) Allow(op string) (ok bool, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if next := l.last[op].Add(l.intervalLocked(op)); !l.last[op].IsZero() && now.Before(next) {
		return false, next.Sub(now)
	}
	l.last[op] = now
	return true, 0
}

// Wait returns how long until op may run, without recording a run.
func (l *Limiter) Wait(op string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last[op].IsZero() {
		return 0
	}
	if d := l.last[op].Add(l.intervalLocked(op)).Sub(l.now()); d > 0 {
		return d
	}
	return 0
}

// Record notes that op ran at t, as when the last probe report is read
// back from disk at start.
func (l *Limiter) Record(op string, t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := l.now(); t.After(now) {
		// A clock that was ahead must not block probes for longer.
		t = now
	}
	if t.After(l.last[op]) {
		l.last[op] = t
	}
}

// AllowOrWait waits until op may run and records the run, or returns
// ctx's error.
func (l *Limiter) AllowOrWait(ctx context.Context, op string) error {
	for {
		ok, wait := l.Allow(op)
		if ok {
			return nil
		}
		if err := siteagent.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// Paused returns how long Slurm commands stay paused, or 0.
func (l *Limiter) Paused() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if d := l.pausedUntil.Sub(l.now()); d > 0 {
		return d
	}
	return 0
}

// WaitUnpaused waits out a pause of the Slurm commands.
func (l *Limiter) WaitUnpaused(ctx context.Context) error {
	for {
		d := l.Paused()
		if d <= 0 {
			return ctx.Err()
		}
		if err := siteagent.Sleep(ctx, d); err != nil {
			return err
		}
	}
}

// SlurmBusy pauses every Slurm command: for PauseMin the first time,
// twice the last pause each time after, up to PauseMax. It returns the
// pause.
func (l *Limiter) SlurmBusy() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.pause <= 0:
		l.pause = l.limits.PauseMin
	default:
		l.pause *= 2
	}
	if l.pause > l.limits.PauseMax {
		l.pause = l.limits.PauseMax
	}
	l.pausedUntil = l.now().Add(l.pause)
	return l.pause
}

// SlurmOK records a Slurm command that answered, so the next pause
// starts again from PauseMin.
func (l *Limiter) SlurmOK() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.now().Before(l.pausedUntil) {
		l.pause = 0
	}
}

// AcquireSubmit waits for a submit's turn: no pause, a token from the
// bucket, and a free slot. release ends the submit.
func (l *Limiter) AcquireSubmit(ctx context.Context) (release func(), err error) {
	for {
		if err := l.WaitUnpaused(ctx); err != nil {
			return nil, err
		}
		l.mu.Lock()
		now := l.now()
		lim := l.limits
		if lim.SubmitInterval > 0 && !l.tokensAt.IsZero() {
			l.tokens += float64(now.Sub(l.tokensAt)) / float64(lim.SubmitInterval)
		} else if lim.SubmitInterval <= 0 {
			l.tokens = float64(lim.SubmitBurst)
		}
		if l.tokens > float64(lim.SubmitBurst) {
			l.tokens = float64(lim.SubmitBurst)
		}
		l.tokensAt = now
		var wait time.Duration
		var slot <-chan struct{}
		switch {
		case l.running >= lim.SubmitConcurrent:
			slot = l.slotFree
		case l.tokens < 1:
			wait = time.Duration((1 - l.tokens) * float64(lim.SubmitInterval))
		default:
			l.tokens--
			l.running++
			l.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					l.mu.Lock()
					l.running--
					close(l.slotFree)
					l.slotFree = make(chan struct{})
					l.mu.Unlock()
				})
			}, nil
		}
		l.mu.Unlock()
		if slot != nil {
			select {
			case <-slot:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			continue
		}
		if err := siteagent.Sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}
