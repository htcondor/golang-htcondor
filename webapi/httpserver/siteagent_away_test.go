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
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// awayFixture is alice's cluster anvil with jobs in each state the away
// hold concerns, its agent's last sign of life and the jobs' last
// changes moved back to before.
type awayFixture struct {
	f *siteAgentFixture
	a *manualAgent
}

func newAwayFixture(t *testing.T, mutate func(*SiteAgentConfig)) *awayFixture {
	t.Helper()
	f := newSiteAgentFixture(t, mutate)
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	alice := f.user(t, "alice")
	ctx := t.Context()
	for _, key := range []string{"queued-0001", "running-001", "batchheld-1", "created-001"} {
		if _, err := alice.CreateJob(ctx, "anvil", key, simpleJob([]byte(key)), 0); err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		if key == "created-001" {
			break // its submit is never claimed
		}
		a.submitted(t, key, map[string]string{"queued-0001": "4242", "running-001": "4243", "batchheld-1": "4244"}[key])
	}
	a.report(t,
		siteagent.AgentJobUpdate{Key: "running-001", Generation: 1, State: siteagent.BatchRunning, Ad: siteagent.StatusAd{WorkerNode: "c001"}},
		siteagent.AgentJobUpdate{Key: "batchheld-1", Generation: 1, State: siteagent.BatchHeld, Ad: siteagent.StatusAd{HoldReason: "Slurm holds the job (JobHeldUser)."}})
	return &awayFixture{f: f, a: a}
}

// rewind moves the agent's last sign of life, and every job's last
// change, back to at.
func (x *awayFixture) rewind(t *testing.T, at time.Time) {
	t.Helper()
	db := x.f.server.db
	if _, err := db.ExecContext(t.Context(), `UPDATE site_clusters SET last_seen = ?, lease_expires = ?`, dbTime(at), dbTime(at)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE site_jobs SET updated_at = ?`, dbTime(at)); err != nil {
		t.Fatal(err)
	}
}

func (x *awayFixture) job(t *testing.T, key string) *siteJobRow {
	t.Helper()
	j, err := x.f.server.siteAgents().getJob(t.Context(), "alice", "anvil", key)
	if err != nil || j == nil {
		t.Fatalf("job %s: %v", key, err)
	}
	return j
}

// pendingSubmits counts the job's submit tasks not yet answered.
func (x *awayFixture) pendingSubmits(t *testing.T, key string) []siteagent.JobSubmitTask {
	t.Helper()
	rows, err := x.f.server.db.QueryContext(t.Context(),
		`SELECT payload FROM site_agent_tasks WHERE kind = ? AND state IN ('pending', 'leased')
		   AND job_id = (SELECT j.id FROM site_jobs j WHERE j.job_key = ?)`, siteagent.TaskJobSubmit, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []siteagent.JobSubmitTask
	for rows.Next() {
		var raw string
		_ = rows.Scan(&raw)
		var p siteagent.JobSubmitTask
		_ = json.Unmarshal([]byte(raw), &p)
		out = append(out, p)
	}
	return out
}

// An agent away for HTTP_API_SITE_AGENT_HOLD_AFTER: its jobs are held
// with the code and a reason saying when it was last seen and how to
// start it; a job submitted meanwhile waits as long, then is held;
// releasing puts a job back as it was; the agent's return puts back
// the rest.
func TestSiteAgentAwayHolds(t *testing.T) { //nolint:gocyclo // one outage, step by step
	t.Parallel()
	x := newAwayFixture(t, nil)
	h := x.f.server.Handler
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	if h.siteAgent.HoldAfter != 24*time.Hour {
		t.Fatalf("HoldAfter defaults to %v", h.siteAgent.HoldAfter)
	}
	lastSeen := now.Add(-24*time.Hour + time.Minute)
	x.rewind(t, lastSeen)

	// A minute short of the limit: nothing.
	h.holdAwaySiteJobs(ctx, now)
	for _, key := range []string{"queued-0001", "running-001", "created-001"} {
		if j := x.job(t, key); j.State == siteagent.JobHeld {
			t.Fatalf("%s held before its time", key)
		}
	}

	// Past it: every job waiting on the agent is held.
	later := now.Add(2 * time.Minute)
	h.holdAwaySiteJobs(ctx, later)
	want := map[string]string{"queued-0001": siteagent.JobQueued, "running-001": siteagent.JobRunning, "created-001": siteagent.JobCreated}
	for key, from := range want {
		j := x.job(t, key)
		v := j.view()
		if j.State != siteagent.JobHeld || j.HoldKind != siteHoldAway || j.HeldFrom != from ||
			v.Ad.JobStatus != siteagent.StatusHeld || v.Ad.HoldReasonCode != siteagent.HoldCodeAgentAway {
			t.Fatalf("%s after the limit: state %s kind %s from %s ad %+v", key, j.State, j.HoldKind, j.HeldFrom, v.Ad)
		}
		for _, frag := range []string{"cluster anvil", lastSeen.Format("2006-01-02 15:04 UTC"), "login.anvil.example.org",
			"htcondor-site-agent start", "24h0m0s"} {
			if !strings.Contains(v.Ad.HoldReason, frag) {
				t.Fatalf("%s's hold reason lacks %q: %s", key, frag, v.Ad.HoldReason)
			}
		}
	}
	if j := x.job(t, "batchheld-1"); j.HoldKind != siteHoldBatch {
		t.Fatalf("a job held in Slurm was held again: %+v", j)
	}
	if n := len(x.pendingSubmits(t, "created-001")); n != 0 {
		t.Fatalf("a held job's submit is still waiting (%d)", n)
	}
	// Another sweep changes nothing.
	before := x.job(t, "queued-0001").UpdatedAt
	h.holdAwaySiteJobs(ctx, later.Add(time.Hour))
	if x.job(t, "queued-0001").UpdatedAt != before {
		t.Fatal("a second sweep moved a held job")
	}

	// A job submitted while the agent is away waits HoldAfter itself.
	alice := x.f.user(t, "alice")
	if _, err := alice.CreateJob(ctx, "anvil", "latecomer-1", simpleJob([]byte("late")), 0); err != nil {
		t.Fatal(err)
	}
	submitted := x.job(t, "latecomer-1").CreatedAt
	h.holdAwaySiteJobs(ctx, submitted.Add(23*time.Hour))
	if j := x.job(t, "latecomer-1"); j.State != siteagent.JobCreated || len(x.pendingSubmits(t, "latecomer-1")) != 1 {
		t.Fatalf("a new job was held before it waited out the limit: %s", j.State)
	}
	h.holdAwaySiteJobs(ctx, submitted.Add(24*time.Hour+time.Minute))
	late := x.job(t, "latecomer-1").view()
	if late.State != siteagent.JobHeld || !strings.Contains(late.Ad.HoldReason, "This job waited from "+submitted.Format("2006-01-02 15:04 UTC")) {
		t.Fatalf("the new job after the limit: %s %q", late.State, late.Ad.HoldReason)
	}

	// Releasing a job that has a batch job puts it back as it was: no
	// submit. One that never reached Slurm is submitted again, as the
	// same generation.
	v, err := alice.Release(ctx, "anvil", "queued-0001", 0)
	if err != nil || v.State != siteagent.JobQueued || v.Ad.JobStatus != siteagent.StatusIdle || v.Ad.HoldReason != "" ||
		v.Ad.BatchJobID != "4242" {
		t.Fatalf("release of a queued job: %+v %v", v, err)
	}
	if n := len(x.pendingSubmits(t, "queued-0001")); n != 0 {
		t.Fatalf("releasing a job that is in Slurm queued %d submits", n)
	}
	v, err = alice.Release(ctx, "anvil", "created-001", 0)
	if err != nil || v.State != siteagent.JobCreated {
		t.Fatalf("release of a job that never reached Slurm: %+v %v", v, err)
	}
	if subs := x.pendingSubmits(t, "created-001"); len(subs) != 1 || subs[0].Generation != 1 {
		t.Fatalf("its submit: %+v", subs)
	}

	// The agent comes back: what is still held goes back as it was.
	status, body := x.f.asAgent(t, x.a.access, http.MethodPost, siteagent.PathAgentSession, session(sessionB, "login.anvil.example.org"))
	if status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	if j := x.job(t, "running-001"); j.State != siteagent.JobRunning || j.HoldKind != "" || j.HeldFrom != "" || j.Ad.WorkerNode != "c001" {
		t.Fatalf("running job after the agent's return: %+v", j)
	}
	if j := x.job(t, "latecomer-1"); j.State != siteagent.JobCreated || len(x.pendingSubmits(t, "latecomer-1")) != 1 {
		t.Fatalf("late job after the agent's return: %s", j.State)
	}
	if j := x.job(t, "batchheld-1"); j.HoldKind != siteHoldBatch {
		t.Fatalf("the agent's return released a Slurm hold: %+v", j)
	}
	// And it resumes tracking them.
	list := struct{ Jobs []siteagent.AgentJob }{}
	status, body = x.f.asAgent(t, x.a.access, http.MethodGet, siteagent.PathAgentJobs, nil)
	_ = json.Unmarshal(body, &list)
	keys := map[string]bool{}
	for _, j := range list.Jobs {
		keys[j.Key] = true
	}
	if status != http.StatusOK || !keys["running-001"] || !keys["queued-0001"] {
		t.Fatalf("the agent's job list: %d %s", status, body)
	}
}

// Removing a job held while its agent was away cancels its batch job
// when the agent returns, rather than leaving it running unwatched.
func TestSiteAgentAwayCancel(t *testing.T) {
	t.Parallel()
	x := newAwayFixture(t, nil)
	h := x.f.server.Handler
	now := time.Now()
	x.rewind(t, now.Add(-25*time.Hour))
	h.holdAwaySiteJobs(t.Context(), now)
	alice := x.f.user(t, "alice")
	v, err := alice.DeleteJob(t.Context(), "anvil", "running-001", 0)
	if err != nil || v.State != siteagent.JobCancelRequested {
		t.Fatalf("delete: %+v %v", v, err)
	}
	// The agent returns and finds the cancel waiting.
	if status, body := x.f.asAgent(t, x.a.access, http.MethodPost, siteagent.PathAgentSession,
		session(sessionA, "login.anvil.example.org")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	if j := x.job(t, "running-001"); j.State != siteagent.JobCancelRequested {
		t.Fatalf("the agent's return undid the cancel: %s", j.State)
	}
	// With it, the submit of the job that never reached Slurm, put back.
	var p siteagent.JobTask
	kinds := map[string]int{}
	for _, task := range x.a.claim(t) {
		kinds[task.Kind]++
		if task.Kind == siteagent.TaskJobCancel {
			_ = json.Unmarshal(task.Payload, &p)
		}
	}
	if p.Key != "running-001" || p.BatchJobID != "4243" || kinds[siteagent.TaskJobCancel] != 1 || kinds[siteagent.TaskJobSubmit] != 1 {
		t.Fatalf("claimed %v; cancel %+v", kinds, p)
	}
}

// An agent that renews its session but is below the minimum version
// and cannot update counts as away: its jobs are held saying why, its
// error shows on the cluster, and its sessions lift nothing.
func TestSiteAgentAwayCannotUpdate(t *testing.T) {
	t.Parallel()
	x := newAwayFixture(t, func(c *SiteAgentConfig) { c.HoldAfter = time.Hour })
	h := x.f.server.Handler
	ctx := t.Context()
	h.siteAgent.MinVersion = "2.0.0"
	req := session(sessionA, "login.anvil.example.org")
	req.UpdateError = "the server has no agent build for linux-arm64 (it has: linux-amd64)\x07"
	if status, body := x.f.asAgent(t, x.a.access, http.MethodPost, siteagent.PathAgentSession, req); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	status, body := x.f.asUser(t, "alice", http.MethodGet, siteagent.PathClusters+"/anvil", nil)
	var c siteagent.Cluster
	_ = json.Unmarshal(body, &c)
	if status != http.StatusOK || c.Agent == nil || !strings.HasPrefix(c.Agent.UpdateError, "the server has no agent build") ||
		strings.ContainsRune(c.Agent.UpdateError, 0x07) {
		t.Fatalf("cluster: %d %s", status, body)
	}
	// The agent is seen, but its jobs have waited past the limit.
	if _, err := x.f.server.db.ExecContext(ctx, `UPDATE site_jobs SET updated_at = ?`, dbTime(time.Now().Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	h.holdAwaySiteJobs(ctx, time.Now())
	v := x.job(t, "queued-0001").view()
	if v.State != siteagent.JobHeld || !strings.Contains(v.Ad.HoldReason, "cannot update itself") ||
		!strings.Contains(v.Ad.HoldReason, "2.0.0") {
		t.Fatalf("held job: %s %q", v.State, v.Ad.HoldReason)
	}
	// Its renewals lift nothing: it can do no work.
	if status, _ := x.f.asAgent(t, x.a.access, http.MethodPost, siteagent.PathAgentSession, req); status != http.StatusOK {
		t.Fatal("renewal refused")
	}
	if j := x.job(t, "queued-0001"); j.State != siteagent.JobHeld {
		t.Fatal("an agent that cannot work lifted the hold")
	}
	// Once it updates, its session clears the error and lifts the holds.
	req.UpdateError = ""
	req.Platform.AgentVersion = "2.0.1"
	if status, _ := x.f.asAgent(t, x.a.access, http.MethodPost, siteagent.PathAgentSession, req); status != http.StatusOK {
		t.Fatal("renewal refused")
	}
	if j := x.job(t, "queued-0001"); j.State != siteagent.JobQueued {
		t.Fatalf("after the update: %s", j.State)
	}
	_, body = x.f.asUser(t, "alice", http.MethodGet, siteagent.PathClusters+"/anvil", nil)
	if strings.Contains(string(body), "update_error") {
		t.Fatalf("the update error stayed: %s", body)
	}
}

// The session's settings carry the cache limit and the input limit.
func TestSiteAgentSessionSettings(t *testing.T) {
	t.Parallel()
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) {
		c.CacheLimit = 512 << 20
		c.MaxInputBytes = 100 << 20
	})
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	status, body := f.asAgent(t, a.access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login.anvil.example.org"))
	var sr siteagent.SessionResponse
	_ = json.Unmarshal(body, &sr)
	if status != http.StatusOK || sr.Settings.CacheLimitBytes != 512<<20 || sr.Settings.MaxInputBytes != 100<<20 {
		t.Fatalf("settings: %d %s", status, body)
	}
}

func TestSiteAwaySweepEvery(t *testing.T) {
	t.Parallel()
	for in, want := range map[time.Duration]time.Duration{
		24 * time.Hour: 10 * time.Minute, time.Hour: 75 * time.Second, time.Minute: 10 * time.Second,
	} {
		if got := siteAwaySweepEvery(in); got != want {
			t.Errorf("siteAwaySweepEvery(%v) = %v, want %v", in, got, want)
		}
	}
}
