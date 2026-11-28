package httpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"
)

// Authenticating to the htcondordb mirror.
//
// The mirror connection used to offer only whatever the ambient
// SEC_CLIENT_AUTHENTICATION_METHODS provided, which on a containerised
// access point is usually nothing that can work: FS wants a shared
// filesystem and matching uid, Kerberos wants a ccache, and SSL wants a
// certificate the mirror's has not outlived. An observed failure listed
// all three and never mentioned TOKEN, because cedar skips that method
// when it has no token to offer -- so "all authentication methods
// failed" was reporting on a set that excluded the one likely to work.
//
// This daemon already mints IDTOKENs for talking to the schedd on a
// user's behalf. htcondordb's session command requires READ
// (server.go: srv.Handle(command.DBSession, s.handleSession, "READ")),
// so a short-lived token asserting READ for the daemon's own identity is
// enough, and is the method least coupled to how the two are deployed.

// dbMirrorTokenSubject is the identity the mirror token asserts when the
// operator has not chosen one. "condor@<trust domain>" is HTCondor's
// conventional daemon identity, which is what an htcondordb's ALLOW_READ
// is most likely to already admit.
const dbMirrorTokenSubject = "condor"

// dbMirrorTokenLifetime is short on purpose: the token authenticates
// connections and is never handed to anyone, so a brief expiry limits the
// damage if one leaks into a log.
const dbMirrorTokenLifetime = 10 * time.Minute

// dbMirrorTokenRefresh is how long one minted token is reused before the
// next is minted: half its lifetime, so a token handed to a dial always has
// at least that long left to authenticate it.
//
// Reusing the token is what lets cedar resume a session. cedar files a
// session it negotiated with a token under a hash of that token, so a token
// minted afresh for every dial (with a new jti and iat each time) finds no
// session to resume and pays a full TCP plus TOKEN/ECDH handshake on every
// connection. It also spares re-reading the signing key, as root, per dial.
const dbMirrorTokenRefresh = dbMirrorTokenLifetime / 2

// mirrorTokenSource returns a function that mints an IDTOKEN for the
// htcondordb mirror, or nil when this daemon cannot mint one.
//
// Returning nil rather than a function that always errors is deliberate:
// the Locator treats a nil source as "no token configured" and says
// nothing about it, while a source that fails is reported. A deployment
// with no signing key has not misconfigured anything and should not be
// told it has.
func (h *Handler) mirrorTokenSource() func(context.Context) (string, error) {
	if h.signingKeyPath == "" || h.trustDomain == "" {
		return nil
	}
	subject := h.dbMirrorTokenSubject
	if subject == "" {
		subject = dbMirrorTokenSubject + "@" + h.trustDomain
	}
	keyDir := filepath.Dir(h.signingKeyPath)
	keyID := filepath.Base(h.signingKeyPath)

	mint := func(now time.Time) (string, error) {
		iat := now.Unix()
		exp := now.Add(dbMirrorTokenLifetime).Unix()
		// generateMCPAccessJWT rather than cedar's GenerateJWT for the
		// same reason the schedd path uses it: it backdates nbf to
		// absorb clock skew between this pod and the peer, which has
		// been seen to reject tokens over a single second.
		token, err := generateMCPAccessJWT(keyDir, keyID, subject, h.trustDomain, iat, exp, []string{"READ"})
		if err != nil {
			return "", fmt.Errorf("minting an htcondordb token for %q: %w", subject, err)
		}
		return token, nil
	}
	return cachedTokenSource(mint, dbMirrorTokenRefresh, time.Now)
}

// cachedTokenSource returns a token source that reuses the token mint last
// produced until refresh has passed since it was minted, then mints the
// next. A failed mint is returned and not cached, so the next call tries
// again. Safe for concurrent use; concurrent callers that find the token
// stale mint it once between them.
func cachedTokenSource(mint func(now time.Time) (string, error), refresh time.Duration, now func() time.Time) func(context.Context) (string, error) {
	var (
		mu       sync.Mutex
		token    string
		mintedAt time.Time
	)
	return func(_ context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		t := now()
		if token != "" && t.Sub(mintedAt) < refresh && !t.Before(mintedAt) {
			return token, nil
		}
		tok, err := mint(t)
		if err != nil {
			return "", err
		}
		token, mintedAt = tok, t
		return token, nil
	}
}
