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
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// fakeProcs is a process table the test runs: started processes stay
// alive until the test ends them.
type fakeProcs struct {
	mu       sync.Mutex
	next     int
	live     map[int]bool
	env      map[int][]string
	signals  []string
	failNext error
}

func newFakeProcs() *fakeProcs {
	return &fakeProcs{next: 100, live: map[int]bool{}, env: map[int][]string{}}
}

func (f *fakeProcs) start(_ string, env []string) (int, int, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return 0, 0, 0, err
	}
	f.next += 2
	pid := f.next
	f.live[pid] = true
	f.env[pid] = env
	return pid, pid - 1, uint64(pid) * 10, nil //nolint:gosec // a small positive test pid
}

func (f *fakeProcs) alive(pid int, ticks uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live[pid] && ticks == uint64(pid)*10 //nolint:gosec // a small positive test pid
}

func (f *fakeProcs) signal(pgid int, sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signals = append(f.signals, sig.String()+":"+strconv.Itoa(pgid))
	if sig == syscall.SIGKILL {
		delete(f.live, pgid+1)
	}
	return nil
}

func (f *fakeProcs) rss(int) int64 { return 0 }

func (f *fakeProcs) exit(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, pid)
}

func (f *fakeProcs) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.signals)
}

// testLocalHost is a local batch system of 8 cores, 16 GB and 2 GPUs,
// on a clock the test moves.
func testLocalHost(t *testing.T) (*localHost, *fakeProcs, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	procs := newFakeProcs()
	h := newLocalHost(t.TempDir(), "box.example.edu", slog.New(slog.NewTextHandler(io.Discard, nil)),
		func() localCapacity { return localCapacity{CPUs: 8, MemoryMB: 16384, GPUs: 2} })
	h.procs = procs
	h.now = func() time.Time { return now }
	h.environ = func() []string { return []string{"PATH=/usr/bin", "SLURM_JOB_ID=9", "CUDA_VISIBLE_DEVICES=0,1,2"} }
	return h, procs, &now
}

func localSubmit(t *testing.T, h *localHost, key string, d siteagent.BatchDirectives) string {
	t.Helper()
	j, err := h.request(d)
	if err != nil {
		t.Fatalf("request %s: %v", key, err)
	}
	j.Key, j.Generation, j.Dir = key, 1, t.TempDir()
	id, err := h.submit(j)
	if err != nil {
		t.Fatalf("submit %s: %v", key, err)
	}
	return id
}

func mustQueue(t *testing.T, h *localHost, ids []string) map[string]QueueEntry {
	t.Helper()
	q, err := h.queue(ids)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	return q
}

func mustAcct(t *testing.T, h *localHost, ids []string) map[string]Accounting {
	t.Helper()
	a, err := h.accounting(ids)
	if err != nil {
		t.Fatalf("accounting: %v", err)
	}
	return a
}

func states(h *localHost, ids ...string) []string {
	q, _ := h.queue(ids)
	out := make([]string, len(ids))
	for i, id := range ids {
		if e, ok := q[id]; ok {
			out[i] = e.State
		} else {
			out[i] = "gone"
		}
	}
	return out
}

// Jobs start in submit order while the host has room; one that does not
// fit waits, and so does every job behind it, until a job ends.
func TestLocalStartsInOrderAsRoomAllows(t *testing.T) {
	h, procs, _ := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 6})
	b := localSubmit(t, h, "job-b", siteagent.BatchDirectives{CPUsPerNode: 4})
	c := localSubmit(t, h, "job-c", siteagent.BatchDirectives{CPUsPerNode: 1})
	if got := states(h, a, b, c); !slices.Equal(got, []string{"RUNNING", "PENDING", "PENDING"}) {
		t.Fatalf("after submit: %v (c fits, but waits behind b)", got)
	}
	procs.exit(h.jobs[a].PID)
	if got := states(h, a, b, c); !slices.Equal(got, []string{"gone", "RUNNING", "RUNNING"}) {
		t.Fatalf("after a ended: %v", got)
	}
	acct := mustAcct(t, h, []string{a})
	if acct[a].State != localLost || acct[a].NodeList != "box.example.edu" || acct[a].AllocCPUs != 6 {
		t.Fatalf("a ended with no exit status: %+v", acct[a])
	}
}

// A job that asks for more than the host has is refused at the submit,
// where the refusal reaches the person, rather than waiting forever.
func TestLocalRefusesWhatTheHostCannotRun(t *testing.T) {
	h, _, _ := testLocalHost(t)
	for _, c := range []struct {
		d    siteagent.BatchDirectives
		want string
	}{
		{siteagent.BatchDirectives{CPUsPerNode: 9}, "asks for 9 cores, and this host has 8"},
		{siteagent.BatchDirectives{MemoryMB: 20000}, "this host has 16384 MB"},
		{siteagent.BatchDirectives{GPUs: 3}, "asks for 3 GPUs"},
		{siteagent.BatchDirectives{Nodes: 2}, "asks for 2 nodes"},
	} {
		if _, err := h.request(c.d); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.d, err, c.want)
		}
	}
	j, err := h.request(siteagent.BatchDirectives{WholeNode: true})
	if err != nil || j.CPUs != 8 || j.MemoryMB != 16384 || j.GPUs != 2 {
		t.Fatalf("whole node: %+v %v", j, err)
	}
	if _, err := (localBackend{h}).prepare(t.Context(), nil, "/d", "k", 1,
		&siteagent.JobDescription{Batch: siteagent.BatchDirectives{ExtraArgs: []string{"--qos=x"}}}); err == nil ||
		!strings.Contains(err.Error(), "batch_extra_submit_args") {
		t.Fatalf("extra args: %v", err)
	}
}

// A job is given GPUs of its own, and sees only those; it never sees a
// batch system's variables from the agent's environment.
func TestLocalGivesGPUsAndAClearEnvironment(t *testing.T) {
	h, procs, _ := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1, GPUs: 1})
	b := localSubmit(t, h, "job-b", siteagent.BatchDirectives{CPUsPerNode: 1, GPUs: 1})
	c := localSubmit(t, h, "job-c", siteagent.BatchDirectives{CPUsPerNode: 1})
	envOf := func(id string) []string { return procs.env[h.jobs[id].PID] }
	if !slices.Contains(envOf(a), "CUDA_VISIBLE_DEVICES=0") || !slices.Contains(envOf(b), "CUDA_VISIBLE_DEVICES=1") ||
		!slices.Contains(envOf(c), "CUDA_VISIBLE_DEVICES=") {
		t.Fatalf("GPUs: a %v, b %v, c %v", envOf(a), envOf(b), envOf(c))
	}
	for _, kv := range envOf(a) {
		if strings.HasPrefix(kv, "SLURM_") || kv == "CUDA_VISIBLE_DEVICES=0,1,2" {
			t.Fatalf("the agent's own %q reached the job", kv)
		}
	}
	if !slices.Contains(envOf(a), "HTCONDOR_SITE_AGENT_JOB_ID="+a) {
		t.Fatalf("no job id: %v", envOf(a))
	}
	d := localSubmit(t, h, "job-d", siteagent.BatchDirectives{CPUsPerNode: 1, GPUs: 1})
	if got := states(h, d); got[0] != "PENDING" {
		t.Fatalf("a third GPU job on two GPUs: %v", got)
	}
	procs.exit(h.jobs[a].PID)
	mustQueue(t, h, []string{a})
	if got := envOf(d); !slices.Contains(got, "CUDA_VISIBLE_DEVICES=0") {
		t.Fatalf("d after a: %v", got)
	}
}

// At its time limit a job is sent SIGTERM, and SIGKILL after its grace;
// it ends as TIMEOUT, held as running past its limit, by the agent.
func TestLocalTimeLimit(t *testing.T) {
	h, procs, now := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1, WalltimeMinutes: 60})
	pgid := h.jobs[a].PGID
	*now = now.Add(59 * time.Minute)
	mustQueue(t, h, []string{a})
	if len(procs.sent()) != 0 {
		t.Fatalf("signalled before its limit: %v", procs.sent())
	}
	*now = now.Add(time.Minute)
	mustQueue(t, h, []string{a})
	if got := procs.sent(); !slices.Equal(got, []string{"terminated:" + strconv.Itoa(pgid)}) {
		t.Fatalf("at the limit: %v", got)
	}
	*now = now.Add(localKillGrace)
	if got := states(h, a); got[0] != "RUNNING" {
		t.Fatalf("still stopping: %v", got)
	}
	if got := procs.sent(); len(got) != 2 || got[1] != "killed:"+strconv.Itoa(pgid) {
		t.Fatalf("after its grace: %v", got)
	}
	if got := states(h, a); got[0] != "gone" {
		t.Fatalf("after the kill: %v", got)
	}
	acct := mustAcct(t, h, []string{a})[a]
	state, ad := (localBackend{h}).classifyEnd(EndFacts{Acct: &acct, WalltimeMinutes: 60})
	if state != siteagent.BatchStopped || !strings.Contains(ad.HoldReason, "Ran past its batch_runtime of 60 minutes; the site agent ended it (TIMEOUT)") {
		t.Fatalf("end: %s %+v", state, ad)
	}
}

// A job with no time limit runs until it ends or is cancelled.
func TestLocalNoTimeLimit(t *testing.T) {
	h, procs, now := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1})
	*now = now.Add(400 * 24 * time.Hour)
	if got := states(h, a); got[0] != "RUNNING" || len(procs.sent()) != 0 {
		t.Fatalf("a year on: %v %v", got, procs.sent())
	}
}

// A cancel ends a waiting job at once, and stops a running one.
func TestLocalCancel(t *testing.T) {
	h, procs, _ := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 8})
	b := localSubmit(t, h, "job-b", siteagent.BatchDirectives{CPUsPerNode: 8})
	be := localBackend{h}
	if err := be.control(t.Context(), ctlCancel, b); err != nil {
		t.Fatal(err)
	}
	if got := mustAcct(t, h, []string{b})[b]; got.State != "CANCELLED" {
		t.Fatalf("waiting job cancelled: %+v", got)
	}
	if err := be.control(t.Context(), ctlCancel, a); err != nil {
		t.Fatal(err)
	}
	if got := procs.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "terminated:") {
		t.Fatalf("running job cancelled: %v", got)
	}
	procs.exit(h.jobs[a].PID)
	if got := mustQueue(t, h, []string{a}); len(got) != 0 {
		t.Fatalf("still queued: %v", got)
	}
	acct := mustAcct(t, h, []string{a})[a]
	if state, _ := be.classifyEnd(EndFacts{Acct: &acct, CancelRequested: true}); state != siteagent.BatchCancelled {
		t.Fatalf("cancelled end: %s", state)
	}
	if err := be.control(t.Context(), ctlCancel, "424242"); err != nil {
		t.Fatalf("cancel of a job never known: %v", err)
	}
	if err := be.control(t.Context(), ctlHold, a); err == nil || !strings.Contains(err.Error(), "cannot be held") {
		t.Fatalf("hold: %v", err)
	}
}

// A job whose wrapper recorded its exit status completed; one that
// could not be started is held saying why.
func TestLocalEnds(t *testing.T) {
	h, procs, _ := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1})
	if err := os.WriteFile(filepath.Join(h.jobs[a].Dir, siteagent.ExitStatusName), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procs.exit(h.jobs[a].PID)
	mustQueue(t, h, []string{a})
	if got := mustAcct(t, h, []string{a})[a]; got.State != "COMPLETED" {
		t.Fatalf("completed: %+v", got)
	}

	procs.failNext = os.ErrPermission
	b := localSubmit(t, h, "job-b", siteagent.BatchDirectives{CPUsPerNode: 1})
	acct := mustAcct(t, h, []string{b})[b]
	state, ad := (localBackend{h}).classifyEnd(EndFacts{Acct: &acct})
	if acct.State != "FAILED" || state != siteagent.BatchStopped ||
		!strings.Contains(ad.HoldReason, "could not start the job: permission denied") {
		t.Fatalf("not started: %+v %s %+v", acct, state, ad)
	}

	lost := Accounting{State: localLost}
	if _, ad := (localBackend{h}).classifyEnd(EndFacts{Acct: &lost}); !strings.Contains(ad.HoldReason, "the host restarted") {
		t.Fatalf("lost: %+v", ad)
	}
}

// A submit tried again for the same job and generation is the same
// job; a restarted agent finds the jobs it started, and starts no
// second copy of one still running.
func TestLocalSurvivesRestarts(t *testing.T) {
	h, procs, now := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 4, WalltimeMinutes: 10})
	j, _ := h.request(siteagent.BatchDirectives{CPUsPerNode: 4})
	j.Key, j.Generation, j.Dir = "job-a", 1, h.jobs[a].Dir
	if again, _ := h.submit(j); again != a {
		t.Fatalf("resubmit: %s, want %s", again, a)
	}
	b := localSubmit(t, h, "job-b", siteagent.BatchDirectives{CPUsPerNode: 8})

	h2 := newLocalHost(filepath.Dir(h.path), "box.example.edu", h.log, h.capacity)
	h2.procs, h2.now = procs, h.now
	if got := states(h2, a, b); !slices.Equal(got, []string{"RUNNING", "PENDING"}) {
		t.Fatalf("after restart: %v", got)
	}
	if n := len(procs.live); n != 1 {
		t.Fatalf("%d processes after restart, want 1", n)
	}
	*now = now.Add(10 * time.Minute)
	mustQueue(t, h2, []string{a})
	if got := procs.sent(); len(got) != 1 {
		t.Fatalf("the restarted agent enforces the limit: %v", got)
	}
	id, _ := strconv.ParseUint(h2.newIDLocked(), 10, 64)
	if last, _ := strconv.ParseUint(b, 10, 64); id <= last {
		t.Fatalf("new id %d after %s", id, b)
	}
}

// Jobs of two servers with the same key and generation are two jobs;
// a job that ended is not run again by a submit tried again.
func TestLocalSubmitMatchesTheJobDirectory(t *testing.T) {
	h, procs, _ := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1})
	b := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1})
	if a == b {
		t.Fatalf("two servers' job-a are one job, %s", a)
	}
	procs.exit(h.jobs[a].PID)
	if got := states(h, a); len(got) != 1 || got[0] != "gone" {
		t.Fatalf("ended: %v", got)
	}
	j, _ := h.request(siteagent.BatchDirectives{CPUsPerNode: 1})
	j.Key, j.Generation, j.Dir = "job-a", 1, h.jobs[a].Dir
	if again, err := h.submit(j); err != nil || again != a {
		t.Fatalf("resubmit of an ended job: %s %v, want %s", again, err, a)
	}
	if h.jobs[a].State != localEnded {
		t.Fatalf("the ended job runs again: %+v", h.jobs[a])
	}
}

// A cancel signals nothing when the job's process is gone: its pid may
// be another's by now.
func TestLocalCancelOfAGoneProcess(t *testing.T) {
	h, procs, _ := testLocalHost(t)
	a := localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1})
	procs.mu.Lock()
	delete(procs.live, h.jobs[a].PID) // gone, unseen
	procs.mu.Unlock()
	if err := h.cancel(a); err != nil {
		t.Fatal(err)
	}
	if got := procs.sent(); len(got) != 0 {
		t.Fatalf("signals sent: %v", got)
	}
	if h.jobs[a].State != localEnded || h.jobs[a].End != "CANCELLED" {
		t.Fatalf("job %+v", h.jobs[a])
	}
}

// Records that are not a registry are set aside; records that cannot
// be read stop the local batch system rather than being written over.
func TestLocalUnreadableRecords(t *testing.T) {
	h, _, _ := testLocalHost(t)
	if err := os.WriteFile(h.path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	localSubmit(t, h, "job-a", siteagent.BatchDirectives{CPUsPerNode: 1})
	if aside, _ := filepath.Glob(h.path + ".unreadable-*"); len(aside) != 1 {
		t.Fatalf("set aside: %v", aside)
	}

	h2, _, _ := testLocalHost(t)
	if err := os.Mkdir(h2.path, 0o700); err != nil { // a directory cannot be read as a file
		t.Fatal(err)
	}
	j, _ := h2.request(siteagent.BatchDirectives{CPUsPerNode: 1})
	j.Key, j.Generation, j.Dir = "job-a", 1, t.TempDir()
	if _, err := h2.submit(j); err == nil {
		t.Fatal("a submit went ahead with records that cannot be read")
	}
	if _, err := h2.queue([]string{"1"}); err == nil {
		t.Fatal("the queue answered with records that cannot be read")
	}
	if fi, err := os.Stat(h2.path); err != nil || !fi.IsDir() {
		t.Fatalf("the records were written over: %v %v", fi, err)
	}
}
