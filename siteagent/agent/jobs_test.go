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
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// noLimits lets every command run at once, so a test drives the cycles.
func noLimits() Limits {
	return Limits{SubmitBurst: 100, SubmitConcurrent: 100, SacctMaxJobs: 100, SstatMaxJobs: 100,
		CommandTimeout: 5 * time.Second, PauseMin: time.Second, PauseMax: time.Second}
}

// jobsServer is the server's side of the job endpoints, as far as the
// job manager uses them: status reports recorded, inputs that never
// come.
type jobsServer struct {
	srv *httptest.Server

	mu      sync.Mutex
	reports []siteagent.AgentJobUpdate
	forget  []string
}

func newJobsServer(t *testing.T) *jobsServer {
	s := &jobsServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+siteagent.PathAgentJobsStatus, func(w http.ResponseWriter, r *http.Request) {
		var rep siteagent.JobStatusReport
		_ = json.NewDecoder(r.Body).Decode(&rep)
		s.mu.Lock()
		s.reports = append(s.reports, rep.Jobs...)
		forget := s.forget
		s.mu.Unlock()
		writeJSON(w, 200, siteagent.JobStatusReportResponse{Accepted: len(rep.Jobs), Forget: forget})
	})
	mux.HandleFunc("GET "+siteagent.PathAgentJobs+"/{key}/inputs/{n}", func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // the access point never sends
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *jobsServer) client() *siteagent.Client {
	cl := siteagent.NewClient(s.srv.URL, s.srv.Client())
	cl.Tokens = siteagent.NewTokenSource(cl, nil, siteagent.Token{AccessToken: "access", Expiry: time.Now().Add(time.Hour)}, nil)
	return cl
}

func (s *jobsServer) updates() []siteagent.AgentJobUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]siteagent.AgentJobUpdate(nil), s.reports...)
}

func testManager(cl *siteagent.Client, r Runner, base string) *jobManager {
	return newJobManager(slog.New(slog.NewTextHandler(io.Discard, nil)), cl, "session-1", r, newLimiter(noLimits()), base, nil)
}

func submitTask(t *testing.T, key string, gen int, d siteagent.JobDescription) siteagent.Task {
	raw, err := json.Marshal(siteagent.JobSubmitTask{Key: key, Generation: gen, Description: d})
	if err != nil {
		t.Fatal(err)
	}
	return siteagent.Task{ID: "t-" + key, Kind: siteagent.TaskJobSubmit, Payload: raw, Attempt: 1,
		LeaseExpires: time.Now().Add(30 * time.Minute)}
}

func jobTask(kind, key string) siteagent.Task {
	raw, _ := json.Marshal(siteagent.JobTask{Key: key})
	return siteagent.Task{ID: "t-" + kind, Kind: kind, Payload: raw, Attempt: 1, LeaseExpires: time.Now().Add(5 * time.Minute)}
}

func sbatchRunner() *scriptRunner {
	n := 4241
	var mu sync.Mutex
	return &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		if name != "sbatch" {
			return "", "", nil
		}
		mu.Lock()
		defer mu.Unlock()
		n++
		return strconv.Itoa(n) + "\n", "", nil
	}}
}

func batchID(t *testing.T, res siteagent.TaskResult) string {
	t.Helper()
	if !res.OK {
		t.Fatalf("task failed: %s", res.Error)
	}
	var r siteagent.JobSubmitResult
	_ = json.Unmarshal(res.Data, &r)
	return r.BatchJobID
}

// A submit repeated for a generation already submitted returns the
// batch id recorded in the job's directory, in this process or
// another; a new generation submits again.
func TestSubmitIdempotentByMarker(t *testing.T) {
	base := t.TempDir()
	r := sbatchRunner()
	m := testManager(nil, r, base)
	ctx := t.Context()
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\necho hi > out\n", Outputs: siteagent.OutputSpec{Files: []string{"out"}},
		Batch: siteagent.BatchDirectives{Queue: "normal", WalltimeMinutes: 5}}

	first := batchID(t, m.handle(ctx, submitTask(t, "job-key-0001", 1, desc)))
	if first != "4242" {
		t.Fatalf("batch id %q", first)
	}
	if again := batchID(t, m.handle(ctx, submitTask(t, "job-key-0001", 1, desc))); again != first {
		t.Fatalf("a repeated submit returned %q", again)
	}
	other := testManager(nil, r, base) // another login node, the same filesystem
	if again := batchID(t, other.handle(ctx, submitTask(t, "job-key-0001", 1, desc))); again != first {
		t.Fatalf("another agent's repeated submit returned %q", again)
	}
	if n := len(r.callsOf("sbatch")); n != 1 {
		t.Fatalf("sbatch ran %d times", n)
	}
	args := r.callsOf("sbatch")[0]
	dir := filepath.Join(base, "job-key-0001")
	if args[len(args)-1] != filepath.Join(dir, siteagent.WrapperName) || !strings.Contains(strings.Join(args, " "), "--time=5") {
		t.Fatalf("sbatch arguments: %q", args)
	}
	st, err := os.Stat(filepath.Join(dir, siteagent.WrapperName))
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("wrapper: %v %v", st, err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, siteagent.WrapperName)) //nolint:gosec // the test's own directory
	if string(got) != desc.Wrapper {
		t.Fatalf("wrapper contents %q", got)
	}
	// Releasing a job whose batch job ended submits generation 2.
	if second := batchID(t, m.handle(ctx, submitTask(t, "job-key-0001", 2, desc))); second == first {
		t.Fatal("a new generation was not submitted again")
	}
	if n := len(r.callsOf("sbatch")); n != 2 {
		t.Fatalf("sbatch ran %d times after a new generation", n)
	}
	if keys := m.trackedKeys(); len(keys) != 1 {
		t.Fatalf("tracked %v", keys)
	}
}

// The job's record keeps the sbatch command line, as it ran.
func TestSubmitRecordsCommand(t *testing.T) {
	base := t.TempDir()
	r := sbatchRunner()
	m := testManager(nil, r, base)
	desc := siteagent.JobDescription{Wrapper: "x", Batch: siteagent.BatchDirectives{Queue: "debug", ExtraArgs: []string{"--qos=low"}}}
	batchID(t, m.handle(t.Context(), submitTask(t, "job-key-0009", 1, desc)))
	raw, err := os.ReadFile(filepath.Join(base, "job-key-0009", recordName)) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	var rec jobRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	want := append([]string{"sbatch"}, r.callsOf("sbatch")[0]...)
	if !slices.Equal(rec.SubmitCommand, want) || !slices.Contains(want, "--qos=low") {
		t.Fatalf("recorded %q, ran %q", rec.SubmitCommand, want)
	}
}

// The agent checks the job itself: a URL that is not http or https is
// refused plainly, and a bad path never reaches the filesystem.
func TestSubmitRefusals(t *testing.T) {
	base := t.TempDir()
	r := sbatchRunner()
	m := testManager(nil, r, base)
	for _, c := range []struct {
		d    siteagent.JobDescription
		want string
	}{
		{siteagent.JobDescription{Wrapper: "x", Inputs: []siteagent.InputFile{{Name: "ref.fa", URL: "ftp://example.org/ref.fa"}}},
			"not an http or https URL"},
		{siteagent.JobDescription{Wrapper: "x", Inputs: []siteagent.InputFile{{Name: "../../.bashrc", Size: 1, SHA256: sum([]byte("x"))}}},
			"leaves the job's directory"},
		{siteagent.JobDescription{Wrapper: "x", Batch: siteagent.BatchDirectives{Queue: "a b"}}, "queue"},
	} {
		res := m.handle(t.Context(), submitTask(t, "job-key-0002", 1, c.d))
		if res.OK || !strings.Contains(res.Error, c.want) {
			t.Errorf("submit of %+v: %+v", c.d, res)
		}
	}
	if len(r.callsOf("sbatch")) != 0 {
		t.Fatal("a refused job reached sbatch")
	}
	if _, err := os.Stat(filepath.Join(base, "job-key-0002")); err == nil {
		t.Fatal("a refused job got a directory")
	}
}

// A cancel does not wait for a submit stuck on its inputs: it stops it.
func TestCancelStopsSubmit(t *testing.T) {
	s := newJobsServer(t)
	r := sbatchRunner()
	m := testManager(s.client(), r, t.TempDir())
	desc := siteagent.JobDescription{Wrapper: "x", Inputs: []siteagent.InputFile{{Name: "in", Size: 1, SHA256: sum([]byte("x"))}}}
	done := make(chan siteagent.TaskResult, 1)
	go func() { done <- m.handle(t.Context(), submitTask(t, "job-key-0003", 1, desc)) }()
	time.Sleep(200 * time.Millisecond)
	res := m.handle(t.Context(), jobTask(siteagent.TaskJobCancel, "job-key-0003"))
	if !res.OK {
		t.Fatalf("cancel: %+v", res)
	}
	select {
	case sub := <-done:
		if sub.OK {
			t.Fatalf("the stopped submit: %+v", sub)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the submit did not stop")
	}
	if len(r.callsOf("sbatch")) != 0 || len(r.callsOf("scancel")) != 0 {
		t.Fatalf("calls: %q", r.calls)
	}
}

// One status cycle: squeue for every tracked job, sacct for the ones
// that left, sstat for running ones, one report of what changed.
func TestStatusCycle(t *testing.T) { //nolint:gocyclo // one cycle after another, each checked
	s := newJobsServer(t)
	base := t.TempDir()
	var mu sync.Mutex
	queue := "501|RUNNING|None|c001\n502|PENDING|Priority|\n503|RUNNING|None|c003\n"
	acct := ""
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "squeue":
			return queue, "", nil
		case "sacct":
			return acct, "", nil
		case "sstat":
			return "501.batch|3145728\n", "", nil
		}
		return "", "", nil
	}}
	m := testManager(s.client(), r, base)
	for _, tr := range []*tracked{
		{key: "job-key-0501", batchID: "501", generation: 1, outputs: siteagent.OutputSpec{Stdout: "out", Files: []string{"result"}}},
		{key: "job-key-0502", batchID: "502", generation: 1},
		{key: "job-key-0503", batchID: "503", generation: 1, walltime: 30},
	} {
		m.track(tr)
	}
	ctx := t.Context()
	m.cycle(ctx)
	ups := s.updates()
	if len(ups) != 3 {
		t.Fatalf("first report: %+v", ups)
	}
	byKey := map[string]siteagent.AgentJobUpdate{}
	for _, u := range ups {
		byKey[u.Key] = u
	}
	if u := byKey["job-key-0501"]; u.State != siteagent.BatchRunning || u.Ad.JobStatus != 2 || u.Ad.WorkerNode != "c001" ||
		u.Ad.ResidentSetSize != 3072 || u.Ad.BatchJobID != "501" {
		t.Fatalf("running job: %+v", u)
	}
	if u := byKey["job-key-0502"]; u.State != siteagent.BatchQueued || u.Ad.JobStatus != 1 {
		t.Fatalf("queued job: %+v", u)
	}
	// Nothing changed: nothing is reported.
	m.cycle(ctx)
	if n := len(s.updates()); n != 3 {
		t.Fatalf("an unchanged cycle reported %d more", n-3)
	}

	// 501 finishes with an exit status and its outputs; 503 runs out of
	// time; 502 is held.
	dir := filepath.Join(base, "job-key-0501")
	_ = os.MkdirAll(dir, 0o700)
	for name, content := range map[string]string{siteagent.ExitStatusName: "0\n", "out": "hello\n", "result": "42\n"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	}
	mu.Lock()
	queue = "502|PENDING|JobHeldAdmin|\n"
	acct = "501|COMPLETED|0:0|00:01:00|00:00:30|00:00:01||1|1000M|c001\n" +
		"503|TIMEOUT|0:0|00:30:00|00:29:00|00:00:01||1|1000M|c003\n"
	mu.Unlock()
	m.cycle(ctx)
	ups = s.updates()[3:]
	byKey = map[string]siteagent.AgentJobUpdate{}
	for _, u := range ups {
		byKey[u.Key] = u
	}
	u := byKey["job-key-0501"]
	if u.State != siteagent.BatchFinished || u.Ad.ExitCode == nil || *u.Ad.ExitCode != 0 || len(u.Outputs) != 2 ||
		u.Outputs[1].Name != "result" || u.Outputs[1].SHA256 != sum([]byte("42\n")) || u.Ad.ResidentSetSize != 3072 {
		t.Fatalf("finished job: %+v", u)
	}
	if u := byKey["job-key-0503"]; u.State != siteagent.BatchStopped || u.Ad.HoldReasonCode != 47 ||
		!strings.Contains(u.Ad.HoldReason, "30 minutes") {
		t.Fatalf("timed out job: %+v", u)
	}
	if u := byKey["job-key-0502"]; u.State != siteagent.BatchHeld || u.Ad.HoldReason != "Slurm holds the job (JobHeldAdmin)." {
		t.Fatalf("held job: %+v", u)
	}
	// Jobs whose end the server has are not tracked any more; one the
	// server says to forget goes too.
	if keys := m.trackedKeys(); len(keys) != 1 || keys[0] != "job-key-0502" {
		t.Fatalf("tracked after the ends: %v", keys)
	}
	s.mu.Lock()
	s.forget = []string{"job-key-0502"}
	s.mu.Unlock()
	mu.Lock()
	queue = "502|PENDING|Priority|\n"
	mu.Unlock()
	m.cycle(ctx)
	if keys := m.trackedKeys(); len(keys) != 0 {
		t.Fatalf("tracked after forget: %v", keys)
	}
	if calls := r.callsOf("squeue"); len(calls) != 4 || !strings.Contains(strings.Join(calls[0], " "), "--me -a --states=all --jobs=501,502,503") {
		t.Fatalf("squeue calls: %q", calls)
	}
}

// A job that left the queue with no accounting record is decided from
// its directory after sacct has had its tries.
func TestStatusWithoutAccounting(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	r := &scriptRunner{} // squeue and sacct know nothing
	m := testManager(s.client(), r, base)
	_ = os.MkdirAll(filepath.Join(base, "job-key-0601"), 0o700)
	_ = os.WriteFile(filepath.Join(base, "job-key-0601", siteagent.ExitStatusName), []byte("2\n"), 0o600)
	m.track(&tracked{key: "job-key-0601", batchID: "601", generation: 1})
	for i := range sacctTries {
		if keys := m.trackedKeys(); len(keys) != 1 {
			t.Fatalf("decided after %d sacct tries", i)
		}
		m.cycle(t.Context())
	}
	ups := s.updates()
	last := ups[len(ups)-1]
	if last.State != siteagent.BatchFinished || last.Ad.ExitCode == nil || *last.Ad.ExitCode != 2 {
		t.Fatalf("decided as %+v", last)
	}
	if n := len(r.callsOf("sacct")); n != sacctTries {
		t.Fatalf("sacct ran %d times", n)
	}
}

// At a site with no accounting, sacct says so: the agent stops asking
// and judges each job's end at once from the state squeue last showed
// (with --states=all, an ended job stays listed for a while) and the
// job's directory.
func TestStatusNoAccountingStorage(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	var mu sync.Mutex
	squeue := "701|RUNNING|None|c001\n702|PENDING|Priority|\n"
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "squeue":
			return squeue, "", nil
		case "sacct":
			return "", "sacct: error: Slurm accounting storage is disabled\n", errors.New("exit status 1")
		}
		return "", "", nil
	}}
	m := testManager(s.client(), r, base)
	m.track(&tracked{key: "job-key-0701", batchID: "701", generation: 1, walltime: 5})
	m.track(&tracked{key: "job-key-0702", batchID: "702", generation: 1})
	_ = os.MkdirAll(filepath.Join(base, "job-key-0702"), 0o700)
	_ = os.WriteFile(filepath.Join(base, "job-key-0702", siteagent.ExitStatusName), []byte("0\n"), 0o600)
	m.cycle(t.Context())

	// 701 ran out of time and shows so; 702 ran and left the queue.
	mu.Lock()
	squeue = "701|TIMEOUT|TimeLimit|c001\n"
	mu.Unlock()
	m.cycle(t.Context())
	m.cycle(t.Context())
	byKey := map[string]siteagent.AgentJobUpdate{}
	for _, u := range s.updates() {
		byKey[u.Key] = u
	}
	if u := byKey["job-key-0701"]; u.State != siteagent.BatchStopped || u.Ad.HoldReasonCode != siteagent.HoldCodeJobExecuteExceeded ||
		!strings.Contains(u.Ad.HoldReason, "batch_runtime of 5 minutes") {
		t.Fatalf("701: %+v", u)
	}
	if u := byKey["job-key-0702"]; u.State != siteagent.BatchFinished || u.Ad.ExitCode == nil || *u.Ad.ExitCode != 0 {
		t.Fatalf("702: %+v", u)
	}
	if n := len(r.callsOf("sacct")); n != 1 {
		t.Fatalf("sacct ran %d times; once tells the agent there is no accounting", n)
	}
	if !m.noAccounting.Load() || len(m.trackedKeys()) != 0 {
		t.Fatalf("no accounting %v, still tracking %v", m.noAccounting.Load(), m.trackedKeys())
	}
}
