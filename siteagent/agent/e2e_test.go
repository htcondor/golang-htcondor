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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

type postedResult struct {
	id     string
	result siteagent.TaskResult
}

// fakeServer implements the agent's side of the protocol minimally:
// metadata, the device grant approved after a few polls, rotating
// refresh tokens, a session lease, probe upload, one probe task, and
// results.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu           sync.Mutex
	approveAfter int
	polls        int
	report       *siteagent.EnrollmentReport
	scope        string
	n            int
	refresh      string
	access       map[string]bool
	accessTTL    int
	refreshes    int
	leaseHolder  string
	probes       []siteagent.ProbeReport
	taskGiven    bool
	claims       int
	results      chan postedResult
	// Self-update: the minimum version sessions carry, the manifest
	// and build served, and every session request.
	minVersion string
	manifest   siteagent.Manifest
	build      []byte
	sessions   []siteagent.SessionRequest
	// jobTasks are given out by the first job claim; jobReports are the
	// job status reports.
	jobTasks   []siteagent.Task
	jobReports []siteagent.AgentJobUpdate
	// onDevicePoll, when set, runs at each device-code poll before it
	// is answered, without the lock: the person approving, slowly.
	onDevicePoll func()
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{t: t, approveAfter: 3, access: map[string]bool{}, accessTTL: 3600, results: make(chan postedResult, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, siteagent.Metadata{Issuer: f.srv.URL, TokenEndpoint: f.srv.URL + "/oauth2/token", DeviceAuthorizationEndpoint: f.srv.URL + "/oauth2/device/authorize"})
	})
	mux.HandleFunc("POST /oauth2/device/authorize", f.deviceAuthorize)
	mux.HandleFunc("POST /oauth2/token", f.token)
	mux.HandleFunc("POST "+siteagent.PathAgentSession, f.authed(f.session))
	mux.HandleFunc("POST "+siteagent.PathAgentProbe, f.authed(f.probe))
	mux.HandleFunc("POST "+siteagent.PathAgentClaim, f.authed(f.claim))
	mux.HandleFunc("POST "+siteagent.PathAgentTasks+"/{id}/result", f.authed(f.result))
	mux.HandleFunc("GET "+siteagent.PathAgentJobs, f.authed(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, siteagent.AgentJobList{})
	}))
	mux.HandleFunc("POST "+siteagent.PathAgentJobsStatus, f.authed(func(w http.ResponseWriter, r *http.Request) {
		var rep siteagent.JobStatusReport
		_ = decodeBody(r, &rep)
		f.mu.Lock()
		f.jobReports = append(f.jobReports, rep.Jobs...)
		f.mu.Unlock()
		writeJSON(w, 200, siteagent.JobStatusReportResponse{Accepted: len(rep.Jobs)})
	}))
	mux.HandleFunc("GET "+siteagent.PathManifest, func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, f.manifest)
	})
	mux.HandleFunc("GET "+siteagent.PathDownload, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, b := range f.manifest.Builds {
			if b.Platform == r.URL.Query().Get("platform") {
				_, _ = w.Write(f.build)
				return
			}
		}
		apiErr(w, 404, "not_found", "no build")
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, siteagent.Error{Error: code, Message: msg, Code: status})
}

func (f *fakeServer) deviceAuthorize(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.PostForm.Get("client_id") != siteagent.ClientID {
		apiErr(w, 400, "invalid_client", "unknown client")
		return
	}
	rep, err := siteagent.ParseEnrollmentReport(r.PostForm.Get(siteagent.ReportFormField))
	if err != nil {
		apiErr(w, 400, "invalid_request", err.Error())
		return
	}
	f.mu.Lock()
	f.report = &rep
	f.scope = r.PostForm.Get("scope")
	f.mu.Unlock()
	writeJSON(w, 200, siteagent.DeviceAuthorization{
		DeviceCode: "device-code", UserCode: "WXYZ-1234",
		VerificationURI: f.srv.URL + "/device", VerificationURIComplete: f.srv.URL + "/device?user_code=WXYZ-1234",
		ExpiresIn: 600, Interval: 5,
	})
}

func (f *fakeServer) issueLocked(w http.ResponseWriter) {
	f.n++
	f.refresh = fmt.Sprintf("rt-%d", f.n)
	at := fmt.Sprintf("at-%d", f.n)
	f.access[at] = true
	writeJSON(w, 200, map[string]any{"access_token": at, "refresh_token": f.refresh, "token_type": "Bearer", "expires_in": f.accessTTL, "scope": "site-agent offline_access"})
}

func (f *fakeServer) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.PostForm.Get("grant_type") == "urn:ietf:params:oauth:grant-type:device_code" {
		f.mu.Lock()
		hook := f.onDevicePoll
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.PostForm.Get("client_id") != siteagent.ClientID {
		apiErr(w, 400, "invalid_request", "client_id is required")
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		if r.PostForm.Get("device_code") != "device-code" {
			apiErr(w, 400, "invalid_grant", "unknown device code")
			return
		}
		f.polls++
		if f.polls < f.approveAfter {
			apiErr(w, 400, "authorization_pending", "Authorization pending")
			return
		}
		f.issueLocked(w)
	case "refresh_token":
		if r.PostForm.Get("refresh_token") != f.refresh {
			apiErr(w, 400, "invalid_grant", "the refresh token is not valid")
			return
		}
		f.refreshes++
		f.issueLocked(w)
	default:
		apiErr(w, 400, "unsupported_grant_type", "no")
	}
}

func (f *fakeServer) authed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		ok := f.access[tok]
		f.mu.Unlock()
		if !ok {
			apiErr(w, 401, "invalid_token", "the access token is not valid")
			return
		}
		h(w, r)
	}
}

func decodeBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, siteagent.MaxProbeReportBytes+1)).Decode(v)
}

var leaseSince = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

func (f *fakeServer) session(w http.ResponseWriter, r *http.Request) {
	var req siteagent.SessionRequest
	if err := decodeBody(r, &req); err != nil {
		apiErr(w, 400, "bad_request", err.Error())
		return
	}
	if err := req.Platform.Validate(); err != nil {
		f.t.Errorf("the agent sent a platform the server refuses: %v", err)
		apiErr(w, 400, "bad_request", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leaseHolder != "" && f.leaseHolder != req.SessionID {
		writeJSON(w, http.StatusConflict, siteagent.SessionConflict{
			Message: "cluster anvil is served by another agent", Host: "login01.anvil.rcac.purdue.edu",
			Since: leaseSince, Expires: leaseSince.Add(time.Minute),
		})
		return
	}
	f.leaseHolder = req.SessionID
	f.sessions = append(f.sessions, req)
	writeJSON(w, 200, siteagent.SessionResponse{Owner: "alice", Cluster: "anvil", LeaseSeconds: 3, RenewSeconds: 1,
		Settings: siteagent.Settings{ClaimWaitSeconds: 1, MinAgentVersion: f.minVersion}})
}

func (f *fakeServer) probe(w http.ResponseWriter, r *http.Request) {
	var rep siteagent.ProbeReport
	if err := decodeBody(r, &rep); err != nil {
		apiErr(w, 400, "bad_request", err.Error())
		return
	}
	f.mu.Lock()
	f.probes = append(f.probes, rep)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeServer) claim(w http.ResponseWriter, r *http.Request) {
	var req siteagent.ClaimRequest
	if err := decodeBody(r, &req); err != nil {
		apiErr(w, 400, "bad_request", err.Error())
		return
	}
	f.mu.Lock()
	f.claims++
	if req.SessionID != f.leaseHolder {
		f.mu.Unlock()
		apiErr(w, 409, "conflict", "not your lease")
		return
	}
	if len(req.Kinds) != 1 || req.Kinds[0] != siteagent.TaskProbe {
		// The job loop's claim: the job tasks, once.
		tasks := f.jobTasks
		f.jobTasks = nil
		f.mu.Unlock()
		if !slices.Equal(req.Kinds, siteagent.JobTaskKinds) {
			f.t.Errorf("claimed kinds %v, want probe or the job kinds", req.Kinds)
		}
		if len(tasks) > 0 {
			writeJSON(w, 200, siteagent.ClaimResponse{Tasks: tasks})
			return
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-r.Context().Done():
		}
		writeJSON(w, 200, siteagent.ClaimResponse{})
		return
	}
	give := !f.taskGiven
	f.taskGiven = true
	f.mu.Unlock()
	if give {
		payload, _ := json.Marshal(siteagent.ProbeTask{})
		writeJSON(w, 200, siteagent.ClaimResponse{Tasks: []siteagent.Task{{ID: "task-1", Kind: siteagent.TaskProbe, Payload: payload, Attempt: 1, LeaseExpires: time.Now().Add(time.Minute)}}})
		return
	}
	// The long-poll, shortened.
	select {
	case <-time.After(100 * time.Millisecond):
	case <-r.Context().Done():
	}
	writeJSON(w, 200, siteagent.ClaimResponse{})
}

func (f *fakeServer) result(w http.ResponseWriter, r *http.Request) {
	var res siteagent.TaskResult
	if err := decodeBody(r, &res); err != nil {
		apiErr(w, 400, "bad_request", err.Error())
		return
	}
	f.results <- postedResult{id: r.PathValue("id"), result: res}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeServer) get(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// syncBuffer is a bytes.Buffer safe for the logger's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestEnrollThenRun drives the agent against the fake server: enroll,
// then run until the server's probe task has its result. Along the
// way: the report reaches the approval page, the code is shown, the
// refresh token is kept and rotated, the session is handed from enroll
// to run, the probe limit holds, and a second agent is told the
// cluster is served while the first keeps working.
func TestEnrollThenRun(t *testing.T) { //nolint:gocyclo // one scenario, checked step by step
	fs := newFakeServer(t)
	server, err := NormalizeServer(fs.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var out, logs syncBuffer
	cfg := Config{
		Server:       server,
		Store:        testStore(t),
		HTTPClient:   fs.srv.Client(),
		Prober:       testProber(slurmHost(), map[string]string{"HOME": "/home/x-alice"}),
		StateDir:     t.TempDir(),
		Logger:       slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Out:          &out,
		pollInterval: 10 * time.Millisecond,
		backoffMax:   50 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("enroll: %v\nlog:\n%s", err, logs.String())
	}
	if res.Cluster != "anvil" || res.Owner != "alice" {
		t.Fatalf("enroll result = %+v", res)
	}
	fs.get(func() {
		if fs.report == nil || fs.report.SuggestedCluster != "anvil" || fs.report.Platform.BatchSystem != "slurm" || fs.report.Platform.User != "x-alice" {
			t.Fatalf("the approval page got report %+v", fs.report)
		}
		if fs.scope != "site-agent offline_access" {
			t.Fatalf("asked for scope %q", fs.scope)
		}
		if fs.polls != fs.approveAfter {
			t.Fatalf("polled %d times, want %d", fs.polls, fs.approveAfter)
		}
		if len(fs.probes) != 1 || fs.probes[0].Probes["batch.slurm"].Data == nil {
			t.Fatalf("probe reports at enrollment: %d", len(fs.probes))
		}
	})
	shown := out.String()
	for _, want := range []string{"WXYZ-1234", fs.srv.URL + "/device?user_code=WXYZ-1234", `"anvil"`} {
		if !strings.Contains(shown, want) {
			t.Fatalf("enroll did not show %q:\n%s", want, shown)
		}
	}
	e, err := cfg.Store.Load(server)
	if err != nil || e == nil || e.RefreshToken != "rt-1" || e.Cluster != "anvil" || e.Owner != "alice" {
		t.Fatalf("stored entry = %+v, %v", e, err)
	}

	// Make access tokens expire within the refresh leeway, so every
	// call refreshes: the run below rotates the refresh token many
	// times, and the second agent rotates it under the first.
	fs.get(func() { fs.accessTTL = 61 })

	runCfg := cfg
	runCfg.Limiter = NewLimiter() // a new process; the limit comes back from the state directory
	runErr := make(chan error, 1)
	go func() { runErr <- Run(ctx, runCfg, res.SessionID) }()

	var got postedResult
	select {
	case got = <-fs.results:
	case err := <-runErr:
		t.Fatalf("run ended early: %v\nlog:\n%s", err, logs.String())
	case <-ctx.Done():
		t.Fatalf("no task result\nlog:\n%s", logs.String())
	}
	if got.id != "task-1" || !got.result.OK || got.result.SessionID != res.SessionID {
		t.Fatalf("result = %+v (session %q, enroll's %q)", got, got.result.SessionID, res.SessionID)
	}
	var data ProbeTaskData
	if err := json.Unmarshal(got.result.Data, &data); err != nil {
		t.Fatal(err)
	}
	// The probes ran at enrollment a moment ago, so the task got that
	// report back rather than another run.
	if data.Fresh || !strings.Contains(data.Note, "10m0s") {
		t.Fatalf("probe task data = %+v, want the last report, not a fresh run", data)
	}
	fs.get(func() {
		if len(fs.probes) != 2 || !fs.probes[1].GeneratedAt.Equal(fs.probes[0].GeneratedAt) {
			t.Fatalf("probe reports: %d", len(fs.probes))
		}
	})

	// A second agent, as on another login node sharing the home
	// directory, is told the cluster is served.
	second := cfg
	second.Limiter = NewLimiter()
	err = Run(ctx, second, "")
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Conflict == nil || ce.Conflict.Host != "login01.anvil.rcac.purdue.edu" {
		t.Fatalf("second agent: %v", err)
	}
	if !strings.Contains(ce.Error(), "login01.anvil.rcac.purdue.edu") {
		t.Fatalf("conflict message does not name the host: %s", ce.Error())
	}

	// The second agent spent the first one's refresh token; the first
	// must keep working by picking up the stored one.
	var before int
	fs.get(func() { before = fs.refreshes })
	deadline := time.Now().Add(5 * time.Second)
	for {
		var now, claims int
		fs.get(func() { now, claims = fs.refreshes, fs.claims })
		if now >= before+3 && claims > 2 {
			break
		}
		select {
		case err := <-runErr:
			t.Fatalf("the first agent stopped after the second refreshed: %v\nlog:\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the first agent made no progress (refreshes %d -> %d)\nlog:\n%s", before, now, logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("run after cancel: %v", err)
	}
	e, _ = cfg.Store.Load(server)
	fs.get(func() {
		if e.RefreshToken != fs.refresh {
			t.Fatalf("stored refresh token %q, server's current %q", e.RefreshToken, fs.refresh)
		}
	})
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "rt-") || strings.Contains(l, "at-") {
			t.Fatalf("a token appears in the log: %s", l)
		}
	}
}

// TestRunReauth: when the server refuses the stored refresh token, run
// stops and says to enroll again.
func TestRunReauth(t *testing.T) {
	fs := newFakeServer(t)
	server, _ := NormalizeServer(fs.srv.URL)
	cfg := Config{Server: server, Store: testStore(t), HTTPClient: fs.srv.Client(), Prober: testProber(slurmHost(), nil)}
	if err := cfg.Store.Save(server, CredEntry{RefreshToken: "revoked"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, cfg, "")
	if !errors.Is(err, siteagent.ErrReauthRequired) {
		t.Fatalf("err = %v, want ErrReauthRequired", err)
	}
	if err := Run(ctx, Config{Server: "https://other.example.edu", Store: cfg.Store, Prober: cfg.Prober}, ""); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("err = %v, want ErrNotEnrolled", err)
	}
}

// TestProbeRequested: a session whose settings ask for a probe gets a
// fresh report once the limit allows.
func TestProbeRequested(t *testing.T) {
	fs := newFakeServer(t)
	server, _ := NormalizeServer(fs.srv.URL)
	cfg := Config{Server: server, Store: testStore(t), HTTPClient: fs.srv.Client(), Prober: testProber(slurmHost(), nil), backoffMax: 50 * time.Millisecond}
	fs.get(func() {
		fs.refresh = "rt-0"
		fs.taskGiven = true
	})
	if err := cfg.Store.Save(server, CredEntry{RefreshToken: "rt-0"}); err != nil {
		t.Fatal(err)
	}
	r := &runner{cfg: cfg, probeWanted: make(chan struct{}, 1)}
	r.cfg.defaults()
	r.log = r.cfg.Logger
	r.cl = r.cfg.client()
	r.cl.Tokens = r.cfg.tokenSource(r.cl, nil, siteagent.Token{RefreshToken: "rt-0"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go r.probeWorker(ctx)
	r.applySettings(siteagent.Settings{ProbeRequested: true})
	r.applySettings(siteagent.Settings{ProbeRequested: true}) // coalesced
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		fs.get(func() { n = len(fs.probes) })
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no probe report after ProbeRequested")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	fs.get(func() {
		if len(fs.probes) != 1 {
			t.Fatalf("%d reports for two requests in a row; the limit allows one", len(fs.probes))
		}
	})
}

// TestRunReopensALapsedSession: a renewal that comes late lets the
// lease lapse, and the next claim is refused with a 409 that names no
// other agent. The agent reopens its session and keeps serving rather
// than stopping as if another agent held the cluster.
func TestRunReopensALapsedSession(t *testing.T) {
	fs := newFakeServer(t)
	server, _ := NormalizeServer(fs.srv.URL)
	var logs syncBuffer
	cfg := Config{
		Server:     server,
		Store:      testStore(t),
		HTTPClient: fs.srv.Client(),
		Prober:     testProber(slurmHost(), map[string]string{"HOME": "/home/x-alice"}),
		StateDir:   t.TempDir(),
		JobsDir:    t.TempDir(),
		CacheDir:   t.TempDir(),
		Logger:     slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		backoffMax: 50 * time.Millisecond,
	}
	fs.get(func() {
		fs.refresh = "rt-0"
		fs.taskGiven = true
	})
	if err := cfg.Store.Save(server, CredEntry{RefreshToken: "rt-0"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- Run(ctx, cfg, "") }()

	waitSessions := func(n int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var got int
			fs.get(func() { got = len(fs.sessions) })
			if got >= n {
				return
			}
			select {
			case err := <-runErr:
				t.Fatalf("the agent stopped: %v\nlog:\n%s", err, logs.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d session requests, want %d\nlog:\n%s", got, n, logs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitSessions(1)
	// The lease lapses and nobody else takes the cluster: claims are
	// refused until the agent opens the session again.
	var before int
	fs.get(func() {
		fs.leaseHolder = ""
		before = fs.claims
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		var holder string
		var claims int
		fs.get(func() { holder, claims = fs.leaseHolder, fs.claims })
		if holder != "" && claims > before+2 {
			break
		}
		select {
		case err := <-runErr:
			t.Fatalf("the agent stopped after its lease lapsed: %v\nlog:\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent did not reopen its session (holder %q, claims %d -> %d)\nlog:\n%s", holder, before, claims, logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("run: %v", err)
	}
}
