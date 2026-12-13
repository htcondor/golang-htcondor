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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

var transferType = url.Values{"requested_token_type": {siteagent.SiteJobTransferTokenType}}

// transferToken asks for generation 1 of key's transfer token and
// returns it, failing the test unless it is issued.
func (a *manualAgent) transferToken(t *testing.T, key string) string {
	t.Helper()
	status, body := a.exchange(t, key, 1, transferType)
	if status != http.StatusOK {
		t.Fatalf("transfer token for %s.1: %d %v", key, status, body)
	}
	tok, _ := body["access_token"].(string)
	if !strings.HasPrefix(tok, siteagent.TransferTokenPrefix) || body["issued_token_type"] != siteagent.SiteJobTransferTokenType ||
		body["expires_in"] != float64(3600) || body["refresh_token"] != nil {
		t.Fatalf("transfer token answer: %v", body)
	}
	return tok
}

// podRequest sends a request with a transfer token, as a job's pod
// does, and returns the status and body.
func (f *siteAgentFixture) podRequest(t *testing.T, token, method, path string, body []byte) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, f.ts.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	return f.do(t, req)
}

func podClient(f *siteAgentFixture, token string) *siteagent.TransferClient {
	return &siteagent.TransferClient{BaseURL: f.ts.URL, HTTPClient: f.ts.Client(),
		Token: func() (string, error) { return token, nil }}
}

// A transfer token is issued, by token exchange, to the agent holding
// the cluster's lease, for the current generation of a job of its
// cluster that is being submitted, queued, running or finished; never
// otherwise.
func TestSiteJobTransferTokenIssued(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	b := f.enrollAs(t, "bob", "bobs", sessionB)
	alice := f.user(t, "alice")
	ctx := t.Context()
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", simpleJob([]byte("x")), 0); err != nil {
		t.Fatal(err)
	}
	refused := func(who *manualAgent, key string, gen int, extra url.Values, status int, why string) {
		t.Helper()
		v := url.Values{}
		for k, vs := range transferType {
			v[k] = vs
		}
		for k, vs := range extra {
			v[k] = vs
		}
		got, body := who.exchange(t, key, gen, v)
		if got != status || !strings.Contains(answerText(body)+" "+mustJSON(t, body), why) {
			t.Fatalf("%s.%d: %d %v, want %d %q", key, gen, got, body, status, why)
		}
	}
	// Not yet taken by the agent.
	refused(a, "job-key-001", 1, nil, http.StatusBadRequest, "is created")
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	a.transferToken(t, "job-key-001")
	refused(a, "job-key-002", 1, nil, http.StatusBadRequest, "no such job")
	refused(b, "job-key-001", 1, nil, http.StatusBadRequest, "no such job")
	refused(a, "job-key-001", 2, nil, http.StatusBadRequest, "not the job's current one")
	refused(a, "job-key-001", 1, url.Values{"session_id": {sessionB}}, http.StatusConflict, siteagent.ErrorSessionNotHeld)
	refused(a, "job-key-001", 1, url.Values{"requested_token_type": {"urn:example:other"}}, http.StatusBadRequest,
		"transfer token")

	// Issued for queued and running jobs too, a few at a time.
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: "htcondor-job-1", Generation: 1})
	a.transferToken(t, "job-key-001")
	if status, body := a.exchange(t, "job-key-001", 1, transferType); status != http.StatusOK && status != http.StatusTooManyRequests {
		t.Fatalf("third: %d %v", status, body)
	}
	if status, _ := a.exchange(t, "job-key-001", 1, transferType); status != http.StatusTooManyRequests {
		t.Fatalf("fourth in a row: %d, want 429", status)
	}

	// Not once the job has ended for good.
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(0)}})
	waitForSiteJob(t, f, "job-key-001", func(j *siteJobRow) bool { return j.State == siteagent.JobCompleted })
	refused(a, "job-key-001", 1, nil, http.StatusBadRequest, "is completed")
}

// podJob is alice's job-key-001 on anvil, submitted by her agent a as a
// pod: its submit claimed, a transfer token issued, and the submit
// answered. It returns the agent and the token.
func podJob(t *testing.T, f *siteAgentFixture, desc siteagent.JobDescription) (*manualAgent, string) {
	t.Helper()
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	if _, err := f.user(t, "alice").CreateJob(t.Context(), "anvil", "job-key-001", desc, 0); err != nil {
		t.Fatal(err)
	}
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	tok := a.transferToken(t, "job-key-001")
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: "htcondor-job-1", Generation: 1})
	return a, tok
}

// A job's pod receives its inputs with its transfer token, while the job
// is queued or running, as the agent does while it submits.
func TestSitePodReceivesInputs(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = 5 * time.Second })
	content := []byte("#!/bin/sh\necho hello\n")
	_, tok := podJob(t, f, simpleJob(content))
	alice := f.user(t, "alice")
	ctx := t.Context()
	pod := podClient(f, tok)
	type got struct {
		body []byte
		err  error
	}
	ch := make(chan got, 1)
	go func() {
		body, _, err := pod.FetchInput(ctx, "job-key-001", 0)
		if err != nil {
			ch <- got{err: err}
			return
		}
		b, err := io.ReadAll(body)
		_ = body.Close()
		ch <- got{b, err}
	}()
	list, err := alice.Wanted(ctx, 10*time.Second)
	if err != nil || len(list) != 1 || list[0].N != 0 {
		t.Fatalf("wanted: %+v %v", list, err)
	}
	if err := alice.SendInput(ctx, list[0], bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if g := <-ch; g.err != nil || !bytes.Equal(g.body, content) {
		t.Fatalf("pod received %q %v", g.body, g.err)
	}
}

// A transfer token reaches its own job's file endpoints and nothing
// else: not another job's, not the agent's other endpoints, not any
// user endpoint; and not once it expired, its job was submitted again,
// or its job ended for good.
func TestSiteJobTransferTokenWorksNowhereElse(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = time.Second })
	a, tok := podJob(t, f, simpleJob([]byte("x")))
	alice := f.user(t, "alice")
	ctx := t.Context()
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-002", simpleJob([]byte("y")), 0); err != nil {
		t.Fatal(err)
	}
	a.claimOne(t, siteagent.TaskJobSubmit)
	other := a.transferToken(t, "job-key-002")

	// Its own job: the wanted long-poll answers.
	if status, body := f.podRequest(t, tok, http.MethodGet, siteagent.PathAgentJobs+"/job-key-001/outputs/wanted?wait=0", nil); status != http.StatusOK {
		t.Fatalf("own job: %d %s", status, body)
	}
	// Another job's files.
	for _, p := range []struct{ method, path string }{
		{http.MethodGet, "/job-key-002/inputs/0"},
		{http.MethodGet, "/job-key-002/outputs/wanted?wait=0"},
		{http.MethodPost, "/job-key-002/outputs"},
		{http.MethodPut, "/job-key-002/outputs/0?transfer=x"},
	} {
		if status, body := f.podRequest(t, tok, p.method, siteagent.PathAgentJobs+p.path, []byte("{}")); status != http.StatusForbidden ||
			!strings.Contains(string(body), "another job") {
			t.Errorf("%s %s with job-key-001's token: %d %s", p.method, p.path, status, body)
		}
	}
	if status, _ := f.podRequest(t, other, http.MethodGet, siteagent.PathAgentJobs+"/job-key-001/inputs/0", nil); status != http.StatusForbidden {
		t.Errorf("job-key-001's input with job-key-002's token: %d", status)
	}
	// The agent's own endpoints.
	for _, p := range []string{siteagent.PathAgentJobs, siteagent.PathAgentJobsStatus, siteagent.PathAgentSession,
		siteagent.PathAgentClaim, siteagent.PathAgentProbe} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			if status, body := f.podRequest(t, tok, m, p, []byte("{}")); status/100 == 2 {
				t.Errorf("%s %s with a transfer token: %d %s", m, p, status, body)
			}
		}
	}
	// Every documented endpoint outside the agent's.
	checked := 0
	for _, p := range openAPIPaths(t) {
		path := concrete(p)
		if strings.HasPrefix(path, "/api/v1/agent/") {
			continue
		}
		anon, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.ts.URL+path, nil)
		anonStatus, _ := f.do(t, anon)
		status, body := f.podRequest(t, tok, http.MethodGet, path, nil)
		if status/100 == 2 && anonStatus/100 != 2 {
			t.Errorf("GET %s answered a transfer token %d where an anonymous request gets %d: %.200s", path, status, anonStatus, body)
		}
		checked++
	}
	if checked < 60 {
		t.Fatalf("only %d routes checked", checked)
	}
	// Nor is it an agent's token, for the exchange.
	if status, _ := f.form(t, "/oauth2/token", url.Values{
		"grant_type": {siteagent.GrantTypeTokenExchange}, "client_id": {siteagent.ClientID},
		"subject_token": {siteagent.CredentialSubject("job-key-001", 1)}, "subject_token_type": {siteagent.SiteJobTokenType},
		"actor_token": {tok}, "actor_token_type": {siteagent.TokenTypeAccessToken}, "session_id": {sessionA},
		"requested_token_type": {siteagent.SiteJobTransferTokenType},
	}); status == http.StatusOK {
		t.Fatal("a transfer token was taken as the agent's")
	}
	// A token not issued, with the right prefix.
	if status, _ := f.podRequest(t, siteagent.TransferTokenPrefix+"bogus", http.MethodGet,
		siteagent.PathAgentJobs+"/job-key-001/outputs/wanted?wait=0", nil); status != http.StatusUnauthorized {
		t.Errorf("an unknown token: %d", status)
	}
	// Expired.
	if _, err := f.server.db.ExecContext(ctx, `UPDATE site_job_transfer_tokens SET expires_at = ? WHERE token_hash = ?`,
		dbTime(time.Now().Add(-time.Minute)), transferTokenHash(other)); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.podRequest(t, other, http.MethodGet, siteagent.PathAgentJobs+"/job-key-002/outputs/wanted?wait=0", nil); status != http.StatusUnauthorized {
		t.Errorf("an expired token: %d", status)
	}
	// Still expired once the job runs.
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-002", Generation: 1, State: siteagent.BatchRunning,
		Ad: siteagent.StatusAd{JobStatus: 2}})
	waitForSiteJob(t, f, "job-key-002", func(j *siteJobRow) bool { return j.State == siteagent.JobRunning })
	if status, _ := f.podRequest(t, other, http.MethodGet, siteagent.PathAgentJobs+"/job-key-002/inputs/0", nil); status != http.StatusUnauthorized {
		t.Errorf("an expired token on a running job: %d", status)
	}
	// An earlier generation's: the job held, released, submitted again.
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchStopped,
		Ad: siteagent.StatusAd{JobStatus: 5, HoldReason: "evicted"}})
	waitForSiteJob(t, f, "job-key-001", func(j *siteJobRow) bool { return j.State == siteagent.JobHeld })
	if status, body := f.podRequest(t, tok, http.MethodGet, siteagent.PathAgentJobs+"/job-key-001/outputs/wanted?wait=0", nil); status != http.StatusForbidden ||
		!strings.Contains(string(body), "held") {
		t.Errorf("a held job's token: %d %s", status, body)
	}
	if _, err := alice.Release(ctx, "anvil", "job-key-001", 0); err != nil {
		t.Fatal(err)
	}
	a.claimOne(t, siteagent.TaskJobSubmit)
	if status, body := f.podRequest(t, tok, http.MethodGet, siteagent.PathAgentJobs+"/job-key-001/outputs/wanted?wait=0", nil); status != http.StatusForbidden ||
		!strings.Contains(string(body), "earlier submission") {
		t.Errorf("generation 1's token on generation 2: %d %s", status, body)
	}
}

// A finished job's pod lists its outputs; the agent's report of the end
// waits for the list, and then the job finishes with it. Each output
// the owner asks for goes to the pod's long-poll, not to the agent.
func TestSitePodSendsOutputs(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = 10 * time.Second })
	a, tok := podJob(t, f, simpleJob([]byte("x")))
	alice := f.user(t, "alice")
	pod := podClient(f, tok)
	ctx := t.Context()
	end := siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(3)}, OutputsFromPod: true}
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchRunning,
		Ad: siteagent.StatusAd{JobStatus: 2}})

	// No list yet: the end waits.
	if rep := a.report(t, end); rep.Accepted != 0 || len(rep.Waiting) != 1 || rep.Waiting[0] != "job-key-001" {
		t.Fatalf("an end before the list: %+v", rep)
	}
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobRunning {
		t.Fatalf("while the end waits: %s", v.State)
	}
	outs := [][]byte{[]byte("stdout\n"), bytes.Repeat([]byte("r"), 100000)}
	list := siteagent.PodOutputs{Generation: 1, Outputs: []siteagent.OutputFile{
		{N: 0, Name: "out", Size: int64(len(outs[0])), SHA256: sha(outs[0])},
		{N: 1, Name: "result.txt", Size: int64(len(outs[1])), SHA256: sha(outs[1])},
	}}
	// Lists that do not fit are refused.
	bad := list
	bad.Generation = 2
	if err := pod.PostOutputs(ctx, "job-key-001", bad); statusOf(err) != http.StatusConflict {
		t.Fatalf("a list for another generation: %v", err)
	}
	bad = siteagent.PodOutputs{Generation: 1, Outputs: []siteagent.OutputFile{{N: 0, Name: "../etc/passwd", SHA256: sha(nil)}}}
	if err := pod.PostOutputs(ctx, "job-key-001", bad); statusOf(err) != http.StatusBadRequest {
		t.Fatalf("a list naming a path outside the job: %v", err)
	}
	if err := pod.PostOutputs(ctx, "job-key-001", list); err != nil {
		t.Fatal(err)
	}
	if rep := a.report(t, end); rep.Accepted != 1 || len(rep.Waiting) != 0 {
		t.Fatalf("the end after the list: %+v", rep)
	}
	v, _ := alice.Job(ctx, "anvil", "job-key-001")
	if v.State != siteagent.JobFinished || len(v.Outputs) != 2 || v.Outputs[1].Name != "result.txt" || *v.Ad.ExitCode != 3 {
		t.Fatalf("after the end: %+v", v)
	}

	for n, want := range outs {
		ch := make(chan []byte, 1)
		go func() {
			body, _, err := alice.FetchOutput(ctx, "anvil", "job-key-001", n)
			if err != nil {
				ch <- []byte("error: " + err.Error())
				return
			}
			b, _ := io.ReadAll(body)
			_ = body.Close()
			ch <- b
		}()
		wanted, err := pod.WantedOutputs(ctx, "job-key-001", 10*time.Second)
		if err != nil || len(wanted) != 1 || wanted[0].N != n || wanted[0].SHA256 != sha(want) {
			t.Fatalf("wanted: %+v %v", wanted, err)
		}
		if err := pod.SendOutput(ctx, "job-key-001", wanted[0], bytes.NewReader(want)); err != nil {
			t.Fatalf("send %d: %v", n, err)
		}
		if got := <-ch; !bytes.Equal(got, want) {
			t.Fatalf("output %d: %.100q", n, got)
		}
	}
	// The agent was never asked.
	if tasks := a.claim(t); len(tasks) != 0 {
		t.Fatalf("the agent was given %+v", tasks)
	}
	waitForSiteJob(t, f, "job-key-001", func(j *siteJobRow) bool { return j.State == siteagent.JobCompleted })
	// The job is done: its tokens are gone.
	if _, err := pod.WantedOutputs(ctx, "job-key-001", 0); statusOf(err) != http.StatusUnauthorized {
		t.Fatalf("after completion: %v", err)
	}
	if n := transferTokens(t, f); n != 0 {
		t.Fatalf("%d transfer tokens kept after completion", n)
	}
}

// Declared outputs the pod did not find hold the job, as the agent's own
// listing does.
func TestSitePodMissingOutputsHold(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a, tok := podJob(t, f, simpleJob([]byte("x")))
	if err := podClient(f, tok).PostOutputs(t.Context(), "job-key-001",
		siteagent.PodOutputs{Generation: 1, Outputs: []siteagent.OutputFile{}, Missing: []string{"result.txt"}}); err != nil {
		t.Fatal(err)
	}
	if rep := a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(0)}, OutputsFromPod: true}); rep.Accepted != 1 {
		t.Fatalf("report: %+v", rep)
	}
	v, _ := f.user(t, "alice").Job(t.Context(), "anvil", "job-key-001")
	if v.State != siteagent.JobHeld || v.Ad.HoldReasonCode != siteagent.HoldCodeTransferOutputError ||
		!strings.Contains(v.Ad.HoldReason, "result.txt") {
		t.Fatalf("missing outputs: %+v", v)
	}
}

// An output transfer belongs to its job: a pod sending with its own
// token, on its own job's path, cannot take another job's transfer.
func TestSitePodSendsOnlyItsOwnOutputs(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = 10 * time.Second })
	a, tok1 := podJob(t, f, simpleJob([]byte("x")))
	alice := f.user(t, "alice")
	ctx := t.Context()
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-002", simpleJob([]byte("y")), 0); err != nil {
		t.Fatal(err)
	}
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	tok2 := a.transferToken(t, "job-key-002")
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: "htcondor-job-2", Generation: 1})
	body := []byte("the same size\n")
	for _, c := range []struct{ key, tok string }{{"job-key-001", tok1}, {"job-key-002", tok2}} {
		list := siteagent.PodOutputs{Generation: 1, Outputs: []siteagent.OutputFile{
			{N: 0, Name: "out", Size: int64(len(body)), SHA256: sha(body)}}}
		if err := podClient(f, c.tok).PostOutputs(ctx, c.key, list); err != nil {
			t.Fatal(err)
		}
		if rep := a.report(t, siteagent.AgentJobUpdate{Key: c.key, Generation: 1, State: siteagent.BatchFinished,
			Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(0)}, OutputsFromPod: true}); rep.Accepted != 1 {
			t.Fatalf("%s: %+v", c.key, rep)
		}
	}
	got := make(chan error, 1)
	go func() {
		rd, _, err := alice.FetchOutput(ctx, "anvil", "job-key-002", 0)
		if err == nil {
			_, err = io.ReadAll(rd)
			_ = rd.Close()
		}
		got <- err
	}()
	wanted, err := podClient(f, tok2).WantedOutputs(ctx, "job-key-002", 10*time.Second)
	if err != nil || len(wanted) != 1 {
		t.Fatalf("wanted %+v %v", wanted, err)
	}
	// Job 1's pod, on its own path, naming job 2's transfer.
	if err := podClient(f, tok1).SendOutput(ctx, "job-key-001", wanted[0], bytes.NewReader(body)); statusOf(err) != http.StatusNotFound {
		t.Fatalf("job 1's pod took job 2's transfer: %v", err)
	}
	// Nor does the agent's own token take it.
	r := a.fileRequest(ctx, t, http.MethodPut, fmt.Sprintf("%s/job-key-002/outputs/0?session=%s&transfer=%s",
		siteagent.PathAgentJobs, a.session, wanted[0].Transfer), bytes.NewReader(body), int64(len(body)))
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("the agent took a pod's transfer: %d", r.StatusCode)
	}
	if err := podClient(f, tok2).SendOutput(ctx, "job-key-002", wanted[0], bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func transferTokens(t *testing.T, f *siteAgentFixture) int {
	t.Helper()
	var n int
	if err := f.server.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM site_job_transfer_tokens`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// As for a job's credential, a transfer token is issued only while the
// access point asks after the job; asking again brings it back.
func TestSiteJobTransferFollowsTheGAHP(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a, _ := podJob(t, f, simpleJob([]byte("x")))
	old := dbTime(time.Now().Add(-siteJobGAHPLease - time.Minute))
	if _, err := f.server.db.ExecContext(t.Context(), `UPDATE site_jobs SET created_at = ?, gahp_seen_at = ?`, old, old); err != nil {
		t.Fatal(err)
	}
	status, body := a.exchange(t, "job-key-001", 1, transferType)
	if status != http.StatusBadRequest || !strings.Contains(answerText(body), "has not asked after this job") {
		t.Fatalf("with the access point away: %d %v", status, body)
	}
	// The GAHP's status query.
	if _, err := f.user(t, "alice").JobsStatus(t.Context(), []string{siteagent.JobID("anvil", "job-key-001")}); err != nil {
		t.Fatal(err)
	}
	a.transferToken(t, "job-key-001")
}

// A removed job's transfer tokens are deleted, not only refused.
func TestSiteJobTransferTokensGoWithTheJob(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a, tok := podJob(t, f, simpleJob([]byte("x")))
	if n := transferTokens(t, f); n != 1 {
		t.Fatalf("%d tokens", n)
	}
	if _, err := f.user(t, "alice").DeleteJob(t.Context(), "anvil", "job-key-001", 0); err != nil {
		t.Fatal(err)
	}
	if n := transferTokens(t, f); n != 1 {
		t.Fatalf("%d tokens while the cancel is under way", n)
	}
	if status, _ := f.podRequest(t, tok, http.MethodGet, siteagent.PathAgentJobs+"/job-key-001/outputs/wanted?wait=0", nil); status != http.StatusForbidden {
		t.Fatalf("a cancelled job's token: %d", status)
	}
	a.result(t, a.claimOne(t, siteagent.TaskJobCancel), true, "", nil)
	if n := transferTokens(t, f); n != 0 {
		t.Fatalf("%d tokens once the job is cancelled", n)
	}
}

// A finished job whose pod is gone before its outputs were fetched is
// held with the agent's reason; the access point's next fetch is
// refused rather than left waiting for the pod.
func TestSitePodOutputsLost(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a, tok := podJob(t, f, simpleJob([]byte("x")))
	body := []byte("out\n")
	if err := podClient(f, tok).PostOutputs(t.Context(), "job-key-001", siteagent.PodOutputs{Generation: 1,
		Outputs: []siteagent.OutputFile{{N: 0, Name: "out", Size: int64(len(body)), SHA256: sha(body)}}}); err != nil {
		t.Fatal(err)
	}
	end := siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(0)}, OutputsFromPod: true}
	if rep := a.report(t, end); rep.Accepted != 1 {
		t.Fatalf("end: %+v", rep)
	}
	lost := siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchStopped, OutputsLost: true,
		Ad: siteagent.StatusAd{JobStatus: 5, HoldReason: "The job finished, but its pod and the outputs in it are gone (the pod is gone)."}}
	// Another generation's loss is not this job's.
	other := lost
	other.Generation = 2
	if rep := a.report(t, other); rep.Accepted != 0 {
		t.Fatalf("another generation's loss: %+v", rep)
	}
	if rep := a.report(t, lost); rep.Accepted != 1 {
		t.Fatalf("loss: %+v", rep)
	}
	v, _ := f.user(t, "alice").Job(t.Context(), "anvil", "job-key-001")
	if v.State != siteagent.JobHeld || v.Ad.HoldReasonCode != siteagent.HoldCodeTransferOutputError ||
		!strings.Contains(v.Ad.HoldReason, "its pod and the outputs in it are gone") {
		t.Fatalf("after the loss: %+v", v)
	}
	if _, _, err := f.user(t, "alice").FetchOutput(t.Context(), "anvil", "job-key-001", 0); statusOf(err) != http.StatusConflict {
		t.Fatalf("fetch after the loss: %v", err)
	}
	// Reported again, the held job is the agent's to forget.
	if rep := a.report(t, lost); rep.Accepted != 0 || len(rep.Forget) != 1 {
		t.Fatalf("loss again: %+v", rep)
	}
	// Released, it runs again.
	if _, err := f.user(t, "alice").Release(t.Context(), "anvil", "job-key-001", 0); err != nil {
		t.Fatal(err)
	}
	a.claimOne(t, siteagent.TaskJobSubmit)
}

// The output list is taken only once the job has run: not while it is
// being submitted. And a pod gets no input once its job has finished.
func TestSitePodStateChecks(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	if _, err := alice.CreateJob(t.Context(), "anvil", "job-key-001", simpleJob([]byte("x")), 0); err != nil {
		t.Fatal(err)
	}
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	tok := a.transferToken(t, "job-key-001")
	pod := podClient(f, tok)
	list := siteagent.PodOutputs{Generation: 1, Outputs: []siteagent.OutputFile{}}
	if err := pod.PostOutputs(t.Context(), "job-key-001", list); statusOf(err) != http.StatusConflict {
		t.Fatalf("a list while submitting: %v", err)
	}
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: "htcondor-job-1", Generation: 1})
	body := []byte("out\n")
	list.Outputs = []siteagent.OutputFile{{N: 0, Name: "out", Size: int64(len(body)), SHA256: sha(body)}}
	if err := pod.PostOutputs(t.Context(), "job-key-001", list); err != nil {
		t.Fatal(err)
	}
	if rep := a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(0)}, OutputsFromPod: true}); rep.Accepted != 1 {
		t.Fatalf("end: %+v", rep)
	}
	if _, _, err := pod.FetchInput(t.Context(), "job-key-001", 0); statusOf(err) != http.StatusConflict {
		t.Fatalf("an input for a finished job: %v", err)
	}
}
