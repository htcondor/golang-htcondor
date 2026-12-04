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

//go:build unix

package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
)

// jobsE2E is the real agent, with a fake Slurm that runs jobs on this
// machine, against the real server, driven through the job endpoints as
// the GAHP will drive them.
type jobsE2E struct {
	f       *siteAgentFixture
	owner   string
	slurm   *fakeSlurm
	logs    *lockedBuffer
	store   *agent.CredStore
	jobsDir string
	// cacheDir is the agents' input cache: login nodes share $HOME.
	cacheDir string
	gahp     *siteagent.UserClient

	// files are the GAHP's manifests: what it will send for each
	// input, by job key.
	mu    sync.Mutex
	files map[string][][]byte
	sent  map[string]int
}

func fastLimits() agent.Limits {
	return agent.Limits{
		ProbeInterval:    10 * time.Minute,
		SubmitInterval:   10 * time.Millisecond,
		SubmitBurst:      5,
		SubmitConcurrent: 2,
		SqueueInterval:   200 * time.Millisecond,
		SacctInterval:    200 * time.Millisecond,
		SacctMaxJobs:     100,
		SstatInterval:    500 * time.Millisecond,
		SstatMaxJobs:     100,
		ControlInterval:  50 * time.Millisecond,
		CommandTimeout:   10 * time.Second,
		PauseMin:         time.Second,
		PauseMax:         2 * time.Second,
	}
}

func newJobsE2E(t *testing.T, mutate func(*SiteAgentConfig)) *jobsE2E {
	t.Helper()
	return newJobsE2EFor(t, "alice", newSiteAgentFixture(t, func(c *SiteAgentConfig) {
		c.ClaimWait = time.Second
		c.Lease = 2 * time.Second
		if mutate != nil {
			mutate(c)
		}
	}))
}

// newJobsE2EFor is the story for owner, on a server made elsewhere.
func newJobsE2EFor(t *testing.T, owner string, f *siteAgentFixture) *jobsE2E {
	t.Helper()
	f.server.oauth2Provider.UpdateIssuer(f.ts.URL)
	sid, _, err := f.server.sessionStore.Create(owner, []string{"users"})
	if err != nil {
		t.Fatal(err)
	}
	gahp := siteagent.NewUserClient(f.ts.URL, f.ts.Client(), func(r *http.Request) {
		r.Header.Set("Origin", f.ts.URL)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	})
	return &jobsE2E{
		f: f, owner: owner, slurm: newFakeSlurm(t), logs: &lockedBuffer{},
		store:    &agent.CredStore{Path: filepath.Join(t.TempDir(), "credentials.json")},
		jobsDir:  filepath.Join(t.TempDir(), "jobs"),
		cacheDir: filepath.Join(t.TempDir(), "cache"),
		gahp:     gahp,
		files:    map[string][][]byte{},
		sent:     map[string]int{},
	}
}

// agentConfig is one login node's agent.
func (e *jobsE2E) agentConfig(t *testing.T, host string) agent.Config {
	server, err := agent.NormalizeServer(e.f.ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	return agent.Config{
		Server:     server,
		Store:      e.store,
		HTTPClient: e.f.ts.Client(),
		Prober: &agent.Prober{
			Runner:    e.slurm,
			LookupEnv: func(string) (string, bool) { return "", false },
			ReadFile:  func(string) ([]byte, error) { return nil, os.ErrNotExist },
			Hostname:  func() (string, error) { return host, nil },
			UserName:  func() string { return "x-alice" },
			Version:   "1.0.0",
		},
		SlurmRunner: e.slurm,
		Limiter:     agent.NewTestingLimiter(fastLimits()),
		JobsDir:     e.jobsDir,
		CacheDir:    e.cacheDir,
		StateDir:    t.TempDir(),
		Logger:      slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

// enroll signs the agent in, approved by its owner as cluster anvil.
func (e *jobsE2E) enroll(ctx context.Context, t *testing.T, cfg agent.Config) *agent.EnrollResult {
	t.Helper()
	approved := make(chan error, 1)
	go func() {
		db := e.f.server.oauth2Provider.GetStorage().GetDB()
		for ctx.Err() == nil {
			var code string
			err := db.QueryRowContext(ctx,
				`SELECT user_code FROM oauth2_device_codes WHERE client_id = ? AND status = 'pending'`,
				siteagent.ClientID).Scan(&code)
			if errors.Is(err, sql.ErrNoRows) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if err != nil {
				approved <- err
				return
			}
			status, body := e.f.asUser(t, e.owner, http.MethodPost, siteagent.PathEnrollments+"/"+code,
				siteagent.EnrollmentDecision{Action: "approve", Cluster: "anvil"})
			if status != http.StatusOK {
				approved <- errors.New("approve: " + string(body))
				return
			}
			approved <- nil
			return
		}
	}()
	res, err := agent.Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("enroll: %v\nlog:\n%s", err, e.logs.String())
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	return res
}

// run starts an agent and returns a function that stops it and waits.
func (e *jobsE2E) run(ctx context.Context, t *testing.T, cfg agent.Config, sessionID string) func() {
	t.Helper()
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- agent.Run(rctx, cfg, sessionID) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("run: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Error("the agent did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// serveInputs is the GAHP's wanted loop: it sends each input an agent
// asks for, after checking it against the job's own manifest.
func (e *jobsE2E) serveInputs(ctx context.Context, t *testing.T) {
	for ctx.Err() == nil {
		wanted, err := e.gahp.Wanted(ctx, 5*time.Second)
		if err != nil {
			if ctx.Err() == nil {
				t.Errorf("wanted: %v", err)
			}
			return
		}
		for _, w := range wanted {
			e.mu.Lock()
			files := e.files[w.Key]
			e.mu.Unlock()
			if w.Cluster != "anvil" || w.N < 0 || w.N >= len(files) {
				t.Errorf("asked for an input not in the manifest: %+v", w)
				continue
			}
			body := files[w.N]
			if int64(len(body)) != w.Size || digest(body) != w.SHA256 {
				t.Errorf("asked for %+v, which does not match the manifest", w)
				continue
			}
			if err := e.gahp.SendInput(ctx, w, bytes.NewReader(body)); err != nil {
				t.Errorf("send input %s/%d: %v", w.Key, w.N, err)
				continue
			}
			e.mu.Lock()
			e.sent[w.Key]++
			e.mu.Unlock()
		}
	}
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// describe makes a job description whose inputs are files, and records
// them as the GAHP's manifest.
func (e *jobsE2E) describe(key, wrapper string, inputs []siteagent.InputFile, contents [][]byte,
	outputs siteagent.OutputSpec, batch siteagent.BatchDirectives) siteagent.JobDescription {
	for i := range inputs {
		inputs[i].Size = int64(len(contents[i]))
		inputs[i].SHA256 = digest(contents[i])
	}
	e.mu.Lock()
	e.files[key] = contents
	e.mu.Unlock()
	return siteagent.JobDescription{Wrapper: wrapper, Inputs: inputs, Outputs: outputs, Batch: batch}
}

// wrapperFor is a job wrapper as the GAHP writes it: run the job, keep
// its exit code, exit 0.
func wrapperFor(command string) string {
	return "#!/bin/sh\ncd \"$(dirname \"$0\")\" || exit 1\nrm -f .htcondor_exit_status\n" +
		command + " </dev/null >_condor_stdout 2>_condor_stderr\n" +
		"rc=$?\necho \"$rc\" > .htcondor_exit_status\nexit 0\n"
}

// waitFor polls a job until cond holds.
func (e *jobsE2E) waitFor(ctx context.Context, t *testing.T, key string, what string, cond func(*siteagent.JobView) bool) *siteagent.JobView {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		v, err := e.gahp.Job(ctx, "anvil", key)
		if err != nil {
			t.Fatalf("read job %s: %v", key, err)
		}
		if cond(v) {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s is not %s after 45s: %+v\nagent log:\n%s", key, what, v, e.logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func inState(states ...string) func(*siteagent.JobView) bool {
	return func(v *siteagent.JobView) bool { return slices.Contains(states, v.State) }
}

// fetchOutputs reads every output of a finished job, as the GAHP does
// into the job's Iwd, checking each against its listing.
func (e *jobsE2E) fetchOutputs(ctx context.Context, t *testing.T, v *siteagent.JobView) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, o := range v.Outputs {
		body, size, err := e.gahp.FetchOutput(ctx, "anvil", v.Key, o.N)
		if err != nil {
			t.Fatalf("fetch output %d (%s): %v", o.N, o.Name, err)
		}
		raw, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil {
			t.Fatalf("read output %s: %v", o.Name, err)
		}
		if size != o.Size || int64(len(raw)) != o.Size || digest(raw) != o.SHA256 {
			t.Fatalf("output %s: %d bytes (header %d), listed %d with %s", o.Name, len(raw), size, o.Size, o.SHA256)
		}
		got[o.Name] = string(raw)
	}
	return got
}

func (e *jobsE2E) jobDirExists(key string) bool {
	_, err := os.Stat(filepath.Join(e.jobsDir, key))
	return err == nil
}

// The real agent runs remote jobs against the real server, with a
// fake Slurm that runs each job here: a job with inputs, outputs and
// stdout; one that runs out of walltime; one cancelled; and one whose
// agent stops mid-job and whose cluster another agent takes over.
func TestSiteAgentJobsEndToEnd(t *testing.T) { //nolint:gocyclo // one story, step by step
	e := newJobsE2E(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()

	cfg := e.agentConfig(t, "login03.anvil.rcac.purdue.edu")
	res := e.enroll(ctx, t, cfg)
	stopFirst := e.run(ctx, t, cfg, res.SessionID)
	gctx, stopGAHP := context.WithCancel(ctx)
	var gahpDone sync.WaitGroup
	gahpDone.Add(1)
	go func() {
		defer gahpDone.Done()
		e.serveInputs(gctx, t)
	}()
	defer gahpDone.Wait()
	defer stopGAHP()

	t.Run("hello world", func(t *testing.T) {
		script := []byte("#!/bin/sh\necho \"hello from the cluster with $1\"\n" +
			"tr a-z A-Z < data/input.txt > output.txt\necho 'a warning' >&2\nexit 3\n")
		input := []byte("some input\n")
		desc := e.describe("hello-world-1",
			wrapperFor("./hello.sh 'an argument'"),
			[]siteagent.InputFile{{Name: "hello.sh", Mode: 0o755}, {Name: "data/input.txt"}},
			[][]byte{script, input},
			siteagent.OutputSpec{Stdout: "_condor_stdout", Stderr: "_condor_stderr", Files: []string{"output.txt"}},
			siteagent.BatchDirectives{Queue: "normal", Project: "abc123", CPUsPerNode: 1, MemoryMB: 1000, WalltimeMinutes: 10})

		v, err := e.gahp.CreateJob(ctx, "anvil", "hello-world-1", desc, 30*time.Second)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if v.State != siteagent.JobQueued && v.State != siteagent.JobRunning && v.State != siteagent.JobFinished {
			t.Fatalf("after the submit wait: %+v\nlog:\n%s", v, e.logs.String())
		}
		if v.Ad.BatchJobID == "" || v.ID != "site/anvil/hello-world-1" {
			t.Fatalf("submitted job: %+v", v)
		}
		// Creating it again is the same job.
		again, err := e.gahp.CreateJob(ctx, "anvil", "hello-world-1", desc, 0)
		if err != nil || again.Ad.BatchJobID != v.Ad.BatchJobID {
			t.Fatalf("create again: %+v %v", again, err)
		}

		v = e.waitFor(ctx, t, "hello-world-1", "finished", inState(siteagent.JobFinished))
		if v.Ad.JobStatus != siteagent.StatusRunning {
			t.Fatalf("a finished job whose outputs are not fetched reports %d", v.Ad.JobStatus)
		}
		names := []string{}
		for _, o := range v.Outputs {
			names = append(names, o.Name)
		}
		if !slices.Equal(names, []string{"_condor_stdout", "_condor_stderr", "output.txt"}) {
			t.Fatalf("outputs %v", names)
		}
		got := e.fetchOutputs(ctx, t, v)
		if got["output.txt"] != "SOME INPUT\n" || got["_condor_stdout"] != "hello from the cluster with an argument\n" ||
			got["_condor_stderr"] != "a warning\n" {
			t.Fatalf("outputs: %q", got)
		}
		v = e.waitFor(ctx, t, "hello-world-1", "completed", inState(siteagent.JobCompleted))
		ad := v.Ad
		if ad.JobStatus != siteagent.StatusCompleted || ad.ExitCode == nil || *ad.ExitCode != 3 ||
			ad.ExitBySignal == nil || *ad.ExitBySignal || ad.UserCPU == nil || *ad.UserCPU <= 0 || ad.CpusProvisioned != 1 ||
			ad.MemoryProvisioned != 1000 || ad.ResidentSetSize != 51200 || ad.WorkerNode != "fake-node-1" {
			t.Fatalf("completed ad: %+v", ad)
		}
		// The inputs went once each, and the job ran under the agent's
		// arguments, not a shell's.
		e.mu.Lock()
		sent := e.sent["hello-world-1"]
		e.mu.Unlock()
		if sent != 2 {
			t.Fatalf("%d inputs sent, want 2", sent)
		}

		dv, err := e.gahp.DeleteJob(ctx, "anvil", "hello-world-1", 10*time.Second)
		if err != nil || dv == nil {
			t.Fatalf("delete: %+v %v", dv, err)
		}
		v = e.waitFor(ctx, t, "hello-world-1", "cleaned", inState(siteagent.JobCleaned))
		if v.Ad.JobStatus != siteagent.StatusCompleted || e.jobDirExists("hello-world-1") {
			t.Fatalf("after clean-up: %+v, directory there: %v", v.Ad, e.jobDirExists("hello-world-1"))
		}
	})

	t.Run("cache and URL inputs", func(t *testing.T) {
		var mu sync.Mutex
		var agents []string
		web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			agents = append(agents, r.UserAgent())
			mu.Unlock()
			_, _ = io.WriteString(w, "from the web\n")
		}))
		defer web.Close()
		data := bytes.Repeat([]byte("a large reference file, the same for both jobs\n"), 2000)
		for i, key := range []string{"cache-first", "cache-second"} {
			inputs := []siteagent.InputFile{{Name: "data.txt"}}
			contents := [][]byte{data}
			command := "sh -c 'wc -l < data.txt > count.txt'"
			if i == 1 {
				// The second job also has a URL input, which the agent
				// fetches itself.
				inputs = append(inputs, siteagent.InputFile{Name: "web.txt", URL: web.URL + "/web.txt"})
				contents = append(contents, nil)
				command = "sh -c 'wc -l < data.txt > count.txt; cp web.txt copy.txt'"
			}
			desc := e.describe(key, wrapperFor(command), inputs[:1], contents[:1],
				siteagent.OutputSpec{NewFiles: true}, siteagent.BatchDirectives{})
			desc.Inputs = inputs
			if _, err := e.gahp.CreateJob(ctx, "anvil", key, desc, 30*time.Second); err != nil {
				t.Fatalf("create %s: %v", key, err)
			}
			v := e.waitFor(ctx, t, key, "finished", inState(siteagent.JobFinished))
			got := e.fetchOutputs(ctx, t, v)
			if strings.TrimSpace(got["count.txt"]) != "2000" {
				t.Fatalf("%s outputs: %q", key, got)
			}
			if i == 1 && got["copy.txt"] != "from the web\n" {
				t.Fatalf("the URL input: %q", got)
			}
			e.waitFor(ctx, t, key, "completed", inState(siteagent.JobCompleted))
		}
		e.mu.Lock()
		first, second := e.sent["cache-first"], e.sent["cache-second"]
		e.mu.Unlock()
		if first != 1 || second != 0 {
			t.Fatalf("inputs sent: %d for the first job, %d for the second; the second's comes from the cache", first, second)
		}
		if !strings.Contains(e.logs.String(), "input taken from the cache") {
			t.Fatalf("no cache hit logged:\n%s", e.logs.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(agents) != 1 || !strings.HasPrefix(agents[0], "htcondor-site-agent/") {
			t.Fatalf("URL requests: %q", agents)
		}
	})

	t.Run("walltime", func(t *testing.T) {
		desc := e.describe("too-slow-01", wrapperFor("sleep 30"), nil, nil,
			siteagent.OutputSpec{Stdout: "_condor_stdout"},
			siteagent.BatchDirectives{WalltimeMinutes: 1})
		if _, err := e.gahp.CreateJob(ctx, "anvil", "too-slow-01", desc, 30*time.Second); err != nil {
			t.Fatalf("create: %v", err)
		}
		v := e.waitFor(ctx, t, "too-slow-01", "held", inState(siteagent.JobHeld))
		if v.Ad.JobStatus != siteagent.StatusHeld || v.Ad.HoldReasonCode != siteagent.HoldCodeJobExecuteExceeded ||
			!strings.Contains(v.Ad.HoldReason, "batch_runtime of 1 minute") || !strings.Contains(v.Ad.HoldReason, "TIMEOUT") {
			t.Fatalf("held ad: %+v", v.Ad)
		}
		if v.Ad.ExitCode != nil {
			t.Fatalf("a job Slurm stopped for its walltime reports exit code %d", *v.Ad.ExitCode)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		desc := e.describe("cancel-me-1", wrapperFor("sleep 60"), nil, nil, siteagent.OutputSpec{}, siteagent.BatchDirectives{})
		v, err := e.gahp.CreateJob(ctx, "anvil", "cancel-me-1", desc, 30*time.Second)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		batchID := v.Ad.BatchJobID
		e.waitFor(ctx, t, "cancel-me-1", "running", inState(siteagent.JobRunning))
		dv, err := e.gahp.DeleteJob(ctx, "anvil", "cancel-me-1", 20*time.Second)
		if err != nil || dv == nil || (dv.State != siteagent.JobCleaning && dv.State != siteagent.JobCleaned) {
			t.Fatalf("cancel: %+v %v\nlog:\n%s", dv, err, e.logs.String())
		}
		if st := e.slurm.state(batchID); st != "CANCELLED" {
			t.Fatalf("the batch job is %s after the cancel", st)
		}
		v = e.waitFor(ctx, t, "cancel-me-1", "cleaned", inState(siteagent.JobCleaned))
		if v.Ad.JobStatus != siteagent.StatusRemoved || e.jobDirExists("cancel-me-1") {
			t.Fatalf("after the cancel: %+v", v)
		}
	})

	t.Run("another login node takes over", func(t *testing.T) {
		desc := e.describe("survivor-1", wrapperFor("sh -c 'sleep 3; echo done > out.txt'"), nil, nil,
			siteagent.OutputSpec{Files: []string{"out.txt"}}, siteagent.BatchDirectives{})
		if _, err := e.gahp.CreateJob(ctx, "anvil", "survivor-1", desc, 30*time.Second); err != nil {
			t.Fatalf("create: %v", err)
		}
		e.waitFor(ctx, t, "survivor-1", "running", inState(siteagent.JobRunning))
		stopFirst()
		// The first agent held the lease; the second takes the cluster
		// once it lapses.
		time.Sleep(2500 * time.Millisecond)
		before := len(e.logs.String())
		second := e.agentConfig(t, "login04.anvil.rcac.purdue.edu")
		e.run(ctx, t, second, "")
		v := e.waitFor(ctx, t, "survivor-1", "finished", inState(siteagent.JobFinished))
		if got := e.fetchOutputs(ctx, t, v); got["out.txt"] != "done\n" {
			t.Fatalf("outputs after the takeover: %q", got)
		}
		e.waitFor(ctx, t, "survivor-1", "completed", inState(siteagent.JobCompleted))
		if !strings.Contains(e.logs.String()[before:], "tracking the cluster's jobs") {
			t.Fatalf("the second agent did not resume tracking:\n%s", e.logs.String()[before:])
		}
		c, _ := e.f.server.siteAgents().get(ctx, "alice", "anvil")
		if c.AgentHost != "login04.anvil.rcac.purdue.edu" {
			t.Fatalf("the cluster's agent is on %s", c.AgentHost)
		}
	})

	if e.slurm.callsOf("sbatch") != 6 {
		t.Errorf("sbatch ran %d times for 6 jobs", e.slurm.callsOf("sbatch"))
	}
	if strings.Contains(e.logs.String(), "eyJ") {
		t.Error("the agent logged something token-shaped")
	}
}
