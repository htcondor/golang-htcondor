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
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A Slurm that times out or says it is busy pauses every Slurm command:
// 30 seconds, doubling to 10 minutes, back to 30 after one answers.
func TestSlurmPauseBackoff(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	l := NewLimiter()
	l.now = func() time.Time { return now }
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		10 * time.Minute, 10 * time.Minute}
	for i, w := range want {
		if got := l.SlurmBusy(); got != w {
			t.Fatalf("pause %d: %v, want %v", i, got, w)
		}
		if p := l.Paused(); p != w {
			t.Fatalf("paused %v after pause %d", p, i)
		}
	}
	// An answer while paused (a command already under way) does not
	// reset the doubling; one after the pause does.
	l.SlurmOK()
	if got := l.SlurmBusy(); got != 10*time.Minute {
		t.Fatalf("pause after an answer during the pause: %v", got)
	}
	now = now.Add(11 * time.Minute)
	if l.Paused() != 0 {
		t.Fatal("still paused after the pause")
	}
	l.SlurmOK()
	if got := l.SlurmBusy(); got != 30*time.Second {
		t.Fatalf("pause after Slurm answered again: %v", got)
	}
}

// Every command stops while Slurm is paused; a timeout and the busy
// messages start the pause.
func TestSlurmCommandsPause(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer func(ctx context.Context) (string, error)
	}{
		{"timeout", func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}},
		{"socket timed out", func(context.Context) (string, error) {
			return "squeue: error: slurm_load_jobs error: Socket timed out on send/recv operation", errors.New("exit status 1")
		}},
		{"resource temporarily unavailable", func(context.Context) (string, error) {
			return "sbatch: error: Batch job submission failed: Resource temporarily unavailable", errors.New("exit status 1")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			lim := DefaultLimits()
			lim.CommandTimeout = 50 * time.Millisecond
			l := newLimiter(lim)
			var calls atomic.Int32
			s := &Slurm{Runner: ctxRunner{func(ctx context.Context) ([]byte, []byte, error) {
				calls.Add(1)
				e, err := c.answer(ctx)
				return nil, []byte(e), err
			}}, Limiter: l}
			_, err := s.Queue(t.Context(), []string{"1"})
			if !errors.Is(err, errSlurmBusy) || !strings.Contains(err.Error(), "pausing Slurm commands for 30s") {
				t.Fatalf("first command: %v", err)
			}
			if l.Paused() <= 0 {
				t.Fatal("not paused")
			}
			for _, try := range []func() error{
				func() error { _, err := s.Queue(t.Context(), []string{"1"}); return err },
				func() error { _, err := s.Accounting(t.Context(), []string{"1"}); return err },
				func() error { _, err := s.Usage(t.Context(), []string{"1"}); return err },
				func() error { _, _, err := s.run(t.Context(), "sbatch", "x"); return err },
			} {
				if err := try(); !errors.Is(err, errSlurmPaused) {
					t.Fatalf("a command during the pause: %v", err)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("%d commands reached Slurm", calls.Load())
			}
		})
	}
	// A plain failure is not a reason to pause.
	l := NewLimiter()
	s := &Slurm{Runner: ctxRunner{func(context.Context) ([]byte, []byte, error) {
		return nil, []byte("sbatch: error: invalid partition specified: x"), errors.New("exit status 1")
	}}, Limiter: l}
	if _, _, err := s.run(t.Context(), "sbatch"); err == nil || errors.Is(err, errSlurmBusy) || l.Paused() != 0 {
		t.Fatalf("an ordinary refusal: %v, paused %v", err, l.Paused())
	}
}

type ctxRunner struct {
	fn func(ctx context.Context) ([]byte, []byte, error)
}

func (ctxRunner) LookPath(name string) (string, error) { return "/usr/bin/" + name, nil }
func (r ctxRunner) Run(ctx context.Context, _ string, _ ...string) ([]byte, []byte, error) {
	return r.fn(ctx)
}

// A site's guidance makes the limits stricter and never looser.
func TestLimitsRestrict(t *testing.T) {
	l := NewLimiter()
	l.Restrict(Limits{SqueueInterval: 5 * time.Minute, SacctMaxJobs: 20, SubmitBurst: 1, CommandTimeout: 30 * time.Second})
	l.Restrict(Limits{SqueueInterval: time.Second, SacctInterval: time.Second, SacctMaxJobs: 1000, SubmitBurst: 50,
		SubmitConcurrent: 100, ControlInterval: time.Millisecond, CommandTimeout: time.Hour, PauseMin: time.Second, PauseMax: time.Second})
	got := l.Limits()
	d := DefaultLimits()
	if got.SqueueInterval != 5*time.Minute || got.SacctInterval != d.SacctInterval || got.SacctMaxJobs != 20 ||
		got.SubmitBurst != 1 || got.SubmitConcurrent != d.SubmitConcurrent || got.ControlInterval != d.ControlInterval ||
		got.CommandTimeout != 30*time.Second || got.PauseMin != d.PauseMin || got.PauseMax != d.PauseMax {
		t.Fatalf("limits after restricting: %+v", got)
	}
}

// Submits: bursts of SubmitBurst, then one per SubmitInterval, and no
// more than SubmitConcurrent at once.
func TestAcquireSubmit(t *testing.T) {
	lim := DefaultLimits()
	lim.SubmitInterval = 100 * time.Millisecond
	lim.SubmitBurst = 3
	lim.SubmitConcurrent = 2
	l := newLimiter(lim)
	ctx := t.Context()

	var running, peak atomic.Int32
	var wg sync.WaitGroup
	start := time.Now()
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := l.AcquireSubmit(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			if n := running.Add(1); n > peak.Load() {
				peak.Store(n)
			}
			time.Sleep(20 * time.Millisecond)
			running.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("%d submits at once", peak.Load())
	}
	// Three from the burst, then two more a tenth of a second apart.
	if d := time.Since(start); d < 180*time.Millisecond {
		t.Fatalf("five submits took %s; the bucket allows three at once", d)
	}
	// A pause holds submits too.
	l.SlurmBusy()
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := l.AcquireSubmit(cctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a submit during a pause: %v", err)
	}
}
