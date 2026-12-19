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

package idmap

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// gateEnum is an enumerator a test can hold mid-enumeration, make fail,
// and count.
type gateEnum struct {
	mu          sync.Mutex
	accounts    []Account
	err         error
	hold        chan struct{} // when set, Enumerate waits for it to close
	calls       int
	inFlight    int
	maxInFlight int
	// ctxErrs records ctx.Err() as each enumeration finishes waiting.
	ctxErrs []error
}

func (e *gateEnum) Name() string { return "gate" }

func (e *gateEnum) Enumerate(ctx context.Context) ([]Account, error) {
	e.mu.Lock()
	e.calls++
	e.inFlight++
	e.maxInFlight = max(e.maxInFlight, e.inFlight)
	hold := e.hold
	e.mu.Unlock()

	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.inFlight--
	e.ctxErrs = append(e.ctxErrs, ctx.Err())
	if e.err != nil {
		return nil, e.err
	}
	return e.accounts, nil
}

// set replaces what the next enumeration answers.
func (e *gateEnum) set(accounts []Account, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.accounts, e.err = accounts, err
}

// block makes enumerations wait until the returned function is called.
func (e *gateEnum) block() (release func()) {
	ch := make(chan struct{})
	e.mu.Lock()
	e.hold = ch
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		e.hold = nil
		e.mu.Unlock()
		close(ch)
	}
}

func (e *gateEnum) counts() (calls, maxInFlight int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.maxInFlight
}

var (
	oldAccounts = []Account{{Username: "tannenba", Gecos: "tatannen"}}
	newAccounts = []Account{{Username: "tannenba", Gecos: "tatannen"}, {Username: "bbockelm", Gecos: "bockelman"}}
)

// result is what one Resolve returned.
type result struct {
	account string
	err     error
}

// resolveAsync resolves "tatannen", the subject every test here asks
// about, on its own goroutine.
func resolveAsync(ctx context.Context, r *Resolver) <-chan result {
	ch := make(chan result, 1)
	go func() {
		account, err := r.Resolve(ctx, "tatannen")
		ch <- result{account, err}
	}()
	return ch
}

// received reports the result, if ch has one yet.
func received(ch <-chan result) (result, bool) {
	select {
	case res := <-ch:
		return res, true
	default:
		return result{}, false
	}
}

// A login that finds the index past its TTL is answered from that index
// at once; the rebuild it starts runs behind it.
func TestAStaleIndexAnswersWithoutWaitingForTheRebuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enum := &gateEnum{accounts: oldAccounts}
		r := New(enum, nil, WithTTL(time.Minute))
		if err := r.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		time.Sleep(2 * time.Minute)
		enum.set(newAccounts, nil)
		release := enum.block()

		login := resolveAsync(t.Context(), r)
		synctest.Wait()
		res, ok := received(login)
		if !ok {
			release()
			t.Fatal("a login waited for the rebuild although the index it already had could answer it")
		}
		if res.err != nil || res.account != "tannenba" {
			t.Errorf("Resolve = %q, %v; want tannenba from the existing index", res.account, res.err)
		}
		if calls, _ := enum.counts(); calls != 2 {
			t.Errorf("enumerated %d times, want 2: the stale index should have started a rebuild", calls)
		}

		release()
		synctest.Wait()
		// The rebuild landed: an account only it listed now resolves,
		// and the index is fresh again.
		if got, err := r.Resolve(t.Context(), "bockelman"); err != nil || got != "bbockelm" {
			t.Errorf("after the rebuild: Resolve(bockelman) = %q, %v; want bbockelm", got, err)
		}
		if calls, _ := enum.counts(); calls != 2 {
			t.Errorf("enumerated %d times, want 2: the rebuilt index is fresh", calls)
		}
	})
}

// Logins and the background refresh share one enumeration, whether there
// is an index to answer from or not.
func TestLoginsAndRefreshShareOneEnumeration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index bool
	}{
		{"stale index", true},
		{"no index", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				enum := &gateEnum{accounts: oldAccounts}
				r := New(enum, nil, WithTTL(time.Minute))
				wantCalls := 1
				if tc.index {
					if err := r.Refresh(t.Context()); err != nil {
						t.Fatal(err)
					}
					time.Sleep(2 * time.Minute)
					wantCalls = 2
				}
				release := enum.block()

				var logins []<-chan result
				refreshes := make(chan error, 3)
				for i := 0; i < 20; i++ {
					logins = append(logins, resolveAsync(t.Context(), r))
					if i%8 == 0 {
						// What refreshLoop does on its tick.
						go func() { refreshes <- r.Refresh(t.Context()) }()
					}
				}
				synctest.Wait()
				calls, maxInFlight := enum.counts()
				release()
				synctest.Wait()

				if calls != wantCalls || maxInFlight != 1 {
					t.Errorf("enumerated %d times, at most %d at once; want %d, one at a time",
						calls, maxInFlight, wantCalls)
				}
				for i, ch := range logins {
					if res := <-ch; res.err != nil || res.account != "tannenba" {
						t.Errorf("login %d: %q, %v", i, res.account, res.err)
					}
				}
				for i := 0; i < 3; i++ {
					if err := <-refreshes; err != nil {
						t.Errorf("Refresh: %v", err)
					}
				}
			})
		})
	}
}

// With no index to answer from, a login waits for the build -- but only
// for as long as its own context allows. The build carries on for the
// next caller.
func TestALookupWithNoIndexStopsWaitingWhenItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enum := &gateEnum{accounts: oldAccounts}
		r := New(enum, nil, WithTTL(time.Minute))
		release := enum.block()

		ctx, cancel := context.WithCancel(t.Context())
		login := resolveAsync(ctx, r)
		synctest.Wait()
		if _, ok := received(login); ok {
			t.Fatal("a login with no index returned before any index was built")
		}

		cancel()
		synctest.Wait()
		res, ok := received(login)
		if !ok {
			release()
			t.Fatal("the login kept waiting for the build after its context was cancelled")
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("Resolve error = %v, want context.Canceled", res.err)
		}

		// A deadline is honoured the same way, joining the same build.
		deadline, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		if _, err := r.Resolve(deadline, "tatannen"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Resolve with a 10s deadline = %v, want context.DeadlineExceeded", err)
		}

		release()
		synctest.Wait()
		enum.mu.Lock()
		ctxErrs := append([]error(nil), enum.ctxErrs...)
		enum.mu.Unlock()
		for i, err := range ctxErrs {
			if err != nil {
				t.Errorf("enumeration %d saw its context end (%v); a caller giving up must not cancel it", i, err)
			}
		}
		if got, err := r.Resolve(t.Context(), "tatannen"); err != nil || got != "tannenba" {
			t.Errorf("after the build: %q, %v; want tannenba", got, err)
		}
		if calls, _ := enum.counts(); calls != 1 {
			t.Errorf("enumerated %d times, want 1 shared by every caller", calls)
		}
	})
}

// A rebuild that fails leaves the index in place, is reported once, and
// is not retried by every login that follows.
func TestAFailedRebuildKeepsTheIndexAndIsNotRetriedPerLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enum := &gateEnum{accounts: oldAccounts}
		var (
			mu       sync.Mutex
			reported []error
		)
		r := New(enum, nil, WithTTL(5*time.Minute), WithRebuildFailureHook(func(err error) {
			mu.Lock()
			defer mu.Unlock()
			reported = append(reported, err)
		}))
		if err := r.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		time.Sleep(6 * time.Minute)
		enum.set(nil, errors.New("directory unreachable"))
		for i := 0; i < 10; i++ {
			if got, err := r.Resolve(t.Context(), "tatannen"); err != nil || got != "tannenba" {
				t.Fatalf("login %d: %q, %v; the existing index should answer", i, got, err)
			}
			synctest.Wait()
			time.Sleep(time.Second)
		}
		if calls, _ := enum.counts(); calls != 2 {
			t.Errorf("enumerated %d times for 10 logins after a failure, want 2 (the build and one rebuild)", calls)
		}
		mu.Lock()
		n := len(reported)
		mu.Unlock()
		if n != 1 {
			t.Errorf("the failed rebuild was reported %d times, want 1", n)
		}

		// Once the retry interval has passed, the next login tries again.
		time.Sleep(rebuildRetryAfter)
		if _, err := r.Resolve(t.Context(), "tatannen"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if calls, _ := enum.counts(); calls != 3 {
			t.Errorf("enumerated %d times, want 3: a login after the retry interval should rebuild", calls)
		}

		// Refresh is not held to the interval, and reports to its caller
		// rather than to the hook.
		if err := r.Refresh(t.Context()); err == nil {
			t.Error("Refresh reported success while the directory was failing")
		}
		mu.Lock()
		n = len(reported)
		mu.Unlock()
		if n != 2 {
			t.Errorf("the hook saw %d failures, want 2: Refresh's own failure is its caller's", n)
		}
		if calls, _ := enum.counts(); calls != 4 {
			t.Errorf("enumerated %d times, want 4: Refresh rebuilds regardless of the retry interval", calls)
		}
	})
}

// With a TTL shorter than rebuildRetryAfter, a failed rebuild is retried
// after one TTL: never less often than a working index is refreshed.
func TestAFailedRebuildIsRetriedAfterAShortTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enum := &gateEnum{accounts: oldAccounts}
		r := New(enum, nil, WithTTL(10*time.Second))
		if err := r.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		time.Sleep(11 * time.Second)
		enum.set(nil, errors.New("directory unreachable"))
		for range 2 {
			if _, err := r.Resolve(t.Context(), "tatannen"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			time.Sleep(9 * time.Second)
		}
		// The second login came 9s after the failure, and did not retry.
		if calls, _ := enum.counts(); calls != 2 {
			t.Fatalf("enumerated %d times within 10s of a failure, want 2", calls)
		}
		if _, err := r.Resolve(t.Context(), "tatannen"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if calls, _ := enum.counts(); calls != 3 {
			t.Errorf("enumerated %d times, want 3: a login 18s after a failure with a 10s TTL should rebuild", calls)
		}
	})
}

// An index older than maxStale is not answered from: the login waits for
// a rebuild, and fails if that fails.
func TestAnIndexOlderThanMaxStaleMakesLookupsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enum := &gateEnum{accounts: oldAccounts}
		r := New(enum, nil, WithTTL(time.Minute))
		if err := r.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		time.Sleep(r.maxStale() + time.Second)
		enum.set(newAccounts, nil)
		release := enum.block()
		login := resolveAsync(t.Context(), r)
		synctest.Wait()
		if _, ok := received(login); ok {
			t.Fatal("a login was answered from an index older than maxStale")
		}
		release()
		if res := <-login; res.err != nil || res.account != "tannenba" {
			t.Errorf("after the rebuild: %q, %v", res.account, res.err)
		}

		// Again, with the rebuild failing.
		time.Sleep(r.maxStale() + time.Second)
		enum.set(nil, errors.New("directory unreachable"))
		if got, err := r.Resolve(t.Context(), "tatannen"); err == nil {
			t.Errorf("resolved %q from an index older than maxStale that could not be rebuilt", got)
		}
		// Within the retry interval the next login fails without
		// enumerating again.
		before, _ := enum.counts()
		if got, err := r.Resolve(t.Context(), "tatannen"); err == nil {
			t.Errorf("resolved %q from an index older than maxStale", got)
		}
		if after, _ := enum.counts(); after != before {
			t.Errorf("a login within the retry interval enumerated again (%d -> %d)", before, after)
		}
	})
}

type panicEnum struct{}

func (panicEnum) Name() string { return "panic" }
func (panicEnum) Enumerate(context.Context) ([]Account, error) {
	panic("enumerator bug")
}

// The enumeration runs on its own goroutine, where a panic would take the
// whole process down.
func TestAPanickingEnumerationIsAnError(t *testing.T) {
	r := New(panicEnum{}, nil)
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("a panicking enumeration reported success")
	}
	if _, err := r.Resolve(context.Background(), "tatannen"); err == nil {
		t.Fatal("resolved a subject with no index")
	}
}
