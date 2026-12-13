package usercli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/ssh"
)

// fakeAP is an access point's OAuth2 token endpoint and SSH certificate
// API, signing real certificates with a CA of its own.
type fakeAP struct {
	t   *testing.T
	srv *httptest.Server
	ca  ssh.Signer

	mu          sync.Mutex
	accessToken string // the one the API accepts
	gatewayPort int
	certStatus  int // 0 for success

	refreshes atomic.Int32
	issued    atomic.Int32
}

func newFakeAP(t *testing.T) *fakeAP {
	t.Helper()
	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ssh.NewSignerFromKey(caKey)
	if err != nil {
		t.Fatal(err)
	}
	ap := &fakeAP{t: t, ca: ca, accessToken: "at-0", gatewayPort: 2222}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"token_endpoint": ap.srv.URL + "/token"})
	})
	mux.HandleFunc("/token", ap.handleToken)
	mux.HandleFunc("/api/v1/ssh/ca", ap.handleCA)
	mux.HandleFunc("/api/v1/ssh/certificate", ap.handleCert)
	ap.srv = httptest.NewServer(mux)
	t.Cleanup(ap.srv.Close)
	return ap
}

func (ap *fakeAP) domain() string {
	u, _ := url.Parse(ap.srv.URL)
	return u.Host
}

func (ap *fakeAP) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "refresh_token" {
		http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
		return
	}
	n := ap.refreshes.Add(1)
	ap.mu.Lock()
	ap.accessToken = fmt.Sprintf("at-%d", n)
	token := ap.accessToken
	ap.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": token, "refresh_token": "rt-" + token, "token_type": "bearer",
		"expires_in": 3600, "scope": "openid condor:/WRITE",
	})
}

func (ap *fakeAP) authorized(w http.ResponseWriter, r *http.Request) bool {
	ap.mu.Lock()
	want := "Bearer " + ap.accessToken
	ap.mu.Unlock()
	if r.Header.Get("Authorization") != want {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "Unauthorized", "message": "Authentication required"})
		return false
	}
	return true
}

func (ap *fakeAP) handleCA(w http.ResponseWriter, r *http.Request) {
	if !ap.authorized(w, r) {
		return
	}
	ap.mu.Lock()
	port := ap.gatewayPort
	ap.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"public_key":       strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ap.ca.PublicKey()))),
		"known_hosts_line": "@cert-authority * ignored",
		"gateway_host":     "gw.example.test",
		"gateway_port":     port,
	})
}

func (ap *fakeAP) handleCert(w http.ResponseWriter, r *http.Request) {
	if !ap.authorized(w, r) {
		return
	}
	ap.mu.Lock()
	status := ap.certStatus
	ap.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "x", "message": "the CA is unwell"})
		return
	}
	var req struct {
		PublicKey       string `json:"public_key"`
		LifetimeSeconds int64  `json:"lifetime_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(req.PublicKey))
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	now := time.Now()
	cert := &ssh.Certificate{
		Key: pub, CertType: ssh.UserCert, KeyId: "alice", ValidPrincipals: []string{"alice"},
		ValidAfter: uint64(now.Add(-time.Minute).Unix()), ValidBefore: uint64(now.Add(time.Duration(req.LifetimeSeconds) * time.Second).Unix()), //nolint:gosec // test times
		Serial: uint64(ap.issued.Add(1)), //nolint:gosec // a small counter
	}
	if err := cert.SignCert(rand.Reader, ap.ca); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"certificate":  strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert))),
		"principal":    "alice",
		"valid_before": time.Unix(int64(cert.ValidBefore), 0).UTC(), //nolint:gosec // a unix time
		"serial":       "1",
	})
}

// storeExpiredToken records an unencrypted store whose access token has
// expired and whose refresh token the fake access point will honour.
func (ap *fakeAP) storeExpiredToken(t *testing.T) {
	t.Helper()
	path, err := getTokenStorePath()
	if err != nil {
		t.Fatal(err)
	}
	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.requested = protectionNone
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	s.put(&TokenInfo{
		TrustDomain: ap.domain(), ClientID: "c", ClientSecret: "s", RefreshToken: "rt-0",
		ExpiresAt: time.Now().Add(-time.Hour), IssuerURL: ap.srv.URL,
	})
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
}

func newTestGateway(t *testing.T, ap *fakeAP) *sshGateway {
	t.Helper()
	root, err := sshRoot()
	if err != nil {
		t.Fatal(err)
	}
	g := &sshGateway{
		Name: "ap", AccessPoint: ap.srv.URL, TrustDomain: ap.domain(), Program: "/usr/bin/htcondor-api",
		LifetimeSeconds: int64((7 * 24 * time.Hour).Seconds()), dir: filepath.Join(root, "ap"),
	}
	if err := os.MkdirAll(g.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := g.save(); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestSSHRefreshRenewsThroughTheRefreshToken(t *testing.T) {
	useTokenHome(t)
	home := useSSHHome(t, "")
	ap := newFakeAP(t)
	ap.storeExpiredToken(t)
	g := newTestGateway(t, ap)

	msg, err := g.refresh(false, true, time.Now())
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !strings.HasPrefix(msg, "renewed") {
		t.Errorf("refresh said %q", msg)
	}
	if ap.refreshes.Load() != 1 || ap.issued.Load() != 1 {
		t.Fatalf("refreshes=%d issued=%d, want 1 and 1", ap.refreshes.Load(), ap.issued.Load())
	}

	// The renewed access token is where HTCondor tools look for it.
	if token, err := readAccessToken(ap.domain()); err != nil || token != "at-1" {
		t.Errorf("access token file = %q, %v; want at-1", token, err)
	}
	pub, err := g.publicKey()
	if err != nil {
		t.Fatal(err)
	}
	cert := g.certificate(pub)
	if !usable(cert, time.Now()) || needsRenewal(cert, time.Now()) {
		t.Fatalf("certificate after renewal: %s", describeCert(cert, time.Now()))
	}
	config := readFile(t, g.path(sshConfigFile))
	for _, want := range []string{"HostName gw.example.test", "Port 2222", "Match originalhost ap exec"} {
		if !strings.Contains(config, want) {
			t.Errorf("config lacks %q:\n%s", want, config)
		}
	}
	known := readFile(t, g.path(sshKnownHosts))
	if !strings.HasPrefix(known, "@cert-authority gw.example.test,[gw.example.test]:* ssh-ed25519 ") {
		t.Errorf("known_hosts does not scope the CA to the gateway: %q", known)
	}
	if info, err := os.Stat(g.path(sshKeyFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("private key mode: %v, %v", info, err)
	}
	if !strings.HasPrefix(g.dir, filepath.Join(home, ".ssh", "htcondor")) {
		t.Errorf("gateway directory %s is not under the ssh home", g.dir)
	}

	// Nothing to do: no request at all.
	if _, err := g.refresh(false, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ap.refreshes.Load() != 1 || ap.issued.Load() != 1 {
		t.Errorf("a fresh certificate was renewed again: refreshes=%d issued=%d", ap.refreshes.Load(), ap.issued.Load())
	}

	// The gateway moves: the next renewal follows it.
	ap.mu.Lock()
	ap.gatewayPort = 2200
	ap.mu.Unlock()
	if _, err := g.refresh(true, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if config := readFile(t, g.path(sshConfigFile)); !strings.Contains(config, "Port 2200") {
		t.Errorf("config did not follow the new port:\n%s", config)
	}
	if ap.refreshes.Load() != 1 {
		t.Errorf("an access token with an hour left was renewed (%d refreshes)", ap.refreshes.Load())
	}
}

func TestSSHRefreshBacksOffAfterAFailure(t *testing.T) {
	useTokenHome(t)
	useSSHHome(t, "")
	ap := newFakeAP(t)
	ap.storeExpiredToken(t)
	g := newTestGateway(t, ap)
	ap.mu.Lock()
	ap.certStatus = http.StatusInternalServerError
	ap.mu.Unlock()

	if _, err := g.refresh(false, true, time.Now()); err == nil || !strings.Contains(err.Error(), "the CA is unwell") {
		t.Fatalf("refresh error = %v, want the server's message", err)
	}
	issuedAfterFirst := ap.issued.Load()
	ap.mu.Lock()
	ap.certStatus = 0
	ap.mu.Unlock()

	// Unattended, the next try waits out the backoff without a request.
	if _, err := g.refresh(false, true, time.Now()); err == nil || !strings.Contains(err.Error(), "next try after") {
		t.Fatalf("second unattended refresh = %v, want the backoff", err)
	}
	if ap.issued.Load() != issuedAfterFirst {
		t.Error("the backoff still asked for a certificate")
	}
	// A person running it by hand is not made to wait.
	if _, err := g.refresh(false, false, time.Now()); err != nil {
		t.Fatalf("attended refresh: %v", err)
	}
	if _, err := os.Stat(g.path(sshFailureFile)); !os.IsNotExist(err) {
		t.Errorf("the failure record survived a success: %v", err)
	}
}

func TestSSHRefreshWithoutARefreshToken(t *testing.T) {
	useTokenHome(t)
	useSSHHome(t, "")
	ap := newFakeAP(t)
	g := newTestGateway(t, ap)
	_, err := g.refresh(false, true, time.Now())
	if err == nil || !strings.Contains(err.Error(), "token fetch") {
		t.Fatalf("refresh with nothing stored = %v, want a sign-in hint", err)
	}
	if ap.issued.Load() != 0 {
		t.Error("a certificate was issued without a token")
	}
}

// signedToken is a JWT "token fetch" accepts as a valid token on disk.
func signedToken(t *testing.T, issuer string, exp time.Time) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Issuer: issuer, ExpiresAt: jwt.NewNumericDate(exp),
	}).SignedString([]byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestSSHAdd(t *testing.T) {
	tokensDir := useTokenHome(t)
	home := useSSHHome(t, "Host mine\n\tUser me\n")
	ap := newFakeAP(t)

	// Signed in already, so "add" signs in without a browser.
	token := signedToken(t, ap.srv.URL, time.Now().Add(time.Hour))
	writeFile(t, filepath.Join(tokensDir, strings.ReplaceAll(ap.domain(), ":", "_")), token, 0o600)
	ap.mu.Lock()
	ap.accessToken = token
	ap.mu.Unlock()
	ap.storeExpiredToken(t)
	path, _ := getTokenStorePath()
	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	info := s.tokens[ap.domain()]
	info.ExpiresAt = time.Now().Add(time.Hour)
	s.put(info)
	if err := s.save(); err != nil {
		t.Fatal(err)
	}

	if err := runSSHAdd([]string{ap.srv.URL, "--name", "ap"}); err != nil {
		t.Fatalf("ssh add: %v", err)
	}
	root, _ := sshRoot()
	g, err := loadGateway(root, "ap")
	if err != nil {
		t.Fatal(err)
	}
	if g.Host != "gw.example.test" || g.Port != 2222 || g.AccessPoint != ap.srv.URL {
		t.Errorf("gateway.json = %+v", g)
	}
	pub, _ := g.publicKey()
	if !usable(g.certificate(pub), time.Now()) {
		t.Error("no usable certificate after add")
	}
	sshConfig := readFile(t, filepath.Join(home, ".ssh", "config"))
	if !strings.HasPrefix(sshConfig, "# BEGIN htcondor-api ssh gateways\nInclude htcondor/*/config\n") ||
		!strings.Contains(sshConfig, "Host mine\n") {
		t.Errorf("~/.ssh/config:\n%s", sshConfig)
	}

	// Another access point may not take the same name, and a name the
	// person's own configuration uses is refused.
	if err := runSSHAdd([]string{"https://other.example.edu", "--name", "ap"}); err == nil ||
		!strings.Contains(err.Error(), "already the gateway of") {
		t.Errorf("reusing a name for another access point: %v", err)
	}
	if err := runSSHAdd([]string{ap.srv.URL, "--name", "mine"}); err == nil ||
		!strings.Contains(err.Error(), "already says something about") {
		t.Errorf("a name from ~/.ssh/config: %v", err)
	}

	// Adding the same one again renews and rewrites; removing deletes it.
	issued := ap.issued.Load()
	if err := runSSHAdd([]string{ap.srv.URL, "--name", "ap"}); err != nil {
		t.Fatalf("second add: %v", err)
	}
	if ap.issued.Load() != issued+1 {
		t.Error("a second add did not renew the certificate")
	}
	if err := runSSHRemove([]string{"ap"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(g.dir); !os.IsNotExist(err) {
		t.Errorf("gateway directory survived removal: %v", err)
	}
}

func TestShadowsHost(t *testing.T) {
	if !shadowsHost("localhost") {
		t.Error("localhost is a host")
	}
	if shadowsHost("no-such-host-for-htcondor-api.invalid") {
		t.Error(".invalid never resolves")
	}
}
