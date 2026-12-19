package droppriv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// UserInfo contains user and group information.
type UserInfo struct {
	UID       uint32
	GID       uint32
	Username  string
	Groupname string
	HomeDir   string
	Shell     string
}

// LookupStrategy defines the interface for UID/GID lookup implementations.
type LookupStrategy interface {
	// LookupUser looks up a user by username and returns user info.
	LookupUser(ctx context.Context, username string) (*UserInfo, error)

	// Name returns the name of this lookup strategy.
	Name() string
}

// CachedLookup wraps a lookup strategy with caching.
//
// Failures are not cached. Once an answer has expired, a lookup that
// fails, or has not answered within a second of starting, gets the caller
// the expired answer; a slow lookup is left running and updates the cache
// when it succeeds. An answer is served this way for at most an hour
// after the strategy gave it. ErrUserNotFound is returned, not covered,
// and drops the cached answer. Only one lookup per user runs at a time.
type CachedLookup struct {
	strategy LookupStrategy
	cache    *staleCache[*UserInfo]
}

// NewCachedLookup creates a new cached lookup with the given strategy and TTL.
func NewCachedLookup(strategy LookupStrategy, ttl time.Duration) *CachedLookup {
	return &CachedLookup{strategy: strategy, cache: newStaleCache[*UserInfo](ttl, userAbsent)}
}

// userAbsent recognises a strategy's "no such user".
func userAbsent(err error) bool {
	var notFound *ErrUserNotFound
	return errors.As(err, &notFound) || errors.Is(err, ErrUnknownUser)
}

// LookupUser looks up a user, using cache if available.
func (c *CachedLookup) LookupUser(ctx context.Context, username string) (*UserInfo, error) {
	return c.cache.get(ctx, username, func(ctx context.Context) (*UserInfo, error) {
		info, err := c.strategy.LookupUser(ctx, username)
		if err != nil {
			return nil, err
		}
		return info, nil
	})
}

// Name returns the name of the underlying strategy.
func (c *CachedLookup) Name() string {
	return c.strategy.Name()
}

// OnStale registers fn to be told when an expired answer is returned
// because its lookup is slow or failed, and when that lookup fails. It is
// called at most once each per lookup. nil removes it.
func (c *CachedLookup) OnStale(fn func(StaleAnswer)) { c.cache.onStale(fn) }

// ClearCache clears all cached entries.
func (c *CachedLookup) ClearCache() { c.cache.clear() }

// defaultLookup is the global lookup instance, initialized on first use.
var (
	defaultLookup     LookupStrategy
	defaultLookupOnce sync.Once
)

// DefaultLookup returns the default lookup strategy for the system.
func DefaultLookup() LookupStrategy {
	defaultLookupOnce.Do(func() {
		defaultLookup = NewCachedLookup(selectBestStrategy(), time.Minute)
	})
	return defaultLookup
}

// selectBestStrategy is defined in uidgid_select.go and uidgid_select_nocgo.go
// with different implementations based on CGO availability.

// LookupUser is a convenience function using the default lookup strategy.
func LookupUser(ctx context.Context, username string) (*UserInfo, error) {
	return DefaultLookup().LookupUser(ctx, username)
}

// ErrUserNotFound is returned when a user is not found.
type ErrUserNotFound struct {
	Username string
}

func (e *ErrUserNotFound) Error() string {
	return fmt.Sprintf("user not found: %s", e.Username)
}
