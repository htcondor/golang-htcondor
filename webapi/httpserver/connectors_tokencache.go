package httpserver

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
)

// connectorTokenReuseMargin is how long a cached access token must
// still have to run before it is handed out again.
const connectorTokenReuseMargin = time.Minute

// connectorTokenCache keeps the access token each user's grant last
// yielded, so a burst of requests -- a person browsing a data source,
// a page asking for a picker token -- renews once rather than once per
// request.
//
// An entry is tied to the refresh token it was minted from: connecting
// again stores a different one, and the old access token is not
// reused for the new grant. A disconnected grant has no refresh token
// to compare against, so nothing is served for it.
type connectorTokenCache struct {
	mu      sync.Mutex
	entries map[connectorTokenKey]cachedConnectorToken
}

type connectorTokenKey struct {
	user string
	id   string
}

type cachedConnectorToken struct {
	grant [sha256.Size]byte
	tok   connectors.AccessToken
}

func (c *connectorTokenCache) get(user string, id connectors.ID, grant []byte, now time.Time) (connectors.AccessToken, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[connectorTokenKey{user, id.String()}]
	if !ok || e.grant != sha256.Sum256(grant) || !now.Add(connectorTokenReuseMargin).Before(e.tok.Expiry) {
		return connectors.AccessToken{}, false
	}
	return e.tok, true
}

func (c *connectorTokenCache) put(user string, id connectors.ID, grant []byte, tok connectors.AccessToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := connectorTokenKey{user, id.String()}
	if tok.Expiry.IsZero() {
		// A provider that does not say when the token ends gives
		// nothing to reuse it against.
		delete(c.entries, key)
		return
	}
	if c.entries == nil {
		c.entries = make(map[connectorTokenKey]cachedConnectorToken)
	}
	tok.RefreshToken = ""
	c.entries[key] = cachedConnectorToken{grant: sha256.Sum256(grant), tok: tok}
}

// connectorGrantToken is refreshConnectorGrant for a request that needs
// a token now: it serves the last one while it has more than
// connectorTokenReuseMargin left. The caller holds the grant's lock.
//
// Only for a data listing, which is done with the token within
// seconds. A spool, an output write or the browser's chooser may hold a
// token for minutes, and each gets a fresh one.
func (s *Handler) connectorGrantToken(
	ctx context.Context,
	def connectors.Definition,
	user string,
) (connectors.AccessToken, error) {
	store := s.connectorStore()
	if store == nil {
		return s.refreshConnectorGrant(ctx, def, user)
	}
	grant, err := store.RefreshToken(ctx, user, def.ID)
	if err != nil {
		return s.refreshConnectorGrant(ctx, def, user)
	}
	if tok, ok := s.connectorTokens.get(user, def.ID, grant, time.Now()); ok {
		return tok, nil
	}
	tok, err := s.refreshConnectorGrant(ctx, def, user)
	if err != nil {
		return tok, err
	}
	// Key it to the refresh token the store holds now, which a
	// rotating provider has just replaced.
	if now, err := store.RefreshToken(ctx, user, def.ID); err == nil {
		s.connectorTokens.put(user, def.ID, now, tok)
	}
	return tok, nil
}
