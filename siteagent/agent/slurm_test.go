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
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// scriptRunner answers the job commands from a function and records
// every call.
type scriptRunner struct {
	mu     sync.Mutex
	calls  [][]string
	answer func(name string, args []string) (stdout, stderr string, err error)
}

func (s *scriptRunner) LookPath(name string) (string, error) { return "/usr/bin/" + name, nil }

func (s *scriptRunner) Run(ctx context.Context, path string, args ...string) ([]byte, []byte, error) {
	name := strings.TrimPrefix(path, "/usr/bin/")
	s.mu.Lock()
	s.calls = append(s.calls, append([]string{name}, args...))
	s.mu.Unlock()
	if s.answer == nil {
		return nil, nil, nil
	}
	o, e, err := s.answer(name, args)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return []byte(o), []byte(e), err
}

func (s *scriptRunner) callsOf(name string) [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]string
	for _, c := range s.calls {
		if c[0] == name {
			out = append(out, c[1:])
		}
	}
	return out
}

func TestSubmitArgs(t *testing.T) {
	b := siteagent.BatchDirectives{
		Queue: "gpu", Project: "abc123", Nodes: 2, CPUsPerNode: 16, MemoryMB: 64000, GPUs: 4,
		WalltimeMinutes: 90, ExtraArgs: []string{"--constraint=a100", "--qos=normal"}, JobName: "annex",
	}
	got := SubmitArgs("/scratch/u/htcondor-site-agent/key-0001", "key-0001", b, false)
	want := []string{"--parsable", "--job-name=annex", "--partition=gpu", "--account=abc123", "--nodes=2",
		"--ntasks-per-node=1", "--cpus-per-task=16", "--mem=64000", "--gpus=4", "--time=90",
		"--chdir=/scratch/u/htcondor-site-agent/key-0001",
		"--output=/scratch/u/htcondor-site-agent/key-0001/.htcondor_slurm.out",
		"--error=/scratch/u/htcondor-site-agent/key-0001/.htcondor_slurm.err",
		"--constraint=a100", "--qos=normal",
		"/scratch/u/htcondor-site-agent/key-0001/.htcondor_job.sh"}
	if !slices.Equal(got, want) {
		t.Fatalf("args:\n got %q\nwant %q", got, want)
	}

	// One node, cores as one task; Vista's partitions take --mem=1.
	got = SubmitArgs("/d", "key-0002", siteagent.BatchDirectives{CPUsPerNode: 4, MemoryMB: 8000}, true)
	if !slices.Contains(got, "--ntasks=1") || !slices.Contains(got, "--cpus-per-task=4") || !slices.Contains(got, "--mem=1") ||
		!slices.Contains(got, "--job-name=htcondor-key-0002") {
		t.Fatalf("single node, memory unrecorded: %q", got)
	}
	got = SubmitArgs("/d", "key-0003", siteagent.BatchDirectives{NTasks: 128}, false)
	if !slices.Contains(got, "--ntasks=128") || slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, "--cpus-per-task") || strings.HasPrefix(a, "--mem") }) {
		t.Fatalf("ntasks: %q", got)
	}
}

func TestParseSbatch(t *testing.T) {
	for in, want := range map[string]string{"12345\n": "12345", "  42  ": "42"} {
		if got, err := parseSbatch(in); err != nil || got != want {
			t.Errorf("parseSbatch(%q) = %q, %v", in, got, err)
		}
	}
	// A job on another cluster would vanish from squeue and sacct here.
	if got, err := parseSbatch("678;anvil\n"); err == nil || !strings.Contains(err.Error(), "scancel -M anvil 678") {
		t.Errorf("parseSbatch of a job on another cluster = %q, %v", got, err)
	}
	for _, bad := range []string{"", "Submitted batch job 12", "12; rm -rf /", "abc"} {
		if got, err := parseSbatch(bad); err == nil {
			t.Errorf("parseSbatch(%q) = %q, want an error", bad, got)
		}
	}
}

func TestParseSqueueAndState(t *testing.T) {
	out := "101|RUNNING|None|c001\n102|PENDING|Resources|\n103|PENDING|JobHeldUser|\n104|PENDING|JobHeldAdmin|\n" +
		"105|COMPLETED|None|c002\n106|SUSPENDED|None|c003\n107|REQUEUE_HOLD|launch failed requeued held|\ngarbage\n"
	q := parseSqueue(out)
	cases := map[string]struct{ state, why string }{
		"101": {siteagent.BatchRunning, ""},
		"102": {siteagent.BatchQueued, ""},
		"103": {siteagent.BatchHeld, "Slurm holds the job (JobHeldUser)."},
		"104": {siteagent.BatchHeld, "Slurm holds the job (JobHeldAdmin)."},
		"105": {"", ""}, // ended: sacct has the rest
		"106": {siteagent.BatchRunning, ""},
		"107": {siteagent.BatchHeld, "Slurm holds the job (launch failed requeued held)."},
	}
	if len(q) != len(cases) {
		t.Fatalf("parsed %d jobs: %+v", len(q), q)
	}
	for id, want := range cases {
		st, why := queueState(q[id])
		if st != want.state || why != want.why {
			t.Errorf("job %s: %q %q, want %q %q", id, st, why, want.state, want.why)
		}
	}
	if q["101"].Nodes != "c001" {
		t.Errorf("nodes: %+v", q["101"])
	}
}

func TestParseSacct(t *testing.T) {
	out := "200|COMPLETED|0:0|01:02:03|00:10:00.500|00:00:30|0|8|4000M|c[001-002]\n" +
		"200.batch|COMPLETED|0:0|01:02:03|00:09:00|00:00:20|1048576|8||c001\n" +
		"200.extern|COMPLETED|0:0|01:02:03|00:00:00|00:00:00|4096|8||c[001-002]\n" +
		"200.0|COMPLETED|0:0|01:00:00|00:01:00|00:00:10|2097152|8||c002\n" +
		"201|CANCELLED by 5555|0:15|1-00:00:01|00:00:00|00:00:00||1|2000Mc|None assigned\n" +
		"202|OUT_OF_MEMORY|0:125|00:05:00|04:00.250|00:01.5||4|1000Mn|c009\n" +
		"202.batch|OUT_OF_MEMORY|0:125|00:05:00|04:00.250|00:01.5|1073741824|4||c009\n" +
		"203|FAILED|0:9|00:00:10|00:00:01|00:00:00||1|1G|c010\n"
	a := parseSacct(out)
	if len(a) != 4 {
		t.Fatalf("parsed %+v", a)
	}
	j := a["200"]
	if j.State != "COMPLETED" || j.Elapsed != 3723 || j.UserCPU != 600.5 || j.SysCPU != 30 || j.AllocCPUs != 8 ||
		j.ReqMemMB != 4000 || j.MaxRSS != 2097152 || j.NodeList != "c[001-002]" {
		t.Errorf("job 200: %+v", j)
	}
	j = a["201"]
	if j.State != "CANCELLED" || j.Signal != 15 || j.Elapsed != 86401 || j.ReqMemMB != 2000 || j.MaxRSS != -1 {
		t.Errorf("job 201: %+v", j)
	}
	j = a["202"]
	if j.State != "OUT_OF_MEMORY" || j.UserCPU != 240.25 || j.SysCPU != 1.5 || j.ReqMemMB != 1000 || j.MaxRSS != 1<<30 {
		t.Errorf("job 202: %+v", j)
	}
	if j := a["203"]; j.Signal != 9 || j.ReqMemMB != 1024 {
		t.Errorf("job 203: %+v", j)
	}
	if got := parseSstat("300.batch|1000\n300.0|5000\n301.extern|7\nbad\n"); got["300"] != 5000 || got["301"] != 7 || len(got) != 2 {
		t.Errorf("sstat: %+v", got)
	}
}

func TestParseSlurmValues(t *testing.T) {
	for in, want := range map[string]float64{
		"00:00:00": 0, "01:00": 60, "1-02:03:04": 93784, "02:03.250": 123.25, "": 0, "INVALID": 0, "x:y": 0,
	} {
		if got := parseSlurmDuration(in); got != want {
			t.Errorf("parseSlurmDuration(%q) = %v, want %v", in, got, want)
		}
	}
	for _, c := range []struct {
		in   string
		unit int64
		want int64
		ok   bool
	}{
		{"1234", 1, 1234, true}, {"10K", 1, 10240, true}, {"2M", 1, 2 << 20, true}, {"1.5G", 1, 3 << 29, true},
		{"4000", 1 << 20, 4000 << 20, true}, {"", 1, 0, false}, {"-5", 1, 0, false}, {"abc", 1, 0, false},
	} {
		if got, ok := parseSlurmBytes(c.in, c.unit); got != c.want || ok != c.ok {
			t.Errorf("parseSlurmBytes(%q) = %d %v, want %d %v", c.in, got, ok, c.want, c.ok)
		}
	}
	if code, sig := parseExitCode("2:15"); code != 2 || sig != 15 {
		t.Errorf("parseExitCode: %d %d", code, sig)
	}
}

func intp(n int) *int { return &n }

// How a batch job's end becomes a status, as HTCondor would report a
// vanilla job its starter stopped.
func TestClassifyEnd(t *testing.T) {
	acct := func(state string, code, sig int, rss int64) *Accounting {
		return &Accounting{State: state, ExitCode: code, Signal: sig, Elapsed: 61, UserCPU: 5, SysCPU: 1,
			AllocCPUs: 2, ReqMemMB: 4000, MaxRSS: rss, NodeList: "c001"}
	}
	cases := []struct {
		name        string
		f           EndFacts
		state       string
		status      int
		code, sub   int
		reason      string
		exit        *int
		bySignal    *bool
		signal      *int
		exitReason  string
		rssKiB      int64
		wantNoUsage bool
	}{
		{name: "walltime", f: EndFacts{Acct: acct("TIMEOUT", 0, 15, 0), WalltimeMinutes: 60, ExitStatus: intp(0)},
			state: siteagent.BatchStopped, status: 5, code: 47,
			reason: "Ran past its batch_runtime of 60 minutes; Slurm ended it (TIMEOUT)."},
		{name: "deadline", f: EndFacts{Acct: acct("DEADLINE", 0, 0, 0)},
			state: siteagent.BatchStopped, status: 5, code: 47, reason: "Ran past its time limit; Slurm ended it (DEADLINE)."},
		{name: "memory", f: EndFacts{Acct: acct("OUT_OF_MEMORY", 0, 125, 5<<30), MemoryMB: 4096},
			state: siteagent.BatchStopped, status: 5, code: 34, sub: 102, rssKiB: 5 << 20,
			reason: "Used more than the 4096 MB it was given (peak 5120 MB); Slurm ended it (OUT_OF_MEMORY)."},
		{name: "node failure", f: EndFacts{Acct: acct("NODE_FAIL", 0, 0, 0)},
			state: siteagent.BatchStopped, status: 5,
			reason: "Slurm ended the job before it finished (NODE_FAIL). Releasing the job submits it again."},
		{name: "preempted", f: EndFacts{Acct: acct("PREEMPTED", 0, 0, 0)}, state: siteagent.BatchStopped, status: 5,
			reason: "Slurm ended the job before it finished (PREEMPTED). Releasing the job submits it again."},
		{name: "boot failure", f: EndFacts{Acct: acct("BOOT_FAIL", 0, 0, 0)}, state: siteagent.BatchStopped, status: 5,
			reason: "Slurm ended the job before it finished (BOOT_FAIL). Releasing the job submits it again."},
		{name: "cancelled at the site", f: EndFacts{Acct: acct("CANCELLED", 0, 15, 0)},
			state: siteagent.BatchRemoved, status: 3, exitReason: "Cancelled at the site, not through HTCondor (CANCELLED)."},
		{name: "cancelled by us", f: EndFacts{Acct: acct("CANCELLED", 0, 15, 0), CancelRequested: true},
			state: siteagent.BatchCancelled, status: 3},
		{name: "exit status file", f: EndFacts{Acct: acct("COMPLETED", 0, 0, 3<<20), ExitStatus: intp(7)},
			state: siteagent.BatchFinished, status: 4, exit: intp(7), bySignal: new(bool), rssKiB: 3 << 10},
		{name: "exit status file, no accounting", f: EndFacts{ExitStatus: intp(0)},
			state: siteagent.BatchFinished, status: 4, exit: intp(0), bySignal: new(bool), wantNoUsage: true},
		{name: "killed by a signal", f: EndFacts{Acct: acct("FAILED", 0, 9, 0)},
			state: siteagent.BatchFinished, status: 4, bySignal: ptr(true), signal: intp(9)},
		{name: "failed before the wrapper", f: EndFacts{Acct: acct("FAILED", 1, 0, 0)}, state: siteagent.BatchStopped, status: 5,
			reason: "The batch job ended (FAILED, exit code 1) without the job wrapper recording an exit status, so the job may not have started. Releasing the job submits it again."},
		{name: "no record at all", f: EndFacts{}, state: siteagent.BatchStopped, status: 5,
			reason:      "The batch job left the queue, and Slurm has no accounting record of it and the job wrapper recorded no exit status. Releasing the job submits it again.",
			wantNoUsage: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, ad := classifyEnd(c.f)
			if state != c.state || ad.JobStatus != c.status || ad.HoldReasonCode != c.code || ad.HoldReasonSubCode != c.sub ||
				ad.HoldReason != c.reason || ad.ExitReason != c.exitReason {
				t.Fatalf("got %s %+v", state, ad)
			}
			if !eqPtr(ad.ExitCode, c.exit) || !eqPtr(ad.ExitBySignal, c.bySignal) || !eqPtr(ad.ExitSignal, c.signal) {
				t.Fatalf("exit: code %v signal %v/%v", deref(ad.ExitCode), deref(ad.ExitBySignal), deref(ad.ExitSignal))
			}
			if ad.ResidentSetSize != c.rssKiB || ad.ImageSize != c.rssKiB {
				t.Fatalf("memory: %d/%d KiB, want %d", ad.ResidentSetSize, ad.ImageSize, c.rssKiB)
			}
			if c.wantNoUsage != (ad.WallClock == nil) {
				t.Fatalf("usage: %+v", ad)
			}
			if !c.wantNoUsage && (*ad.WallClock != 61 || *ad.UserCPU != 5 || ad.CpusProvisioned != 2 ||
				ad.MemoryProvisioned != 4000 || ad.WorkerNode != "c001") {
				t.Fatalf("usage: %+v", ad)
			}
		})
	}
}

func eqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// The control commands carry every id asked for since the last call,
// one call per interval; a cancel of a job already gone succeeds.
func TestControlBatches(t *testing.T) {
	r := &scriptRunner{answer: func(name string, args []string) (string, string, error) {
		if name == "scancel" && slices.Contains(args, "999") {
			return "", "scancel: error: Kill job error on job id 999: Invalid job id specified\n", errors.New("exit status 1")
		}
		return "", "", nil
	}}
	lim := DefaultLimits()
	lim.ControlInterval = 300 * time.Millisecond
	s := &Slurm{Runner: r, Limiter: newLimiter(lim)}
	// The first call goes at once and takes the interval's turn.
	if err := s.Control(t.Context(), ctlHold, "1"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, id := range []string{"10", "11", "12", "999"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Control(t.Context(), ctlCancel, id)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("cancel: %v", err)
		}
	}
	calls := r.callsOf("scancel")
	if len(calls) != 1 || len(calls[0]) != 4 {
		t.Fatalf("scancel calls: %q", calls)
	}
	if hold := r.callsOf("scontrol"); len(hold) != 1 || !slices.Equal(hold[0], []string{"hold", "1"}) {
		t.Fatalf("scontrol calls: %q", hold)
	}
	if err := s.Control(t.Context(), ctlRelease, "1;reboot"); err == nil {
		t.Fatal("a job id that is not one was passed on")
	}
}
