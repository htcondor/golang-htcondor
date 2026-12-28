// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package siteagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/internal/testnet"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthErr(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, Error{Error: code, Message: code + " (from the test server)", Code: 400})
}

// recordSleeps makes c record its waits instead of sleeping.
func recordSleeps(c *Client) *[]time.Duration {
	var mu sync.Mutex
	var waits []time.Duration
	c.sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return ctx.Err()
	}
	return &waits
}

func testReport() EnrollmentReport {
	return EnrollmentReport{
		Platform: Platform{
			Host: "login03.anvil.rcac.purdue.edu", User: "x-alice", OS: "linux", Arch: "amd64",
			Distro: "rocky 9.4", Kernel: "5.14.0-427.el9.x86_64", BatchSystem: "slurm", AgentVersion: "1.0.0",
		},
		SuggestedCluster: "anvil",
	}
}

// TestPollDeviceToken walks RFC 8628's answers: pending keeps the
// interval, slow_down adds 5 s for good, and approval ends it.
func TestPollDeviceToken(t *testing.T) {
	answers := []string{"authorization_pending", "slow_down", "authorization_pending", ""}
	var mu sync.Mutex
	var forms []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		forms = append(forms, map[string]string{
			"grant_type": r.PostForm.Get("grant_type"), "device_code": r.PostForm.Get("device_code"), "client_id": r.PostForm.Get("client_id"),
		})
		a := answers[0]
		answers = answers[1:]
		mu.Unlock()
		if a != "" {
			oauthErr(w, a)
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": "at", "refresh_token": "rt", "expires_in": 3600, "token_type": "Bearer"})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())
	waits := recordSleeps(c)
	md := &Metadata{TokenEndpoint: srv.URL + "/token"}
	tok, err := c.PollDeviceToken(context.Background(), md, &DeviceAuthorization{DeviceCode: "dc", Interval: 2, ExpiresIn: 600}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "at" || tok.RefreshToken != "rt" || tok.Expiry.IsZero() {
		t.Fatalf("token = %+v", tok)
	}
	want := []time.Duration{2 * time.Second, 2 * time.Second, 7 * time.Second, 7 * time.Second}
	if fmt.Sprint(*waits) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", *waits, want)
	}
	for _, f := range forms {
		if f["grant_type"] != "urn:ietf:params:oauth:grant-type:device_code" || f["device_code"] != "dc" || f["client_id"] != ClientID {
			t.Fatalf("poll form = %v", f)
		}
	}
}

func TestPollDeviceTokenEnds(t *testing.T) {
	cases := []struct {
		answer string
		want   error
	}{
		{"access_denied", ErrAccessDenied},
		{"expired_token", ErrCodeExpired},
	}
	for _, tc := range cases {
		t.Run(tc.answer, func(t *testing.T) {
			polls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				polls++
				if polls == 1 {
					oauthErr(w, "authorization_pending")
					return
				}
				oauthErr(w, tc.answer)
			}))
			defer srv.Close()
			c := NewClient(srv.URL, srv.Client())
			recordSleeps(c)
			_, err := c.PollDeviceToken(context.Background(), &Metadata{TokenEndpoint: srv.URL}, &DeviceAuthorization{DeviceCode: "dc"}, 0)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if polls != 2 {
				t.Fatalf("polled %d times, want 2", polls)
			}
		})
	}
}

// TestPollDeviceTokenRetryAfter: a 429 while polling waits out the
// server's Retry-After and keeps polling.
func TestPollDeviceTokenRetryAfter(t *testing.T) {
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		polls++
		if polls == 1 {
			w.Header().Set("Retry-After", "17")
			writeJSON(w, http.StatusTooManyRequests, Error{Error: "rate_limited", Message: "slow down", Code: 429})
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": "at", "refresh_token": "rt"})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())
	waits := recordSleeps(c)
	if _, err := c.PollDeviceToken(context.Background(), &Metadata{TokenEndpoint: srv.URL}, &DeviceAuthorization{DeviceCode: "dc", Interval: 1}, 0); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{time.Second, 17 * time.Second}; fmt.Sprint(*waits) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", *waits, want)
	}
}

func TestStartDeviceAuthorizationSendsReport(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = map[string]string{"client_id": r.PostForm.Get("client_id"), "scope": r.PostForm.Get("scope"), "report": r.PostForm.Get(ReportFormField)}
		writeJSON(w, 200, DeviceAuthorization{DeviceCode: "dc", UserCode: "ABCD-EFGH", VerificationURI: "https://x/device", ExpiresIn: 600, Interval: 5})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())
	da, err := c.StartDeviceAuthorization(context.Background(), &Metadata{DeviceAuthorizationEndpoint: srv.URL}, testReport())
	if err != nil {
		t.Fatal(err)
	}
	if da.UserCode != "ABCD-EFGH" || got["client_id"] != ClientID || got["scope"] != "site-agent offline_access" {
		t.Fatalf("da = %+v, form = %v", da, got)
	}
	rep, err := ParseEnrollmentReport(got["report"])
	if err != nil {
		t.Fatalf("the server could not read the report: %v", err)
	}
	if rep.SuggestedCluster != "anvil" || rep.Platform.Host != "login03.anvil.rcac.purdue.edu" {
		t.Fatalf("report = %+v", rep)
	}
}

// fakeIssuer is a token endpoint that rotates refresh tokens, refusing
// any but the newest, and an agent endpoint that takes only the newest
// access token.
type fakeIssuer struct {
	mu        sync.Mutex
	n         int
	refresh   string
	access    string
	expiresIn int
	refreshes int
	// reject401 makes the agent endpoint refuse every token.
	reject401 bool
	// rotated and answer, when set, pause /token after it rotates.
	rotated, answer chan struct{}
	srv             *httptest.Server
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	f := &fakeIssuer{refresh: "rt-0", expiresIn: 3600}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, Metadata{Issuer: f.srv.URL, TokenEndpoint: f.srv.URL + "/token", DeviceAuthorizationEndpoint: f.srv.URL + "/device"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("client_id") != ClientID {
			oauthErr(w, "invalid_request")
			return
		}
		if r.PostForm.Get("refresh_token") != f.refresh {
			oauthErr(w, "invalid_grant")
			return
		}
		f.n++
		f.refreshes++
		f.refresh = fmt.Sprintf("rt-%d", f.n)
		f.access = fmt.Sprintf("at-%d", f.n)
		if f.rotated != nil {
			// The old token is spent; answer only once the test says.
			f.rotated <- struct{}{}
			<-f.answer
		}
		writeJSON(w, 200, map[string]any{"access_token": f.access, "refresh_token": f.refresh, "expires_in": f.expiresIn})
	})
	mux.HandleFunc(PathAgentProbe, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ok := !f.reject401 && r.Header.Get("Authorization") == "Bearer "+f.access
		f.mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusUnauthorized, Error{Error: "invalid_token", Message: "the token is not valid", Code: 401})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

type memStore struct {
	mu    sync.Mutex
	token string
	saves [][2]string
}

func (m *memStore) Begin() (string, func(), error) {
	m.mu.Lock()
	return m.token, m.mu.Unlock, nil
}

func (m *memStore) Save(prev, next string) error {
	// Called inside Begin's hold.
	if m.token != prev {
		return errors.New("stale")
	}
	m.token = next
	m.saves = append(m.saves, [2]string{prev, next})
	return nil
}

// TestTokenSourceRotates: every refresh saves the rotated refresh
// token, and the next refresh presents it.
func TestTokenSourceRotates(t *testing.T) {
	f := newFakeIssuer(t)
	c := NewClient(f.srv.URL, f.srv.Client())
	store := &memStore{token: "rt-0"}
	ts := NewTokenSource(c, nil, Token{RefreshToken: "rt-0"}, store)
	now := time.Now()
	ts.now = func() time.Time { return now }
	ctx := context.Background()

	a1, err := ts.Token(ctx)
	if err != nil || a1 != "at-1" {
		t.Fatalf("first token %q, %v", a1, err)
	}
	if a, _ := ts.Token(ctx); a != "at-1" {
		t.Fatalf("a valid token was replaced: %q", a)
	}
	// 30 s before expiry is inside the leeway: refresh.
	now = now.Add(time.Hour - 30*time.Second)
	a2, err := ts.Token(ctx)
	if err != nil || a2 != "at-2" {
		t.Fatalf("second token %q, %v", a2, err)
	}
	if want := "[[rt-0 rt-1] [rt-1 rt-2]]"; fmt.Sprint(store.saves) != want {
		t.Fatalf("saves = %v, want %s", store.saves, want)
	}
}

// A refresh the server has answered is kept even when the caller stops
// waiting: the old refresh token is spent either way.
func TestTokenSourceKeepsARefreshTheCallerCancelled(t *testing.T) {
	f := newFakeIssuer(t)
	f.rotated, f.answer = make(chan struct{}), make(chan struct{})
	c := NewClient(f.srv.URL, f.srv.Client())
	store := &memStore{token: "rt-0"}
	ts := NewTokenSource(c, nil, Token{RefreshToken: "rt-0"}, store)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ts.Token(ctx)
		done <- err
	}()
	<-f.rotated
	cancel()
	close(f.answer)
	if err := <-done; err != nil {
		t.Fatalf("Token: %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.token != "rt-1" {
		t.Fatalf("stored %q after a cancelled refresh the server answered with rt-1", store.token)
	}
}

// TestTokenSourceAdoptsStoredToken: when another process has refreshed
// and stored a newer token, the source refreshes with that one rather
// than the spent one in memory.
func TestTokenSourceAdoptsStoredToken(t *testing.T) {
	f := newFakeIssuer(t)
	c := NewClient(f.srv.URL, f.srv.Client())
	store := &memStore{token: "rt-0"}
	a := NewTokenSource(c, nil, Token{RefreshToken: "rt-0"}, store)
	b := NewTokenSource(c, nil, Token{RefreshToken: "rt-0"}, store)
	ctx := context.Background()
	if _, err := a.Token(ctx); err != nil {
		t.Fatal(err)
	}
	// b still holds rt-0, which a spent.
	tok, err := b.Token(ctx)
	if err != nil {
		t.Fatalf("b could not refresh after a did: %v", err)
	}
	if tok != "at-2" || store.token != "rt-2" {
		t.Fatalf("b got %q, store has %q", tok, store.token)
	}
}

// TestTokenSourceSerializesRefresh: concurrent callers share one
// refresh; a second refresh with the same token would be refused.
func TestTokenSourceSerializesRefresh(t *testing.T) {
	f := newFakeIssuer(t)
	c := NewClient(f.srv.URL, f.srv.Client())
	ts := NewTokenSource(c, nil, Token{RefreshToken: "rt-0"}, &memStore{token: "rt-0"})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ts.Token(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if f.refreshes != 1 {
		t.Fatalf("refreshed %d times, want 1", f.refreshes)
	}
}

// TestAgentCall401RefreshesOnce: a 401 refreshes and retries once; a
// second 401 means the agent must enroll again, without a refresh loop.
func TestAgentCall401RefreshesOnce(t *testing.T) {
	f := newFakeIssuer(t)
	c := NewClient(f.srv.URL, f.srv.Client())
	// Start with an access token the server does not know.
	c.Tokens = NewTokenSource(c, nil, Token{AccessToken: "revoked", RefreshToken: "rt-0"}, &memStore{token: "rt-0"})
	if err := c.PostProbe(context.Background(), ProbeReport{}); err != nil {
		t.Fatalf("after one refresh the call should succeed: %v", err)
	}
	if f.refreshes != 1 {
		t.Fatalf("refreshed %d times, want 1", f.refreshes)
	}

	f.mu.Lock()
	f.reject401 = true
	f.mu.Unlock()
	err := c.PostProbe(context.Background(), ProbeReport{})
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("err = %v, want ErrReauthRequired", err)
	}
	if f.refreshes != 2 {
		t.Fatalf("refreshed %d times, want 2 (one per refused call)", f.refreshes)
	}
}

// TestRefreshRefusedIsReauth: a refused refresh token means enrolling
// again.
func TestRefreshRefusedIsReauth(t *testing.T) {
	f := newFakeIssuer(t)
	c := NewClient(f.srv.URL, f.srv.Client())
	c.Tokens = NewTokenSource(c, nil, Token{RefreshToken: "rt-stolen"}, nil)
	err := c.PostProbe(context.Background(), ProbeReport{})
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("err = %v, want ErrReauthRequired", err)
	}
}

// TestErrorMessageAndRetryAfter: the server's message is what the
// error says, and a 429 or 503 is sent again after Retry-After.
func TestErrorMessageAndRetryAfter(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		switch calls {
		case 1:
			w.Header().Set("Retry-After", "3")
			writeJSON(w, http.StatusServiceUnavailable, Error{Error: "unavailable", Message: "restarting", Code: 503})
		case 2:
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, http.StatusBadRequest, Error{Error: "bad_request", Message: "the report has no platform", Code: 400})
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())
	c.Tokens = NewTokenSource(c, &Metadata{}, Token{AccessToken: "at"}, nil)
	waits := recordSleeps(c)
	if err := c.PostProbe(context.Background(), ProbeReport{}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(*waits) != "[3s]" {
		t.Fatalf("waits = %v", *waits)
	}
	err := c.PostProbe(context.Background(), ProbeReport{})
	if err == nil || !strings.Contains(err.Error(), "the report has no platform") || StatusOf(err) != 400 {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionConflict(t *testing.T) {
	since := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusConflict, SessionConflict{Message: "anvil is served", Host: "login01.anvil.rcac.purdue.edu", Since: since, Expires: since.Add(time.Minute)})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())
	c.Tokens = NewTokenSource(c, &Metadata{}, Token{AccessToken: "at"}, nil)
	_, err := c.Session(context.Background(), SessionRequest{SessionID: "s"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Conflict == nil || ae.Conflict.Host != "login01.anvil.rcac.purdue.edu" || !ae.Conflict.Since.Equal(since) {
		t.Fatalf("err = %#v", err)
	}
}

func TestRequestLimits(t *testing.T) {
	c := NewClient(testnet.HangUpURL(t), nil)
	c.Tokens = NewTokenSource(c, &Metadata{}, Token{AccessToken: "at"}, nil)
	big := json.RawMessage(`"` + strings.Repeat("x", MaxTaskResultBytes) + `"`)
	err := c.PostResult(context.Background(), "t1", TaskResult{OK: true, Data: big})
	if err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("err = %v", err)
	}
	if err := c.PostResult(context.Background(), "../x", TaskResult{}); err == nil {
		t.Fatal("a task id with a slash was put in the path")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"":                              0,
		"5":                             5 * time.Second,
		"-1":                            0,
		"Thu, 03 Dec 2026 12:00:10 GMT": 10 * time.Second,
		"garbage":                       0,
	} {
		if got := parseRetryAfter(in, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

// Only the lease refusal is a lapsed session: by its code, or by its
// message from a server that predates the code. Other 409s, and a
// session conflict naming the holder, are not.
func TestSessionNotHeld(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&APIError{Status: http.StatusConflict, Body: Error{Error: ErrorSessionNotHeld}}, true},
		{fmt.Errorf("input: %w", &APIError{Status: http.StatusConflict, Body: Error{Error: "Conflict", Message: SessionNotHeldMessage}}), true},
		{&APIError{Status: http.StatusConflict, Body: Error{Error: "Conflict", Message: "The job is not being submitted (it is running)"}}, false},
		{&APIError{Status: http.StatusConflict, Body: Error{Error: ErrorSessionNotHeld}, Conflict: &SessionConflict{Host: "h"}}, false},
		{&APIError{Status: http.StatusBadRequest, Body: Error{Error: ErrorSessionNotHeld}}, false},
		{errors.New("409"), false},
	} {
		if got := SessionNotHeld(c.err); got != c.want {
			t.Errorf("%v: %v", c.err, got)
		}
	}
}
