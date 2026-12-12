package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ory/fosite"
)

// A confined scope makes a bearer token good for a few endpoints and
// nothing else, whatever other scopes or identity it carries. Each entry
// names the scope, what a bearer holding it may call, and what every other
// route answers it with.
type confinedScope struct {
	scope   string
	allowed func(method, path string) bool
	refusal string
}

// confinedScopes are the scopes confinedBearerGate enforces. A bearer that
// holds more than one is allowed only where every one of them allows it.
var confinedScopes = []confinedScope{
	{
		scope:   placementScope,
		allowed: placementBearerAllowed,
		refusal: "A placement token can only request a placement token.",
	},
	{
		scope:   identityScope,
		allowed: identityBearerAllowed,
		refusal: "This token can only be used to ask who you are, at /api/v1/whoami.",
	},
}

// confinedSet is the set of confinedScopes a grant holds, one bit per entry.
type confinedSet uint8

// confinedSetOf is the confinedSet of a grant's scopes.
func confinedSetOf(scopes []string) confinedSet {
	var set confinedSet
	for i, c := range confinedScopes {
		for _, s := range scopes {
			if s == c.scope {
				set |= 1 << i
				break
			}
		}
	}
	return set
}

// holds reports whether the set includes scope.
func (set confinedSet) holds(scope string) bool {
	for i, c := range confinedScopes {
		if c.scope == scope {
			return set&(1<<i) != 0
		}
	}
	return false
}

// gateBearer returns the bearer token on r for the gate, or "".
//
// The scheme is matched without regard to case, and surrounding space is
// dropped, so the gate sees every token any handler below it would accept:
// the MCP endpoint reads the scheme case-insensitively.
func gateBearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// confinedBearerGate keeps a bearer token holding a confined scope to the
// endpoints that scope is for. Every other route refuses it before a handler
// runs. It reports whether it refused.
//
// Which confined scopes a bearer holds is cached by the token's hash: a
// grant's confined scopes never change (it can neither gain nor lose one;
// see the admin scope editor), so the answer is stable.
func (h *Handler) confinedBearerGate(w http.ResponseWriter, r *http.Request) bool {
	if h.oauth2Provider == nil {
		return false
	}
	bearer := gateBearer(r)
	if bearer == "" {
		return false
	}
	set := h.confinedBearers.held(r.Context(), h, bearer)
	if set == 0 {
		return false
	}
	for i, c := range confinedScopes {
		if set&(1<<i) != 0 && !c.allowed(r.Method, r.URL.Path) {
			h.writeError(w, http.StatusForbidden, c.refusal)
			return true
		}
	}
	return false
}

// confinedBearerCache remembers which confined scopes bearers hold.
type confinedBearerCache struct {
	mu      sync.Mutex
	entries map[string]confinedBearerEntry
}

type confinedBearerEntry struct {
	set   confinedSet
	until time.Time
}

const confinedBearerCacheMax = 10000

// held is the confinedSet of the grant behind bearer, or none for a token
// this server did not issue or that is no longer live.
func (c *confinedBearerCache) held(ctx context.Context, h *Handler, bearer string) confinedSet {
	sum := sha256.Sum256([]byte(bearer))
	key := hex.EncodeToString(sum[:])
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now.Before(e.until) {
		c.mu.Unlock()
		return e.set
	}
	c.mu.Unlock()

	var set confinedSet
	until := now.Add(time.Hour)
	if ar, err := h.oauth2Provider.IntrospectAccessToken(ctx, bearer); err == nil {
		set = confinedSetOf(ar.GetGrantedScopes())
		if exp := ar.GetSession().GetExpiresAt(fosite.AccessToken); !exp.IsZero() && exp.Before(until) {
			until = exp
		}
	} else {
		// Not a token this server issued, or not live: nothing to keep
		// out here, and the handler will refuse it if it must. Not
		// cached for long, so a token issued a moment later is seen.
		until = now.Add(time.Minute)
	}
	c.mu.Lock()
	if c.entries == nil || len(c.entries) >= confinedBearerCacheMax {
		c.entries = make(map[string]confinedBearerEntry)
	}
	c.entries[key] = confinedBearerEntry{set: set, until: until}
	c.mu.Unlock()
	return set
}
