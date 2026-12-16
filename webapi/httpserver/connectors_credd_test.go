package httpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/appdb"
)

// A connector whose provider is Tapis and whose tokens may be kept in
// the credd: the user's access token goes there, as the user, and this
// server keeps it fresh.

// memCredd keeps OAuth service credentials per AUTHENTICATED user, the
// way the credd does: a caller reads and writes only its own.
type memCredd struct {
	htcondor.CreddClient

	mu    sync.Mutex
	creds map[string][]byte // user + "/" + service
	puts  int
}

func newMemCredd() *memCredd { return &memCredd{creds: map[string][]byte{}} }

func (m *memCredd) key(ctx context.Context, service string) string {
	return htcondor.GetAuthenticatedUserFromContext(ctx) + "/" + service
}

func (m *memCredd) PutServiceCred(ctx context.Context, _ htcondor.CredType, cred []byte, service, handle, user string, refresh *bool) error {
	if user != "" || handle != "" {
		return fmt.Errorf("unexpected user %q / handle %q", user, handle)
	}
	if refresh == nil || *refresh {
		return fmt.Errorf("stored with NeedRefresh %v; want false", refresh)
	}
	if htcondor.GetAuthenticatedUserFromContext(ctx) == "" {
		return fmt.Errorf("no authenticated user on the context")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creds[m.key(ctx, service)] = append([]byte(nil), cred...)
	m.puts++
	return nil
}

func (m *memCredd) GetCredential(ctx context.Context, _ htcondor.CredType, service, _, _ string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.creds[m.key(ctx, service)]
	if !ok {
		return nil, htcondor.ErrCredentialNotFound
	}
	return b, nil
}

func (m *memCredd) DeleteServiceCred(ctx context.Context, _ htcondor.CredType, service, _, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(ctx, service)
	if _, ok := m.creds[k]; !ok {
		return htcondor.ErrCredentialNotFound
	}
	delete(m.creds, k)
	return nil
}

func (m *memCredd) GetServiceCredStatus(ctx context.Context, _ htcondor.CredType, service, _, _ string) (htcondor.CredentialStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.creds[m.key(ctx, service)]; !ok {
		return htcondor.CredentialStatus{}, htcondor.ErrCredentialNotFound
	}
	return htcondor.CredentialStatus{Exists: true}, nil
}

func (m *memCredd) stored(user string) (creddToken, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.creds[user+"/"+taccService]
	if !ok {
		return creddToken{}, false
	}
	var doc creddToken
	_ = json.Unmarshal(b, &doc)
	return doc, true
}

// tapisTokens is the refresh grant of the Tapis Authenticator: Basic
// client credentials, a result envelope, a new refresh token each time.
type tapisTokens struct {
	mu        sync.Mutex
	refreshes map[string]string
	issued    int
	ttl       time.Duration
}

func (tt *tapisTokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	fail := func(msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"status":"error","message":%q,"result":null}`, msg)
	}
	if id, key, ok := r.BasicAuth(); !ok || id != "ap-client" || key != "tapis-key" {
		fail("Invalid client credentials")
		return
	}
	_ = r.ParseForm()
	user, ok := tt.refreshes[r.PostForm.Get("refresh_token")]
	if r.PostForm.Get("grant_type") != "refresh_token" || !ok {
		fail("Invalid refresh_token.")
		return
	}
	tt.issued++
	rt := fmt.Sprintf("rotated-%d", tt.issued)
	tt.refreshes[rt] = user
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"tapis/username": user, "n": tt.issued})
	access := enc([]byte(`{"alg":"RS256"}`)) + "." + enc(claims) + ".sig"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "success",
		"result": map[string]any{
			"access_token":  map[string]any{"access_token": access, "expires_in": int(tt.ttl.Seconds())},
			"refresh_token": map[string]any{"refresh_token": rt, "expires_in": 3600 * 24 * 365},
		},
	})
}

type creddFixture struct {
	*connectFixture
	credd  *memCredd
	tokens *tapisTokens
	id     connectors.ID
}

const taccService = "webapi-site-tacc"

// newCreddFixture declares site:tacc for groups. settings are further
// HTTP_API_CONNECTOR_SITE_TACC_ settings, as "NAME = value".
func newCreddFixture(t *testing.T, groups string, settings ...string) *creddFixture {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	seedMigratedAppDB(dbPath)
	db, err := appdb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := appdb.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		db:             db,
		logger:         testLogger(t),
		signingKeyPath: writeTestSigningKey(t),
		trustDomain:    "test.htcondor.org",
		uidDomain:      "test.htcondor.org",
		tokenCache:     NewTokenCache(),
	}
	h.sessionStore = createTestSessionStore(t, time.Hour)
	h.connectorStored = connectors.NewStore(db, nil)
	h.connectorFlows = connectors.NewFlow()
	credd := newMemCredd()
	h.setCredd(credd)
	h.creddAvailable.Store(true)

	tokens := &tapisTokens{refreshes: map[string]string{}, ttl: 4 * time.Hour}
	tapis := httptest.NewServer(tokens)
	t.Cleanup(tapis.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/connect":
			h.handleConnectCollection(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/v1/connect/"):
			h.handleConnectItem(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	h.httpBaseURL = srv.URL

	secretFP := filepath.Join(t.TempDir(), "tacc.secret")
	if err := os.WriteFile(secretFP, []byte("tapis-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		"HTTP_API_CONNECTORS = site:tacc",
		"HTTP_API_CONNECTOR_SITE_TACC_KIND = oauth2",
		"HTTP_API_CONNECTOR_SITE_TACC_CLIENT_ID = ap-client",
		"HTTP_API_CONNECTOR_SITE_TACC_CLIENT_SECRET_FILE = " + secretFP,
		"HTTP_API_CONNECTOR_SITE_TACC_AUTHORIZATION_URL = " + tapis.URL + "/v3/oauth2/authorize",
		"HTTP_API_CONNECTOR_SITE_TACC_TOKEN_URL = " + tapis.URL + "/v3/oauth2/tokens",
		"HTTP_API_CONNECTOR_SITE_TACC_TOKEN_FORMAT = tapis",
		"HTTP_API_CONNECTOR_SITE_TACC_GROUPS = " + groups,
	}
	for _, setting := range settings {
		lines = append(lines, "HTTP_API_CONNECTOR_SITE_TACC_"+setting)
	}
	cfg, err := config.NewFromReader(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	h.SetConnectorConfig(cfg)
	return &creddFixture{
		connectFixture: &connectFixture{h: h, srv: srv, secretFP: secretFP},
		credd:          credd,
		tokens:         tokens,
		id:             connectors.MustParse("site:tacc"),
	}
}

// grant stores user's grant with a refresh token the provider knows.
func (f *creddFixture) grant(t *testing.T, user string) {
	t.Helper()
	f.tokens.mu.Lock()
	f.tokens.refreshes["initial-"+user] = user
	f.tokens.mu.Unlock()
	if err := f.h.connectorStore().PutCredential(t.Context(), connectors.Credential{
		Subject: user, Connector: f.id, ProviderSubject: user,
	}, []byte("initial-"+user)); err != nil {
		t.Fatal(err)
	}
}

func (f *creddFixture) do(t *testing.T, c *http.Client, method, path string) (int, map[string]any, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func TestStoreInCreddWritesTheUsersAccessTokenAsTheUser(t *testing.T) {
	f := newCreddFixture(t, "condor-users", "CREDD = true")
	alice := f.login(t, "alice", "condor-users")
	f.grant(t, "alice")

	status, body, raw := f.do(t, alice, http.MethodPost, "/api/v1/connect/site:tacc/credd")
	if status != http.StatusOK {
		t.Fatalf("POST credd: %d %s", status, raw)
	}
	if body["service"] != taccService || body["stored"] != true {
		t.Errorf("response = %s", raw)
	}

	doc, ok := f.credd.stored("alice@test.htcondor.org")
	if !ok {
		t.Fatalf("nothing stored as alice; credd holds %v", f.credd.creds)
	}
	if doc.AccessToken == "" || doc.TokenType != "Bearer" || doc.ExpiresAt == 0 || doc.IssuedAt == 0 {
		t.Errorf("stored document = %+v", doc)
	}
	if strings.Contains(raw, doc.AccessToken) {
		t.Error("the access token is in the response; it belongs in the credd only")
	}
	stored, _ := f.credd.creds["alice@test.htcondor.org/"+taccService]
	for _, secret := range []string{"tapis-key", "initial-alice", "rotated-1"} {
		if strings.Contains(string(stored), secret) {
			t.Errorf("the credd copy carries %q; only the access token may go there", secret)
		}
	}

	// The provider rotated the refresh token; the grant now holds the new one.
	rt, err := f.h.connectorStore().RefreshToken(t.Context(), "alice", f.id)
	if err != nil || string(rt) != "rotated-1" {
		t.Errorf("stored refresh token = %q, %v; want the rotated one", rt, err)
	}

	status, body, raw = f.do(t, alice, http.MethodGet, "/api/v1/connect/site:tacc/credd")
	if status != http.StatusOK || body["stored"] != true || body["expires_at"] == nil {
		t.Errorf("GET credd: %d %s", status, raw)
	}
}

func TestStoreInCreddTouchesOnlyTheCaller(t *testing.T) {
	f := newCreddFixture(t, "condor-users", "CREDD = true")
	alice := f.login(t, "alice", "condor-users")
	bob := f.login(t, "bob", "condor-users")
	f.grant(t, "alice")

	if status, _, raw := f.do(t, alice, http.MethodPost, "/api/v1/connect/site:tacc/credd"); status != http.StatusOK {
		t.Fatalf("alice: %d %s", status, raw)
	}
	// Bob has no grant: he is told to connect, and nothing of alice's
	// reaches his credd entry.
	status, body, raw := f.do(t, bob, http.MethodPost, "/api/v1/connect/site:tacc/credd")
	if status != http.StatusConflict || body["connected"] != false {
		t.Errorf("bob: %d %s", status, raw)
	}
	if _, ok := f.credd.stored("bob@test.htcondor.org"); ok {
		t.Error("something was stored for bob")
	}
	status, body, _ = f.do(t, bob, http.MethodGet, "/api/v1/connect/site:tacc/credd")
	if status != http.StatusOK || body["stored"] != false {
		t.Errorf("bob sees a stored token: %v", body)
	}
}

// Whether a token may be kept in the credd is CREDD alone. TRANSFER is
// how files reach a job, and direct does not stand in for it.
func TestStoreInCreddNeedsCredd(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings []string
	}{
		{"unset", nil},
		{"false", []string{"CREDD = false"}},
		{"direct transfer", []string{"TRANSFER = direct"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCreddFixture(t, "condor-users", tc.settings...)
			alice := f.login(t, "alice", "condor-users")
			f.grant(t, "alice")
			if status, _, raw := f.do(t, alice, http.MethodPost, "/api/v1/connect/site:tacc/credd"); status != http.StatusConflict {
				t.Errorf("stored to the credd: %d %s", status, raw)
			}
			if f.credd.puts != 0 {
				t.Error("the credd was written")
			}
		})
	}
}

func TestStoreInCreddRefusesACallerOutsideTheGroups(t *testing.T) {
	f := newCreddFixture(t, "condor-users", "CREDD = true")
	mallory := f.login(t, "mallory", "other")
	f.grant(t, "mallory")
	if status, _, _ := f.do(t, mallory, http.MethodPost, "/api/v1/connect/site:tacc/credd"); status != http.StatusForbidden {
		t.Errorf("status %d, want 403", status)
	}
}

func TestDisconnectRemovesTheCreddCopy(t *testing.T) {
	f := newCreddFixture(t, "condor-users", "CREDD = true")
	alice := f.login(t, "alice", "condor-users")
	f.grant(t, "alice")
	if status, _, raw := f.do(t, alice, http.MethodPost, "/api/v1/connect/site:tacc/credd"); status != http.StatusOK {
		t.Fatalf("store: %d %s", status, raw)
	}
	if status, _, raw := f.do(t, alice, http.MethodDelete, "/api/v1/connect/site:tacc"); status != http.StatusOK {
		t.Fatalf("disconnect: %d %s", status, raw)
	}
	if _, ok := f.credd.stored("alice@test.htcondor.org"); ok {
		t.Error("the credd still holds a token issued from a forgotten grant")
	}
}

func TestListingNamesTheCreddService(t *testing.T) {
	f := newCreddFixture(t, "condor-users", "CREDD = true")
	alice := f.login(t, "alice", "condor-users")
	f.grant(t, "alice")
	resp := f.get(t, alice, "/api/v1/connect", "application/json")
	defer func() { _ = resp.Body.Close() }()
	var list []ConnectorStatus
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].CreddService != taccService || !list[0].Connected || list[0].ProviderSubject != "alice" {
		t.Errorf("listing = %+v", list)
	}
}

// --- the refresher ---------------------------------------------------

// storeForAlice stores alice's token from her browser session and
// returns the stored document.
func (f *creddFixture) storeForAlice(t *testing.T) creddToken {
	t.Helper()
	const user = "alice"
	c := f.login(t, user, "condor-users")
	if status, _, raw := f.do(t, c, http.MethodPost, "/api/v1/connect/site:tacc/credd"); status != http.StatusOK {
		t.Fatalf("store: %d %s", status, raw)
	}
	doc, _ := f.credd.stored(user + "@test.htcondor.org")
	return doc
}

func TestRefresherReplacesATokenPastItsHalfLife(t *testing.T) {
	f := newCreddFixture(t, "*", "CREDD = true")
	f.h.connectorCreddKeepalive.Store(int64(7 * 24 * time.Hour))
	f.grant(t, "alice")
	first := f.storeForAlice(t)

	// Before half-life: left alone.
	f.h.refreshCreddTokens(t.Context(), time.Now().Add(time.Hour))
	if doc, _ := f.credd.stored("alice@test.htcondor.org"); doc.AccessToken != first.AccessToken {
		t.Fatal("a fresh token was replaced")
	}

	// Past it: replaced, as alice.
	f.h.refreshCreddTokens(t.Context(), time.Now().Add(3*time.Hour))
	doc, _ := f.credd.stored("alice@test.htcondor.org")
	if doc.AccessToken == first.AccessToken {
		t.Fatal("a token past its half-life was not replaced")
	}
}

func TestRefresherLeavesASweptCredentialGone(t *testing.T) {
	f := newCreddFixture(t, "*", "CREDD = true")
	f.h.connectorCreddKeepalive.Store(int64(7 * 24 * time.Hour))
	f.grant(t, "alice")
	f.storeForAlice(t)

	// The credd dropped it (the user has no jobs).
	f.credd.mu.Lock()
	f.credd.creds = map[string][]byte{}
	puts := f.credd.puts
	f.credd.mu.Unlock()

	f.h.refreshCreddTokens(t.Context(), time.Now().Add(3*time.Hour))
	if f.credd.puts != puts {
		t.Error("the refresher recreated a credential the credd had dropped")
	}
}

func TestRefresherStopsAfterTheKeepalive(t *testing.T) {
	f := newCreddFixture(t, "*", "CREDD = true")
	f.h.connectorCreddKeepalive.Store(int64(time.Hour))
	f.grant(t, "alice")
	first := f.storeForAlice(t)

	f.h.refreshCreddTokens(t.Context(), time.Now().Add(3*time.Hour))
	if doc, _ := f.credd.stored("alice@test.htcondor.org"); doc.AccessToken != first.AccessToken {
		t.Error("refreshed for a user who last stored a token longer ago than the keepalive")
	}
}

func TestRefresherProceedsWhenGroupMembershipIsUnknown(t *testing.T) {
	// A named group, and no system group source: nothing can say whether
	// alice is still a member, which on an access point with an identity
	// provider is the ordinary case. The refresh goes ahead, as the
	// output sweep does (connectorStillPermitted).
	f := newCreddFixture(t, "condor-users", "CREDD = true")
	f.h.connectorCreddKeepalive.Store(int64(7 * 24 * time.Hour))
	f.grant(t, "alice")
	first := f.storeForAlice(t)

	f.h.refreshCreddTokens(t.Context(), time.Now().Add(3*time.Hour))
	if doc, _ := f.credd.stored("alice@test.htcondor.org"); doc.AccessToken == first.AccessToken {
		t.Error("not refreshed although membership could not be checked")
	}
}

// The refresher's own writes are not use: the keepalive runs from the
// last time the user stored a token, or it would never run out.
func TestRefresherDoesNotRenewItsOwnKeepalive(t *testing.T) {
	f := newCreddFixture(t, "*", "CREDD = true")
	f.h.connectorCreddKeepalive.Store(int64(7 * 24 * time.Hour))
	f.grant(t, "alice")
	f.storeForAlice(t)

	sixDaysAgo := time.Now().Add(-6 * 24 * time.Hour)
	if _, err := f.h.db.ExecContext(t.Context(),
		`UPDATE connector_credentials SET last_used_at = ? WHERE subject = 'alice'`, sixDaysAgo); err != nil {
		t.Fatal(err)
	}
	f.h.refreshCreddTokens(t.Context(), time.Now().Add(3*time.Hour))
	second, _ := f.credd.stored("alice@test.htcondor.org")

	f.h.refreshCreddTokens(t.Context(), time.Now().Add(2*24*time.Hour))
	third, _ := f.credd.stored("alice@test.htcondor.org")
	if third.AccessToken != second.AccessToken {
		t.Error("refreshed eight days after the user last stored a token (keepalive 7d)")
	}
}

// A provider that stops answering mid-refresh must not hold a request
// for the same grant past the request's own deadline.
func TestAStalledRefreshDoesNotHoldOtherRequests(t *testing.T) {
	f := newCreddFixture(t, "*", "CREDD = true")
	f.h.connectorCreddKeepalive.Store(int64(7 * 24 * time.Hour))
	f.grant(t, "alice")
	f.storeForAlice(t)

	f.tokens.mu.Lock() // the token endpoint now hangs
	defer f.tokens.mu.Unlock()

	go f.h.refreshCreddTokens(context.Background(), time.Now().Add(3*time.Hour))
	time.Sleep(300 * time.Millisecond)

	def, _ := f.h.connectorDefinition(f.id)
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() { _, err := f.h.connectorAccessToken(ctx, def, "alice"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a token was issued while the provider hangs")
		}
	case <-time.After(4 * time.Second):
		t.Error("a request with a 1s deadline is still blocked on the grant after 4s")
	}
}

func TestAnUnreadableClientSecretIs503(t *testing.T) {
	f := newCreddFixture(t, "*", "CREDD = true")
	alice := f.login(t, "alice", "condor-users")
	f.grant(t, "alice")
	if err := os.Remove(f.secretFP); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/connect/site:tacc/token"},
		{http.MethodPost, "/api/v1/connect/site:tacc/credd"},
	} {
		if status, _, raw := f.do(t, alice, c.method, c.path); status != http.StatusServiceUnavailable {
			t.Errorf("%s %s: %d %s; want 503", c.method, c.path, status, raw)
		}
	}
}

func TestCreddTokenDue(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	at := func(d time.Duration) float64 { return float64(now.Add(d).Unix()) }
	for _, tc := range []struct {
		name string
		doc  creddToken
		want bool
	}{
		{"no expiry, no issue time", creddToken{}, true},
		{"no expiry, stored recently", creddToken{IssuedAt: at(-10 * time.Minute)}, false},
		{"no expiry, stored an hour ago", creddToken{IssuedAt: at(-time.Hour)}, true},
		{"before half-life", creddToken{IssuedAt: at(-time.Hour), ExpiresAt: at(3 * time.Hour)}, false},
		{"past half-life", creddToken{IssuedAt: at(-3 * time.Hour), ExpiresAt: at(time.Hour)}, true},
		{"unknown issue, far", creddToken{ExpiresAt: at(2 * time.Hour)}, false},
		{"unknown issue, near", creddToken{ExpiresAt: at(30 * time.Minute)}, true},
		{"expired", creddToken{IssuedAt: at(-5 * time.Hour), ExpiresAt: at(-time.Hour)}, true},
	} {
		if got := creddTokenDue(tc.doc, now); got != tc.want {
			t.Errorf("%s: due = %v, want %v", tc.name, got, tc.want)
		}
	}
}
