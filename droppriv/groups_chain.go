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
	"strings"
	"sync"
	"time"
)

// groupChain merges the answers of several group lookups, the way glibc
// merges NSS services for a group query.
//
// The group database is a union, not a first-match: getgrouplist walks
// every service and combines what they return, because an account can
// hold local groups AND directory groups at once. Stopping at the first
// source that answers would drop half of somebody's membership.
type groupChain struct{ sources []GroupLookup }

// Name lists the chained sources, so a log line says what was consulted.
func (c *groupChain) Name() string {
	names := make([]string, 0, len(c.sources))
	for _, s := range c.sources {
		names = append(names, s.Name())
	}
	return "chain(" + strings.Join(names, ",") + ")"
}

// LookupGroups returns the union of every source's answer.
func (c *groupChain) LookupGroups(ctx context.Context, username string) ([]string, error) {
	var (
		merged   []string
		known    bool
		degraded *DegradedError
	)
	for _, s := range c.sources {
		groups, err := s.LookupGroups(ctx, username)
		if err != nil {
			if errors.Is(err, ErrUnknownUser) {
				// This service simply has no record of the account.
				continue
			}
			// Unavailable. Keep going, as glibc does, but remember.
			if degraded == nil {
				degraded = &DegradedError{Source: s.Name(), Err: err}
			}
			continue
		}
		known = true
		merged = append(merged, groups...)
	}

	if !known {
		if degraded != nil {
			// Nothing answered AND something was broken: an outage, not an
			// unknown account. Returning an empty list here would read
			// downstream as "belongs to nothing", which is what an
			// authorization decision misreads.
			return nil, fmt.Errorf("no source could answer for %q: %w", username, degraded)
		}
		return nil, fmt.Errorf("%w: no configured source knows %q", ErrUnknownUser, username)
	}

	merged = NormalizeGroups(merged)
	if degraded != nil {
		degraded.Groups = merged
		return merged, degraded
	}
	return merged, nil
}

// unsupportedMethod stands in for an nsswitch method this package cannot
// speak, so its absence is recorded rather than ignored.
//
// It returns a plain error rather than ErrUnknownUser, and the difference
// is the point: ErrUnknownUser means "this source knows the population and
// your account is not in it", which contributes nothing and is normal.
// This means "a service the administrator configured was not consulted at
// all", which makes the list possibly short.
//
// Note this can only arise without cgo. A cgo build resolves groups through
// getgrouplist(3), which speaks every method itself.
type unsupportedMethod struct {
	method string
	reason string
}

// Name identifies the method in logs.
func (u *unsupportedMethod) Name() string { return "unsupported:" + u.method }

// LookupGroups always fails, which marks the chain's read degraded.
func (u *unsupportedMethod) LookupGroups(context.Context, string) ([]string, error) {
	return nil, fmt.Errorf("%s is not implemented here, so its groups are missing from this answer (%s)",
		u.method, u.reason)
}

// CachedGroupLookup wraps a GroupLookup with a short positive cache.
//
// There is deliberately NO negative caching: a directory blip would
// otherwise become minutes of denied access for a user who is in fact a
// member. Degraded answers are not cached either, for the same reason.
//
// Once an answer has expired, a lookup that fails, or has not answered
// within a second of starting, gets the caller the expired answer; a slow
// lookup is left running and updates the cache when it succeeds. An
// answer is served this way for at most an hour after the source gave it.
// ErrUnknownUser is returned, not covered, and drops the cached answer.
// Only one lookup per user runs at a time.
type CachedGroupLookup struct {
	source GroupLookup
	cache  *staleCache[[]string]
}

// NewCachedGroupLookup wraps source, reusing answers for ttl.
func NewCachedGroupLookup(source GroupLookup, ttl time.Duration) *CachedGroupLookup {
	return &CachedGroupLookup{source: source, cache: newStaleCache[[]string](ttl, groupsAbsent)}
}

// groupsAbsent recognises the chain's "every source answered and none
// knows this account", as opposed to an outage.
func groupsAbsent(err error) bool {
	var degraded *DegradedError
	return errors.Is(err, ErrUnknownUser) && !errors.As(err, &degraded)
}

// Name returns the underlying lookup's name.
func (c *CachedGroupLookup) Name() string { return "cached(" + c.source.Name() + ")" }

// LookupGroups returns the account's groups, using the cache if fresh.
func (c *CachedGroupLookup) LookupGroups(ctx context.Context, username string) ([]string, error) {
	// Errors, including the degraded case, are not stored, so the next
	// call gets a fresh chance at the source that was down.
	return c.cache.get(ctx, username, func(ctx context.Context) ([]string, error) {
		return c.source.LookupGroups(ctx, username)
	})
}

// OnStale registers fn to be told when an expired answer is returned
// because its lookup is slow or failed, and when that lookup fails. It is
// called at most once each per lookup. nil removes it.
func (c *CachedGroupLookup) OnStale(fn func(StaleAnswer)) { c.cache.onStale(fn) }

// Forget drops any cached answer for username.
func (c *CachedGroupLookup) Forget(username string) { c.cache.forget(username) }

var (
	defaultGroupLookupMu   sync.Mutex
	defaultGroupLookup     GroupLookup
	defaultGroupLookupOnce sync.Once
)

// DefaultGroupLookup returns the best group lookup for this system,
// chosen the same way DefaultLookup chooses a user lookup.
func DefaultGroupLookup() GroupLookup {
	defaultGroupLookupMu.Lock()
	defer defaultGroupLookupMu.Unlock()
	defaultGroupLookupOnce.Do(func() {
		defaultGroupLookup = NewCachedGroupLookup(selectBestGroupLookup(), time.Minute)
	})
	return defaultGroupLookup
}

// resetDefaultGroupLookup forces the next DefaultGroupLookup call to
// re-select. Intended for testing, via SetNSSSwitchPath.
func resetDefaultGroupLookup() {
	defaultGroupLookupMu.Lock()
	defer defaultGroupLookupMu.Unlock()
	defaultGroupLookupOnce = sync.Once{}
	defaultGroupLookup = nil
}

// NewGroupChain merges several group sources the way glibc merges NSS
// services: the answer is the UNION, not the first match.
//
// That is the whole point of allowing more than one. An account can hold
// directory groups and hand-maintained ones at the same time, and stopping
// at the first source that answers would drop half of somebody's
// membership. A source that is unavailable marks the read degraded rather
// than truncating it silently; see DegradedError.
//
// A single source is returned as-is rather than wrapped, so logs say
// "sssd" instead of "chain(sssd)" where there is nothing to merge.
func NewGroupChain(sources ...GroupLookup) GroupLookup {
	kept := make([]GroupLookup, 0, len(sources))
	for _, s := range sources {
		if s != nil {
			kept = append(kept, s)
		}
	}
	switch len(kept) {
	case 0:
		return nil
	case 1:
		return kept[0]
	default:
		return &groupChain{sources: kept}
	}
}

// NewSystemGroupLookup returns the best group lookup for this system,
// caching answers for ttl.
//
// Prefer DefaultGroupLookup unless the caller has its own TTL policy;
// this exists so a daemon can tie group freshness to its own
// configuration rather than to this package's default.
func NewSystemGroupLookup(ttl time.Duration) GroupLookup {
	if ttl <= 0 {
		ttl = time.Minute
	}
	return NewCachedGroupLookup(selectBestGroupLookup(), ttl)
}

// LookupGroups is a convenience wrapper over the default group lookup.
func LookupGroups(ctx context.Context, username string) ([]string, error) {
	return DefaultGroupLookup().LookupGroups(ctx, username)
}
