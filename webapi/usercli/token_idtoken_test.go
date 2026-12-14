package usercli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestParseTokenFetchArgsIDToken(t *testing.T) {
	cfg, _, err := parseTokenFetchArgs([]string{"https://ap.example.edu", "--idtoken"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IDToken || !slices.Contains(cfg.Scopes, idTokenScope) || !slices.Contains(cfg.Scopes, "offline_access") {
		t.Errorf("--idtoken: %+v", cfg)
	}
	if slices.Contains(defaultFetchScopes, idTokenScope) {
		t.Error("the default scopes were changed in place")
	}

	cfg, _, err = parseTokenFetchArgs([]string{"https://ap.example.edu", "--scopes", "READ", "--idtoken"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Scopes, " "); got != "condor:/READ offline_access "+idTokenScope {
		t.Errorf("--scopes READ --idtoken: %q", got)
	}

	cfg, _, err = parseTokenFetchArgs([]string{"https://ap.example.edu"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IDToken || slices.Contains(cfg.Scopes, idTokenScope) {
		t.Errorf("without --idtoken: %+v", cfg)
	}
	if !slices.Contains(cfg.Scopes, "offline_access") {
		t.Errorf("default scopes %v cannot refresh", cfg.Scopes)
	}
}

func signedTestToken(t *testing.T, scope string, exp time.Time) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": "pool.example.edu", "sub": "alice@example.edu", "exp": exp.Unix(), "scope": scope,
	}).SignedString([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestValidAccessIDTokenAt(t *testing.T) {
	tokensDir := useTokenHome(t)
	if err := os.MkdirAll(tokensDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(tokensDir, "ap.example.edu_8443")
	write := func(tok string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(tok), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]struct {
		token string
		want  bool
	}{
		"IDTOKEN good for an hour":     {signedTestToken(t, "condor:/READ "+idTokenScope, time.Now().Add(time.Hour)), true},
		"IDTOKEN expiring shortly":     {signedTestToken(t, "condor:/READ "+idTokenScope, time.Now().Add(time.Minute)), false},
		"pool token without the scope": {signedTestToken(t, "condor:/READ", time.Now().Add(time.Hour)), false},
		"opaque access token":          {"ory_at_abc.def", false},
	}
	for name, tc := range cases {
		write(tc.token + "\n")
		if got := validAccessIDTokenAt("ap.example.edu:8443"); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if validAccessIDTokenAt("ap.example.edu:8443") {
		t.Error("no file, yet valid")
	}
}

// An IDTOKEN asked for and not issued is an error, after the token that
// did come back is saved.
func TestStoreFetchedIDTokenReportsAnOpaqueToken(t *testing.T) {
	tokensDir := useTokenHome(t)
	store, err := openDefaultTokenStore()
	if err != nil {
		t.Fatal(err)
	}
	store.requested = protectionNone
	if err := store.prepare(); err != nil {
		t.Fatal(err)
	}
	info := &TokenInfo{TrustDomain: "ap.example.edu", AccessToken: "ory_at_abc.def", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)} //nolint:gosec // G101: test token
	if err := storeFetchedIDToken(store, info, true); err == nil || !strings.Contains(err.Error(), "did not issue an IDTOKEN") {
		t.Errorf("opaque token with --idtoken: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(tokensDir, "ap.example.edu")) //nolint:gosec // G304: test's own temporary directory
	if err != nil || strings.TrimSpace(string(data)) != "ory_at_abc.def" {
		t.Errorf("token not saved: %q %v", data, err)
	}
	if err := storeFetchedIDToken(store, info, false); err != nil {
		t.Errorf("opaque token without --idtoken: %v", err)
	}
	info.AccessToken = signedTestToken(t, "condor:/READ "+idTokenScope, time.Now().Add(time.Hour))
	if err := storeFetchedIDToken(store, info, true); err != nil {
		t.Errorf("IDTOKEN with --idtoken: %v", err)
	}
}

// --project asks for an IDTOKEN naming the project.
func TestTokenFetchProjectFlag(t *testing.T) {
	cfg, _, err := parseTokenFetchArgs([]string{"https://ap.example.edu", "--project", "lab"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != "lab" || !cfg.IDToken || !slices.Contains(cfg.Scopes, "htcondor:project.lab") || !slices.Contains(cfg.Scopes, idTokenScope) {
		t.Errorf("config = %+v", cfg)
	}
	for _, bad := range []string{"", "a.b", "a b"} {
		if _, _, err := parseTokenFetchArgs([]string{"https://ap.example.edu", "--project", bad}); err == nil {
			t.Errorf("--project %q accepted", bad)
		}
	}
}
