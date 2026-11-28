package httpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func writeSigningKey(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "POOL")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i * 3)
	}
	if err := os.WriteFile(path, key, 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return path
}

// No signing key means no source at all, rather than a source that
// always fails. The Locator reads nil as "not configured" and stays
// quiet, which is right for a deployment that never set one up.
func TestMirrorTokenSourceAbsentWithoutAKey(t *testing.T) {
	h := &Handler{trustDomain: "example.org"}
	if h.mirrorTokenSource() != nil {
		t.Error("a handler with no signing key should offer no token source")
	}
	h = &Handler{signingKeyPath: "/tmp/POOL"}
	if h.mirrorTokenSource() != nil {
		t.Error("a handler with no trust domain should offer no token source")
	}
}

// The minted token has to be one htcondordb will accept: the daemon's
// identity, the pool's trust domain as issuer, and READ -- which is what
// its session command requires.
func TestMirrorTokenSourceMintsAReadTokenForTheDaemon(t *testing.T) {
	h := &Handler{signingKeyPath: writeSigningKey(t), trustDomain: "flock.example.org"}

	src := h.mirrorTokenSource()
	if src == nil {
		t.Fatal("no token source")
	}
	raw, err := src(context.Background())
	if err != nil {
		t.Fatalf("minting: %v", err)
	}

	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		t.Fatalf("the minted token does not parse: %v", err)
	}
	if sub, _ := claims["sub"].(string); sub != "condor@flock.example.org" {
		t.Errorf("sub = %q, want the daemon identity in the trust domain", sub)
	}
	if iss, _ := claims["iss"].(string); iss != "flock.example.org" {
		t.Errorf("iss = %q, want the trust domain", iss)
	}
	// scope carries the authz limits; READ is what DBSession needs.
	scope, _ := claims["scope"].(string)
	if !strings.Contains(strings.ToUpper(scope), "READ") {
		t.Errorf("scope = %q, want READ", scope)
	}
}

// The operator owns the mirror's ALLOW_READ, so they can name the
// identity the token asserts.
func TestMirrorTokenSubjectIsConfigurable(t *testing.T) {
	h := &Handler{
		signingKeyPath:       writeSigningKey(t),
		trustDomain:          "flock.example.org",
		dbMirrorTokenSubject: "apdaemon@other.domain",
	}
	raw, err := h.mirrorTokenSource()(context.Background())
	if err != nil {
		t.Fatalf("minting: %v", err)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sub, _ := claims["sub"].(string); sub != "apdaemon@other.domain" {
		t.Errorf("sub = %q, want the configured subject", sub)
	}
}

// Short-lived on purpose: it authenticates one connection and is never
// handed out.
func TestMirrorTokenIsShortLived(t *testing.T) {
	h := &Handler{signingKeyPath: writeSigningKey(t), trustDomain: "flock.example.org"}
	raw, err := h.mirrorTokenSource()(context.Background())
	if err != nil {
		t.Fatalf("minting: %v", err)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		t.Fatalf("parse: %v", err)
	}
	iat, _ := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	if lifetime := exp - iat; lifetime > 3600 {
		t.Errorf("token lifetime is %.0fs; it authenticates one connection and should be short", lifetime)
	}
}

// One token serves every dial until it is half spent, so cedar can resume
// the session it negotiated with it; then the next is minted. A failed mint
// is not cached, and a clock that steps backwards mints afresh rather than
// trusting an age it cannot measure.
func TestCachedTokenSourceReusesUntilRefresh(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	mints := 0
	fail := false
	src := cachedTokenSource(func(now time.Time) (string, error) {
		if fail {
			return "", errors.New("signing key unreadable")
		}
		mints++
		return fmt.Sprintf("token-%d@%d", mints, now.Unix()), nil
	}, 5*time.Minute, func() time.Time { return clock })

	get := func() string {
		t.Helper()
		tok, err := src(context.Background())
		if err != nil {
			t.Fatalf("token source: %v", err)
		}
		return tok
	}
	first := get()
	clock = clock.Add(4*time.Minute + 59*time.Second)
	if got := get(); got != first || mints != 1 {
		t.Fatalf("within the refresh window: got %q after %d mints, want %q after 1", got, mints, first)
	}
	clock = clock.Add(time.Second)
	second := get()
	if second == first || mints != 2 {
		t.Fatalf("at the refresh boundary: got %q after %d mints, want a new token after 2", second, mints)
	}

	clock = clock.Add(10 * time.Minute)
	fail = true
	if _, err := src(context.Background()); err == nil {
		t.Fatal("a failed mint was not reported")
	}
	fail = false
	if got := get(); got == second || mints != 3 {
		t.Fatalf("after a failed mint: got %q after %d mints, want a fresh token after 3", got, mints)
	}

	clock = clock.Add(-time.Hour)
	if get(); mints != 4 {
		t.Fatalf("after the clock stepped back: %d mints, want 4", mints)
	}
}

// Concurrent callers that find the token stale mint it once between them.
func TestCachedTokenSourceMintsOnceUnderConcurrency(t *testing.T) {
	var mints atomic.Int32
	src := cachedTokenSource(func(time.Time) (string, error) {
		mints.Add(1)
		time.Sleep(10 * time.Millisecond)
		return "tok", nil
	}, time.Minute, time.Now)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := src(context.Background()); err != nil {
				t.Errorf("token source: %v", err)
			}
		}()
	}
	wg.Wait()
	if n := mints.Load(); n != 1 {
		t.Fatalf("%d mints for 16 concurrent callers, want 1", n)
	}
}

// The real source hands back the same token on consecutive calls.
func TestMirrorTokenSourceReusesItsToken(t *testing.T) {
	h := &Handler{signingKeyPath: writeSigningKey(t), trustDomain: "flock.example.org"}
	src := h.mirrorTokenSource()
	a, err := src(context.Background())
	if err != nil {
		t.Fatalf("minting: %v", err)
	}
	b, err := src(context.Background())
	if err != nil {
		t.Fatalf("minting: %v", err)
	}
	if a != b {
		t.Fatal("consecutive calls minted different tokens; cedar can resume no session")
	}
}
