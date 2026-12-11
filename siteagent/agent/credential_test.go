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

package agent

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// fakeJWT is a token with the given iat and exp and no real signature.
func fakeJWT(issued, expires time.Time) string {
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(map[string]int64{"iat": issued.Unix(), "exp": expires.Unix()})
	return enc.EncodeToString([]byte(`{"alg":"ES256"}`)) + "." + enc.EncodeToString(claims) + ".c2ln"
}

func TestTokenTimes(t *testing.T) {
	iat := time.Unix(1_800_000_000, 0)
	exp := iat.Add(4 * time.Hour)
	issued, expires, ok := tokenTimes([]byte(fakeJWT(iat, exp) + "\n"))
	if !ok || !issued.Equal(iat) || !expires.Equal(exp) {
		t.Fatalf("tokenTimes = %v %v %v", issued, expires, ok)
	}
	for _, bad := range []string{"", "a.b", "a.!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte(`{"iat":1}`)) + ".c"} {
		if _, _, ok := tokenTimes([]byte(bad)); ok {
			t.Errorf("tokenTimes(%q) read times", bad)
		}
	}
}

func TestCredentialDue(t *testing.T) {
	iat := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		name            string
		issued, expires time.Time
		now             time.Time
		want            bool
	}{
		{"fresh", iat, iat.Add(4 * time.Hour), iat.Add(time.Hour), false},
		{"just before half", iat, iat.Add(4 * time.Hour), iat.Add(2*time.Hour - time.Minute), false},
		{"half gone", iat, iat.Add(4 * time.Hour), iat.Add(2 * time.Hour), true},
		{"expired", iat, iat.Add(4 * time.Hour), iat.Add(5 * time.Hour), true},
		// A short token is replaced credentialAhead before its end even
		// with less than half its life gone.
		{"short, near its end", iat, iat.Add(40 * time.Minute), iat.Add(30 * time.Minute), true},
		{"no iat, far from its end", time.Time{}, iat.Add(4 * time.Hour), iat, false},
		{"no iat, near its end", time.Time{}, iat.Add(4 * time.Hour), iat.Add(4*time.Hour - credentialAhead), true},
	} {
		if got := credentialDue(c.issued, c.expires, c.now); got != c.want {
			t.Errorf("%s: credentialDue = %v, want %v", c.name, got, c.want)
		}
	}
}

// exchangeServer is a token endpoint answering token exchanges with
// status, keeping each request's form.
type exchangeServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	status int
	token  string
	got    []url.Values
}

func newExchangeServer(t *testing.T) *exchangeServer {
	s := &exchangeServer{status: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, siteagent.Metadata{Issuer: s.srv.URL, TokenEndpoint: s.srv.URL + "/oauth2/token",
			DeviceAuthorizationEndpoint: s.srv.URL + "/oauth2/device"})
	})
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, r.PostForm)
		if s.status != http.StatusOK {
			writeJSON(w, s.status, map[string]string{"error": "invalid_grant", "message": "no"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": s.token, "issued_token_type": siteagent.TokenTypeJWT,
			"token_type": "N_A", "expires_in": 4 * 3600})
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *exchangeServer) requests() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]url.Values(nil), s.got...)
}

func (s *exchangeServer) client() *siteagent.Client {
	cl := siteagent.NewClient(s.srv.URL, s.srv.Client())
	cl.Tokens = siteagent.NewTokenSource(cl, nil, siteagent.Token{AccessToken: "access", Expiry: time.Now().Add(time.Hour)}, nil)
	return cl
}

// trackWithCredential puts a job whose credential file holds tok in m.
func trackWithCredential(t *testing.T, m *jobManager, key, tok string) string {
	t.Helper()
	root, err := m.dirs.open(key, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = root.Close()
	path := filepath.Join(m.dirs.dirFor(key), key, "idtoken")
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.jobs[key] = &tracked{key: key, generation: 2, batchID: "1", credential: "idtoken"}
	m.mu.Unlock()
	return path
}

// A due credential is replaced by token exchange, the job as subject
// and the agent as actor; one not due is left, and the server is not
// asked.
func TestRenewCredentials(t *testing.T) {
	s := newExchangeServer(t)
	now := time.Now()
	s.token = fakeJWT(now, now.Add(4*time.Hour))
	m := testManager(s.client(), &scriptRunner{}, t.TempDir())

	fresh := fakeJWT(now.Add(-time.Hour), now.Add(3*time.Hour))
	freshPath := trackWithCredential(t, m, "job-key-fresh", fresh)
	oldPath := trackWithCredential(t, m, "job-key-old", fakeJWT(now.Add(-3*time.Hour), now.Add(time.Hour)))

	m.renewCredentials(t.Context(), now)
	got := s.requests()
	if len(got) != 1 {
		t.Fatalf("asked the server %d times, want 1", len(got))
	}
	for k, want := range map[string]string{ //nolint:gosec // G101: form parameter names and test values
		"grant_type": siteagent.GrantTypeTokenExchange, "client_id": siteagent.ClientID,
		"subject_token": "job-key-old.2", "subject_token_type": siteagent.SiteJobTokenType,
		"actor_token": "access", "actor_token_type": siteagent.TokenTypeAccessToken,
		"requested_token_type": siteagent.TokenTypeJWT, "session_id": "session-1",
	} {
		if v := got[0].Get(k); v != want {
			t.Errorf("%s = %q, want %q", k, v, want)
		}
	}
	if raw, _ := os.ReadFile(oldPath); strings.TrimSpace(string(raw)) != s.token { //nolint:gosec // the test's own file
		t.Fatalf("the due credential was not replaced: %q", raw)
	}
	if raw, _ := os.ReadFile(freshPath); strings.TrimSpace(string(raw)) != fresh { //nolint:gosec // the test's own file
		t.Fatalf("the fresh credential was changed: %q", raw)
	}
	if fi, err := os.Stat(oldPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credential file: %v %v", fi, err)
	}
}

// A refusal is not asked again for credentialRetry; a failure that is
// not a refusal is asked again at the next check. A job that has ended
// is not asked for.
func TestRenewCredentialsBacksOffOnRefusal(t *testing.T) {
	for _, c := range []struct {
		status   int
		backsOff bool
	}{
		{http.StatusBadRequest, true},
		{http.StatusForbidden, true},
		{http.StatusInternalServerError, false},
	} {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			s := newExchangeServer(t)
			s.status = c.status
			m := testManager(s.client(), &scriptRunner{}, t.TempDir())
			now := time.Now()
			trackWithCredential(t, m, "job-key-old", fakeJWT(now.Add(-3*time.Hour), now.Add(time.Hour)))
			trackWithCredential(t, m, "job-key-done", fakeJWT(now.Add(-3*time.Hour), now.Add(time.Hour)))
			m.mu.Lock()
			m.jobs["job-key-done"].final = &siteagent.AgentJobUpdate{}
			m.mu.Unlock()

			m.renewCredentials(t.Context(), now)
			m.renewCredentials(t.Context(), now.Add(credentialCheck))
			want := 2
			if c.backsOff {
				want = 1
			}
			if n := len(s.requests()); n != want {
				t.Fatalf("asked %d times in two checks, want %d", n, want)
			}
			if c.backsOff {
				m.renewCredentials(t.Context(), now.Add(credentialRetry))
				if n := len(s.requests()); n != 2 {
					t.Fatalf("asked %d times after the backoff, want 2", n)
				}
			}
		})
	}
}

// A submit puts the job's credential in its directory before the batch
// job is submitted, and a refused credential fails the submit.
func TestSubmitObtainsTheCredential(t *testing.T) {
	s := newExchangeServer(t)
	now := time.Now()
	s.token = fakeJWT(now, now.Add(4*time.Hour))
	base := t.TempDir()
	runner := sbatchRunner()
	m := testManager(s.client(), runner, base)
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\n",
		Credential: &siteagent.CredentialRequest{Name: "ap.token", Levels: []string{"READ"}},
		Batch:      siteagent.BatchDirectives{Queue: "normal", WalltimeMinutes: 5}}
	batchID(t, m.handle(t.Context(), submitTask(t, "job-key-0001", 1, desc)))
	path := filepath.Join(base, "job-key-0001", "ap.token")
	if raw, _ := os.ReadFile(path); strings.TrimSpace(string(raw)) != s.token { //nolint:gosec // the test's own file
		t.Fatalf("credential %q", raw)
	}
	if got := s.requests(); len(got) != 1 || got[0].Get("subject_token") != "job-key-0001.1" {
		t.Fatalf("requests %v", got)
	}
	m.mu.Lock()
	tracked := m.jobs["job-key-0001"].credential
	m.mu.Unlock()
	if tracked != "ap.token" {
		t.Errorf("tracked credential %q", tracked)
	}

	s.mu.Lock()
	s.status = http.StatusBadRequest
	s.mu.Unlock()
	res := m.handle(t.Context(), submitTask(t, "job-key-0002", 1, desc))
	if res.OK || !strings.Contains(res.Error, "credential") {
		t.Fatalf("a refused credential: %+v", res)
	}
}

// An ended job's credential is removed, and is not among its outputs.
func TestFinishRemovesTheCredential(t *testing.T) {
	base := t.TempDir()
	m := testManager(nil, &scriptRunner{}, base)
	dir := filepath.Join(base, "job-key-0001")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"idtoken": "a.b.c\n", "result.txt": "42\n", siteagent.ExitStatusName: "0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tr := &tracked{key: "job-key-0001", generation: 1, batchID: "1", credential: "idtoken",
		outputs: siteagent.OutputSpec{NewFiles: true}}
	u := m.finish(tr, EndFacts{QueueState: "COMPLETED", Acct: &Accounting{State: "COMPLETED"}})
	if u.State != siteagent.BatchFinished {
		t.Fatalf("update %+v", u)
	}
	if _, err := os.Stat(filepath.Join(dir, "idtoken")); !os.IsNotExist(err) {
		t.Errorf("the credential is still there: %v", err)
	}
	var names []string
	for _, o := range u.Outputs {
		names = append(names, o.Name)
	}
	if strings.Join(names, " ") != "result.txt" {
		t.Errorf("outputs %v", names)
	}
}

// A renewal that comes after the job's end removed its credential, as
// one already under way when the job ended does, writes nothing back:
// the end is not recorded yet, so only the removal can say so.
func TestNoRenewalAfterTheCredentialIsRemoved(t *testing.T) {
	s := newExchangeServer(t)
	now := time.Now()
	s.token = fakeJWT(now, now.Add(4*time.Hour))
	m := testManager(s.client(), &scriptRunner{}, t.TempDir())
	path := trackWithCredential(t, m, "job-key-old", fakeJWT(now.Add(-3*time.Hour), now.Add(time.Hour)))
	m.mu.Lock()
	tr := m.jobs["job-key-old"]
	m.mu.Unlock()
	root, err := m.dirs.open("job-key-old", false)
	if err != nil {
		t.Fatal(err)
	}
	m.removeCredential(root, tr)
	_ = root.Close()

	if err := m.renewCredential(t.Context(), "job-key-old", "idtoken", 2, now); err != nil {
		t.Fatal(err)
	}
	if n := len(s.requests()); n != 0 {
		t.Errorf("asked the server %d times", n)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the credential was written back: %v", err)
	}
}
