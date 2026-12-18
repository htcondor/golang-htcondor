package httpserver

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/ory/fosite"
	"github.com/ory/fosite/handler/oauth2"
)

// idTokenScope asks for the grant's access token to be an HTCondor
// IDTOKEN: signed with the pool key, for the grant's user, bounded by
// the grant's levels, expiring with the access token. HTCondor's own
// tools can then present it to the schedd directly.
//
// It is not advertised. Agents tend to ask for every advertised scope,
// and this one is for a CLI that writes the token where HTCondor's tools
// look for one.
const idTokenScope = "htcondor:idtoken"

// idTokenAccessStrategy is the HMAC strategy, except that an access token
// for a grant holding idTokenScope is an IDTOKEN. fosite stores and looks
// up every access token by its signature, so the IDTOKEN is revoked,
// introspected and refreshed like any other access token.
//
// When the IDTOKEN cannot be minted -- no signing key, multi-AP mode, a
// grant whose scopes map to no level -- the access token is the usual
// opaque one.
type idTokenAccessStrategy struct {
	oauth2.CoreStrategy
	hooks atomic.Pointer[grantIDTokenHooks]
}

// grantIDTokenHooks mint and verify the IDTOKEN form of an access token.
// The Handler supplies them once it exists; until then every access
// token is opaque, and an IDTOKEN-shaped one never validates.
type grantIDTokenHooks struct {
	mint   func(ctx context.Context, r fosite.Requester) (string, error)
	verify func(token string) error
}

func newIDTokenAccessStrategy(core oauth2.CoreStrategy) *idTokenAccessStrategy {
	return &idTokenAccessStrategy{CoreStrategy: core}
}

// setHooks installs the mint and verify functions.
func (s *idTokenAccessStrategy) setHooks(h *grantIDTokenHooks) {
	s.hooks.Store(h)
}

// isAccessIDToken reports whether token has the shape of an IDTOKEN-form
// access token: a JWT, as against fosite's ory_at_<key>.<signature>.
func isAccessIDToken(token string) bool {
	return !strings.HasPrefix(token, "ory_") && strings.Count(token, ".") == 2
}

// wantsAccessIDToken reports whether r's access token should be an
// IDTOKEN: the grant holds the scope and the client may still have it.
func wantsAccessIDToken(r fosite.Requester) bool {
	if !r.GetGrantedScopes().Has(idTokenScope) {
		return false
	}
	client := r.GetClient()
	return client != nil && client.GetScopes().Has(idTokenScope)
}

func (s *idTokenAccessStrategy) GenerateAccessToken(ctx context.Context, r fosite.Requester) (string, string, error) {
	if wantsAccessIDToken(r) {
		if hooks := s.hooks.Load(); hooks != nil {
			token, err := hooks.mint(ctx, r)
			if err == nil {
				return token, s.AccessTokenSignature(ctx, token), nil
			}
			// A project the token may not name, a grant bound to a
			// project the account left, or none where one is required,
			// refuses the grant: an opaque token in its place would hide
			// why.
			if errors.Is(err, errProjectRequired) || errors.Is(err, errProjectRefused) || errors.Is(err, errProjectMembershipChanged) {
				return "", "", fosite.ErrAccessDenied.WithWrap(grantTokenRefusal{err}).WithHint(err.Error())
			}
			// mint logged why; the grant still gets a working,
			// opaque access token.
		}
	}
	return s.CoreStrategy.GenerateAccessToken(ctx, r)
}

// grantTokenRefusal is a grant whose IDTOKEN may not be minted: its project
// is refused or required. fosite's refresh and code exchange report any
// error from GenerateAccessToken as server_error, which a client retries;
// the token endpoint finds this one in the chain and answers invalid_grant
// (grantRefusalError).
type grantTokenRefusal struct{ err error }

func (e grantTokenRefusal) Error() string { return e.err.Error() }
func (e grantTokenRefusal) Unwrap() error { return e.err }

// grantRefusalError is err as the token endpoint answers it: invalid_grant,
// with the reason, for a grantTokenRefusal anywhere in its chain, else err.
func grantRefusalError(err error) error {
	var refusal grantTokenRefusal
	if !errors.As(err, &refusal) {
		return err
	}
	return fosite.ErrInvalidGrant.WithWrap(refusal).WithHint(capitalize(refusal.Error()) + ".")
}

// AccessTokenSignature is the key fosite stores the token under. For an
// IDTOKEN it is the JWT's signature segment.
func (s *idTokenAccessStrategy) AccessTokenSignature(ctx context.Context, token string) string {
	if isAccessIDToken(token) {
		return token[strings.LastIndex(token, ".")+1:]
	}
	return s.CoreStrategy.AccessTokenSignature(ctx, token)
}

// ValidateAccessToken is called after fosite found the stored session for
// the token's signature. For an IDTOKEN it checks the signature with the
// pool key and the session's expiry, as the HMAC strategy does for an
// opaque token.
func (s *idTokenAccessStrategy) ValidateAccessToken(ctx context.Context, r fosite.Requester, token string) error {
	if !isAccessIDToken(token) {
		return s.CoreStrategy.ValidateAccessToken(ctx, r, token)
	}
	hooks := s.hooks.Load()
	if hooks == nil {
		return fosite.ErrTokenSignatureMismatch.WithHint("IDTOKEN access tokens are not available.")
	}
	if err := hooks.verify(token); err != nil {
		return fosite.ErrTokenSignatureMismatch.WithWrap(err).WithDebug(err.Error())
	}
	exp := r.GetSession().GetExpiresAt(fosite.AccessToken)
	if exp.IsZero() || !exp.After(time.Now().UTC()) {
		return fosite.ErrTokenExpired.WithHintf("Access token expired at '%s'.", exp)
	}
	return nil
}

// grantIDTokensAvailable reports whether this server can mint IDTOKEN
// access tokens at all. Multi-AP mode has no single pool key to sign
// with.
func (h *Handler) grantIDTokensAvailable() bool {
	return h.multi == nil && h.signingKeyPath != "" && h.trustDomain != ""
}

// mintAccessIDToken mints the IDTOKEN form of r's access token. It
// expires when the access token does, carries the grant's levels as
// generateGrantHTCondorToken would map them, and lists the grant's other
// scopes -- idTokenScope among them -- after the levels, which marks it
// as an access token of this server rather than a pool token to pass
// through.
func (h *Handler) mintAccessIDToken(_ context.Context, r fosite.Requester) (string, error) {
	clientID := ""
	if c := r.GetClient(); c != nil {
		clientID = c.GetID()
	}
	token, jti, exp, err := h.mintAccessIDTokenFor(r)
	if err != nil {
		h.logger.Warn(logging.DestinationSecurity, "Issuing an opaque access token in place of the IDTOKEN the grant asked for",
			"client_id", clientID, "error", err)
		return "", err
	}
	h.logger.Info(logging.DestinationSecurity, "Issued IDTOKEN access token",
		"client_id", clientID, "subject", h.extractUsernameFromToken(r), "jti", jti, "exp", exp)
	return token, nil
}

func (h *Handler) mintAccessIDTokenFor(r fosite.Requester) (string, string, time.Time, error) {
	if !h.grantIDTokensAvailable() {
		return "", "", time.Time{}, errors.New("this server does not sign IDTOKENs")
	}
	if ar, ok := r.(fosite.AccessRequester); ok && ar.GetGrantTypes().ExactOne("client_credentials") {
		return "", "", time.Time{}, errors.New("a client credentials grant has no user to issue an IDTOKEN for")
	}
	username := h.extractUsernameFromToken(r)
	if username == "" {
		return "", "", time.Time{}, errors.New("the grant names no user")
	}
	exp := r.GetSession().GetExpiresAt(fosite.AccessToken)
	if exp.IsZero() {
		return "", "", time.Time{}, errors.New("the access token has no expiry")
	}
	var extra []string
	for _, scope := range r.GetGrantedScopes() {
		if !strings.HasPrefix(scope, "condor:/") {
			extra = append(extra, scope)
		}
	}
	token, jti, err := h.mintGrantIDToken(grantIDTokenRequest{
		username:    username,
		identity:    grantIdentity(r),
		scopes:      grantScopes(r),
		issuedAt:    time.Now(),
		expiresAt:   exp,
		extraScopes: extra,
	})
	if err != nil {
		return "", "", time.Time{}, err
	}
	return token, jti, exp, nil
}

// verifyAccessIDToken checks token's signature against the pool key.
// fosite has already found the grant stored under that signature, so a
// valid signature means this is the token issued for it, unaltered.
func (h *Handler) verifyAccessIDToken(token string) error {
	if !h.grantIDTokensAvailable() {
		return errors.New("this server does not sign IDTOKENs")
	}
	_, err := verifyPoolJWT(filepath.Dir(h.signingKeyPath), filepath.Base(h.signingKeyPath), token)
	return err
}

// carriesIDTokenScope reports whether a token's claims list idTokenScope
// in their scope claim.
func carriesIDTokenScope(claims map[string]any) bool {
	scope, _ := claims["scope"].(string)
	for _, s := range strings.Fields(scope) {
		if s == idTokenScope {
			return true
		}
	}
	return false
}

// isAccessIDTokenOfOurs reports whether token claims to be an access
// token this server issued in IDTOKEN form. The claim is unverified: it
// only routes the token to the authorization server, which refuses one
// it did not issue.
func isAccessIDTokenOfOurs(token string) bool {
	return isAccessIDToken(token) && inspectToken(token).AccessIDToken
}

// errAccessIDTokenNotForwarded is cacheForwardedToken refusing one of
// this server's access tokens.
var errAccessIDTokenNotForwarded = errors.New("an OAuth2 access token of this server, not a token to forward")

// cacheForwardedToken is tokenCache.Add, which takes a JWT as a pool token
// to pass to the schedd as is, except that it refuses an access token of
// this server in IDTOKEN form. The schedd would accept that on its
// signature alone, so neither revocation of its grant nor the grant's
// scopes would be checked; it must go to the authorization server, as an
// opaque access token does.
func (h *Handler) cacheForwardedToken(token string) (*TokenCacheEntry, error) {
	if isAccessIDTokenOfOurs(token) {
		return nil, errAccessIDTokenNotForwarded
	}
	return h.tokenCache.Add(token)
}
