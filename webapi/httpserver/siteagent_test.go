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

package httpserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ory/fosite"

	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/siteagent"
)

// siteAgentFixture is a routed server with site agents on, behind a real
// HTTP listener, so requests cross the whole mux and its gates.
type siteAgentFixture struct {
	server *Server
	ts     *httptest.Server
}

func newSiteAgentFixture(t *testing.T, mutate func(*SiteAgentConfig)) *siteAgentFixture {
	t.Helper()
	return newSiteAgentFixtureWith(t, mutate, nil, nil)
}

// newSiteAgentFixtureWith is newSiteAgentFixture with changes to the
// server's Config, served on ts when it is given (unstarted; it is
// started here, so its URL can be known first).
func newSiteAgentFixtureWith(t *testing.T, mutate func(*SiteAgentConfig), mutateCfg func(*Config),
	ts *httptest.Server) *siteAgentFixture {
	t.Helper()
	sa := SiteAgentConfig{Enabled: true, Groups: "*", ClaimWait: 2 * time.Second, Lease: 30 * time.Second}
	if mutate != nil {
		mutate(&sa)
	}
	cfg := Config{
		Logger:         newTestLogger(t),
		ScheddName:     "ap.example",
		ScheddAddr:     testnet.HangUpAddr(t),
		EnableMCP:      true,
		OAuth2DBPath:   t.TempDir() + "/oauth2.db",
		OAuth2Issuer:   "http://localhost:8080",
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		UIDDomain:      "d",
		SessionTTL:     time.Hour,
		SiteAgent:      sa,
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.oauth2Provider.Close() })
	srv.setupRoutes()
	if sa.Enabled {
		if err := srv.seedSiteAgentClient(t.Context()); err != nil {
			t.Fatalf("seeding the agent client: %v", err)
		}
	}
	if ts == nil {
		ts = httptest.NewServer(srv)
	} else {
		ts.Config.Handler = srv
		ts.Start()
	}
	t.Cleanup(ts.Close)
	return &siteAgentFixture{server: srv, ts: ts}
}

func testReport(host, cluster string) siteagent.EnrollmentReport {
	return siteagent.EnrollmentReport{
		Platform: siteagent.Platform{
			Host: host, User: "alice", OS: "linux", Arch: "arm64",
			Distro: "rocky 9.8", BatchSystem: "slurm", AgentVersion: "1.0.0",
		},
		SuggestedCluster: cluster,
	}
}

// do sends a request and returns the status and body.
func (f *siteAgentFixture) do(t *testing.T, req *http.Request) (int, []byte) {
	t.Helper()
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// asUser sends a request as username's browser session, from this
// origin, as the web UI would.
func (f *siteAgentFixture) asUser(t *testing.T, username, method, path string, body any) (int, []byte) {
	t.Helper()
	sid, _, err := f.server.sessionStore.Create(username, []string{"users"})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, f.ts.URL+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", f.ts.URL)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	return f.do(t, req)
}

// asAgent sends a JSON request with an agent's bearer token.
func (f *siteAgentFixture) asAgent(t *testing.T, token, method, path string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, f.ts.URL+path, r)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return f.do(t, req)
}

func (f *siteAgentFixture) form(t *testing.T, path string, values url.Values) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, f.ts.URL+path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, body := f.do(t, req)
	out := map[string]any{}
	_ = json.Unmarshal(body, &out)
	return status, out
}

// startEnrollment begins an agent's device grant and returns its device
// and user codes.
func (f *siteAgentFixture) startEnrollment(t *testing.T, report siteagent.EnrollmentReport) (string, string) {
	t.Helper()
	raw, _ := json.Marshal(report)
	status, out := f.form(t, "/oauth2/device/authorize", url.Values{
		"client_id":               {siteagent.ClientID},
		"scope":                   {strings.Join(siteagent.Scopes, " ")},
		siteagent.ReportFormField: {string(raw)},
	})
	if status != http.StatusOK {
		t.Fatalf("device authorization: %d %v", status, out)
	}
	return out["device_code"].(string), out["user_code"].(string)
}

// token polls once for the device grant's tokens.
func (f *siteAgentFixture) token(t *testing.T, deviceCode string) (int, map[string]any) {
	t.Helper()
	return f.form(t, "/oauth2/token", url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {deviceCode},
		"client_id":   {siteagent.ClientID},
	})
}

// enroll runs an enrollment to the end, approved by alice as cluster anvil,
// and returns the access and refresh tokens.
func (f *siteAgentFixture) enroll(t *testing.T, host string) (string, string) {
	t.Helper()
	deviceCode, userCode := f.startEnrollment(t, testReport(host, "anvil"))
	status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
		siteagent.EnrollmentDecision{Action: "approve", Cluster: "anvil"})
	if status != http.StatusOK {
		t.Fatalf("approve: %d %s", status, body)
	}
	status, tok := f.token(t, deviceCode)
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, tok)
	}
	if tok["scope"] != strings.Join(siteagent.Scopes, " ") {
		t.Fatalf("token scope %v, want %v", tok["scope"], siteagent.Scopes)
	}
	return tok["access_token"].(string), tok["refresh_token"].(string)
}

func session(id, host string) siteagent.SessionRequest {
	return siteagent.SessionRequest{SessionID: id, Platform: testReport(host, "").Platform}
}

const (
	sessionA = "aaaaaaaaaaaaaaaaaaaaaaaa"
	sessionB = "bbbbbbbbbbbbbbbbbbbbbbbb"
)

// The whole path: an agent asks to enroll, its user sees what is asking
// and approves it as a named cluster, the agent signs in, holds the
// cluster, reports, and is given work.
func TestSiteAgentEnrollAndServe(t *testing.T) { //nolint:gocyclo // one scenario, step by step
	f := newSiteAgentFixture(t, nil)

	// A report is required, and checked.
	status, out := f.form(t, "/oauth2/device/authorize", url.Values{
		"client_id": {siteagent.ClientID}, "scope": {strings.Join(siteagent.Scopes, " ")},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("no report: %d %v", status, out)
	}

	deviceCode, userCode := f.startEnrollment(t, testReport("login03.anvil.rcac.purdue.edu", "anvil"))
	if status, tok := f.token(t, deviceCode); status != http.StatusBadRequest || tok["error"] != "authorization_pending" {
		t.Fatalf("before approval: %d %v", status, tok)
	}
	f.backdatePoll(t, deviceCode)

	status, body := f.asUser(t, "alice", http.MethodGet, siteagent.PathEnrollments+"/"+userCode, nil)
	if status != http.StatusOK {
		t.Fatalf("read enrollment: %d %s", status, body)
	}
	var seen siteagent.Enrollment
	_ = json.Unmarshal(body, &seen)
	if seen.Report.Platform.Host != "login03.anvil.rcac.purdue.edu" || seen.Report.SuggestedCluster != "anvil" || seen.Existing {
		t.Fatalf("enrollment as seen: %+v", seen)
	}

	status, body = f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
		siteagent.EnrollmentDecision{Action: "approve"})
	if status != http.StatusOK || !strings.Contains(string(body), `"cluster":"anvil"`) {
		t.Fatalf("approve: %d %s", status, body)
	}
	status, tok := f.token(t, deviceCode)
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, tok)
	}
	access, refresh := tok["access_token"].(string), tok["refresh_token"].(string)

	status, body = f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.rcac.purdue.edu"))
	if status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	var sess siteagent.SessionResponse
	_ = json.Unmarshal(body, &sess)
	if sess.Owner != "alice" || sess.Cluster != "anvil" || !sess.Settings.ProbeRequested || sess.RenewSeconds <= 0 {
		t.Fatalf("session: %+v", sess)
	}

	// One agent holds the cluster: another session is turned away and
	// told who has it.
	status, body = f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionB, "login04.anvil.rcac.purdue.edu"))
	if status != http.StatusConflict || !strings.Contains(string(body), "login03.anvil.rcac.purdue.edu") {
		t.Fatalf("second session: %d %s", status, body)
	}

	report := siteagent.ProbeReport{GeneratedAt: time.Now().UTC(), Platform: testReport("login03.anvil.rcac.purdue.edu", "").Platform,
		Probes: map[string]siteagent.ProbeResult{"batch.slurm": {OK: true, Data: json.RawMessage(`{"partitions":["gh"]}`)}}}
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentProbe, report); status != http.StatusNoContent {
		t.Fatalf("probe: %d %s", status, body)
	}
	status, body = f.asUser(t, "alice", http.MethodGet, siteagent.PathClusters, nil)
	var list siteagent.ClusterList
	_ = json.Unmarshal(body, &list)
	if status != http.StatusOK || len(list.Clusters) != 1 || list.Clusters[0].BatchSystem != "slurm" ||
		list.Clusters[0].Agent == nil || !list.Clusters[0].Agent.Online || list.Clusters[0].Probe != nil {
		t.Fatalf("clusters: %d %s", status, body)
	}
	status, body = f.asUser(t, "alice", http.MethodGet, siteagent.PathClusters+"/anvil", nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"partitions":["gh"]`) {
		t.Fatalf("cluster: %d %s", status, body)
	}
	// Another user sees none of it.
	if status, body := f.asUser(t, "bob", http.MethodGet, siteagent.PathClusters+"/anvil", nil); status != http.StatusNotFound {
		t.Fatalf("bob reading alice's cluster: %d %s", status, body)
	}

	// Work: a probe the user asks for reaches the agent's claim.
	if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathClusters+"/anvil/probe", struct{}{}); status != http.StatusAccepted {
		t.Fatalf("queue probe: %d %s", status, body)
	}
	claim := siteagent.ClaimRequest{SessionID: sessionA, Kinds: []string{siteagent.TaskProbe, "rm -rf"}, Max: 5, WaitSeconds: 1}
	status, body = f.asAgent(t, access, http.MethodPost, siteagent.PathAgentClaim, claim)
	var claimed siteagent.ClaimResponse
	_ = json.Unmarshal(body, &claimed)
	if status != http.StatusOK || len(claimed.Tasks) != 1 || claimed.Tasks[0].Kind != siteagent.TaskProbe || claimed.Tasks[0].Attempt != 1 {
		t.Fatalf("claim: %d %s", status, body)
	}
	// A claim from a session not holding the cluster is refused with
	// the code agents tell a lapsed lease by.
	status, body = f.asAgent(t, access, http.MethodPost, siteagent.PathAgentClaim,
		siteagent.ClaimRequest{SessionID: sessionB, Kinds: []string{siteagent.TaskProbe}, Max: 1, WaitSeconds: 1})
	var refusal siteagent.Error
	_ = json.Unmarshal(body, &refusal)
	if status != http.StatusConflict || refusal.Error != siteagent.ErrorSessionNotHeld || refusal.Message != siteagent.SessionNotHeldMessage {
		t.Fatalf("claim from another session: %d %s", status, body)
	}
	resultPath := siteagent.PathAgentTasks + "/" + claimed.Tasks[0].ID + "/result"
	if status, body := f.asAgent(t, access, http.MethodPost, resultPath, siteagent.TaskResult{SessionID: sessionB, OK: true}); status != http.StatusConflict {
		t.Fatalf("result from the wrong session: %d %s", status, body)
	}
	if status, body := f.asAgent(t, access, http.MethodPost, resultPath, siteagent.TaskResult{SessionID: sessionA, OK: true}); status != http.StatusNoContent {
		t.Fatalf("result: %d %s", status, body)
	}
	if status, body := f.asAgent(t, access, http.MethodPost, resultPath, siteagent.TaskResult{SessionID: sessionA, OK: true}); status != http.StatusConflict {
		t.Fatalf("second result: %d %s", status, body)
	}

	// The refresh token rotates and keeps working.
	status, out = f.form(t, "/oauth2/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {siteagent.ClientID},
	})
	if status != http.StatusOK || out["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", status, out)
	}
	access2 := out["access_token"].(string)
	if status, body := f.asAgent(t, access2, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.rcac.purdue.edu")); status != http.StatusOK {
		t.Fatalf("session after refresh: %d %s", status, body)
	}

	// Removing the cluster signs the agent out.
	if status, body := f.asUser(t, "alice", http.MethodDelete, siteagent.PathClusters+"/anvil", nil); status != http.StatusNoContent {
		t.Fatalf("remove: %d %s", status, body)
	}
	if status, body := f.asAgent(t, access2, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.rcac.purdue.edu")); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("session after removal: %d %s", status, body)
	}
}

// backdatePoll moves a device code's last poll an interval back, so the
// next poll is not answered slow_down.
func (f *siteAgentFixture) backdatePoll(t *testing.T, deviceCode string) {
	t.Helper()
	db := f.server.oauth2Provider.GetStorage().GetDB()
	if _, err := db.ExecContext(t.Context(),
		`UPDATE oauth2_device_codes SET last_polled_at = ? WHERE device_code = ?`,
		time.Now().UTC().Add(-deviceCodePollInterval), sessionKey(deviceCode)); err != nil {
		t.Fatalf("backdating the poll: %v", err)
	}
}

// An agent's token buys nothing outside the agent endpoints. Without
// the refusal, a grant with no condor: scope would be minted READ as
// its user by the legacy MCP mapping, so this checks every documented
// route: whatever an agent's token gets there, an anonymous request
// gets too.
func TestSiteAgentTokenWorksNowhereElse(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	access, _ := f.enroll(t, "login03.anvil.rcac.purdue.edu")

	checked := 0
	for _, p := range openAPIPaths(t) {
		path := concrete(p)
		if strings.HasPrefix(path, "/api/v1/agent/") {
			continue
		}
		anon, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+path, nil)
		anonStatus, _ := f.do(t, anon)
		withToken, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+path, nil)
		withToken.Header.Set("Authorization", "Bearer "+access)
		status, body := f.do(t, withToken)
		if status/100 == 2 && anonStatus/100 != 2 {
			t.Errorf("GET %s answered an agent's token %d where an anonymous request gets %d: %.200s",
				path, status, anonStatus, body)
		}
		checked++
	}
	if checked < 60 {
		t.Fatalf("only %d routes checked", checked)
	}
	// whoami answers everyone 200; it must not name the agent's user.
	status, body := f.asAgent(t, access, http.MethodGet, "/api/v1/whoami", nil)
	if status != http.StatusOK || strings.Contains(string(body), "alice") {
		t.Fatalf("whoami with an agent's token: %d %s", status, body)
	}
	// Nor can it be traded for another token.
	status, out := f.form(t, "/oauth2/token", url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {access},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
		"client_id":          {siteagent.ClientID},
	})
	if status == http.StatusOK {
		t.Fatalf("token exchange of an agent's token: %d %v", status, out)
	}
}

// Enrolling again for a cluster replaces its agent: the new one works,
// the old one's tokens stop.
func TestSiteAgentReenrollReplaces(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	first, firstRefresh := f.enroll(t, "login03.anvil.rcac.purdue.edu")
	if status, body := f.asAgent(t, first, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.rcac.purdue.edu")); status != http.StatusOK {
		t.Fatalf("first session: %d %s", status, body)
	}

	deviceCode, userCode := f.startEnrollment(t, testReport("login04.anvil.rcac.purdue.edu", "anvil"))
	status, body := f.asUser(t, "alice", http.MethodGet, siteagent.PathEnrollments+"/"+userCode, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"existing":true`) {
		t.Fatalf("an enrollment for an existing cluster: %d %s", status, body)
	}
	status, body = f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
		siteagent.EnrollmentDecision{Action: "approve"})
	if status != http.StatusOK || !strings.Contains(string(body), `"replaced":true`) {
		t.Fatalf("approve again: %d %s", status, body)
	}
	_, tok := f.token(t, deviceCode)
	second := tok["access_token"].(string)

	if status, body := f.asAgent(t, first, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.rcac.purdue.edu")); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("the replaced agent: %d %s", status, body)
	}
	// Nor can it refresh its way back in.
	if status, out := f.form(t, "/oauth2/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {firstRefresh}, "client_id": {siteagent.ClientID},
	}); status == http.StatusOK {
		t.Fatalf("the replaced agent refreshed: %v", out)
	}
	// The old session's lease went with it, so the new agent need not
	// wait it out.
	if status, body := f.asAgent(t, second, http.MethodPost, siteagent.PathAgentSession, session(sessionB, "login04.anvil.rcac.purdue.edu")); status != http.StatusOK {
		t.Fatalf("the new agent: %d %s", status, body)
	}
}

// A task whose lease runs out goes back to pending for another attempt,
// a late answer from the first holder is refused, and a task out of
// attempts fails.
func TestSiteAgentTaskLeases(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	store := f.server.siteAgents()
	ctx := t.Context()
	t0 := time.Now()
	if _, err := store.bindGrant(ctx, "alice", "anvil", "grant-1", "{}", t0); err != nil {
		t.Fatal(err)
	}
	c, _ := store.get(ctx, "alice", "anvil")
	id, err := store.enqueue(ctx, c.ID, siteagent.TaskProbe, nil, time.Minute, 2, 10, t0)
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{siteagent.TaskProbe}

	got, err := store.claim(ctx, c.ID, sessionA, kinds, 5, t0)
	if err != nil || len(got) != 1 || got[0].ID != id || got[0].Attempt != 1 {
		t.Fatalf("first claim: %v %+v", err, got)
	}
	if again, _ := store.claim(ctx, c.ID, sessionB, kinds, 5, t0.Add(30*time.Second)); len(again) != 0 {
		t.Fatalf("a leased task was claimed again: %+v", again)
	}
	got, _ = store.claim(ctx, c.ID, sessionB, kinds, 5, t0.Add(2*time.Minute))
	if len(got) != 1 || got[0].Attempt != 2 {
		t.Fatalf("after the lease ran out: %+v", got)
	}
	if ok, _ := store.finish(ctx, c.ID, id, sessionA, true, "", nil, t0.Add(2*time.Minute)); ok {
		t.Fatal("the first holder's late answer was accepted")
	}
	// The second lease runs out too; two attempts were allowed.
	if got, _ := store.claim(ctx, c.ID, sessionB, kinds, 5, t0.Add(4*time.Minute)); len(got) != 0 {
		t.Fatalf("a task out of attempts was offered: %+v", got)
	}
	var state, why string
	if err := f.server.db.QueryRowContext(ctx, `SELECT state, error FROM site_agent_tasks WHERE id = ?`, id).Scan(&state, &why); err != nil {
		t.Fatal(err)
	}
	if state != siteTaskFailed || !strings.Contains(why, "2 times") {
		t.Fatalf("task after its attempts: %s %q", state, why)
	}
}

// A waiting claim returns when work is queued, not when its wait ends.
func TestSiteAgentClaimWakes(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.ClaimWait = 20 * time.Second })
	access, _ := f.enroll(t, "login03.anvil.rcac.purdue.edu")
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "h.example.org")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	done := make(chan []byte, 1)
	start := time.Now()
	go func() {
		_, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentClaim,
			siteagent.ClaimRequest{SessionID: sessionA, Kinds: []string{siteagent.TaskProbe}, Max: 1, WaitSeconds: 20})
		done <- body
	}()
	time.Sleep(300 * time.Millisecond)
	if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathClusters+"/anvil/probe", struct{}{}); status != http.StatusAccepted {
		t.Fatalf("queue: %d %s", status, body)
	}
	select {
	case body := <-done:
		if !strings.Contains(string(body), `"kind":"probe"`) {
			t.Fatalf("claim: %s", body)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Fatalf("the claim waited %s", took)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the claim was not woken")
	}
}

// What can be created or held is bounded.
func TestSiteAgentLimits(t *testing.T) {
	t.Run("pending enrollments", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxPendingEnrollments = 1 })
		f.startEnrollment(t, testReport("a.example.org", "a"))
		raw, _ := json.Marshal(testReport("b.example.org", "b"))
		status, out := f.form(t, "/oauth2/device/authorize", url.Values{
			"client_id": {siteagent.ClientID}, "scope": {strings.Join(siteagent.Scopes, " ")},
			siteagent.ReportFormField: {string(raw)},
		})
		if status != http.StatusTooManyRequests {
			t.Fatalf("second pending enrollment: %d %v", status, out)
		}
	})
	t.Run("clusters per user", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxClustersPerUser = 1 })
		f.enroll(t, "login.anvil.example.org")
		_, userCode := f.startEnrollment(t, testReport("login.vista.example.org", "vista"))
		status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
			siteagent.EnrollmentDecision{Action: "approve"})
		if status != http.StatusConflict {
			t.Fatalf("second cluster: %d %s", status, body)
		}
		// Replacing an existing cluster's agent is not another cluster.
		_, userCode = f.startEnrollment(t, testReport("login2.anvil.example.org", "anvil"))
		if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
			siteagent.EnrollmentDecision{Action: "approve"}); status != http.StatusOK {
			t.Fatalf("re-enrolling: %d %s", status, body)
		}
	})
	t.Run("pending tasks", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxPendingTasks = 1 })
		f.enroll(t, "login.anvil.example.org")
		if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathClusters+"/anvil/probe", struct{}{}); status != http.StatusAccepted {
			t.Fatalf("first: %d %s", status, body)
		}
		if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathClusters+"/anvil/probe", struct{}{}); status != http.StatusTooManyRequests {
			t.Fatalf("second: %d %s", status, body)
		}
	})
}

// Approving takes membership in HTTP_API_SITE_AGENT_GROUPS; unset is
// nobody. Off, the endpoints say which setting turns them on.
func TestSiteAgentGatesAndSwitch(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.Groups = "" })
	_, userCode := f.startEnrollment(t, testReport("login.anvil.example.org", "anvil"))
	status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
		siteagent.EnrollmentDecision{Action: "approve"})
	if status != http.StatusForbidden || !strings.Contains(string(body), "HTTP_API_SITE_AGENT_GROUPS") {
		t.Fatalf("approve with no groups allowed: %d %s", status, body)
	}

	off := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.Enabled = false })
	for _, path := range []string{siteagent.PathClusters, siteagent.PathInstallScript, siteagent.PathManifest} {
		status, body := off.asUser(t, "alice", http.MethodGet, path, nil)
		if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "HTTP_API_SITE_AGENT") {
			t.Errorf("GET %s with site agents off: %d %s", path, status, body)
		}
	}
}

// The generic consent page does not approve an agent's code, which would
// leave its grant serving no cluster.
func TestSiteAgentCodeRefusedByGenericConsent(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	_, userCode := f.startEnrollment(t, testReport("login.anvil.example.org", "anvil"))
	status, body := f.asUser(t, "alice", http.MethodGet, "/oauth2/device/verify?user_code="+url.QueryEscape(userCode), nil)
	if !strings.Contains(string(body), "signs in a site agent") {
		t.Fatalf("consent page for an agent's code: %d %.300s", status, body)
	}
}

// With the web UI compiled in, the verification link an agent prints
// lands on the UI's approval for its code; any other client's code is
// left to the generic page, and without the UI nothing redirects.
func TestSiteAgentApproveRedirect(t *testing.T) {
	agent := fosite.NewRequest()
	agent.Client = &fosite.DefaultClient{ID: siteagent.ClientID}
	other := fosite.NewRequest()
	other.Client = &fosite.DefaultClient{ID: "some-app"}
	if got := siteAgentApproveRedirect(agent, "BCDF-GHJK", true); got != "/annexes/approve?user_code=BCDF-GHJK" {
		t.Errorf("agent code, UI embedded: %q", got)
	}
	if got := siteAgentApproveRedirect(agent, "BCDF-GHJK", false); got != "" {
		t.Errorf("agent code, no UI: %q", got)
	}
	if got := siteAgentApproveRedirect(other, "BCDF-GHJK", true); got != "" {
		t.Errorf("another client's code: %q", got)
	}
	if got := siteAgentApproveRedirect(nil, "BCDF-GHJK", true); got != "" {
		t.Errorf("no request: %q", got)
	}
}

// The session tells the web UI whether to offer the Annexes page and
// the agent's install line: the line only to someone who may enroll an
// agent, and always with the URL agents reach this server at.
func TestSiteAgentSessionAdvertisement(t *testing.T) {
	me := func(t *testing.T, f *siteAgentFixture) AuthMeResponse {
		t.Helper()
		status, body := f.asUser(t, "alice", http.MethodGet, "/api/v1/auth/me", nil)
		if status != http.StatusOK {
			t.Fatalf("auth/me: %d %s", status, body)
		}
		var resp AuthMeResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("auth/me: %v", err)
		}
		return resp
	}
	t.Run("everyone may enroll", func(t *testing.T) {
		resp := me(t, newSiteAgentFixture(t, nil))
		if resp.SiteAgentInstallURL != "http://localhost:8080"+siteagent.PathInstallScript {
			t.Errorf("install URL: %q", resp.SiteAgentInstallURL)
		}
		if resp.Annexes {
			t.Error("annexes advertised with HTTP_API_ANNEX off")
		}
	})
	t.Run("not in the groups", func(t *testing.T) {
		resp := me(t, newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.Groups = "admins" }))
		if resp.SiteAgentInstallURL != "" {
			t.Errorf("install URL for someone who may not enroll: %q", resp.SiteAgentInstallURL)
		}
	})
	t.Run("in the groups", func(t *testing.T) {
		resp := me(t, newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.Groups = "admins, users" }))
		if resp.SiteAgentInstallURL == "" {
			t.Error("no install URL for a member of the groups")
		}
	})
	t.Run("site agents off, annexes on", func(t *testing.T) {
		resp := me(t, newSiteAgentFixtureWith(t, func(c *SiteAgentConfig) { c.Enabled = false },
			func(c *Config) { c.Annex = true }, nil))
		if resp.SiteAgentInstallURL != "" {
			t.Errorf("install URL with site agents off: %q", resp.SiteAgentInstallURL)
		}
		if !resp.Annexes {
			t.Error("annexes not advertised with HTTP_API_ANNEX on")
		}
	})
}

func TestSiteAgentVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		have, min string
		want      bool
	}{
		{"1.2.3", "", true}, {"dev", "", true}, {"dev", "1.0.0", false},
		{"1.2.3", "1.2.3", true}, {"1.2.10", "1.2.9", true}, {"1.2", "1.2.1", false},
		{"v2.0.0-rc1", "1.9", true}, {"1.0.0+abc", "1.0.0", true}, {"0.9.9", "1.0.0", false},
	} {
		if got := siteagent.VersionAtLeast(c.have, c.min); got != c.want {
			t.Errorf("VersionAtLeast(%q, %q) = %v, want %v", c.have, c.min, got, c.want)
		}
	}
}

// A grant is honoured only for a cluster of its own subject. Nothing in
// the server binds one otherwise; this is the check that would catch a
// row that says otherwise.
func TestSiteAgentGrantOwnerMustMatch(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	access, _ := f.enroll(t, "login.anvil.example.org")
	if _, err := f.server.db.ExecContext(t.Context(), `UPDATE site_clusters SET owner = 'bob' WHERE name = 'anvil'`); err != nil {
		t.Fatal(err)
	}
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "h.example.org")); status != http.StatusForbidden {
		t.Fatalf("alice's agent on a cluster filed as bob's: %d %s", status, body)
	}
}

// The install script, run: it picks this machine's build from the
// manifest, checks it, installs it and runs it to enroll against this
// server. The "build" is a script that records how it was run.
func TestSiteAgentInstallScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, tool := range []string{"curl", "awk", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	builds := t.TempDir()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/ran-with\"\n"
	//nolint:gosec // G306: the build has to be executable
	if err := os.WriteFile(filepath.Join(builds, "htcondor-site-agent-"+platform), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	// Not a build: wrong prefix, and a name that is no platform.
	_ = os.WriteFile(filepath.Join(builds, "README"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(builds, "htcondor-site-agent-../../x"), []byte("x"), 0o600)

	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.Dir = builds })
	f.server.oauth2Provider.UpdateIssuer(f.ts.URL)

	status, body := f.asUser(t, "alice", http.MethodGet, siteagent.PathManifest+"?format=text", nil)
	sum := sha256.Sum256([]byte(fake))
	wantLine := platform + " " + hex.EncodeToString(sum[:]) + " " + strconv.Itoa(len(fake)) + " htcondor-site-agent\n"
	if status != http.StatusOK || string(body) != wantLine {
		t.Fatalf("text manifest: %d %q, want %q", status, body, wantLine)
	}

	status, script := f.asUser(t, "alice", http.MethodGet, siteagent.PathInstallScript, nil)
	if status != http.StatusOK || !strings.Contains(string(script), "server='"+f.ts.URL+"'") {
		t.Fatalf("install script: %d %.200s", status, script)
	}
	if sc, err := exec.LookPath("shellcheck"); err == nil {
		path := filepath.Join(t.TempDir(), "install.sh")
		_ = os.WriteFile(path, script, 0o600)
		//nolint:gosec // G204: shellcheck, found on PATH, on a file this test wrote
		if out, err := exec.CommandContext(t.Context(), sc, "-s", "sh", path).CombinedOutput(); err != nil {
			t.Errorf("shellcheck: %v\n%s", err, out)
		}
	}

	home := t.TempDir()
	cmd := exec.CommandContext(t.Context(), sh) //nolint:gosec // G204: the system's sh, found on PATH
	cmd.Stdin = bytes.NewReader(script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	ran, err := os.ReadFile(filepath.Join(home, "ran-with")) //nolint:gosec // G304: a file in this test's own directory
	if err != nil {
		t.Fatalf("the build was not run: %v", err)
	}
	if string(ran) != "enroll\n--server\n"+f.ts.URL+"\n" {
		t.Fatalf("the build ran with %q", ran)
	}
	if info, err := os.Stat(filepath.Join(home, ".local", "bin", "htcondor-site-agent")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed build: %v %v", info, err)
	}
	if left, _ := filepath.Glob(filepath.Join(home, ".local", "bin", ".htcondor-install.*")); len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}

	// sh -s -- passes the rest to enroll.
	cmd = exec.CommandContext(t.Context(), sh, "-s", "--", "--batch-system", "local") //nolint:gosec // G204: the system's sh, found on PATH
	cmd.Stdin = bytes.NewReader(script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install with options: %v\n%s", err, out)
	}
	ran, _ = os.ReadFile(filepath.Join(home, "ran-with")) //nolint:gosec // G304: a file in this test's own directory
	if string(ran) != "enroll\n--server\n"+f.ts.URL+"\n--batch-system\nlocal\n" {
		t.Fatalf("the build ran with %q", ran)
	}

	// A build that does not match the manifest is not installed.
	f.server.distDigests.mu.Lock()
	for k, d := range f.server.distDigests.digests {
		d.sum = strings.Repeat("0", 64) // the manifest now disagrees with the bytes served
		f.server.distDigests.digests[k] = d
	}
	f.server.distDigests.mu.Unlock()
	cmd = exec.CommandContext(t.Context(), sh) //nolint:gosec // G204: the system's sh, found on PATH
	cmd.Stdin = bytes.NewReader(script)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "does not match the manifest") {
		t.Fatalf("a mismatched build: %v\n%s", err, out)
	}
}

// TestSiteAgentsRefuseAccountsOfAnotherDomain: an account of another
// domain named like a local user shares that user's Owner, under which
// clusters are filed; it is refused rather than shown, or allowed to
// approve into, alice's.
func TestSiteAgentsRefuseAccountsOfAnotherDomain(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	f.enroll(t, "login1.example")
	sid := placementdSession(t, f.server, "alice@remote.example")
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, siteagent.PathClusters},
		{http.MethodGet, siteagent.PathClusters + "/anvil"},
		{http.MethodDelete, siteagent.PathClusters + "/anvil"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), c.method, f.ts.URL+c.path, nil)
		req.Header.Set("Origin", f.ts.URL)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
		status, body := f.do(t, req)
		if status != http.StatusForbidden || !strings.Contains(string(body), "not in this access point's domain (d)") {
			t.Errorf("%s %s as alice@remote.example: %d %s", c.method, c.path, status, body)
		}
	}
	if status, body := f.asUser(t, "alice", http.MethodGet, siteagent.PathClusters+"/anvil", nil); status != http.StatusOK {
		t.Fatalf("alice's own cluster after the refusals: %d %s", status, body)
	}
}
