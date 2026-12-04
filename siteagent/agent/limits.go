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
	"path/filepath"
	"sync"
	"time"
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
	OpProbe = "probe"
)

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
	if slurmCommands[filepath.Base(name)] {
		return SlurmCommandTimeout
	}
	return 0
}

// Limiter spaces out operations that load the site: each operation
// runs at most once per its interval. Later phases add the batch
// commands (sbatch, squeue, sacct) to it.
type Limiter struct {
	mu       sync.Mutex
	now      func() time.Time
	interval map[string]time.Duration
	last     map[string]time.Time
}

// NewLimiter returns a limiter with the agent's default intervals.
func NewLimiter() *Limiter {
	return &Limiter{
		now:      time.Now,
		interval: map[string]time.Duration{OpProbe: ProbeInterval},
		last:     map[string]time.Time{},
	}
}

// Allow reports whether op may run now, and if so records that it
// did. When it may not, wait is how long until it may.
func (l *Limiter) Allow(op string) (ok bool, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if next := l.last[op].Add(l.interval[op]); !l.last[op].IsZero() && now.Before(next) {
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
	if d := l.last[op].Add(l.interval[op]).Sub(l.now()); d > 0 {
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
