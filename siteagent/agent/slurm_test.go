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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// scriptRunner answers the job commands from a function and records
// every call.
type scriptRunner struct {
	mu     sync.Mutex
	calls  [][]string
	answer func(name string, args []string) (stdout, stderr string, err error)
	// answerCtx, when set, answers in answer's place, given the call's
	// context.
	answerCtx func(ctx context.Context, name string, args []string) (stdout, stderr string, err error)
}

func (s *scriptRunner) LookPath(name string) (string, error) { return "/usr/bin/" + name, nil }

func (s *scriptRunner) Run(ctx context.Context, path string, args ...string) ([]byte, []byte, error) {
	name := strings.TrimPrefix(path, "/usr/bin/")
	s.mu.Lock()
	s.calls = append(s.calls, append([]string{name}, args...))
	s.mu.Unlock()
	answer := s.answer
	if s.answerCtx != nil {
		answer = func(name string, args []string) (string, string, error) { return s.answerCtx(ctx, name, args) }
	}
	if answer == nil {
		return nil, nil, nil
	}
	o, e, err := answer(name, args)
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
	// A GPU model, whole nodes.
	got = SubmitArgs("/d", "key-0004", siteagent.BatchDirectives{GPUs: 2, GPUType: "a100", WholeNode: true}, false)
	if !slices.Contains(got, "--gpus=a100:2") || !slices.Contains(got, "--exclusive") {
		t.Fatalf("GPU model, whole node: %q", got)
	}
	// Where Slurm takes GPUs only as --gres: per node.
	for _, c := range []struct {
		b    siteagent.BatchDirectives
		want string
	}{
		{siteagent.BatchDirectives{GPUs: 2}, "--gres=gpu:2"},
		{siteagent.BatchDirectives{GPUs: 2, GPUType: "v100"}, "--gres=gpu:v100:2"},
		{siteagent.BatchDirectives{GPUs: 8, Nodes: 2}, "--gres=gpu:4"},
		{siteagent.BatchDirectives{GPUs: 3, Nodes: 2, GPUType: "a100"}, "--gres=gpu:a100:2"},
	} {
		got := submitArgs("/d", "key-0005", c.b, submitOptions{gresGPUs: true})
		if !slices.Contains(got, c.want) || slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, "--gpus") }) {
			t.Errorf("%+v with --gres: %q, want %s", c.b, got, c.want)
		}
	}
	got = SubmitArgs("/d", "key-0003", siteagent.BatchDirectives{NTasks: 128}, false)
	if !slices.Contains(got, "--ntasks=128") || slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, "--cpus-per-task") || strings.HasPrefix(a, "--mem") }) {
		t.Fatalf("ntasks: %q", got)
	}
}

func TestParseSbatch(t *testing.T) {
	for in, want := range map[string]string{
		"12345\n": "12345",
		"  42  ":  "42",
		// A site's wrapper of sbatch, talking before and after.
		"Welcome to Anvil!\nYour allocation abc123 has 1000 SUs left.\n4242\nGood luck.\n": "4242",
		// A wrapper that drops --parsable.
		"Submitted batch job 777\n":                                    "777",
		"NOTICE: jobs over 48h are refused\nSubmitted batch job 778\n": "778",
		// The same id twice is one job.
		"Submitted batch job 9\n9\n": "9",
	} {
		if got, err := parseSbatch(in); err != nil || got != want {
			t.Errorf("parseSbatch(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"12; rm -rf /", "abc", "Your job is 12 minutes", "Welcome\n"} {
		if got, err := parseSbatch(bad); !errors.Is(err, errNoJobID) {
			t.Errorf("parseSbatch(%q) = %q, %v; want errNoJobID", bad, got, err)
		}
	}
	if got, err := parseSbatch("12\nSubmitted batch job 13\n"); !errors.Is(err, errNoJobID) ||
		!strings.Contains(err.Error(), "more than one: 12, 13") {
		t.Errorf("two ids: %q, %v", got, err)
	}
	// A job on another cluster would vanish from squeue and sacct here.
	for _, in := range []string{"678;anvil\n", "banner\n678;anvil\n", "Submitted batch job 678 on cluster anvil\n"} {
		if got, err := parseSbatch(in); err == nil || !strings.Contains(err.Error(), "scancel -M anvil 678") {
			t.Errorf("parseSbatch(%q) of a job on another cluster = %q, %v", in, got, err)
		}
	}
}

// When sbatch succeeds without one id, or times out, the job may be in
// the queue anyway: one pending or running job of its name, in its
// directory, submitted since the sbatch began, is taken; none or
// several fail with what to look for. The lookup runs although the
// timeout paused the Slurm commands.
func TestSubmitFindsJobByName(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.Local)
	at := func(d time.Duration) string { return now.Add(d).Format(slurmTimeLayout) }
	dir := "/scratch/u/htcondor-site-agent/key-0002"
	args := SubmitArgs(dir, "key-0002", siteagent.BatchDirectives{JobName: "myrun"}, false)
	noID := func(context.Context) (string, string, error) { return "Thanks for using Anvil\n", "", nil }
	timeout := func(ctx context.Context) (string, string, error) {
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	cases := []struct {
		name   string
		sbatch func(ctx context.Context) (string, string, error)
		squeue string
		want   string // the id, or part of the error
		ok     bool
	}{
		{"no id, one match", noID, "4242|" + dir + "|" + at(time.Second) + "\n", "4242", true},
		{"two ids printed, one match", func(context.Context) (string, string, error) { return "12\n13\n", "", nil },
			"13|" + dir + "|" + at(0) + "\n", "13", true},
		{"clock skew within a minute", noID, "4242|" + dir + "|" + at(-50*time.Second) + "\n", "4242", true},
		{"no id, no match", noID, "", "squeue shows no job of that name in its directory submitted since): " +
			"look for a job named myrun in squeue", false},
		// Another job of the user's named myrun, in another job's directory.
		{"same name, another job", timeout, "777|/scratch/u/htcondor-site-agent/key-0001|" + at(time.Second) + "\n",
			"squeue shows no job", false},
		// An earlier submission of this job, in its directory, still there.
		{"earlier submission", noID, "700|" + dir + "|" + at(-time.Hour) + "\n", "squeue shows no job", false},
		{"unreadable time", noID, "4242|" + dir + "|Dec 5 10:00\n", "squeue shows no job", false},
		{"two matches", noID, "4242|" + dir + "|" + at(0) + "\n4243|" + dir + "|" + at(time.Second) + "\n",
			"squeue shows 2 jobs of that name in its directory submitted since: 4242, 4243", false},
		{"timed out, one match among others", timeout,
			"777|/scratch/u/htcondor-site-agent/key-0001|" + at(0) + "\n4244|" + dir + "/|" + at(0) + "\n", "4244", true},
		{"busy, no match", func(context.Context) (string, string, error) {
			return "", "sbatch: error: Batch job submission failed: Socket timed out on send/recv operation\n", errors.New("exit status 1")
		}, "", "may or may not have been submitted", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &scriptRunner{answerCtx: func(ctx context.Context, name string, _ []string) (string, string, error) {
				switch name {
				case "sbatch":
					return c.sbatch(ctx)
				case "squeue":
					return c.squeue, "", nil
				}
				return "", "", nil
			}}
			lim := noLimits()
			lim.CommandTimeout = 100 * time.Millisecond
			s := &Slurm{Runner: r, Limiter: newLimiter(lim), now: func() time.Time { return now }}
			id, err := s.Submit(t.Context(), args)
			if c.ok && (err != nil || id != c.want) {
				t.Fatalf("Submit = %q, %v; want %q", id, err, c.want)
			}
			if !c.ok && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("Submit = %q, %v; want an error with %q", id, err, c.want)
			}
			q := r.callsOf("squeue")
			if len(q) != 1 || !slices.Equal(q[0], []string{"--me", "-a", "--states=PENDING,RUNNING,CONFIGURING",
				"--name=myrun", "-h", "-o", "%i|%Z|%V"}) {
				t.Fatalf("squeue calls %q", q)
			}
		})
	}
	// A refusal is not looked up: sbatch said no.
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		return "", "sbatch: error: invalid partition specified: nope\n", errors.New("exit status 1")
	}}
	s := &Slurm{Runner: r, Limiter: newLimiter(noLimits())}
	if _, err := s.Submit(t.Context(), args); err == nil || len(r.callsOf("squeue")) != 0 {
		t.Fatalf("refused submit: %v, squeue %q", err, r.callsOf("squeue"))
	}
}

// --slurm-bin-dir: the Slurm commands come from the directory, others
// from PATH; a command missing there is named with the directory.
func TestExecRunnerSlurmBinDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sbatch"), []byte("#!/bin/sh\necho 17\n"), 0o755); err != nil { //nolint:gosec // a fake sbatch, executable
		t.Fatal(err)
	}
	r := ExecRunner{SlurmBinDir: dir}
	if p, err := r.LookPath("sbatch"); err != nil || p != filepath.Join(dir, "sbatch") {
		t.Fatalf("sbatch: %q %v", p, err)
	}
	if _, err := r.LookPath("squeue"); err == nil || !strings.Contains(err.Error(), dir) {
		t.Fatalf("squeue missing from the directory: %v", err)
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		if p, err := r.LookPath("sh"); err != nil || p != sh {
			t.Fatalf("sh: %q %v, want %q from PATH", p, err, sh)
		}
	}
	t.Setenv("PATH", t.TempDir()) // no sbatch on PATH: the directory is used all the same
	s := &Slurm{Runner: r, Limiter: newLimiter(noLimits())}
	if id, err := s.Submit(t.Context(), []string{"--parsable"}); err != nil || id != "17" {
		t.Fatalf("Submit = %q, %v", id, err)
	}
}

func TestSlurmBinDirFlag(t *testing.T) {
	var stderr strings.Builder
	if _, code, done := parseCommand("start", []string{"--slurm-bin-dir", "opt/slurm/bin"}, "", io.Discard, &stderr); !done || code != exitUsage {
		t.Fatalf("a relative directory: %d %v", code, done)
	}
	fl, _, done := parseCommand("keepalive", []string{"--slurm-bin-dir", "/opt/slurm/bin", "--cache-limit", "1G"}, "", io.Discard, &stderr)
	if done || !slices.Equal(fl.carried(), []string{"--cache-limit", "1G", "--slurm-bin-dir", "/opt/slurm/bin"}) {
		t.Fatalf("carried %q (%s)", fl.carried(), stderr.String())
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

func TestParseSelectType(t *testing.T) {
	for _, c := range []struct {
		out      string
		gres, ok bool
	}{
		{"SelectType              = select/cons_tres\nSelectTypeParameters    = CR_CORE_MEMORY\n", false, true},
		{"SelectType              = select/cons_res\nSelectTypeParameters    = CR_CORE\n", true, true},
		{"SelectType              = select/linear\n", true, true},
		{"SelectType              = select/cray_aries\nSelectTypeParameters    = CR_CORE_MEMORY,OTHER_CONS_TRES\n", false, true},
		{"SelectType              = select/cray_aries\nSelectTypeParameters    = CR_CORE_MEMORY,OTHER_CONS_RES\n", true, true},
		{"Configuration data as of 2026-12-05T10:00:00\nAccountingStorageType = accounting_storage/none\n", false, false},
	} {
		if gres, ok := parseSelectType(c.out); gres != c.gres || ok != c.ok {
			t.Errorf("parseSelectType(%q) = %v, %v", c.out, gres, ok)
		}
	}
}

// A GPU job asks scontrol once which select plugin runs; with cons_res
// the GPUs go as --gres, and a job without GPUs never asks.
func TestSubmitGPUsByGres(t *testing.T) {
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		switch name {
		case "scontrol":
			return "SelectType              = select/cons_res\n", "", nil
		case "sbatch":
			return "4242\n", "", nil
		}
		return "", "", nil
	}}
	m := testManager(nil, r, t.TempDir())
	desc := siteagent.JobDescription{Wrapper: "x", Batch: siteagent.BatchDirectives{GPUs: 2, GPUType: "a100", WholeNode: true}}
	for _, key := range []string{"job-key-0001", "job-key-0002"} {
		if res := m.handle(t.Context(), submitTask(t, key, 1, desc)); !res.OK {
			t.Fatal(res.Error)
		}
	}
	if res := m.handle(t.Context(), submitTask(t, "job-key-0003", 1, siteagent.JobDescription{Wrapper: "x"})); !res.OK {
		t.Fatal(res.Error)
	}
	sb := r.callsOf("sbatch")
	if len(sb) != 3 || !slices.Contains(sb[0], "--gres=gpu:a100:2") || !slices.Contains(sb[1], "--exclusive") ||
		slices.ContainsFunc(sb[2], func(a string) bool { return strings.Contains(a, "gpu") }) {
		t.Fatalf("sbatch calls %q", sb)
	}
	if sc := r.callsOf("scontrol"); len(sc) != 1 || !slices.Equal(sc[0], []string{"show", "config"}) {
		t.Fatalf("scontrol calls %q", sc)
	}
}

// A failed command is reported by its "error:" line, past a site's
// banner; with none, by the start of stderr, on one line and bounded.
func TestCommandMessage(t *testing.T) {
	banner := "*****************************************\n* Welcome to Anvil. Jobs over 48h are refused. *\n" +
		"*****************************************\n"
	for in, want := range map[string]string{
		banner + "sbatch: error: Batch job submission failed: Invalid account or account/partition combination specified\n": "sbatch: error: Batch job submission failed: Invalid account or account/partition combination specified",
		"Allocation abc123 is expired.\nContact help@example.edu\n":                                                         "Allocation abc123 is expired. Contact help@example.edu",
		"  ERROR: no such partition  \n": "ERROR: no such partition",
		"":                               "",
	} {
		if got := commandMessage(in); got != want {
			t.Errorf("commandMessage(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("é", 600)
	if got := commandMessage(long); len(got) > maxExcerpt+3 || !strings.HasSuffix(got, "...") || !utf8.ValidString(got) {
		t.Errorf("long stderr: %d bytes, %q", len(got), got[len(got)-10:])
	}
	// And so sbatch's refusal reaches the job's hold reason.
	r := &scriptRunner{answer: func(string, []string) (string, string, error) {
		return "", banner + "sbatch: error: invalid partition specified: nope\n", errors.New("exit status 1")
	}}
	s := &Slurm{Runner: r, Limiter: newLimiter(noLimits())}
	if _, err := s.Submit(t.Context(), []string{"--job-name=x"}); err == nil || err.Error() != "sbatch: error: invalid partition specified: nope" {
		t.Fatalf("Submit: %v", err)
	}
}

// Holding a job that has started: scontrol hold refuses it as no
// longer pending, and scontrol requeuehold holds it.
func TestHoldRunningJobRequeues(t *testing.T) {
	r := &scriptRunner{answer: func(name string, args []string) (string, string, error) {
		if name == "scontrol" && args[0] == "hold" {
			return "", "Job is no longer pending execution for job 5\n", errors.New("exit status 1")
		}
		return "", "", nil
	}}
	s := &Slurm{Runner: r, Limiter: newLimiter(noLimits())}
	if err := s.Control(t.Context(), ctlHold, "5"); err != nil {
		t.Fatal(err)
	}
	if calls := r.callsOf("scontrol"); len(calls) != 2 || !slices.Equal(calls[1], []string{"requeuehold", "5"}) {
		t.Fatalf("scontrol calls %q", calls)
	}
	// A release that fails fails.
	r.answer = func(string, []string) (string, string, error) {
		return "", "scontrol: error: Invalid job id specified for job 6\n", errors.New("exit status 1")
	}
	if err := s.Control(t.Context(), ctlRelease, "6"); err == nil || !strings.Contains(err.Error(), "Invalid job id") {
		t.Fatalf("release: %v", err)
	}
}

// One id that fails in a call carrying many fails alone: the ids its
// stderr names are tried again alone, the others went through; when
// stderr names none, each is tried alone. Busy fails them all.
func TestControlBatchPartialFailure(t *testing.T) {
	fail := map[string]string{} // id -> stderr when scontrol is given it alone
	r := &scriptRunner{answer: func(_ string, args []string) (string, string, error) {
		if e, ok := fail[args[1]]; ok && args[0] != "requeuehold" {
			return "", e, errors.New("exit status 1")
		}
		return "", "", nil
	}}
	s := &Slurm{Runner: r, Limiter: newLimiter(noLimits())}
	check := func(res map[string]error, ok, bad []string) {
		t.Helper()
		for _, id := range ok {
			if res[id] != nil {
				t.Errorf("%s: %v", id, res[id])
			}
		}
		for _, id := range bad {
			if res[id] == nil {
				t.Errorf("%s did not fail", id)
			}
		}
	}

	// The batch's stderr names 12; 1 and 123 went through.
	fail["12"] = "Invalid job id specified for job 12\n"
	res := s.settle(t.Context(), ctlHold, []string{"1", "12", "123"}, fail["12"], errors.New("scontrol: Invalid job id"))
	check(res, []string{"1", "123"}, []string{"12"})
	if calls := r.callsOf("scontrol"); len(calls) != 1 || !slices.Equal(calls[0], []string{"hold", "12"}) {
		t.Fatalf("hold retried %q", calls)
	}

	// Named and running: requeuehold for that one.
	r.calls = nil
	fail = map[string]string{"21": "Job is no longer pending execution for job 21\n"}
	res = s.settle(t.Context(), ctlHold, []string{"20", "21"}, fail["21"], errors.New("scontrol: no longer pending"))
	check(res, []string{"20", "21"}, nil)
	if calls := r.callsOf("scontrol"); len(calls) != 2 || !slices.Equal(calls[1], []string{"requeuehold", "21"}) {
		t.Fatalf("scontrol calls %q", calls)
	}

	// Nothing named: each alone.
	r.calls = nil
	fail = map[string]string{"8": "scontrol: error: Job not held\n"}
	res = s.settle(t.Context(), ctlRelease, []string{"7", "8"}, "scontrol: error: something\n", errors.New("scontrol: error"))
	check(res, []string{"7"}, []string{"8"})
	if calls := r.callsOf("scontrol"); len(calls) != 2 {
		t.Fatalf("scontrol calls %q", calls)
	}

	// Slurm busy: every id fails, nothing is tried again.
	r.calls = nil
	busy := fmt.Errorf("%w: scontrol did not answer", errSlurmBusy)
	res = s.settle(t.Context(), ctlRelease, []string{"7", "8"}, "", busy)
	check(res, nil, []string{"7", "8"})
	if calls := r.callsOf("scontrol"); len(calls) != 0 {
		t.Fatalf("retried while busy: %q", calls)
	}
}

func TestMentionsID(t *testing.T) {
	for _, c := range []struct {
		s, id string
		want  bool
	}{
		{"for job 12\n", "12", true}, {"for job 123\n", "12", false}, {"for job 312", "12", false},
		{"12: Invalid", "12", true}, {"job 4123 and 12", "12", true}, {"", "1", false},
	} {
		if got := mentionsID(c.s, c.id); got != c.want {
			t.Errorf("mentionsID(%q, %q) = %v", c.s, c.id, got)
		}
	}
}

// scontrol show config timing out neither pauses the Slurm commands
// nor fails the GPU job, which goes with --gpus; it is not asked again
// for five minutes.
func TestSubmitGPUsSelectProbeFails(t *testing.T) {
	r := &scriptRunner{answerCtx: func(ctx context.Context, name string, _ []string) (string, string, error) {
		switch name {
		case "scontrol":
			<-ctx.Done()
			return "", "", ctx.Err()
		case "sbatch":
			return "4242\n", "", nil
		}
		return "", "", nil
	}}
	m := testManager(nil, r, t.TempDir())
	// A pause would outlast the submit's time.
	m.limiter.Restrict(Limits{CommandTimeout: 100 * time.Millisecond, PauseMin: time.Hour, PauseMax: time.Hour})
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	m.slurm.now = func() time.Time { return now }
	desc := siteagent.JobDescription{Wrapper: "x", Batch: siteagent.BatchDirectives{GPUs: 2}}
	submit := func(key string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if res := m.handle(ctx, submitTask(t, key, 1, desc)); !res.OK {
			t.Fatal(res.Error)
		}
	}
	submit("job-key-0001")
	if d := m.limiter.Paused(); d != 0 {
		t.Fatalf("the probe's timeout paused Slurm for %s", d)
	}
	submit("job-key-0002")
	if n := len(r.callsOf("scontrol")); n != 1 {
		t.Fatalf("scontrol asked %d times within five minutes", n)
	}
	now = now.Add(selectRetry)
	submit("job-key-0003")
	if n := len(r.callsOf("scontrol")); n != 2 {
		t.Fatalf("scontrol asked %d times after five minutes", n)
	}
	for _, a := range r.callsOf("sbatch") {
		if !slices.Contains(a, "--gpus=2") {
			t.Fatalf("sbatch %q", a)
		}
	}
}

// settle's retries alone take turns at the control interval, and stop
// once Slurm is busy: the ids not yet tried fail without a call.
func TestControlRetriesAreSpaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var times []time.Duration
		start := time.Now()
		busyOn := ""
		r := &scriptRunner{answer: func(_ string, args []string) (string, string, error) {
			mu.Lock()
			times = append(times, time.Since(start))
			mu.Unlock()
			if args[1] == busyOn {
				return "", "scontrol: error: Socket timed out on send/recv operation\n", errors.New("exit status 1")
			}
			return "", "", nil
		}}
		lim := noLimits()
		lim.ControlInterval = time.Second
		s := &Slurm{Runner: r, Limiter: newLimiter(lim)}
		ids := []string{"7", "8", "9", "10"}
		res := s.settle(t.Context(), ctlRelease, ids, "scontrol: error: something\n", errors.New("scontrol: error"))
		for _, id := range ids {
			if res[id] != nil {
				t.Fatalf("%s: %v", id, res[id])
			}
		}
		if len(times) != 4 {
			t.Fatalf("%d retries", len(times))
		}
		for i := 1; i < len(times); i++ {
			if gap := times[i] - times[i-1]; gap < time.Second {
				t.Fatalf("retries %d and %d were %s apart: %v", i-1, i, gap, times)
			}
		}

		// Busy on the second: the third and fourth are not tried.
		times, busyOn = nil, "8"
		res = s.settle(t.Context(), ctlRelease, ids, "scontrol: error: something\n", errors.New("scontrol: error"))
		if res["7"] != nil || !errors.Is(res["8"], errSlurmBusy) || !errors.Is(res["9"], errSlurmBusy) || !errors.Is(res["10"], errSlurmBusy) {
			t.Fatalf("results %v", res)
		}
		if len(times) != 2 {
			t.Fatalf("%d calls after Slurm was busy, want 2", len(times))
		}
	})
}
