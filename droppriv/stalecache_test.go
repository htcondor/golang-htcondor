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

package droppriv

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// heldGroups answers each lookup with the next reply sent on replies,
// blocking until one arrives or the lookup's context ends -- the way a
// directory client waits on a slow server.
type heldGroups struct {
	replies chan groupsReply

	mu    sync.Mutex
	calls int
	ctxs  []context.Context
}

type groupsReply struct {
	groups []string
	err    error
}

func newHeldGroups() *heldGroups { return &heldGroups{replies: make(chan groupsReply, 16)} }

func (h *heldGroups) Name() string { return "held" }

func (h *heldGroups) LookupGroups(ctx context.Context, _ string) ([]string, error) {
	h.mu.Lock()
	h.calls++
	h.ctxs = append(h.ctxs, ctx)
	h.mu.Unlock()
	select {
	case r := <-h.replies:
		return r.groups, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *heldGroups) answer(groups ...string) { h.replies <- groupsReply{groups: groups} }
func (h *heldGroups) fail(err error)          { h.replies <- groupsReply{err: err} }

func (h *heldGroups) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func (h *heldGroups) lastCtx() context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ctxs[len(h.ctxs)-1]
}

type lookupResult struct {
	groups []string
	err    error
	at     time.Time
}

// startLookup runs LookupGroups for alice on its own goroutine, so a test
// can see whether it has returned yet.
func startLookup(ctx context.Context, c *CachedGroupLookup) <-chan lookupResult {
	out := make(chan lookupResult, 1)
	go func() {
		g, err := c.LookupGroups(ctx, "alice")
		out <- lookupResult{groups: g, err: err, at: time.Now()}
	}()
	return out
}

// returned reports the lookup's result if it has finished, once every
// goroutine in the bubble is blocked.
func returned(t *testing.T, ch <-chan lookupResult) (lookupResult, bool) {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-ch:
		return r, true
	default:
		return lookupResult{}, false
	}
}

// staleLog records what a cache reported through OnStale.
type staleLog struct {
	mu     sync.Mutex
	events []StaleAnswer
}

func (l *staleLog) record(a StaleAnswer) {
	l.mu.Lock()
	l.events = append(l.events, a)
	l.mu.Unlock()
}

func (l *staleLog) all() []StaleAnswer {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

const testTTL = 5 * time.Minute

// primed returns a cache holding groups for "alice", read at the bubble's
// current time.
func primed(t *testing.T, src *heldGroups, groups ...string) (*CachedGroupLookup, *staleLog) {
	t.Helper()
	c := NewCachedGroupLookup(src, testTTL)
	log := &staleLog{}
	c.OnStale(log.record)
	src.answer(groups...)
	got, err := c.LookupGroups(context.Background(), "alice")
	if err != nil || !slices.Equal(got, groups) {
		t.Fatalf("priming: got %v, %v", got, err)
	}
	return c, log
}

func TestCachedGroupLookupFreshHitSkipsSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, _ := primed(t, src, "a")
		time.Sleep(testTTL - time.Second)

		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"a"}) {
			t.Fatalf("got %v, %v; want the cached [a]", got, err)
		}
		if n := src.callCount(); n != 1 {
			t.Errorf("source called %d times, want 1", n)
		}
	})
}

func TestCachedGroupLookupExpiredFastSourceIsUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		src.answer("b")
		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"b"}) {
			t.Fatalf("got %v, %v; want the fresh [b]", got, err)
		}
		// And it was cached: no further source call.
		got, _ = c.LookupGroups(context.Background(), "alice")
		if !slices.Equal(got, []string{"b"}) || src.callCount() != 2 {
			t.Errorf("got %v after %d calls; want [b] from the cache after 2", got, src.callCount())
		}
		if ev := log.all(); len(ev) != 0 {
			t.Errorf("reported %v; nothing stale was served", ev)
		}
	})
}

func TestCachedGroupLookupExpiredSlowSourceServesStaleThenUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		begun := time.Now()
		ch := startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait - time.Millisecond)
		if _, done := returned(t, ch); done {
			t.Fatal("returned before the wait was up; a source that answers in time must be waited for")
		}
		time.Sleep(time.Millisecond)
		r, done := returned(t, ch)
		if !done {
			t.Fatal("still waiting after the wait was up; want the expired answer")
		}
		if r.err != nil || !slices.Equal(r.groups, []string{"a"}) {
			t.Fatalf("got %v, %v; want the expired [a]", r.groups, r.err)
		}
		if waited := r.at.Sub(begun); waited != staleAnswerWait {
			t.Errorf("waited %v, want %v", waited, staleAnswerWait)
		}
		wantAge := testTTL + time.Minute + staleAnswerWait
		ev := log.all()
		if len(ev) != 1 || ev[0].Key != "alice" || ev[0].Err != nil || ev[0].Age != wantAge {
			t.Errorf("reported %+v; want one stale-served event for alice aged %v", ev, wantAge)
		}

		// The lookup finishes later and the cache takes its answer.
		src.answer("b")
		synctest.Wait()
		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"b"}) {
			t.Fatalf("got %v, %v; want [b] from the finished lookup", got, err)
		}
		if n := src.callCount(); n != 2 {
			t.Errorf("source called %d times, want 2", n)
		}
		if ev := log.all(); len(ev) != 1 {
			t.Errorf("reported %+v; a successful refresh reports nothing more", ev)
		}
	})
}

func TestCachedGroupLookupSlowFailureKeepsOldEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		if r, done := returned(t, startLookup(context.Background(), c)); done {
			t.Fatalf("returned %v at once", r)
		}
		time.Sleep(staleAnswerWait)
		synctest.Wait()
		src.fail(errors.New("ldap timeout"))
		synctest.Wait()

		wantAge := testTTL + time.Minute + staleAnswerWait
		ev := log.all()
		if len(ev) != 2 || ev[1].Err == nil || ev[1].Key != "alice" || ev[1].Age != wantAge {
			t.Errorf("reported %+v; want stale-served then a failure for alice aged %v", ev, wantAge)
		}

		// The old answer is still there to serve against the next slow
		// lookup.
		ch := startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait)
		r, done := returned(t, ch)
		if !done || r.err != nil || !slices.Equal(r.groups, []string{"a"}) {
			t.Fatalf("got %+v (done=%v); want the kept [a]", r, done)
		}
		if n := src.callCount(); n != 3 {
			t.Errorf("source called %d times, want 3", n)
		}
		src.answer("b")
	})
}

func TestCachedGroupLookupDegradedSlowAnswerKeepsOldEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, _ := primed(t, src, "a", "b")
		time.Sleep(testTTL + time.Minute)

		ch := startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait)
		if _, done := returned(t, ch); !done {
			t.Fatal("not served the expired answer")
		}
		src.replies <- groupsReply{groups: []string{"a"}, err: &DegradedError{Groups: []string{"a"}, Source: "sss", Err: errors.New("down")}}
		synctest.Wait()

		ch = startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait)
		r, done := returned(t, ch)
		if !done || r.err != nil || !slices.Equal(r.groups, []string{"a", "b"}) {
			t.Fatalf("got %+v; a degraded answer must not replace [a b]", r)
		}
		src.answer("a", "b")
	})
}

func TestCachedGroupLookupFastFailureServesStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		want := errors.New("ldap refused")
		src.fail(want)
		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"a"}) {
			t.Fatalf("got %v, %v; a failed refresh with an expired answer to hand serves it", got, err)
		}
		synctest.Wait()
		wantAge := testTTL + time.Minute
		ev := log.all()
		if len(ev) != 2 || ev[0].Err != nil || !errors.Is(ev[1].Err, want) || ev[0].Age != wantAge || ev[1].Age != wantAge {
			t.Errorf("reported %+v; want stale-served then the failure, each aged %v", ev, wantAge)
		}

		// Not stored: the next call asks the source again.
		src.answer("b")
		got, _ = c.LookupGroups(context.Background(), "alice")
		if !slices.Equal(got, []string{"b"}) || src.callCount() != 3 {
			t.Errorf("got %v after %d calls; want [b] from a third call", got, src.callCount())
		}
	})
}

func TestCachedGroupLookupSharedFastFailureReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		var chans []<-chan lookupResult
		for range 8 {
			chans = append(chans, startLookup(context.Background(), c))
		}
		synctest.Wait()
		src.fail(errors.New("ldap refused"))
		for i, ch := range chans {
			r, done := returned(t, ch)
			if !done || r.err != nil || !slices.Equal(r.groups, []string{"a"}) {
				t.Errorf("caller %d: got %+v (done=%v), want [a]", i, r, done)
			}
		}
		if ev := log.all(); len(ev) != 2 {
			t.Errorf("reported %d events for one failed lookup, want 2: %+v", len(ev), ev)
		}
	})
}

func TestCachedGroupLookupFastDegradedServesStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a", "b")
		time.Sleep(testTTL + time.Minute)

		src.replies <- groupsReply{groups: []string{"a"}, err: &DegradedError{Groups: []string{"a"}, Source: "sss", Err: errors.New("down")}}
		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("got %v, %v; want the expired [a b] over a degraded answer", got, err)
		}
		if ev := log.all(); len(ev) != 2 {
			t.Errorf("reported %+v; want stale-served and the failure", ev)
		}
	})
}

func TestCachedGroupLookupFastFailureWithoutUsableEntryIsReturned(t *testing.T) {
	for _, tc := range []struct {
		name  string
		prime bool
		after time.Duration
	}{
		{"no entry", false, 0},
		{"beyond max age", true, staleAnswerMaxAge + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := newHeldGroups()
				c := NewCachedGroupLookup(src, testTTL)
				log := &staleLog{}
				c.OnStale(log.record)
				if tc.prime {
					c, log = primed(t, src, "a")
				}
				time.Sleep(tc.after)

				want := errors.New("ldap refused")
				src.fail(want)
				if _, err := c.LookupGroups(context.Background(), "alice"); !errors.Is(err, want) {
					t.Fatalf("err = %v; with nothing usable to serve the error is returned", err)
				}
				synctest.Wait()
				if ev := log.all(); len(ev) != 0 {
					t.Errorf("reported %+v; nothing stale was served", ev)
				}
			})
		})
	}
}

func TestCachedGroupLookupUnknownUserIsReturnedAndDropsEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		src.fail(fmt.Errorf("%w: gone", ErrUnknownUser))
		if _, err := c.LookupGroups(context.Background(), "alice"); !errors.Is(err, ErrUnknownUser) {
			t.Fatalf("err = %v; an account the sources no longer know is not covered with its old groups", err)
		}
		if ev := log.all(); len(ev) != 0 {
			t.Errorf("reported %+v", ev)
		}
		// Dropped: the next slow lookup has nothing to fall back to.
		ch := startLookup(context.Background(), c)
		time.Sleep(10 * time.Second)
		if r, done := returned(t, ch); done {
			t.Fatalf("returned %+v; the dropped answer was served", r)
		}
		src.answer("b")
	})
}

func TestCachedGroupLookupSlowUnknownUserDropsEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		ch := startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait)
		if _, done := returned(t, ch); !done {
			t.Fatal("not served the expired answer")
		}
		src.fail(fmt.Errorf("%w: gone", ErrUnknownUser))
		synctest.Wait()
		if ev := log.all(); len(ev) != 1 {
			t.Errorf("reported %+v; an account that does not exist is not a failed lookup", ev)
		}
		ch = startLookup(context.Background(), c)
		time.Sleep(10 * time.Second)
		if r, done := returned(t, ch); done {
			t.Fatalf("returned %+v; the dropped answer was served", r)
		}
		src.answer("b")
	})
}

func TestCachedGroupLookupNoEntryWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c := NewCachedGroupLookup(src, testTTL)

		ch := startLookup(context.Background(), c)
		time.Sleep(10 * time.Second)
		if r, done := returned(t, ch); done {
			t.Fatalf("returned %+v with nothing to fall back to", r)
		}
		src.answer("a")
		r, done := returned(t, ch)
		if !done || r.err != nil || !slices.Equal(r.groups, []string{"a"}) {
			t.Fatalf("got %+v (done=%v), want [a]", r, done)
		}
	})
}

func TestCachedGroupLookupBeyondMaxAgeWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(staleAnswerMaxAge + time.Second)

		ch := startLookup(context.Background(), c)
		time.Sleep(10 * time.Second)
		if r, done := returned(t, ch); done {
			t.Fatalf("returned %+v; an answer older than %v must not be served", r, staleAnswerMaxAge)
		}
		src.answer("b")
		r, done := returned(t, ch)
		if !done || r.err != nil || !slices.Equal(r.groups, []string{"b"}) {
			t.Fatalf("got %+v (done=%v), want [b]", r, done)
		}
		if ev := log.all(); len(ev) != 0 {
			t.Errorf("reported %v; nothing stale was served", ev)
		}
	})
}

func TestCachedGroupLookupAtMaxAgeStillServes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, _ := primed(t, src, "a")
		time.Sleep(staleAnswerMaxAge)

		ch := startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait)
		r, done := returned(t, ch)
		if !done || !slices.Equal(r.groups, []string{"a"}) {
			t.Fatalf("got %+v (done=%v); an answer exactly %v old is still served", r, done, staleAnswerMaxAge)
		}
		src.answer("b")
	})
}

func TestCachedGroupLookupConcurrentCallersShareOneLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		var chans []<-chan lookupResult
		for range 8 {
			chans = append(chans, startLookup(context.Background(), c))
		}
		time.Sleep(staleAnswerWait)
		for i, ch := range chans {
			r, done := returned(t, ch)
			if !done || !slices.Equal(r.groups, []string{"a"}) {
				t.Errorf("caller %d: got %+v (done=%v), want [a]", i, r, done)
			}
		}
		if n := src.callCount(); n != 2 {
			t.Errorf("source called %d times, want 2 (priming plus one shared refresh)", n)
		}
		if ev := log.all(); len(ev) != 1 {
			t.Errorf("reported %d events for one refresh, want 1: %+v", len(ev), ev)
		}

		// A caller arriving after the refresh has run past the wait gets
		// the expired answer at once.
		time.Sleep(5 * time.Second)
		begun := time.Now()
		r, done := returned(t, startLookup(context.Background(), c))
		if !done || !r.at.Equal(begun) || !slices.Equal(r.groups, []string{"a"}) {
			t.Errorf("late caller: got %+v (done=%v); want [a] without waiting", r, done)
		}
		if n := src.callCount(); n != 2 {
			t.Errorf("source called %d times, want 2", n)
		}
		src.answer("b")
	})
}

func TestCachedGroupLookupConcurrentFirstLookupsShareOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c := NewCachedGroupLookup(src, testTTL)

		var chans []<-chan lookupResult
		for range 8 {
			chans = append(chans, startLookup(context.Background(), c))
		}
		synctest.Wait()
		if n := src.callCount(); n != 1 {
			t.Errorf("source called %d times, want 1", n)
		}
		src.answer("a")
		for i, ch := range chans {
			r, done := returned(t, ch)
			if !done || r.err != nil || !slices.Equal(r.groups, []string{"a"}) {
				t.Errorf("caller %d: got %+v (done=%v), want [a]", i, r, done)
			}
		}
	})
}

func TestCachedGroupLookupCanceledRequestDoesNotCancelLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, _ := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		ctx, cancel := context.WithCancel(context.Background())
		ch := startLookup(ctx, c)
		synctest.Wait()
		cancel()
		r, done := returned(t, ch)
		if !done || r.err != nil || !slices.Equal(r.groups, []string{"a"}) {
			t.Fatalf("got %+v (done=%v); a canceled caller still gets the expired answer", r, done)
		}
		if err := src.lastCtx().Err(); err != nil {
			t.Fatalf("the lookup's context ended with the request's: %v", err)
		}
		src.answer("b")
		synctest.Wait()
		got, _ := c.LookupGroups(context.Background(), "alice")
		if !slices.Equal(got, []string{"b"}) {
			t.Errorf("got %v; the lookup should have finished and been cached", got)
		}
	})
}

func TestCachedGroupLookupCanceledFirstLookupStillCaches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c := NewCachedGroupLookup(src, testTTL)

		ctx, cancel := context.WithCancel(context.Background())
		ch := startLookup(ctx, c)
		synctest.Wait()
		cancel()
		r, done := returned(t, ch)
		if !done || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("got %+v (done=%v); want the caller's cancellation", r, done)
		}
		if err := src.lastCtx().Err(); err != nil {
			t.Fatalf("the lookup's context ended with the request's: %v", err)
		}
		src.answer("a")
		synctest.Wait()
		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"a"}) || src.callCount() != 1 {
			t.Errorf("got %v, %v after %d calls; want [a] cached by the first lookup", got, err, src.callCount())
		}
	})
}

func TestCachedGroupLookupRefreshHasItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, log := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		begun := time.Now()
		startLookup(context.Background(), c)
		synctest.Wait()
		deadline, ok := src.lastCtx().Deadline()
		if !ok || deadline.Sub(begun) != staleRefreshTimeout {
			t.Fatalf("lookup deadline = %v (set=%v), want %v after it started", deadline.Sub(begun), ok, staleRefreshTimeout)
		}
		time.Sleep(staleRefreshTimeout)
		synctest.Wait()
		ev := log.all()
		if len(ev) != 2 || !errors.Is(ev[1].Err, context.DeadlineExceeded) {
			t.Errorf("reported %+v; want the timed-out refresh reported", ev)
		}
	})
}

func TestCachedGroupLookupForgetDropsInFlightAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c, _ := primed(t, src, "a")
		time.Sleep(testTTL + time.Minute)

		startLookup(context.Background(), c)
		time.Sleep(staleAnswerWait)
		synctest.Wait()
		c.Forget("alice")
		src.answer("b")
		synctest.Wait()

		src.answer("c")
		got, err := c.LookupGroups(context.Background(), "alice")
		if err != nil || !slices.Equal(got, []string{"c"}) {
			t.Errorf("got %v, %v; want a lookup made after Forget", got, err)
		}
	})
}

func TestCachedGroupLookupFailedFirstLookupLeavesNoEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newHeldGroups()
		c := NewCachedGroupLookup(src, testTTL)
		src.fail(ErrUnknownUser)
		if _, err := c.LookupGroups(context.Background(), "nobody-here"); !errors.Is(err, ErrUnknownUser) {
			t.Fatalf("err = %v", err)
		}
		synctest.Wait()
		c.cache.mu.Lock()
		n := len(c.cache.entries)
		c.cache.mu.Unlock()
		if n != 0 {
			t.Errorf("%d entries kept for a name that never resolved", n)
		}
	})
}

func TestCachedGroupLookupPanickingSourceIsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCachedGroupLookup(panicGroups{}, testTTL)
		if _, err := c.LookupGroups(context.Background(), "alice"); err == nil {
			t.Fatal("want an error from a source that panicked")
		}
	})
}

type panicGroups struct{}

func (panicGroups) Name() string { return "panic" }
func (panicGroups) LookupGroups(context.Context, string) ([]string, error) {
	panic("boom")
}

// heldUsers is heldGroups for the uid/gid lookup.
type heldUsers struct{ replies chan *UserInfo }

func (h *heldUsers) Name() string { return "held" }
func (h *heldUsers) LookupUser(ctx context.Context, _ string) (*UserInfo, error) {
	select {
	case u := <-h.replies:
		return u, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCachedLookupServesStaleWhileSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &heldUsers{replies: make(chan *UserInfo, 4)}
		c := NewCachedLookup(src, time.Minute)
		var log staleLog
		c.OnStale(log.record)

		src.replies <- &UserInfo{UID: 1000, Username: "alice"}
		if _, err := c.LookupUser(context.Background(), "alice"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)

		out := make(chan *UserInfo, 1)
		go func() {
			u, _ := c.LookupUser(context.Background(), "alice")
			out <- u
		}()
		time.Sleep(staleAnswerWait)
		synctest.Wait()
		select {
		case u := <-out:
			if u == nil || u.UID != 1000 {
				t.Fatalf("got %+v, want the expired uid 1000", u)
			}
		default:
			t.Fatal("still waiting after the wait was up")
		}
		if ev := log.all(); len(ev) != 1 || ev[0].Key != "alice" {
			t.Errorf("reported %+v", ev)
		}

		src.replies <- &UserInfo{UID: 1001, Username: "alice"}
		synctest.Wait()
		u, err := c.LookupUser(context.Background(), "alice")
		if err != nil || u.UID != 1001 {
			t.Errorf("got %+v, %v; want the refreshed uid 1001", u, err)
		}
	})
}

// heldGecos stands in for GecosOf.
type heldGecos struct {
	replies chan groupsReply
	mu      sync.Mutex
	calls   int
}

func (h *heldGecos) lookup(ctx context.Context, _ string) (string, error) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	select {
	case r := <-h.replies:
		if r.err != nil {
			return "", r.err
		}
		return r.groups[0], nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (h *heldGecos) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func newTestGecos() (*CachedGecos, *heldGecos, *staleLog) {
	h := &heldGecos{replies: make(chan groupsReply, 4)}
	c := NewCachedGecos(testTTL)
	c.lookup = h.lookup
	log := &staleLog{}
	c.OnStale(log.record)
	return c, h, log
}

func TestCachedGecosCachesAndServesStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h, log := newTestGecos()
		h.replies <- groupsReply{groups: []string{"http://cilogon.org/serverA/users/1"}}
		if g, err := c.GecosOf(context.Background(), "alice"); err != nil || g != "http://cilogon.org/serverA/users/1" {
			t.Fatalf("got %q, %v", g, err)
		}
		time.Sleep(testTTL - time.Second)
		if _, err := c.GecosOf(context.Background(), "alice"); err != nil || h.callCount() != 1 {
			t.Fatalf("fresh answer not reused: %v after %d calls", err, h.callCount())
		}

		time.Sleep(time.Minute)
		out := make(chan string, 1)
		go func() {
			g, _ := c.GecosOf(context.Background(), "alice")
			out <- g
		}()
		time.Sleep(staleAnswerWait)
		synctest.Wait()
		select {
		case g := <-out:
			if g != "http://cilogon.org/serverA/users/1" {
				t.Fatalf("got %q, want the expired answer", g)
			}
		default:
			t.Fatal("still waiting after the wait was up")
		}
		if ev := log.all(); len(ev) != 1 || ev[0].Key != "alice" {
			t.Errorf("reported %+v", ev)
		}
		h.replies <- groupsReply{groups: []string{"new"}}
		synctest.Wait()
		if g, _ := c.GecosOf(context.Background(), "alice"); g != "new" {
			t.Errorf("got %q; the finished lookup was not cached", g)
		}
	})
}

func TestCachedGecosDoesNotCacheUnknownAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h, _ := newTestGecos()
		for range 3 {
			h.replies <- groupsReply{err: fmt.Errorf("%w: %q", ErrUnknownUser, "nobody")}
			if _, err := c.GecosOf(context.Background(), "nobody"); !errors.Is(err, ErrUnknownUser) {
				t.Fatalf("err = %v", err)
			}
		}
		if n := h.callCount(); n != 3 {
			t.Errorf("lookup called %d times, want 3: an unknown account must not be cached", n)
		}
	})
}

func TestCachedGecosUnknownAccountIsNotCovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h, _ := newTestGecos()
		h.replies <- groupsReply{groups: []string{"alice-subject"}}
		if _, err := c.GecosOf(context.Background(), "alice"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(testTTL + time.Minute)
		h.replies <- groupsReply{err: fmt.Errorf("%w: %q", ErrUnknownUser, "alice")}
		if g, err := c.GecosOf(context.Background(), "alice"); !errors.Is(err, ErrUnknownUser) {
			t.Fatalf("got %q, %v; a deleted account must not answer with its old GECOS", g, err)
		}
	})
}

func TestCachedGecosEmptyUsername(t *testing.T) {
	c, h, _ := newTestGecos()
	if _, err := c.GecosOf(context.Background(), ""); err == nil || h.callCount() != 0 {
		t.Errorf("err = %v after %d lookups; an empty name is refused without a lookup", err, h.callCount())
	}
}

func TestCachedLookupUnknownUserIsNotCovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &failingUsers{}
		c := NewCachedLookup(src, time.Minute)
		src.info = &UserInfo{UID: 1000, Username: "alice"}
		if _, err := c.LookupUser(context.Background(), "alice"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		src.info, src.err = nil, &ErrUserNotFound{Username: "alice"}
		var notFound *ErrUserNotFound
		if u, err := c.LookupUser(context.Background(), "alice"); !errors.As(err, &notFound) {
			t.Fatalf("got %+v, %v; a deleted user must not answer with its old record", u, err)
		}
	})
}

// failingUsers answers at once with whatever it holds.
type failingUsers struct {
	info *UserInfo
	err  error
}

func (f *failingUsers) Name() string { return "fixed" }
func (f *failingUsers) LookupUser(context.Context, string) (*UserInfo, error) {
	return f.info, f.err
}
