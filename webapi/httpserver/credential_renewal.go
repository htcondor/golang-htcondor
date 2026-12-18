package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// The IDTOKENs this server mints for a caller last a minute or five,
// because each is minted for one request. What a request starts can last
// longer -- a stream that keeps polling the schedd, a watch poll shared by
// several viewers, an interactive session's lease -- and copying the
// request's token into it hands it a credential that expires under it.
// Every place that mints one therefore attaches a renewer beside it
// (htcondor.WithRenewableSecurityConfig), and the token is minted again
// from the same identity and authorization when it is about to expire.
//
// A renewal is a fresh act of minting, so it is never made on the strength
// of the original one alone: each renewer first re-checks whatever
// authorized the caller -- the session row, the OAuth2 grant, the API key,
// the live request -- and refuses once that has been revoked, logged out,
// disabled or has expired. The short token lifetime stays what bounds how
// long a revocation takes to reach running work.

// reminter mints a caller's token again, after re-checking the source it
// was minted from.
type reminter func(ctx context.Context) (string, error)

// sessionKeyer is the session cache and tag a token this server minted is
// used with, derived from what the token authorizes.
type sessionKeyer func(token string) (*security.SessionCache, string)

// renewWith is the renewer for base, a config built around a token this
// server minted: remint mints the token again, and the config is rebuilt
// around it as base was. It keeps base's session cache and tag -- they
// stand for the grant, not for one token -- unless rekey is set: then the
// cache and tag are rekey's for the new token, which may authorize
// something else (a session that selected another project). Nil when
// remint is: a credential the caller presented cannot be renewed here.
func renewWith(cfg *config.Config, base *security.SecurityConfig, remint reminter, rekey sessionKeyer) htcondor.SecurityConfigRenewer {
	if remint == nil {
		return nil
	}
	cache, tag := base.SessionCache, base.SecurityTag
	return func(ctx context.Context) (*security.SecurityConfig, error) {
		tok, err := remint(ctx)
		if err != nil {
			return nil, err
		}
		cache, tag := cache, tag
		if rekey != nil {
			cache, tag = rekey(tok)
		}
		sc, err := configureSecurityForToken(cfg, tok, cache, false)
		if err != nil {
			return nil, err
		}
		sc.SecurityTag = tag
		return sc, nil
	}
}

// digestRekey is rekey, or, for a credential tagged by its own digest in a
// cache that is not one user's (a bearer grant's), a keyer that keeps the
// cache and tags a renewal by its own new token: the renewal may name
// another project than the first (a changed default where one is
// required).
func digestRekey(rekey sessionKeyer, cache *security.SessionCache, privateUserCache bool, sessionTag string) sessionKeyer {
	if rekey != nil || privateUserCache || sessionTag != "" {
		return rekey
	}
	return func(tok string) (*security.SessionCache, string) {
		return cache, sessionTagFor("", tok)
	}
}

var (
	// errGrantExpired is a renewal refused because the grant the
	// credential was minted from has itself expired.
	errGrantExpired = errors.New("the grant this credential was minted from has expired")
	// errGrantChanged is a renewal refused because the grant now carries
	// different scopes than the credential was minted with. Re-minting
	// under the old session tag would let the new token resume sessions
	// negotiated with the old authority, so the holder fails and the
	// caller's next request starts over.
	errGrantChanged = errors.New("the grant this credential was minted from has changed its scopes")
	// errSessionEnded is a renewal refused because the browser session it
	// was minted for has been logged out or has expired.
	errSessionEnded = errors.New("the session this credential was minted for has ended")
	// errRequestEnded is a renewal refused because the request whose
	// asserted identity it was minted for is over.
	errRequestEnded = errors.New("the request this credential was minted for has ended")
)

// grantReauthInterval is how often a renewal also re-runs the grant's
// authorization policy (reauthorizeGrant: lifetime cap, group policy,
// revocation oracles). Its liveness -- revoked, expired, or its parent
// grant gone -- is checked on every renewal; the policy, which can reach
// the schedd through the oracles, at most this often per grant.
const grantReauthInterval = 5 * time.Minute

// grantReauthLimiter remembers when each grant's policy was last re-run.
type grantReauthLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// due reports whether grant id's policy should be re-run now, and if so
// records that it is being.
func (l *grantReauthLimiter) due(id string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if t, ok := l.last[id]; ok && now.Sub(t) < grantReauthInterval {
		return false
	}
	if len(l.last) >= 4096 {
		for k, t := range l.last {
			if now.Sub(t) >= grantReauthInterval {
				delete(l.last, k)
			}
		}
	}
	l.last[id] = now
	return true
}

// checkOAuth2Grant re-validates the OAuth2 access token a credential was
// minted from: it is still active, unexpired and unrevoked, as is the grant
// it was exchanged from (the same introspection every bearer check uses),
// and it still carries the scopes the credential was minted with. Every
// few minutes it also re-runs the grant's authorization policy, which
// revokes the grant on a refusal exactly as a refresh would.
func (s *Handler) checkOAuth2Grant(ctx context.Context, bearer string, scopes []string) error {
	_, err := s.checkOAuth2GrantIdentity(ctx, bearer, scopes)
	return err
}

// checkOAuth2GrantIdentity is checkOAuth2Grant, also returning the sign-in
// identity the grant names (see grantIdentity).
func (s *Handler) checkOAuth2GrantIdentity(ctx context.Context, bearer string, scopes []string) (string, error) {
	if s.oauth2Provider == nil {
		return "", errors.New("OAuth2 is not configured; the grant cannot be re-checked")
	}
	ar, err := s.oauth2Provider.IntrospectAccessToken(ctx, bearer)
	if err != nil {
		return "", fmt.Errorf("the OAuth2 grant behind this credential is no longer active: %w", err)
	}
	if !sameScopes(grantScopes(ar), scopes) {
		return "", errGrantChanged
	}
	if s.grantReauth.due(ar.GetID(), time.Now()) {
		granted, err := s.reauthorizeGrant(ctx, ar)
		if err != nil {
			return "", fmt.Errorf("the OAuth2 grant behind this credential was refused on reauthorization: %w", err)
		}
		if !sameScopes(withProjectScope(granted, grantProjectLimit(ar)), scopes) {
			return "", errGrantChanged
		}
	}
	return grantIdentity(ar), nil
}

// grantRecheckInterval is how long a cached OAuth2 bearer is served
// before its grant is checked again, so a revoked or expired grant stops
// working within this long on every REST route.
const grantRecheckInterval = 30 * time.Second

// cachedBearer is the token cache's entry for a bearer, if it has one
// that may still be used: a cached grant is checked again every
// grantRecheckInterval (see recheckCachedGrant), so revoking it ends its
// use within that long rather than only at the credential's next re-mint.
func (s *Handler) cachedBearer(ctx context.Context, bearer string) (*TokenCacheEntry, bool, error) {
	entry, ok := s.tokenCache.Get(bearer)
	if !ok {
		return nil, false, nil
	}
	ok, err := s.recheckCachedGrant(ctx, bearer, entry.Scopes)
	if !ok {
		return nil, false, err
	}
	return entry, true, nil
}

// recheckCachedGrant checks the grant behind a cached OAuth2 bearer once
// grantRecheckInterval has passed since it was last found active. It
// reports whether the cached entry may still be used. On any failure the
// entry is dropped; a grant whose scopes changed is not an error, and the
// caller resolves the bearer afresh.
func (s *Handler) recheckCachedGrant(ctx context.Context, bearer string, scopes []string) (bool, error) {
	if !s.tokenCache.GrantCheckDue(bearer, grantRecheckInterval) {
		return true, nil
	}
	err := s.checkOAuth2Grant(ctx, bearer, scopes)
	if err == nil {
		s.tokenCache.MarkGrantChecked(bearer)
		return true, nil
	}
	s.tokenCache.Remove(bearer)
	if errors.Is(err, errGrantChanged) {
		return false, nil
	}
	return false, err
}

func sameScopes(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

// grantReminter mints the credential for an opaque OAuth2 bearer again,
// while the grant behind it is still good (checkOAuth2Grant) and before its
// expiry, and records it against the bearer so later requests start from
// the fresh one.
func (s *Handler) grantReminter(bearer, username string, scopes []string, notAfter time.Time) reminter {
	scopes = slices.Clone(scopes)
	return func(ctx context.Context) (string, error) {
		if !notAfter.IsZero() && !time.Now().Before(notAfter) {
			return "", errGrantExpired
		}
		identity, err := s.checkOAuth2GrantIdentity(ctx, bearer, scopes)
		if err != nil {
			return "", err
		}
		tok, err := s.generateGrantHTCondorToken(username, identity, scopes)
		if err != nil {
			return "", err
		}
		s.tokenCache.SetCondorCredential(bearer, tok, scopes)
		return tok, nil
	}
}

// requestReminter mints a session-cookie or user-header request's token
// again for subject. Nil for a request whose token was presented, not
// minted (subject empty).
//
// A session-cookie token renews while its http_sessions row is still there
// and unexpired, so logging out ends it. Each renewal reads the row afresh,
// not from SessionStore's cache. A user-header identity has nothing behind
// it to re-check -- the proxy asserted it for one request -- so it renews
// only while that request is still in progress: a stream the caller holds
// open, not work the request left behind.
func (s *Handler) requestReminter(r *http.Request, subject string) reminter {
	if subject == "" {
		return nil
	}
	var live func() error
	if sid, err := getSessionCookie(r); err == nil && s.sessionStore != nil {
		if sd := s.sessionStore.Get(sid); sd.IsDirectoryMapped() {
			// Renewed as it was minted: bounded by the placementd account,
			// which is re-read on the way.
			return func(ctx context.Context) (string, error) {
				now := s.sessionStore.GetFresh(sid)
				if now == nil || now.Username != sd.Username || !now.IsDirectoryMapped() {
					return "", errSessionEnded
				}
				tok, _, err := s.mintPlacementSessionToken(ctx, sid, now)
				return tok, err
			}
		} else if sd != nil {
			user := sd.Username
			live = func() error {
				if now := s.sessionStore.GetFresh(sid); now == nil || now.Username != user {
					return errSessionEnded
				}
				return nil
			}
		}
	}
	if live == nil {
		reqCtx := r.Context()
		live = func() error {
			if reqCtx.Err() != nil {
				return errRequestEnded
			}
			return nil
		}
	}
	return func(ctx context.Context) (string, error) {
		if err := live(); err != nil {
			return "", err
		}
		tok, _, err := s.mintRequestToken(ctx, subject, "renewal")
		return tok, err
	}
}

// cachedGrantReminter is grantReminter for a bearer whose credential was
// minted from an opaque grant on its first request and cached: it expires
// long before the grant does. Nil when the cached credential is the bearer
// itself.
func (s *Handler) cachedGrantReminter(entry *TokenCacheEntry, bearer, credential string) reminter {
	if entry == nil || credential == bearer {
		return nil
	}
	return s.grantReminter(bearer, entry.Username, entry.Scopes, entry.Expiration)
}
