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

package siteagent

import (
	"context"
	"errors"
	"sync"
	"time"
)

// refreshLeeway is how long before its expiry an access token is
// replaced, so a request does not leave with a token that expires on
// the way.
const refreshLeeway = time.Minute

// TokenStore keeps the refresh token where every agent process of the
// user can find it.
//
// The server rotates refresh tokens on use, so processes that share a
// store must take turns: a second agent that refreshes with the token
// the first one holds in memory spends it, and the first one's next
// refresh is refused. Begin is where they take turns.
type TokenStore interface {
	// Begin is called before each refresh. It holds off other
	// processes' refreshes until end is called, and returns the
	// refresh token stored now, or "" when there is none.
	Begin() (stored string, end func(), err error)
	// Save replaces the stored refresh token prev with next.
	Save(prev, next string) error
}

// TokenSource hands out the agent's access token, refreshing it a
// little before it expires. Each rotated refresh token is saved before
// the source moves on, and a token another process stored since is
// used in place of the one in memory.
//
// Refreshes are serialized within the process too: two concurrent
// refreshes with one refresh token would make the second fail, and a
// server may take the reuse of a rotated token for theft and revoke
// the agent.
type TokenSource struct {
	client *Client
	md     *Metadata
	store  TokenStore
	now    func() time.Time

	mu  sync.Mutex
	tok Token
	// saved is the refresh token as last read from or written to the
	// store. It differs from tok.RefreshToken while a save is owed.
	saved string
}

// NewTokenSource returns a source that starts from initial: a fresh
// grant, or only a refresh token read from the store. md may be nil;
// it is discovered on the first refresh. store may be nil when nothing
// is kept.
func NewTokenSource(c *Client, md *Metadata, initial Token, store TokenStore) *TokenSource {
	return &TokenSource{client: c, md: md, store: store, now: time.Now, tok: initial, saved: initial.RefreshToken}
}

// Token returns an access token that is good for at least a minute, or
// has no stated expiry.
func (s *TokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.validLocked() {
		return s.tok.AccessToken, nil
	}
	return s.refreshLocked(ctx)
}

// ForceRefresh replaces stale, an access token the server refused. If
// another caller has already replaced it, the newer token is returned
// without another refresh.
func (s *TokenSource) ForceRefresh(ctx context.Context, stale string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok.AccessToken != stale && s.validLocked() {
		return s.tok.AccessToken, nil
	}
	return s.refreshLocked(ctx)
}

func (s *TokenSource) validLocked() bool {
	if s.tok.AccessToken == "" {
		return false
	}
	return s.tok.Expiry.IsZero() || s.now().Add(refreshLeeway).Before(s.tok.Expiry)
}

// metadata returns the server's metadata, discovering it the first
// time.
func (s *TokenSource) metadata(ctx context.Context) (*Metadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.md == nil {
		md, err := s.client.Discover(ctx)
		if err != nil {
			return nil, err
		}
		s.md = md
	}
	return s.md, nil
}

// refreshTimeout bounds one refresh exchange, which the caller's context
// does not cancel.
const refreshTimeout = time.Minute

func (s *TokenSource) refreshLocked(ctx context.Context) (string, error) {
	if s.md == nil {
		md, err := s.client.Discover(ctx)
		if err != nil {
			return "", err
		}
		s.md = md
	}
	rt := s.tok.RefreshToken
	if s.store != nil {
		stored, end, err := s.store.Begin()
		if err != nil {
			return "", &PersistError{Err: err}
		}
		defer end()
		if stored != "" && stored != s.saved {
			// Another process refreshed since this one last looked;
			// the token in memory is spent.
			rt, s.saved = stored, stored
		}
	}
	if rt == "" {
		return "", ErrReauthRequired
	}
	// The server spends rt as soon as it answers, so a refresh that has
	// started finishes and is saved even when the caller stops waiting
	// (an agent stopping mid-refresh would otherwise keep a spent token
	// and need enrolling again). refreshTimeout bounds it instead.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	nt, err := s.client.Refresh(rctx, s.md, rt)
	if err != nil {
		return "", err
	}
	if nt.RefreshToken == "" {
		// A server that does not rotate keeps the old one valid.
		nt.RefreshToken = rt
	}
	// The old refresh token is spent now, whatever happens to the
	// save: keep the new one in memory.
	s.tok = *nt
	if s.store != nil && s.saved != s.tok.RefreshToken {
		if err := s.store.Save(s.saved, s.tok.RefreshToken); err != nil {
			return "", &PersistError{Err: err}
		}
		s.saved = s.tok.RefreshToken
	}
	return s.tok.AccessToken, nil
}

// PersistError is a failure to read or save the stored refresh token.
type PersistError struct{ Err error }

func (e *PersistError) Error() string {
	return "keeping the agent's credentials: " + e.Err.Error()
}

func (e *PersistError) Unwrap() error { return e.Err }

// IsPersistError reports whether err is a failure to keep credentials.
func IsPersistError(err error) bool {
	var pe *PersistError
	return errors.As(err, &pe)
}
