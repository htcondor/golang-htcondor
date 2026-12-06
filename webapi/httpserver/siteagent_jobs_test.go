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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// manualAgent is an agent driven by hand over HTTP, so a test says
// exactly what the agent does and when.
type manualAgent struct {
	f       *siteAgentFixture
	access  string
	session string
}

// enrollAs enrolls an agent for owner's cluster and opens its session.
func (f *siteAgentFixture) enrollAs(t *testing.T, owner, cluster, session string) *manualAgent {
	t.Helper()
	host := "login." + cluster + ".example.org"
	deviceCode, userCode := f.startEnrollment(t, testReport(host, cluster))
	status, body := f.asUser(t, owner, http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
		siteagent.EnrollmentDecision{Action: "approve", Cluster: cluster})
	if status != http.StatusOK {
		t.Fatalf("approve: %d %s", status, body)
	}
	status, tok := f.token(t, deviceCode)
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, tok)
	}
	a := &manualAgent{f: f, access: tok["access_token"].(string), session: session}
	if status, body := f.asAgent(t, a.access, http.MethodPost, siteagent.PathAgentSession, siteagent.SessionRequest{
		SessionID: session, Platform: testReport(host, "").Platform}); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	return a
}

// claim takes the pending job tasks.
func (a *manualAgent) claim(t *testing.T) []siteagent.Task {
	t.Helper()
	status, body := a.f.asAgent(t, a.access, http.MethodPost, siteagent.PathAgentClaim, siteagent.ClaimRequest{
		SessionID: a.session, Kinds: siteagent.JobTaskKinds, Max: 10})
	if status != http.StatusOK {
		t.Fatalf("claim: %d %s", status, body)
	}
	var resp siteagent.ClaimResponse
	_ = json.Unmarshal(body, &resp)
	return resp.Tasks
}

// claimOne takes exactly one pending task, of kind.
func (a *manualAgent) claimOne(t *testing.T, kind string) siteagent.Task {
	t.Helper()
	tasks := a.claim(t)
	if len(tasks) != 1 || tasks[0].Kind != kind {
		t.Fatalf("claimed %+v, want one %s", tasks, kind)
	}
	return tasks[0]
}

func (a *manualAgent) result(t *testing.T, task siteagent.Task, ok bool, errText string, data any) {
	t.Helper()
	res := siteagent.TaskResult{SessionID: a.session, OK: ok, Error: errText}
	if data != nil {
		res.Data, _ = json.Marshal(data)
	}
	if status, body := a.f.asAgent(t, a.access, http.MethodPost, siteagent.PathAgentTasks+"/"+task.ID+"/result", res); status != http.StatusNoContent {
		t.Fatalf("result: %d %s", status, body)
	}
}

func (a *manualAgent) report(t *testing.T, updates ...siteagent.AgentJobUpdate) siteagent.JobStatusReportResponse {
	t.Helper()
	status, body := a.f.asAgent(t, a.access, http.MethodPost, siteagent.PathAgentJobsStatus,
		siteagent.JobStatusReport{SessionID: a.session, Jobs: updates})
	if status != http.StatusOK {
		t.Fatalf("report: %d %s", status, body)
	}
	var resp siteagent.JobStatusReportResponse
	_ = json.Unmarshal(body, &resp)
	return resp
}

// submitted claims the job's submit and answers it with batchID.
func (a *manualAgent) submitted(t *testing.T, key, batchID string) {
	t.Helper()
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	var p siteagent.JobSubmitTask
	_ = json.Unmarshal(task.Payload, &p)
	if p.Key != key {
		t.Fatalf("submit task for %q, want %q", p.Key, key)
	}
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: batchID, Generation: p.Generation})
}

// fileRequest sends a request on the agent's file endpoints and returns
// the response, body unread.
func (a *manualAgent) fileRequest(ctx context.Context, t *testing.T, method, path string, body io.Reader, size int64) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, method, a.f.ts.URL+path, body)
	req.Header.Set("Authorization", "Bearer "+a.access)
	if body != nil {
		req.ContentLength = size
	}
	resp, err := a.f.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// inputPath is input n of job-key-001, the job these tests submit.
func (a *manualAgent) inputPath(n int) string {
	return fmt.Sprintf("%s/job-key-001/inputs/%d?session=%s", siteagent.PathAgentJobs, n, a.session)
}

// user is a user's client for the job endpoints, as the GAHP is.
func (f *siteAgentFixture) user(t *testing.T, name string) *siteagent.UserClient {
	t.Helper()
	sid, _, err := f.server.sessionStore.Create(name, []string{"users"})
	if err != nil {
		t.Fatal(err)
	}
	return siteagent.NewUserClient(f.ts.URL, f.ts.Client(), func(r *http.Request) {
		r.Header.Set("Origin", f.ts.URL)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	})
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// simpleJob is a description with one input holding content.
func simpleJob(content []byte) siteagent.JobDescription {
	return siteagent.JobDescription{
		Wrapper: "#!/bin/sh\n./run.sh\n",
		Inputs:  []siteagent.InputFile{{Name: "run.sh", Size: int64(len(content)), SHA256: sha(content), Mode: 0o755}},
		Outputs: siteagent.OutputSpec{Stdout: "out", Files: []string{"result.txt"}},
		Batch:   siteagent.BatchDirectives{Queue: "normal", WalltimeMinutes: 60},
	}
}

func statusOf(err error) int { return siteagent.StatusOf(err) }

// Creating a job is idempotent by key: the same description returns the
// job already there, another is refused; each user has their own keys
// per cluster.
func TestSiteJobCreateIdempotent(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	ctx := t.Context()
	desc := simpleJob([]byte("echo hi\n"))

	status, body := f.asUser(t, "alice", http.MethodPut, siteagent.JobPath("anvil", "job-key-001"), desc)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	status, body = f.asUser(t, "alice", http.MethodPut, siteagent.JobPath("anvil", "job-key-001"), desc)
	if status != http.StatusOK || !strings.Contains(string(body), `"state":"created"`) {
		t.Fatalf("create again: %d %s", status, body)
	}
	other := desc
	other.Batch.WalltimeMinutes = 61
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", other, 0); statusOf(err) != http.StatusConflict {
		t.Fatalf("another description under the key: %v", err)
	}
	// Only one submit was queued for the two creates.
	var n int
	_ = f.server.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM site_agent_tasks WHERE kind = ?`, siteagent.TaskJobSubmit).Scan(&n)
	if n != 1 {
		t.Fatalf("%d submit tasks queued", n)
	}
	for _, bad := range []struct {
		path string
		desc siteagent.JobDescription
		want int
	}{
		{siteagent.JobPath("anvil", "short"), desc, http.StatusNotFound},
		{siteagent.JobPath("nosuch", "job-key-002"), desc, http.StatusNotFound},
		{siteagent.JobPath("anvil", "job-key-003"), siteagent.JobDescription{Wrapper: "x", Inputs: []siteagent.InputFile{{Name: "../etc/passwd", SHA256: sha(nil)}}}, http.StatusBadRequest},
		{siteagent.JobPath("anvil", "job-key-004"), siteagent.JobDescription{Wrapper: "x", Batch: siteagent.BatchDirectives{ExtraArgs: []string{"; rm -rf /"}}}, http.StatusBadRequest},
	} {
		if status, body := f.asUser(t, "alice", http.MethodPut, bad.path, bad.desc); status != bad.want {
			t.Errorf("PUT %s: %d %s, want %d", bad.path, status, body, bad.want)
		}
	}
}

// A job's extra options are the cluster's batch system's: sbatch
// options for Slurm, submit lines for HTCondor.
func TestSiteJobExtraOptionsByBatchSystem(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	f.enrollAs(t, "alice", "anvil", sessionA)
	f.enrollAs(t, "alice", "ap2002", sessionB)
	if _, err := f.server.db.ExecContext(t.Context(),
		`UPDATE site_clusters SET batch_system = 'htcondor' WHERE name = 'ap2002'`); err != nil {
		t.Fatal(err)
	}
	lines := simpleJob([]byte("echo hi\n"))
	lines.Batch.SubmitLines = []string{`+ProjectName = "chtc"`}
	sbatch := simpleJob([]byte("echo hi\n"))
	sbatch.Batch.ExtraArgs = []string{"--qos=low"}
	for _, c := range []struct {
		cluster string
		desc    siteagent.JobDescription
		want    int
		says    string
	}{
		{"ap2002", lines, http.StatusCreated, ""},
		{"ap2002", sbatch, http.StatusBadRequest, "runs HTCondor"},
		{"anvil", lines, http.StatusBadRequest, "runs slurm"},
		{"anvil", sbatch, http.StatusCreated, ""},
	} {
		key := fmt.Sprintf("job-key-%s-%d", c.cluster, len(c.desc.Batch.ExtraArgs))
		status, body := f.asUser(t, "alice", http.MethodPut, siteagent.JobPath(c.cluster, key), c.desc)
		if status != c.want || !strings.Contains(string(body), c.says) {
			t.Errorf("%s %+v: %d %s, want %d %q", c.cluster, c.desc.Batch, status, body, c.want, c.says)
		}
	}
}

// What a user can create or hold open is bounded.
func TestSiteJobLimits(t *testing.T) {
	t.Run("active jobs", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxActiveJobs = 1 })
		f.enrollAs(t, "alice", "anvil", sessionA)
		alice := f.user(t, "alice")
		if _, err := alice.CreateJob(t.Context(), "anvil", "job-key-001", simpleJob([]byte("a")), 0); err != nil {
			t.Fatal(err)
		}
		_, err := alice.CreateJob(t.Context(), "anvil", "job-key-002", simpleJob([]byte("b")), 0)
		if statusOf(err) != http.StatusTooManyRequests || !strings.Contains(err.Error(), "HTTP_API_SITE_AGENT_MAX_ACTIVE_JOBS") {
			t.Fatalf("second job: %v", err)
		}
		// Another user has their own count.
		f.enrollAs(t, "bob", "anvil", sessionB)
		if _, err := f.user(t, "bob").CreateJob(t.Context(), "anvil", "job-key-002", simpleJob([]byte("b")), 0); err != nil {
			t.Fatalf("bob's job: %v", err)
		}
	})
	t.Run("creation rate", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.JobCreateRate, c.JobCreateBurst = 0.01, 2 })
		f.enrollAs(t, "alice", "anvil", sessionA)
		alice := f.user(t, "alice")
		for i := range 2 {
			if _, err := alice.CreateJob(t.Context(), "anvil", "job-key-00"+strconv.Itoa(i), simpleJob([]byte("a")), 0); err != nil {
				t.Fatal(err)
			}
		}
		_, err := alice.CreateJob(t.Context(), "anvil", "job-key-009", simpleJob([]byte("a")), 0)
		var ae *siteagent.APIError
		if !errors.As(err, &ae) || ae.Status != http.StatusTooManyRequests || ae.RetryAfter <= 0 {
			t.Fatalf("past the burst: %v", err)
		}
	})
	t.Run("description and input size", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxInputBytes = 1000 })
		f.enrollAs(t, "alice", "anvil", sessionA)
		big := simpleJob(nil)
		big.Inputs[0].Size = 1001
		if status, body := f.asUser(t, "alice", http.MethodPut, siteagent.JobPath("anvil", "job-key-001"), big); status != http.StatusRequestEntityTooLarge ||
			!strings.Contains(string(body), "HTTP_API_SITE_AGENT_MAX_INPUT_BYTES") {
			t.Fatalf("input over the limit: %d %s", status, body)
		}
		huge := simpleJob(nil)
		huge.Wrapper = strings.Repeat("#", siteagent.MaxJobDescriptionBytes)
		if status, body := f.asUser(t, "alice", http.MethodPut, siteagent.JobPath("anvil", "job-key-002"), huge); status != http.StatusRequestEntityTooLarge {
			t.Fatalf("description over 256 KiB: %d %.200s", status, body)
		}
	})
	t.Run("bulk status", func(t *testing.T) {
		f := newSiteAgentFixture(t, nil)
		ids := make([]string, siteagent.MaxBulkStatus+1)
		for i := range ids {
			ids[i] = siteagent.JobID("anvil", fmt.Sprintf("job-key-%04d", i))
		}
		if _, err := f.user(t, "alice").JobsStatus(t.Context(), ids); statusOf(err) != http.StatusRequestEntityTooLarge {
			t.Fatalf("1001 ids: %v", err)
		}
		if resp, err := f.user(t, "alice").JobsStatus(t.Context(), ids[:siteagent.MaxBulkStatus]); err != nil || len(resp.Missing) != siteagent.MaxBulkStatus {
			t.Fatalf("1000 ids: %v", err)
		}
	})
	t.Run("pending tasks", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxPendingTasks = 1 })
		f.enrollAs(t, "alice", "anvil", sessionA)
		alice := f.user(t, "alice")
		if _, err := alice.CreateJob(t.Context(), "anvil", "job-key-001", simpleJob([]byte("a")), 0); err != nil {
			t.Fatal(err)
		}
		if _, err := alice.CreateJob(t.Context(), "anvil", "job-key-002", simpleJob([]byte("b")), 0); statusOf(err) != http.StatusTooManyRequests {
			t.Fatalf("past the pending tasks: %v", err)
		}
	})
	t.Run("transfers per user", func(t *testing.T) {
		f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.MaxTransfersPerUser = 1; c.TransferPeerWait = time.Second })
		a := f.enrollAs(t, "alice", "anvil", sessionA)
		alice := f.user(t, "alice")
		desc := simpleJob([]byte("a"))
		desc.Inputs = append(desc.Inputs, siteagent.InputFile{Name: "two", Size: 1, SHA256: sha([]byte("b"))})
		if _, err := alice.CreateJob(t.Context(), "anvil", "job-key-001", desc, 0); err != nil {
			t.Fatal(err)
		}
		a.claimOne(t, siteagent.TaskJobSubmit)
		first := make(chan int, 1)
		go func() {
			resp := a.fileRequest(t.Context(), t, http.MethodGet, a.inputPath(0), nil, 0)
			_ = resp.Body.Close()
			first <- resp.StatusCode
		}()
		waitForTransfers(t, f, 1)
		resp := a.fileRequest(t.Context(), t, http.MethodGet, a.inputPath(1), nil, 0)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
			t.Fatalf("a second transfer: %d", resp.StatusCode)
		}
		if got := <-first; got != http.StatusGatewayTimeout {
			t.Fatalf("the first transfer, with no sender: %d", got)
		}
	})
}

func waitForTransfers(t *testing.T, f *siteAgentFixture, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.server.siteRelay.mu.Lock()
		got := f.server.siteRelay.total
		f.server.siteRelay.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d transfers under way, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Users reach only their own jobs, and agents only their cluster's.
func TestSiteJobIsolation(t *testing.T) { //nolint:gocyclo // one table of refusals
	f := newSiteAgentFixture(t, nil)
	aliceAnvil := f.enrollAs(t, "alice", "anvil", sessionA)
	bobAnvil := f.enrollAs(t, "bob", "anvil", sessionB)
	aliceVista := f.enrollAs(t, "alice", "vista", "cccccccccccccccccccccccc")
	alice, bob := f.user(t, "alice"), f.user(t, "bob")
	ctx := t.Context()

	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", simpleJob([]byte("alice")), 0); err != nil {
		t.Fatal(err)
	}
	// Bob has a cluster called anvil too; alice's job is not on it.
	for _, try := range []func() error{
		func() error { _, err := bob.Job(ctx, "anvil", "job-key-001"); return err },
		func() error { _, err := bob.DeleteJob(ctx, "anvil", "job-key-001", 0); return err },
		func() error { _, err := bob.Hold(ctx, "anvil", "job-key-001", 0); return err },
		func() error { _, err := bob.Release(ctx, "anvil", "job-key-001", 0); return err },
		func() error { _, _, err := bob.FetchOutput(ctx, "anvil", "job-key-001", 0); return err },
	} {
		if err := try(); statusOf(err) != http.StatusNotFound {
			t.Errorf("bob reaching alice's job: %v", err)
		}
	}
	resp, err := bob.JobsStatus(ctx, []string{siteagent.JobID("anvil", "job-key-001")})
	if err != nil || len(resp.Jobs) != 0 || len(resp.Missing) != 1 {
		t.Fatalf("bob's bulk status of alice's job: %+v %v", resp, err)
	}
	if resp, _ := alice.JobsStatus(ctx, []string{siteagent.JobID("anvil", "job-key-001"), "nonsense"}); len(resp.Jobs) != 1 || len(resp.Missing) != 1 {
		t.Fatalf("alice's bulk status: %+v", resp)
	}

	// Neither bob's agent nor alice's other cluster's sees the job.
	for _, a := range []*manualAgent{bobAnvil, aliceVista} {
		if tasks := a.claim(t); len(tasks) != 0 {
			t.Fatalf("another cluster's agent claimed %+v", tasks)
		}
		status, body := f.asAgent(t, a.access, http.MethodGet, siteagent.PathAgentJobs, nil)
		if status != http.StatusOK || strings.Contains(string(body), "job-key-001") {
			t.Fatalf("another cluster's job list: %d %s", status, body)
		}
		r := a.fileRequest(ctx, t, http.MethodGet, a.inputPath(0), nil, 0)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("another cluster's agent asking for the input: %d", r.StatusCode)
		}
		if rep := a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchRunning}); rep.Accepted != 0 ||
			len(rep.Forget) != 1 {
			t.Fatalf("another cluster's agent reporting the job: %+v", rep)
		}
	}
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobCreated {
		t.Fatalf("the job moved: %+v", v)
	}

	// A transfer is the owner's and its job's alone.
	aliceAnvil.submitted(t, "job-key-001", "1234")
	aliceAnvil.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4}, Outputs: []siteagent.OutputFile{{Name: "out", Size: 2, SHA256: sha([]byte("hi"))}}})
	got := make(chan error, 1)
	go func() {
		body, _, err := alice.FetchOutput(ctx, "anvil", "job-key-001", 0)
		if err == nil {
			_, err = io.ReadAll(body)
			_ = body.Close()
		}
		got <- err
	}()
	waitForTask(t, f, siteagent.TaskJobSendOutput)
	task := aliceAnvil.claimOne(t, siteagent.TaskJobSendOutput)
	var p siteagent.JobSendOutputTask
	_ = json.Unmarshal(task.Payload, &p)
	for _, a := range []*manualAgent{bobAnvil, aliceVista} {
		r := a.fileRequest(ctx, t, http.MethodPut, fmt.Sprintf("%s/job-key-001/outputs/0?session=%s&transfer=%s",
			siteagent.PathAgentJobs, a.session, p.Transfer), strings.NewReader("no"), 2)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("another cluster's agent sending the output: %d", r.StatusCode)
		}
	}
	r := aliceAnvil.fileRequest(ctx, t, http.MethodPut, fmt.Sprintf("%s/job-key-001/outputs/0?session=%s&transfer=%s",
		siteagent.PathAgentJobs, aliceAnvil.session, p.Transfer), strings.NewReader("hi"), 2)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNoContent {
		t.Fatalf("the agent sending the output: %d", r.StatusCode)
	}
	if err := <-got; err != nil {
		t.Fatalf("fetching the output: %v", err)
	}
}

// The relay, inputs: the agent asks, the GAHP is told and sends, and
// the bytes go through with nothing stored. A sender that breaks off,
// sends the wrong bytes or too many is a failed transfer, and asking
// again works.
func TestSiteJobRelayInputs(t *testing.T) { //nolint:gocyclo // one relay, its failures in turn
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = 5 * time.Second })
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	ctx := t.Context()
	small := []byte("#!/bin/sh\necho hello\n")
	large := bytes.Repeat([]byte("0123456789abcdef"), 20000) // 320 KB, several relay buffers
	desc := simpleJob(small)
	desc.Inputs = append(desc.Inputs, siteagent.InputFile{Name: "data/large.bin", Size: int64(len(large)), SHA256: sha(large)})
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", desc, 0); err != nil {
		t.Fatal(err)
	}
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobSubmitting {
		t.Fatalf("after the claim: %s", v.State)
	}

	// receive asks for input n as the agent does; send answers as the
	// GAHP does once the input is wanted.
	type got struct {
		status int
		body   []byte
		err    error
	}
	receive := func(n int) chan got {
		ch := make(chan got, 1)
		go func() {
			resp := a.fileRequest(ctx, t, http.MethodGet, a.inputPath(n), nil, 0)
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			ch <- got{resp.StatusCode, b, err}
		}()
		return ch
	}
	wanted := func(n int) siteagent.WantedInput {
		t.Helper()
		list, err := alice.Wanted(ctx, 10*time.Second)
		if err != nil || len(list) != 1 || list[0].N != n || list[0].Key != "job-key-001" || list[0].Cluster != "anvil" {
			t.Fatalf("wanted: %+v %v", list, err)
		}
		return list[0]
	}
	put := func(w siteagent.WantedInput, body io.Reader, size int64) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, f.ts.URL+siteagent.JobPath(w.Cluster, w.Key)+
			"/inputs/"+strconv.Itoa(w.N)+"?transfer="+w.Transfer, body)
		req.ContentLength = size
		alice.Authorize(req)
		resp, err := f.ts.Client().Do(req)
		if err != nil {
			return -1
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Both inputs, whole.
	r0 := receive(0)
	w := wanted(0)
	if w.Size != int64(len(small)) || w.SHA256 != sha(small) || w.Name != "run.sh" {
		t.Fatalf("wanted input: %+v", w)
	}
	if err := alice.SendInput(ctx, w, bytes.NewReader(small)); err != nil {
		t.Fatalf("send: %v", err)
	}
	if g := <-r0; g.status != http.StatusOK || !bytes.Equal(g.body, small) {
		t.Fatalf("received: %d %q %v", g.status, g.body, g.err)
	}
	r1 := receive(1)
	w = wanted(1)
	if err := alice.SendInput(ctx, w, bytes.NewReader(large)); err != nil {
		t.Fatalf("send large: %v", err)
	}
	if g := <-r1; g.status != http.StatusOK || !bytes.Equal(g.body, large) {
		t.Fatalf("received large: %d %d bytes %v", g.status, len(g.body), g.err)
	}
	// A transfer is used once.
	if err := alice.SendInput(ctx, w, bytes.NewReader(large)); statusOf(err) != http.StatusNotFound {
		t.Fatalf("sending to a finished transfer: %v", err)
	}

	// A sender that breaks off mid-file: the receiver's body ends
	// short, and asking again gets the whole file.
	r1 = receive(1)
	w = wanted(1)
	if st := put(w, io.MultiReader(bytes.NewReader(large[:100000]), errReader{}), int64(len(large))); st == http.StatusNoContent {
		t.Fatalf("a broken send answered %d", st)
	}
	if g := <-r1; g.err == nil && bytes.Equal(g.body, large) {
		t.Fatal("a broken transfer delivered the whole file")
	}
	r1 = receive(1)
	w = wanted(1)
	if err := alice.SendInput(ctx, w, bytes.NewReader(large)); err != nil {
		t.Fatalf("send again: %v", err)
	}
	if g := <-r1; g.status != http.StatusOK || !bytes.Equal(g.body, large) {
		t.Fatalf("after the restart: %d %d bytes %v", g.status, len(g.body), g.err)
	}

	// The wrong bytes, the right size: refused before the receiver
	// has the file.
	r0 = receive(0)
	w = wanted(0)
	wrong := bytes.ToUpper(small)
	if st := put(w, bytes.NewReader(wrong), int64(len(wrong))); st != http.StatusBadGateway {
		t.Fatalf("wrong bytes: %d", st)
	}
	if g := <-r0; g.status != http.StatusBadGateway || bytes.Equal(g.body, wrong) {
		t.Fatalf("the receiver of the wrong bytes: %d %q", g.status, g.body)
	}

	// The wrong size: refused up front, or cut off when unannounced.
	r0 = receive(0)
	w = wanted(0)
	if st := put(w, bytes.NewReader(append(small, 'x')), int64(len(small)+1)); st != http.StatusBadRequest {
		t.Fatalf("a longer body: %d", st)
	}
	if st := put(w, io.NopCloser(bytes.NewReader(append(small, "extra"...))), -1); st == http.StatusNoContent {
		t.Fatalf("a longer unannounced body: %d", st)
	}
	if g := <-r0; g.status == http.StatusOK && bytes.Equal(g.body, small) {
		t.Fatalf("an overlong send delivered: %d", g.status)
	}

	// Nobody sends: the agent is told to ask again.
	f.server.siteAgent.TransferPeerWait = time.Second
	start := time.Now()
	if g := <-receive(0); g.status != http.StatusGatewayTimeout {
		t.Fatalf("no sender: %d %s", g.status, g.body)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("the peer wait took %s", time.Since(start))
	}
	// No transfer is left behind, and nothing was written.
	waitForTransfers(t, f, 0)
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: "77", Generation: 1})
	r := a.fileRequest(ctx, t, http.MethodGet, a.inputPath(0), nil, 0)
	raw, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	var refusal siteagent.Error
	_ = json.Unmarshal(raw, &refusal)
	if r.StatusCode != http.StatusConflict || refusal.Error == siteagent.ErrorSessionNotHeld {
		// Not a lapsed lease: the agent must not wait on it.
		t.Fatalf("an input of a submitted job: %d %s", r.StatusCode, raw)
	}
	// From a session that does not hold the cluster, it is the lease
	// refusal.
	r = a.fileRequest(ctx, t, http.MethodGet, strings.Replace(a.inputPath(0), "session="+a.session, "session=0123456789abcdef0123456789abcdef", 1), nil, 0)
	raw, _ = io.ReadAll(r.Body)
	_ = r.Body.Close()
	refusal = siteagent.Error{}
	_ = json.Unmarshal(raw, &refusal)
	if r.StatusCode != http.StatusConflict || refusal.Error != siteagent.ErrorSessionNotHeld {
		t.Fatalf("an input asked for by another session: %d %s", r.StatusCode, raw)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("the sender's disk went away") }

// The relay, outputs: the GAHP asks, the agent is given a task and
// sends, and once every output has been read the job is complete. An
// agent that does not answer is a 504, and its task is withdrawn.
func TestSiteJobRelayOutputs(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = 5 * time.Second })
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	ctx := t.Context()
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", simpleJob([]byte("x")), 0); err != nil {
		t.Fatal(err)
	}
	a.submitted(t, "job-key-001", "555")
	outs := [][]byte{[]byte("stdout text\n"), bytes.Repeat([]byte("r"), 200000)}
	rep := a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchFinished,
		Ad: siteagent.StatusAd{JobStatus: 4, ExitCode: ptrInt(0)},
		Outputs: []siteagent.OutputFile{
			{Name: "out", Size: int64(len(outs[0])), SHA256: sha(outs[0])},
			{Name: "result.txt", Size: int64(len(outs[1])), SHA256: sha(outs[1])},
		}})
	if rep.Accepted != 1 {
		t.Fatalf("report: %+v", rep)
	}

	fetch := func(n int) chan []byte {
		ch := make(chan []byte, 1)
		go func() {
			body, _, err := alice.FetchOutput(ctx, "anvil", "job-key-001", n)
			if err != nil {
				ch <- []byte("error: " + err.Error())
				return
			}
			b, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil {
				b = []byte("error: " + err.Error())
			}
			ch <- b
		}()
		return ch
	}
	for n, want := range outs {
		ch := fetch(n)
		waitForTask(t, f, siteagent.TaskJobSendOutput)
		task := a.claimOne(t, siteagent.TaskJobSendOutput)
		var p siteagent.JobSendOutputTask
		_ = json.Unmarshal(task.Payload, &p)
		if p.Output.N != n || p.Output.SHA256 != sha(want) || p.Key != "job-key-001" {
			t.Fatalf("send task: %+v", p)
		}
		r := a.fileRequest(ctx, t, http.MethodPut, fmt.Sprintf("%s/job-key-001/outputs/%d?session=%s&transfer=%s",
			siteagent.PathAgentJobs, n, a.session, p.Transfer), bytes.NewReader(want), int64(len(want)))
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("send output %d: %d", n, r.StatusCode)
		}
		a.result(t, task, true, "", nil)
		if got := <-ch; !bytes.Equal(got, want) {
			t.Fatalf("output %d: %.100q", n, got)
		}
		// The fetch is marked after its last byte is sent, so the
		// last output's mark can trail the body by a moment.
		if n == len(outs)-1 {
			v := waitForSiteJob(t, f, "job-key-001", func(j *siteJobRow) bool { return j.State == siteagent.JobCompleted })
			if v.State != siteagent.JobCompleted {
				t.Fatalf("after the last output: %s", v.State)
			}
		} else if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State == siteagent.JobCompleted || v.Ad.JobStatus == 4 {
			t.Fatalf("after output %d: %s %d", n, v.State, v.Ad.JobStatus)
		}
	}
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobCompleted || v.Ad.JobStatus != 4 {
		t.Fatalf("after every output: %s %d", v.State, v.Ad.JobStatus)
	}

	// No agent answers: 504, and the task is withdrawn.
	f.server.siteAgent.TransferPeerWait = time.Second
	if got := <-fetch(0); !strings.Contains(string(got), "504") {
		t.Fatalf("no sender: %s", got)
	}
	if tasks := a.claim(t); len(tasks) != 0 {
		t.Fatalf("a withdrawn send was claimed: %+v", tasks)
	}

	// Cleanup: DELETE of a completed job removes its directory.
	v, err := alice.DeleteJob(ctx, "anvil", "job-key-001", 0)
	if err != nil || v.State != siteagent.JobCleaning || v.Ad.JobStatus != 4 {
		t.Fatalf("delete: %+v %v", v, err)
	}
	task := a.claimOne(t, siteagent.TaskJobCleanup)
	a.result(t, task, true, "", nil)
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobCleaned || v.Ad.JobStatus != 4 {
		t.Fatalf("after the clean-up: %+v", v)
	}
	if _, _, err := alice.FetchOutput(ctx, "anvil", "job-key-001", 0); statusOf(err) != http.StatusConflict {
		t.Fatalf("an output after the clean-up: %v", err)
	}
}

func ptrInt(n int) *int { return &n }

// Cancel, hold and release go to the agent as tasks and move the job by
// its answers; a release of a job whose batch job ended submits it
// again, and a refused submit is a hold with the agent's reason.
func TestSiteJobCancelHoldRelease(t *testing.T) { //nolint:gocyclo // one job's life, step by step
	f := newSiteAgentFixture(t, nil)
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	ctx := t.Context()

	// A submit refused within the create's wait comes back as refused.
	created := make(chan *siteagent.JobView, 1)
	go func() {
		v, err := alice.CreateJob(ctx, "anvil", "job-key-001", simpleJob([]byte("x")), 20*time.Second)
		if err != nil {
			t.Errorf("create: %v", err)
		}
		created <- v
	}()
	waitForTask(t, f, siteagent.TaskJobSubmit)
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	a.result(t, task, false, "sbatch: error: invalid partition specified: normal", nil)
	v := <-created
	if v == nil || v.State != siteagent.JobRefused || v.Ad.JobStatus != 5 || !strings.Contains(v.Ad.HoldReason, "invalid partition") {
		t.Fatalf("refused job: %+v", v)
	}

	// Releasing a refused job submits it again, as generation 2.
	if v, err := alice.Release(ctx, "anvil", "job-key-001", 0); err != nil || v.State != siteagent.JobCreated {
		t.Fatalf("release refused: %+v %v", v, err)
	}
	task = a.claimOne(t, siteagent.TaskJobSubmit)
	var p siteagent.JobSubmitTask
	_ = json.Unmarshal(task.Payload, &p)
	if p.Generation != 2 {
		t.Fatalf("resubmit generation %d", p.Generation)
	}
	a.result(t, task, true, "", siteagent.JobSubmitResult{BatchJobID: "900", Generation: 2})
	// A report about the first generation changes nothing.
	if rep := a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 1, State: siteagent.BatchRunning}); rep.Accepted != 0 {
		t.Fatalf("stale report: %+v", rep)
	}
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 2, State: siteagent.BatchQueued, Ad: siteagent.StatusAd{JobStatus: 1}})

	// Hold, in the batch system.
	if v, err := alice.Hold(ctx, "anvil", "job-key-001", 0); err != nil || v.State != siteagent.JobQueued {
		t.Fatalf("hold: %+v %v", v, err)
	}
	task = a.claimOne(t, siteagent.TaskJobHold)
	var jt siteagent.JobTask
	_ = json.Unmarshal(task.Payload, &jt)
	if jt.BatchJobID != "900" {
		t.Fatalf("hold task: %+v", jt)
	}
	a.result(t, task, true, "", nil)
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobHeld || v.Ad.JobStatus != 5 {
		t.Fatalf("held: %+v", v)
	}
	// Release, in the batch system: no new submit.
	if _, err := alice.Release(ctx, "anvil", "job-key-001", 0); err != nil {
		t.Fatal(err)
	}
	task = a.claimOne(t, siteagent.TaskJobRelease)
	a.result(t, task, true, "", nil)
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobQueued || v.Ad.HoldReason != "" {
		t.Fatalf("released: %+v", v)
	}
	if _, err := alice.Release(ctx, "anvil", "job-key-001", 0); statusOf(err) != http.StatusConflict {
		t.Fatalf("releasing a queued job: %v", err)
	}

	// The batch job runs out of walltime: held, and a release submits
	// it again.
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 2, State: siteagent.BatchStopped,
		Ad: siteagent.StatusAd{JobStatus: 5, HoldReason: "Ran past its batch_runtime of 60 minutes; Slurm ended it (TIMEOUT).", HoldReasonCode: 47}})
	v, _ = alice.Job(ctx, "anvil", "job-key-001")
	if v.State != siteagent.JobHeld || v.Ad.HoldReasonCode != 47 {
		t.Fatalf("stopped: %+v", v)
	}
	if status, body := f.asAgent(t, a.access, http.MethodGet, siteagent.PathAgentJobs, nil); strings.Contains(string(body), "job-key-001") {
		t.Fatalf("an ended job is still listed for the agent to track: %d %s", status, body)
	}
	if v, err := alice.Release(ctx, "anvil", "job-key-001", 0); err != nil || v.State != siteagent.JobCreated {
		t.Fatalf("release stopped: %+v %v", v, err)
	}
	a.submitted(t, "job-key-001", "901")
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 3, State: siteagent.BatchRunning, Ad: siteagent.StatusAd{JobStatus: 2}})

	// Cancel: the agent's answer, waited for, finishes it.
	cancelled := make(chan *siteagent.JobView, 1)
	go func() {
		v, err := alice.DeleteJob(ctx, "anvil", "job-key-001", 20*time.Second)
		if err != nil {
			t.Errorf("delete: %v", err)
		}
		cancelled <- v
	}()
	waitForTask(t, f, siteagent.TaskJobCancel)
	task = a.claimOne(t, siteagent.TaskJobCancel)
	_ = json.Unmarshal(task.Payload, &jt)
	if jt.BatchJobID != "901" {
		t.Fatalf("cancel task: %+v", jt)
	}
	// The batch job's end, reported while the cancel is under way,
	// does not finish the job; the cancel's result does.
	a.report(t, siteagent.AgentJobUpdate{Key: "job-key-001", Generation: 3, State: siteagent.BatchCancelled, Ad: siteagent.StatusAd{JobStatus: 3}})
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobCancelRequested || v.Ad.JobStatus != 3 {
		t.Fatalf("while cancelling: %+v", v)
	}
	a.result(t, task, true, "", nil)
	v = <-cancelled
	if v == nil || v.State != siteagent.JobCleaning || v.Ad.JobStatus != 3 {
		t.Fatalf("cancelled: %+v", v)
	}
	a.result(t, a.claimOne(t, siteagent.TaskJobCleanup), true, "", nil)
	if v, _ := alice.Job(ctx, "anvil", "job-key-001"); v.State != siteagent.JobCleaned {
		t.Fatalf("after the clean-up: %+v", v)
	}
	// Deleting again is a no-op.
	if v, err := alice.DeleteJob(ctx, "anvil", "job-key-001", 0); err != nil || v.State != siteagent.JobCleaned {
		t.Fatalf("delete again: %+v %v", v, err)
	}

	// A job the agent has not taken is cancelled at once.
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-002", simpleJob([]byte("y")), 0); err != nil {
		t.Fatal(err)
	}
	if v, err := alice.DeleteJob(ctx, "anvil", "job-key-002", 0); err != nil || v.State != siteagent.JobCleaned {
		t.Fatalf("cancel before the claim: %+v %v", v, err)
	}
	if tasks := a.claim(t); len(tasks) != 0 {
		t.Fatalf("a cancelled job's submit was claimed: %+v", tasks)
	}
}

// waitForSiteJob waits, up to 10s, for done to hold of the job with
// this key, woken by the server's own job wakeups: each check registers
// for the next wakeup before it reads, so none is missed.
func waitForSiteJob(t *testing.T, f *siteAgentFixture, key string, done func(*siteJobRow) bool) *siteJobRow {
	t.Helper()
	var id int64
	if err := f.server.db.QueryRowContext(t.Context(), `SELECT id FROM site_jobs WHERE job_key = ?`, key).Scan(&id); err != nil {
		t.Fatalf("job %s: %v", key, err)
	}
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for {
		woken, stop := f.server.siteJobWake.wait(id)
		j, err := f.server.siteAgents().jobByID(t.Context(), id)
		if err != nil || j == nil {
			stop()
			t.Fatalf("job %s: %v", key, err)
		}
		if done(j) {
			stop()
			return j
		}
		select {
		case <-woken:
			stop()
		case <-timeout.C:
			stop()
			t.Fatalf("job %s: still %s after 10s", key, j.State)
		}
	}
}

func waitForTask(t *testing.T, f *siteAgentFixture, kind string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		_ = f.server.db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM site_agent_tasks WHERE kind = ? AND state = 'pending'`, kind).Scan(&n)
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s task was queued", kind)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A submit task the agent never answers fails when its attempts run
// out, and the job is refused with that reason; a cluster with active
// jobs is not forgotten without force.
func TestSiteJobExhaustedSubmitAndClusterRemoval(t *testing.T) {
	f := newSiteAgentFixture(t, nil)
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	ctx := t.Context()
	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", simpleJob([]byte("x")), 0); err != nil {
		t.Fatal(err)
	}
	a.claimOne(t, siteagent.TaskJobSubmit)
	// Every lease, spent.
	if _, err := f.server.db.ExecContext(ctx,
		`UPDATE site_agent_tasks SET attempts = max_attempts, lease_expires = ? WHERE kind = ?`,
		time.Now().Add(-time.Minute).UTC().Truncate(time.Second), siteagent.TaskJobSubmit); err != nil {
		t.Fatal(err)
	}
	a.claim(t)
	v, _ := alice.Job(ctx, "anvil", "job-key-001")
	if v.State != siteagent.JobRefused || !strings.Contains(v.Ad.HoldReason, "took no result back") {
		t.Fatalf("after the attempts: %+v", v)
	}

	status, body := f.asUser(t, "alice", http.MethodDelete, siteagent.PathClusters+"/anvil", nil)
	if status != http.StatusConflict || !strings.Contains(string(body), "force=true") {
		t.Fatalf("removing a cluster with an active job: %d %s", status, body)
	}
	if status, body := f.asUser(t, "alice", http.MethodDelete, siteagent.PathClusters+"/anvil?force=true", nil); status != http.StatusNoContent {
		t.Fatalf("with force: %d %s", status, body)
	}
	var n int
	_ = f.server.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM site_jobs`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d jobs left after the cluster went", n)
	}
}

// The wanted long-poll is bounded per user, and lists only the user's
// own inputs.
func TestSiteJobWantedPolls(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.TransferPeerWait = 5 * time.Second })
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice, bob := f.user(t, "alice"), f.user(t, "bob")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg sync.WaitGroup
	results := make(chan []siteagent.WantedInput, 2)
	for range siteWantedPolls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := alice.Wanted(ctx, 20*time.Second)
			if err != nil && ctx.Err() == nil {
				t.Errorf("wanted: %v", err)
			}
			results <- list
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.server.siteRelay.mu.Lock()
		n := f.server.siteRelay.polls["alice"]
		f.server.siteRelay.mu.Unlock()
		if n == siteWantedPolls {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the polls did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := alice.Wanted(ctx, time.Second); statusOf(err) != http.StatusTooManyRequests {
		t.Fatalf("a third poll: %v", err)
	}
	bobDone := make(chan []siteagent.WantedInput, 1)
	go func() {
		list, _ := bob.Wanted(ctx, 2*time.Second)
		bobDone <- list
	}()

	if _, err := alice.CreateJob(ctx, "anvil", "job-key-001", simpleJob([]byte("x")), 0); err != nil {
		t.Fatal(err)
	}
	a.claimOne(t, siteagent.TaskJobSubmit)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.ts.URL+a.inputPath(0), nil)
		req.Header.Set("Authorization", "Bearer "+a.access)
		if r, err := f.ts.Client().Do(req); err == nil {
			_ = r.Body.Close()
		}
	}()
	// One poll gets the input; the other is not offered it again while
	// it waits for its sender.
	got := <-results
	if len(got) != 1 || got[0].Key != "job-key-001" {
		t.Fatalf("woken poll: %+v", got)
	}
	if list := <-bobDone; len(list) != 0 {
		t.Fatalf("bob was offered alice's input: %+v", list)
	}
	cancel()
	wg.Wait()
}
