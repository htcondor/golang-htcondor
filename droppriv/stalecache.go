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
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// staleAnswerWait is how long a caller holding an expired answer
	// waits for its refresh, counted from when the refresh started,
	// before it is handed the expired answer instead.
	staleAnswerWait = time.Second

	// staleAnswerMaxAge is the oldest answer, counted from when the
	// source gave it, that is served in place of a slow refresh. An
	// older one is not served: the caller waits for the source.
	staleAnswerMaxAge = time.Hour

	// staleRefreshTimeout bounds a refresh. It runs detached from the
	// request that started it, so this is its only deadline.
	staleRefreshTimeout = 30 * time.Second
)

// StaleAnswer describes an expired cached answer that was served because
// the lookup refreshing it was slow, or the later failure of that lookup.
type StaleAnswer struct {
	// Key is the username the answer is for.
	Key string
	// Age is how long ago the source gave the answer being served.
	Age time.Duration
	// Err is nil when the expired answer is served, and the refresh's
	// error when that refresh later failed. Either way the expired answer
	// stays in the cache.
	Err error
}

// staleCache is a per-key cache with a TTL, one lookup in flight per key,
// and expired answers served while a refresh is slow.
//
//   - A fresh entry is returned as is.
//   - An expired entry no older than staleAnswerMaxAge starts a refresh
//     (or joins the one in flight) and waits for it until staleAnswerWait
//     after it started. A refresh that answers by then is returned as is,
//     error included. Otherwise the caller gets the expired value and the
//     refresh carries on.
//   - With no usable entry the caller waits for the refresh, until its
//     own context ends.
//
// Only successful answers are stored. A failed refresh leaves the entry
// as it was. Refreshes run on a context detached from the caller's, so a
// caller that gives up does not cancel a lookup other callers share.
type staleCache[V any] struct {
	ttl     time.Duration
	observe atomic.Pointer[func(StaleAnswer)]

	mu      sync.Mutex
	entries map[string]*staleEntry[V]
}

type staleEntry[V any] struct {
	value    V
	storedAt time.Time
	valid    bool
	refresh  *staleRefresh[V]
}

type staleRefresh[V any] struct {
	started time.Time
	done    chan struct{}
	value   V
	err     error

	// servedStale is set, under the cache's lock, once a caller has been
	// given the expired answer while this refresh ran.
	servedStale bool
}

func newStaleCache[V any](ttl time.Duration) *staleCache[V] {
	return &staleCache[V]{ttl: ttl, entries: make(map[string]*staleEntry[V])}
}

func (c *staleCache[V]) onStale(fn func(StaleAnswer)) {
	if fn == nil {
		c.observe.Store(nil)
		return
	}
	c.observe.Store(&fn)
}

func (c *staleCache[V]) report(a StaleAnswer) {
	if fn := c.observe.Load(); fn != nil {
		(*fn)(a)
	}
}

// get returns key's value, calling fetch when the cached one is not fresh.
func (c *staleCache[V]) get(ctx context.Context, key string, fetch func(context.Context) (V, error)) (V, error) {
	c.mu.Lock()
	now := time.Now()
	e := c.entries[key]
	if e != nil && e.valid && now.Before(e.storedAt.Add(c.ttl)) {
		v := e.value
		c.mu.Unlock()
		return v, nil
	}
	if e == nil {
		e = &staleEntry[V]{}
		c.entries[key] = e
	}
	r := e.refresh
	if r == nil {
		r = &staleRefresh[V]{started: now, done: make(chan struct{})}
		e.refresh = r
		go c.run(ctx, key, e, r, fetch)
	}
	stale, storedAt := e.value, e.storedAt
	usable := e.valid && now.Sub(storedAt) <= staleAnswerMaxAge
	c.mu.Unlock()

	if !usable {
		select {
		case <-r.done:
			return r.value, r.err
		case <-ctx.Done():
			var zero V
			return zero, ctx.Err()
		}
	}

	timer := time.NewTimer(time.Until(r.started.Add(staleAnswerWait)))
	defer timer.Stop()
	select {
	case <-r.done:
		return r.value, r.err
	case <-timer.C:
	case <-ctx.Done():
	}

	c.mu.Lock()
	first := !r.servedStale
	r.servedStale = true
	c.mu.Unlock()
	if first {
		c.report(StaleAnswer{Key: key, Age: time.Since(storedAt)})
	}
	return stale, nil
}

// run performs one refresh and stores what it learns.
func (c *staleCache[V]) run(ctx context.Context, key string, e *staleEntry[V], r *staleRefresh[V], fetch func(context.Context) (V, error)) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleRefreshTimeout)
	defer cancel()

	v, err := c.fetchSafely(rctx, fetch)

	c.mu.Lock()
	r.value, r.err = v, err
	if err == nil {
		e.value, e.storedAt, e.valid = v, time.Now(), true
	}
	e.refresh = nil
	if !e.valid && c.entries[key] == e {
		// Nothing was ever learned for key: keep no placeholder for it.
		delete(c.entries, key)
	}
	failedAfterStale := err != nil && r.servedStale
	age := time.Since(e.storedAt)
	c.mu.Unlock()
	close(r.done)

	if failedAfterStale {
		c.report(StaleAnswer{Key: key, Age: age, Err: err})
	}
}

// fetchSafely turns a panic in fetch into an error. fetch runs on its own
// goroutine, where a panic would end the process rather than one request.
func (c *staleCache[V]) fetchSafely(ctx context.Context, fetch func(context.Context) (V, error)) (v V, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("lookup panicked: %v", p)
		}
	}()
	return fetch(ctx)
}

// forget drops key's entry. A refresh in flight for it still completes,
// but what it learns is not stored.
func (c *staleCache[V]) forget(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

// clear drops every entry, as forget does for one.
func (c *staleCache[V]) clear() {
	c.mu.Lock()
	c.entries = make(map[string]*staleEntry[V])
	c.mu.Unlock()
}
