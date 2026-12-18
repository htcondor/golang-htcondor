package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/appdb"
)

// sessionCookieBenchHandler is a Handler set up as a deployment that signs
// browsers in is: the session store on the real application database (a
// file, WAL mode, migrated), a signing key, and a client configuration
// shaped like an access point's.
func sessionCookieBenchHandler(tb testing.TB, logLevel logging.Verbosity) (*Handler, *http.Request) {
	tb.Helper()
	db, err := appdb.Open(filepath.Join(tb.TempDir(), "app.db"))
	if err != nil {
		tb.Fatalf("appdb.Open: %v", err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	if err := appdb.Migrate(tb.Context(), db); err != nil {
		tb.Fatalf("appdb.Migrate: %v", err)
	}
	store, err := NewSessionStore(db, 0)
	if err != nil {
		tb.Fatalf("NewSessionStore: %v", err)
	}
	// Other people's sessions, so the lookup is an index probe rather
	// than a scan of a one-row table.
	for range 500 {
		if _, _, err := store.Create("someone-else", []string{"g1", "g2"}); err != nil {
			tb.Fatal(err)
		}
	}
	sid, _, err := store.Create("alice", []string{"chtc", "osg", "staff"})
	if err != nil {
		tb.Fatal(err)
	}

	cfg, err := config.NewFromReader(strings.NewReader(strings.Join([]string{
		"UID_DOMAIN = test.htcondor.org",
		"TRUST_DOMAIN = $(UID_DOMAIN)",
		"SEC_DEFAULT_AUTHENTICATION = REQUIRED",
		"SEC_DEFAULT_AUTHENTICATION_METHODS = FS, IDTOKENS, SCITOKENS, SSL",
		"SEC_CLIENT_AUTHENTICATION_METHODS = $(SEC_DEFAULT_AUTHENTICATION_METHODS)",
		"SEC_DEFAULT_ENCRYPTION = REQUIRED",
		"SEC_DEFAULT_INTEGRITY = REQUIRED",
		"AUTH_SSL_CLIENT_CAFILE = /etc/pki/tls/certs/ca-bundle.crt",
	}, "\n")))
	if err != nil {
		tb.Fatal(err)
	}

	logger, err := logging.New(&logging.Config{
		OutputPath:        filepath.Join(tb.TempDir(), "api.log"),
		DefaultLevel:      logging.VerbosityWarn,
		DestinationLevels: map[logging.Destination]logging.Verbosity{logging.DestinationSecurity: logLevel},
		SkipGlobalInstall: true,
	})
	if err != nil {
		tb.Fatal(err)
	}

	h := &Handler{
		logger:              logger,
		signingKeyPath:      benchSigningKey(tb),
		trustDomain:         "test.htcondor.org",
		uidDomain:           "test.htcondor.org",
		clientConfig:        cfg,
		sessionStore:        store,
		tokenCache:          NewTokenCache(),
		credentialSessions:  newTokenCache(""),
		cookieSessionCaches: newTokenCache(""),
	}
	req := httptest.NewRequestWithContext(tb.Context(), http.MethodGet, "/api/v1/jobs", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	return h, req
}

// BenchmarkSessionCookieAuth is the work behind the http.auth span for a
// browser request. The info variant logs security at Info, as a
// deployment with HTTP_API_DEBUG = security:info does.
func BenchmarkSessionCookieAuth(b *testing.B) {
	for _, lvl := range []struct {
		name string
		v    logging.Verbosity
	}{{"security-log=warn", logging.VerbosityWarn}, {"security-log=info", logging.VerbosityInfo}} {
		b.Run(lvl.name, func(b *testing.B) {
			h, req := sessionCookieBenchHandler(b, lvl.v)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := h.createAuthenticatedContext(req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkSessionCookieAuthParts times the steps of that work separately.
func BenchmarkSessionCookieAuthParts(b *testing.B) {
	h, req := sessionCookieBenchHandler(b, logging.VerbosityWarn)
	sid, _ := getSessionCookie(req)
	b.Run("SessionStore.Get", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if h.sessionStore.Get(sid) == nil {
				b.Fatal("no session")
			}
		}
	})
	b.Run("mintRequestToken", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := h.mintRequestToken(context.Background(), "alice", "header"); err != nil {
				b.Fatal(err)
			}
		}
	})
	tok, _, _ := h.mintRequestToken(context.Background(), "alice", "header")
	b.Run("configureSecurityForToken", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := configureSecurityForToken(h.clientConfig, tok, nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// benchSigningKey is credTestKey for a benchmark.
func benchSigningKey(tb testing.TB) string {
	tb.Helper()
	raw := []byte("credential-session-test-signing-key")
	deadbeef := []byte{0xde, 0xad, 0xbe, 0xef}
	scrambled := make([]byte, len(raw))
	for i := range raw {
		scrambled[i] = raw[i] ^ deadbeef[i%len(deadbeef)]
	}
	keyPath := filepath.Join(tb.TempDir(), "POOL")
	if err := os.WriteFile(keyPath, scrambled, 0o600); err != nil {
		tb.Fatalf("write signing key: %v", err)
	}
	return keyPath
}
