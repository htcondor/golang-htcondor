package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ory/fosite"

	"github.com/htcondor/golang-htcondor/logging"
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

// headerBearer returns the bearer token in r's Authorization header, or "".
// The scheme is matched without regard to case, as the MCP endpoint and
// fosite match it, and surrounding space is dropped.
func headerBearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// gateBearers returns every bearer token a handler below the gate could
// accept from r: the Authorization header's, as written and trimmed, and on
// the introspection endpoints the access_token form value, which fosite
// reads when the header carries none.
func gateBearers(r *http.Request) []string {
	var out []string
	add := func(tok string) {
		for _, t := range []string{tok, strings.TrimSpace(tok)} {
			if t != "" && !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	if _, raw, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && headerBearer(r) != "" {
		add(raw)
	}
	if isIntrospectionPath(r.URL.Path) {
		add(fosite.AccessTokenFromRequest(r))
	}
	return out
}

// isIntrospectionPath reports whether path is this server's RFC 7662
// endpoint, under either spelling.
func isIntrospectionPath(path string) bool {
	return path == oauth2EndpointPathFor(true, "introspect") || path == oauth2EndpointPathFor(false, "introspect")
}

// confinedBearerGate keeps a bearer token holding a confined scope to the
// endpoints that scope is for. Every other route refuses it before a handler
// runs. It reports whether it refused.
//
// Which confined scopes a bearer holds is cached by the token's hash: a
// grant's confined scopes never change (it can neither gain nor lose one;
// see the admin scope editor), so the answer is stable. A bearer whose
// grant cannot be read -- a storage error, a cancelled request -- is
// refused, and nothing is cached for it.
func (h *Handler) confinedBearerGate(w http.ResponseWriter, r *http.Request) bool {
	if h.oauth2Provider == nil {
		return false
	}
	var set confinedSet
	for _, bearer := range gateBearers(r) {
		held, err := h.confinedBearers.held(r.Context(), h, bearer)
		if err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Could not read the grant behind a bearer token",
				"method", r.Method, "path", r.URL.Path, "error", err)
			h.writeError(w, http.StatusServiceUnavailable, "This token could not be checked right now; try again.")
			return true
		}
		set |= held
	}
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

// confinedBearerCache remembers which confined scopes bearers hold, and
// which project they are limited to (project_limit.go).
type confinedBearerCache struct {
	mu      sync.Mutex
	entries map[string]confinedBearerEntry
}

type confinedBearerEntry struct {
	set   confinedSet
	limit projectLimit
	until time.Time
}

const confinedBearerCacheMax = 10000

// held is the confinedSet of the grant behind bearer: none for a token this
// server did not issue or that is no longer live, and an error when
// introspection could not tell (see unreadable).
func (c *confinedBearerCache) held(ctx context.Context, h *Handler, bearer string) (confinedSet, error) {
	e, err := c.entry(ctx, h, bearer)
	return e.set, err
}

// entry is what the grant behind bearer is held to, on held's terms. A site
// agent's grant has no project limit: its token reaches only the agent
// endpoints, which hold it to its own site.
func (c *confinedBearerCache) entry(ctx context.Context, h *Handler, bearer string) (confinedBearerEntry, error) {
	sum := sha256.Sum256([]byte(bearer))
	key := hex.EncodeToString(sum[:])
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now.Before(e.until) {
		c.mu.Unlock()
		return e, nil
	}
	c.mu.Unlock()

	e := confinedBearerEntry{until: now.Add(time.Hour)}
	ar, err := h.oauth2Provider.introspectAnyAccessToken(ctx, bearer)
	switch {
	case err == nil:
		e.set = confinedSetOf(ar.GetGrantedScopes())
		if project := grantProjectLimit(ar.GetGrantedScopes()); project != "" && !isSiteAgentGrant(ar) {
			e.limit = projectLimit{project: project, username: ar.GetSession().GetSubject(), identity: grantIdentity(ar)}
		}
		if exp := ar.GetSession().GetExpiresAt(fosite.AccessToken); !exp.IsZero() && exp.Before(e.until) {
			e.until = exp
		}
	case !unreadable(err):
		// Not a token this server issued, or not live: nothing to keep
		// out here, and the handler will refuse it if it must. Not
		// cached for long, so a token issued a moment later is seen.
		e.until = now.Add(time.Minute)
	default:
		return confinedBearerEntry{}, err
	}
	c.mu.Lock()
	if c.entries == nil || len(c.entries) >= confinedBearerCacheMax {
		c.entries = make(map[string]confinedBearerEntry)
	}
	c.entries[key] = e
	c.mu.Unlock()
	return e, nil
}

// unreadable reports whether an introspection error is a failure to read
// the token's grant -- the store, or the request's own context -- rather than
// an answer that the token is unknown, malformed, expired or revoked.
func unreadable(err error) bool {
	return errors.Is(err, errTokenStorage) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}
