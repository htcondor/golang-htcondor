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
// the lookup refreshing it was slow or failed, or the failure of that
// lookup.
type StaleAnswer struct {
	// Key is the username the answer is for.
	Key string
	// Age is how long ago the source gave the answer being served.
	Age time.Duration
	// Err is nil when the expired answer is served, and the refresh's
	// error when that refresh failed. Either way the expired answer stays
	// in the cache.
	Err error
}

// staleCache is a per-key cache with a TTL, one lookup in flight per key,
// and expired answers served while a refresh is slow or failing.
//
//   - A fresh entry is returned as is.
//   - An expired entry no older than staleAnswerMaxAge starts a refresh
//     (or joins the one in flight) and waits for it until staleAnswerWait
//     after it started. A refresh that succeeds by then is returned. One
//     that fails, or has not answered by then, gets the caller the
//     expired value; a slow refresh carries on.
//   - With no usable entry the caller waits for the refresh, until its
//     own context ends, and gets its answer, error included.
//
// Only successful answers are stored. A failed refresh leaves the entry
// as it was, except that an error absent reports -- the source saying
// the key does not exist -- drops the entry and is returned rather than
// covered with an expired value. Refreshes run on a context detached from
// the caller's, so a caller that gives up does not cancel a lookup other
// callers share.
type staleCache[V any] struct {
	ttl     time.Duration
	absent  func(error) bool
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
	// given the expired answer instead of this refresh's. failReported is
	// set once this refresh's failure has been reported.
	servedStale  bool
	failReported bool
}

// newStaleCache returns a cache whose entries are fresh for ttl. absent,
// which may be nil, recognises the source's "no such key" error.
func newStaleCache[V any](ttl time.Duration, absent func(error) bool) *staleCache[V] {
	return &staleCache[V]{ttl: ttl, absent: absent, entries: make(map[string]*staleEntry[V])}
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

func (c *staleCache[V]) isAbsent(err error) bool {
	return err != nil && c.absent != nil && c.absent(err)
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
	case <-timer.C:
	case <-ctx.Done():
	}
	done := false
	select {
	case <-r.done:
		done = true
	default:
	}
	if done && (r.err == nil || c.isAbsent(r.err)) {
		return r.value, r.err
	}

	c.mu.Lock()
	first := !r.servedStale
	r.servedStale = true
	var failed error
	if done && !r.failReported {
		r.failReported = true
		failed = r.err
	}
	c.mu.Unlock()
	age := time.Since(storedAt)
	if first {
		c.report(StaleAnswer{Key: key, Age: age})
	}
	if failed != nil {
		c.report(StaleAnswer{Key: key, Age: age, Err: failed})
	}
	return stale, nil
}

// run performs one refresh and stores what it learns.
func (c *staleCache[V]) run(ctx context.Context, key string, e *staleEntry[V], r *staleRefresh[V], fetch func(context.Context) (V, error)) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleRefreshTimeout)
	defer cancel()

	v, err := c.fetchSafely(rctx, fetch)
	absent := c.isAbsent(err)

	c.mu.Lock()
	r.value, r.err = v, err
	switch {
	case err == nil:
		e.value, e.storedAt, e.valid = v, time.Now(), true
	case absent:
		e.valid = false
	}
	e.refresh = nil
	if !e.valid && c.entries[key] == e {
		// Nothing is known for key: keep no placeholder for it.
		delete(c.entries, key)
	}
	var failed error
	if err != nil && !absent && r.servedStale && !r.failReported {
		r.failReported = true
		failed = err
	}
	age := time.Since(e.storedAt)
	c.mu.Unlock()
	close(r.done)

	if failed != nil {
		c.report(StaleAnswer{Key: key, Age: age, Err: failed})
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
