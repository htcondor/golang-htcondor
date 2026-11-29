package httpserver

import (
	"slices"
	"sync"
	"time"
)

// sessionCacheTTL is the longest a session read from http_sessions is
// served from memory without reading the row again.
//
// It bounds only changes made behind this process's back. Every change
// this server makes to a session -- sign-out, a placementd account
// re-read or re-pointed, a placement-only session rotated -- goes
// through SessionStore, which drops the cached copy as it writes, so the
// next request sees it at once. A session's expiry is checked on every
// hit, so it ends on time whatever its age in the cache. What waits for
// this TTL is a row deleted or edited by something other than this
// SessionStore: another process opening the same database file, or an
// operator with the sqlite3 shell.
//
// The cache exists because looking a session up is a whole SQLite
// query: database/sql compiles the statement afresh on every call, the
// read transaction takes and releases a WAL lock with a pair of fcntl(2)
// calls, and the timestamps are parsed from text -- tens of microseconds
// with the pure-Go driver. A request authenticated by a cookie looks its
// session up several times (to mint the token, to choose the cedar
// session cache, to name the caller, to choose owner scoping, and to arm
// credential renewal), and every page makes several requests.
const sessionCacheTTL = 10 * time.Second

// sessionCacheSweepAt is the entry count at which an insert first sweeps
// entries out of their TTL. Entries are made only for sessions that
// exist, so this is about tidiness, not about bounding what a caller can
// make the server hold.
const sessionCacheSweepAt = 1024

// sessionCache is SessionStore's memory of recent lookups, keyed by
// sessionKey (the digest stored in http_sessions, never the cookie).
type sessionCache struct {
	mu      sync.Mutex
	entries map[string]cachedSession
	// gen counts invalidations. A lookup that misses notes it before
	// reading the database and stores what it read only if no
	// invalidation happened meanwhile: otherwise a sign-out landing
	// between the read and the store would be undone by the store.
	gen uint64
}

type cachedSession struct {
	data    SessionData
	fetched time.Time
}

// get returns a copy of the session cached under key, when there is one
// that is younger than sessionCacheTTL and not expired at now.
func (c *sessionCache) get(key string, now time.Time) (*SessionData, bool) {
	c.mu.Lock()
	e, ok := c.entries[key]
	c.mu.Unlock()
	if !ok || now.Sub(e.fetched) >= sessionCacheTTL || !now.Before(e.data.ExpiresAt) {
		return nil, false
	}
	return cloneSessionData(&e.data), true
}

// generation is the invalidation count to hand put after a database read.
func (c *sessionCache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// put caches a copy of sd under key, read at fetched, unless an
// invalidation happened since gen was taken.
func (c *sessionCache) put(key string, sd *SessionData, gen uint64, fetched time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedSession)
	}
	if len(c.entries) >= sessionCacheSweepAt {
		for k, e := range c.entries {
			if fetched.Sub(e.fetched) >= sessionCacheTTL || !fetched.Before(e.data.ExpiresAt) {
				delete(c.entries, k)
			}
		}
	}
	c.entries[key] = cachedSession{data: *cloneSessionData(sd), fetched: fetched}
}

// invalidate forgets key and fails any put whose read started before it.
func (c *sessionCache) invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	delete(c.entries, key)
}

// forget drops key without failing puts in flight: for a lookup that
// found the session gone. A put racing it read the row before it went,
// and whatever removed the row invalidated the cache itself if it was
// this store, or is bounded by the TTL if it was not.
func (c *sessionCache) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// cloneSessionData copies sd deeply enough that a caller changing the
// copy -- its groups, its placementd account -- cannot change the cache.
func cloneSessionData(sd *SessionData) *SessionData {
	out := *sd
	out.Groups = slices.Clone(sd.Groups)
	if sd.Placement != nil {
		p := *sd.Placement
		p.Authorizations = slices.Clone(sd.Placement.Authorizations)
		p.Projects = slices.Clone(sd.Placement.Projects)
		out.Placement = &p
	}
	return &out
}
