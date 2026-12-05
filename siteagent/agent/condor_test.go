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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// condorManager is a job manager whose batch system is HTCondor, its
// submits' tokens fixed.
func condorManager(cl *siteagent.Client, r Runner, base string) *jobManager {
	m := testManager(cl, r, base)
	m.useBatchSystem(siteagent.BatchSystemHTCondor)
	m.batch.(*HTCondor).token = func() string { return "tok1" }
	return m
}

func submitLines(t *testing.T, text string) []string {
	t.Helper()
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func TestCondorSubmitDescription(t *testing.T) {
	d := &siteagent.JobDescription{
		Wrapper: "x",
		Inputs: []siteagent.InputFile{{Name: "glidein.sh"}, {Name: "data/a.txt"}, {Name: "data/b/c.txt"},
			{Name: "idtoken"}},
		Outputs: siteagent.OutputSpec{Stdout: "_condor_stdout", Stderr: "_condor_stderr", Files: []string{"logs.tar.gz"}},
		Batch: siteagent.BatchDirectives{Queue: "x86_64", CPUsPerNode: 8, MemoryMB: 32000, GPUs: 2, GPUType: "a100.80g",
			WalltimeMinutes: 90, SubmitLines: []string{`+ProjectName = "chtc"`, `requirements = HasCHTCStaging`,
				`accounting_group = group_physics`}},
	}
	text, err := condorSubmitDescription("/home/u/jobs/job-key-0001", "job-key-0001", 1, "tok1", d)
	if err != nil {
		t.Fatal(err)
	}
	got := submitLines(t, text)
	want := []string{
		"universe = vanilla",
		"executable = /home/u/jobs/job-key-0001/.htcondor_job.sh",
		"initialdir = /home/u/jobs/job-key-0001",
		"output = /home/u/jobs/job-key-0001/_condor_stdout",
		"error = /home/u/jobs/job-key-0001/_condor_stderr",
		"log = /home/u/jobs/job-key-0001/.htcondor_condor.log",
		"batch_name = htcondor-job-key-0001",
		"notification = never",
		"should_transfer_files = IF_NEEDED",
		"when_to_transfer_output = ON_EXIT",
		"transfer_input_files = glidein.sh, data, idtoken",
		"request_cpus = 8",
		"request_memory = 32000",
		"request_gpus = 2",
		`require_gpus = regexp("a100[.]80g", DeviceName, "i")`,
		"allowed_execute_duration = 5400",
		`requirements = (TARGET.Arch == "x86_64") && (HasCHTCStaging)`,
		`+ProjectName = "chtc"`,
		"accounting_group = group_physics",
		`+SiteAgentKey = "job-key-0001"`,
		"+SiteAgentGeneration = 1",
		`+SiteAgentSubmitId = "tok1"`,
		"queue 1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("submit description:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The default queue names no architecture; tasks are cores; an output
	// in a subdirectory needs the list of outputs, with the exit status.
	d = &siteagent.JobDescription{Wrapper: "x",
		Outputs: siteagent.OutputSpec{Stdout: "out", Files: []string{"res/r.txt"}},
		Batch:   siteagent.BatchDirectives{Queue: "default", NTasks: 4}}
	text, err = condorSubmitDescription("/d", "job-key-0002", 1, "tok1", d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "requirements") || strings.Contains(text, "transfer_input_files") ||
		!strings.Contains(text, "\nrequest_cpus = 4\n") || !strings.Contains(text, "\noutput = /d/.htcondor_condor.out\n") ||
		!strings.Contains(text, "\ntransfer_output_files = res/r.txt, out, .htcondor_exit_status\npreserve_relative_paths = true\n") ||
		strings.Contains(text, "allowed_execute_duration") || strings.Contains(text, "request_memory") {
		t.Fatalf("default queue:\n%s", text)
	}

	for _, c := range []struct {
		b    siteagent.BatchDirectives
		in   []siteagent.InputFile
		dir  string
		want string
	}{
		{b: siteagent.BatchDirectives{ExtraArgs: []string{"--qos=low"}}, want: "takes submit lines"},
		{b: siteagent.BatchDirectives{Nodes: 2}, want: "one machine"},
		{b: siteagent.BatchDirectives{WholeNode: true}, want: "no whole-node jobs"},
		{b: siteagent.BatchDirectives{Project: "abc"}, want: "no allocations"},
		{b: siteagent.BatchDirectives{Queue: "gpu-a100"}, want: "names a CPU architecture"},
		{b: siteagent.BatchDirectives{SubmitLines: []string{"executable = /bin/evil"}}, want: "the agent sets it"},
		{b: siteagent.BatchDirectives{SubmitLines: []string{"+SiteAgentKey = \"other\""}}, want: "marks its jobs"},
		{b: siteagent.BatchDirectives{SubmitLines: []string{"+Foo = $(HOME)"}}, want: "macro"},
		{in: []siteagent.InputFile{{Name: "a,b"}}, want: "comma"},
		{in: []siteagent.InputFile{{Name: "_condor_stdout"}}, want: "job's own output"},
		{dir: "/d/$(x)", want: "cannot go into a submit description"},
	} {
		dir := c.dir
		if dir == "" {
			dir = "/d"
		}
		_, err := condorSubmitDescription(dir, "job-key-0003", 1, "tok1", &siteagent.JobDescription{Wrapper: "x", Inputs: c.in, Batch: c.b})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v %v: %v, want %q", c.b, c.in, err, c.want)
		}
	}
}

func TestParseCondorSubmit(t *testing.T) {
	for _, c := range []struct{ out, id, err string }{
		{"4242.0 - 4242.0\n", "4242.0", ""},
		{"Welcome to the cluster.\nWARNING: your proxy expires soon\n  77.0 - 77.0  \n", "77.0", ""},
		{"Submitting job(s).\n1 job(s) submitted to cluster 88.\n", "88.0", ""},
		{"4242.0 - 4242.3\n", "", "more than one job"},
		{"Submitting job(s)....\n4 job(s) submitted to cluster 9.\n", "", "4 jobs"},
		{"Submitting job(s).\n", "", "did not print one job id"},
		{"1.0 - 1.0\n2.0 - 2.0\n", "", "more than one: 1.0, 2.0"},
	} {
		id, err := parseCondorSubmit(c.out)
		if id != c.id || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%q: %q, %v; want %q, %q", c.out, id, err, c.id, c.err)
		}
	}
}

// A submit through the job manager writes the submit description in the
// job's directory, records the command, and tracks the job by its id.
func TestCondorSubmitThroughManager(t *testing.T) {
	base := t.TempDir()
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		if name == "condor_submit" {
			return "Submitting job(s).\n123.0 - 123.0\n", "", nil
		}
		return "", "", nil
	}}
	m := condorManager(nil, r, base)
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\n", Batch: siteagent.BatchDirectives{CPUsPerNode: 2, WalltimeMinutes: 10}}
	if id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-0101", 1, desc))); id != "123.0" {
		t.Fatalf("batch id %q", id)
	}
	dir := filepath.Join(base, "job-key-0101")
	calls := r.callsOf("condor_submit")
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"-terse", dir + "/" + condorSubmitName}) {
		t.Fatalf("condor_submit calls: %q", calls)
	}
	text, err := os.ReadFile(filepath.Join(dir, condorSubmitName)) //nolint:gosec // the test's own directory
	if err != nil || !strings.Contains(string(text), "\nallowed_execute_duration = 600\n") {
		t.Fatalf("submit description: %s %v", text, err)
	}
	if keys := m.trackedKeys(); !slices.Equal(keys, []string{"job-key-0101"}) {
		t.Fatalf("tracked %v", keys)
	}
	// sbatch options are refused on an HTCondor cluster, before any command.
	desc.Batch.ExtraArgs = []string{"--qos=low"}
	if res := m.handle(t.Context(), submitTask(t, "job-key-0102", 1, desc)); res.OK || !strings.Contains(res.Error, "runs HTCondor") {
		t.Fatalf("sbatch options: %+v", res)
	}
	if len(r.callsOf("condor_submit")) != 1 {
		t.Fatal("refused job reached condor_submit")
	}
}

// When condor_submit's answer is lost -- it timed out, or printed no id
// -- the job is looked for by its key and this submit's token.
func TestCondorSubmitFindsJobByMarks(t *testing.T) {
	for _, c := range []struct {
		name   string
		submit func(context.Context) (string, string, error)
		queue  string
		id     string
		err    string
	}{
		{"no id", func(context.Context) (string, string, error) { return "Submitting job(s).\n", "", nil },
			`[{"ClusterId": 55, "ProcId": 0}]`, "55.0", ""},
		{"timeout", func(ctx context.Context) (string, string, error) { <-ctx.Done(); return "", "", ctx.Err() },
			"[\n{\n\"ClusterId\": 56,\n\"ProcId\": 0\n}\n]\n", "56.0", ""},
		{"not there", func(context.Context) (string, string, error) { return "Submitting job(s).\n", "", nil },
			"", "", "may or may not have been submitted"},
		{"refused", func(context.Context) (string, string, error) {
			return "", "ERROR: on Line 3 of submit file: bad\n", errors.New("exit status 1")
		}, `[{"ClusterId": 57, "ProcId": 0}]`, "", "ERROR: on Line 3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lim := noLimits()
			lim.CommandTimeout = 100 * time.Millisecond
			r := &scriptRunner{answerCtx: func(ctx context.Context, name string, _ []string) (string, string, error) {
				if name == "condor_submit" {
					return c.submit(ctx)
				}
				return c.queue, "", nil
			}}
			h := &HTCondor{Runner: r, Limiter: newLimiter(lim)}
			id, err := h.submit(t.Context(), &submission{args: []string{"-terse", "/d/x.sub"}, key: "job-key-0201", token: "tok9"})
			if id != c.id || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("%q, %v; want %q, %q", id, err, c.id, c.err)
			}
			if c.name == "refused" {
				if len(r.callsOf("condor_q")) != 0 {
					t.Fatal("a refused submit was looked for")
				}
				return
			}
			q := r.callsOf("condor_q")
			if len(q) != 1 || !slices.Contains(q[0], `SiteAgentKey == "job-key-0201" && SiteAgentSubmitId == "tok9"`) {
				t.Fatalf("condor_q calls: %q", q)
			}
		})
	}
}

// condorQueueOut is condor_q -json for five jobs: idle, running, held,
// completed in the queue, and removed in the queue.
const condorQueueOut = `[
{"ClusterId": 101, "ProcId": 0, "JobStatus": 1},
{"ClusterId": 102, "ProcId": 0, "JobStatus": 2, "RemoteHost": "slot1_3@e1001.chtc.wisc.edu", "ResidentSetSize": 2048},
{"ClusterId": 103, "ProcId": 0, "JobStatus": 5, "HoldReason": "The job exceeded allowed execute duration of 1:00:00",
 "HoldReasonCode": 47, "HoldReasonSubCode": 0},
{"ClusterId": 104, "ProcId": 0, "JobStatus": 4, "ExitBySignal": false, "ExitCode": 0, "RemoteWallClockTime": 61.0,
 "RemoteUserCpu": 30.0, "RemoteSysCpu": 1.0, "ResidentSetSize": 4096, "CpusProvisioned": 2, "MemoryProvisioned": 2048,
 "LastRemoteHost": "slot1_1@e1002.chtc.wisc.edu"},
{"ClusterId": 105, "ProcId": 0, "JobStatus": 3, "RemoveReason": "via condor_rm (by user alice)"},
{"ClusterId": 999, "ProcId": 0, "JobStatus": 2}
]
`

// condorQueueRunner answers condor_q with condorQueueOut and
// condor_history with what *history holds.
func condorQueueRunner(mu *sync.Mutex, history *string) *scriptRunner {
	return &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "condor_q":
			return condorQueueOut, "", nil
		case "condor_history":
			return *history, "", nil
		}
		return "", "", nil
	}}
}

var condorQueueIDs = []string{"101.0", "102.0", "103.0", "104.0", "105.0", "106.0"}

func TestCondorQueue(t *testing.T) {
	var mu sync.Mutex
	history := ""
	r := condorQueueRunner(&mu, &history)
	h := &HTCondor{Runner: r, Limiter: newLimiter(noLimits())}
	q, err := h.queue(t.Context(), condorQueueIDs)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q["999.0"]; ok || len(q) != 5 {
		t.Fatalf("queue: %+v", q)
	}
	for id, want := range map[string]struct{ state, why string }{
		"101.0": {siteagent.BatchQueued, ""},
		"102.0": {siteagent.BatchRunning, ""},
		"103.0": {siteagent.BatchHeld, "The cluster's HTCondor holds the job: The job exceeded allowed execute duration of 1:00:00"},
		"104.0": {"", ""},
		"105.0": {"", ""},
	} {
		if st, why := h.queueState(q[id]); st != want.state || why != want.why {
			t.Errorf("%s: %q %q, want %q %q", id, st, why, want.state, want.why)
		}
	}
	if e := q["102.0"]; e.Nodes != "e1001.chtc.wisc.edu" || e.RSS != 2048*1024 {
		t.Errorf("running: %+v", e)
	}
	if e := q["103.0"]; e.HoldCode != 47 {
		t.Errorf("held: %+v", e)
	}
	if args := r.callsOf("condor_q")[0]; !slices.Contains(args, "-json") || !slices.Contains(args, "106.0") {
		t.Errorf("condor_q args: %q", args)
	}
}

// Jobs condor_q showed ended are answered from what it showed; the
// rest from condor_history.
func TestCondorAccounting(t *testing.T) {
	var mu sync.Mutex
	history := `[{"ClusterId": 106, "ProcId": 0, "JobStatus": 4, "ExitBySignal": true, "ExitSignal": 9,
  "RequestCpus": 1, "RequestMemory": 1000, "LastRemoteHost": "slot1@e1003"}]`
	r := condorQueueRunner(&mu, &history)
	h := &HTCondor{Runner: r, Limiter: newLimiter(noLimits())}
	if _, err := h.queue(t.Context(), condorQueueIDs); err != nil {
		t.Fatal(err)
	}
	acct, err := h.accounting(t.Context(), []string{"104.0", "105.0", "106.0"})
	if err != nil {
		t.Fatal(err)
	}
	if a := acct["104.0"]; a.State != "COMPLETED" || a.ExitCode != 0 || a.Elapsed != 61 || a.MaxRSS != 4096*1024 ||
		a.AllocCPUs != 2 || a.ReqMemMB != 2048 || a.NodeList != "e1002.chtc.wisc.edu" {
		t.Errorf("104: %+v", a)
	}
	if a := acct["105.0"]; a.State != "REMOVED" || a.Reason != "via condor_rm (by user alice)" {
		t.Errorf("105: %+v", a)
	}
	if a := acct["106.0"]; a.State != "COMPLETED" || a.Signal != 9 || a.AllocCPUs != 1 || a.ReqMemMB != 1000 || a.MaxRSS != -1 {
		t.Errorf("106: %+v", a)
	}
	hist := r.callsOf("condor_history")
	if len(hist) != 1 || !slices.Contains(hist[0], "(ClusterId == 106 && ProcId == 0)") || !slices.Contains(hist[0], "-scanlimit") {
		t.Fatalf("condor_history calls: %q", hist)
	}
	// What condor_q showed is kept until the job is decided.
	mu.Lock()
	history = ""
	mu.Unlock()
	if a, ok := h.takeEnded("104.0"); !ok || a.State != "COMPLETED" {
		t.Fatalf("taken: %+v %v", a, ok)
	}
	if acct, err := h.accounting(t.Context(), []string{"104.0"}); err != nil || len(acct) != 0 {
		t.Fatalf("again: %+v %v", acct, err)
	}
	if _, ok := h.takeEnded("104.0"); ok {
		t.Fatal("taken twice")
	}
}

func TestCondorClassifyEnd(t *testing.T) {
	h := &HTCondor{}
	zero, three := 0, 3
	for _, c := range []struct {
		name  string
		f     EndFacts
		state string
		check func(siteagent.StatusAd) bool
	}{
		{"exit status", EndFacts{Acct: &Accounting{State: "COMPLETED", Elapsed: 60, MaxRSS: 1 << 20, NodeList: "e1"}, ExitStatus: &three},
			siteagent.BatchFinished, func(ad siteagent.StatusAd) bool {
				return ad.JobStatus == 4 && *ad.ExitCode == 3 && !*ad.ExitBySignal && *ad.WallClock == 60 &&
					ad.ResidentSetSize == 1024 && ad.WorkerNode == "e1"
			}},
		{"signal", EndFacts{Acct: &Accounting{State: "COMPLETED", Signal: 9}}, siteagent.BatchFinished,
			func(ad siteagent.StatusAd) bool { return *ad.ExitBySignal && *ad.ExitSignal == 9 }},
		{"cancelled", EndFacts{Acct: &Accounting{State: "REMOVED"}, CancelRequested: true, ExitStatus: &zero},
			siteagent.BatchCancelled, func(ad siteagent.StatusAd) bool { return ad.JobStatus == 3 }},
		{"removed at the site", EndFacts{Acct: &Accounting{State: "REMOVED", Reason: "via condor_rm (by user alice)"}},
			siteagent.BatchRemoved, func(ad siteagent.StatusAd) bool {
				return ad.JobStatus == 3 && strings.Contains(ad.ExitReason, "(via condor_rm (by user alice))")
			}},
		{"no exit status", EndFacts{Acct: &Accounting{State: "COMPLETED", ExitCode: 1}}, siteagent.BatchStopped,
			func(ad siteagent.StatusAd) bool {
				return ad.JobStatus == 5 && strings.Contains(ad.HoldReason, "exit code 1")
			}},
		{"no record", EndFacts{}, siteagent.BatchStopped,
			func(ad siteagent.StatusAd) bool { return strings.Contains(ad.HoldReason, "no record") }},
		{"queue end only", EndFacts{QueueState: "COMPLETED", ExitStatus: &zero}, siteagent.BatchFinished,
			func(ad siteagent.StatusAd) bool { return *ad.ExitCode == 0 }},
	} {
		state, ad := h.classifyEnd(c.f)
		if state != c.state || !c.check(ad) {
			t.Errorf("%s: %s %+v", c.name, state, ad)
		}
	}
}

// A job's life through the status cycle: running with its memory, then
// held by the pool for its run time, released, and finished.
func TestCondorStatusCycle(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	var mu sync.Mutex
	queue := `[{"ClusterId": 7, "ProcId": 0, "JobStatus": 2, "RemoteHost": "slot1_1@e7", "ResidentSetSize": 3072}]`
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		if name == "condor_q" {
			return queue, "", nil
		}
		return "", "", nil
	}}
	m := condorManager(s.client(), r, base)
	m.track(&tracked{key: "job-key-0007", batchID: "7.0", generation: 1, outputs: siteagent.OutputSpec{Files: []string{"result"}}})
	m.cycle(t.Context())
	ups := s.updates()
	if len(ups) != 1 || ups[0].State != siteagent.BatchRunning || ups[0].Ad.WorkerNode != "e7" || ups[0].Ad.ResidentSetSize != 3072 {
		t.Fatalf("running: %+v", ups)
	}
	mu.Lock()
	queue = `[{"ClusterId": 7, "ProcId": 0, "JobStatus": 5, "HoldReason": "The job exceeded allowed execute duration of 0:10:00",
  "HoldReasonCode": 47}]`
	mu.Unlock()
	m.cycle(t.Context())
	ups = s.updates()
	if u := ups[len(ups)-1]; u.State != siteagent.BatchHeld || u.Ad.HoldReasonCode != 47 || u.Ad.JobStatus != 5 {
		t.Fatalf("held: %+v", u)
	}

	dir := filepath.Join(base, "job-key-0007")
	_ = os.MkdirAll(dir, 0o700)
	for name, content := range map[string]string{siteagent.ExitStatusName: "0\n", "result": "42\n"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	}
	mu.Lock()
	queue = `[{"ClusterId": 7, "ProcId": 0, "JobStatus": 4, "ExitCode": 0, "ExitBySignal": false, "RemoteWallClockTime": 30}]`
	mu.Unlock()
	m.cycle(t.Context())
	ups = s.updates()
	u := ups[len(ups)-1]
	if u.State != siteagent.BatchFinished || *u.Ad.ExitCode != 0 || len(u.Outputs) != 1 || u.Ad.ResidentSetSize != 3072 ||
		*u.Ad.WallClock != 30 || u.Ad.BatchJobID != "7.0" {
		t.Fatalf("finished: %+v", u)
	}
	if len(r.callsOf("condor_history")) != 0 {
		t.Fatal("condor_history ran for a job condor_q showed ended")
	}
	if keys := m.trackedKeys(); len(keys) != 0 {
		t.Fatalf("tracked: %v", keys)
	}
}

func TestCondorControl(t *testing.T) {
	answers := map[string]struct{ out, errOut string }{
		"condor_rm 1.0":      {"Job 1.0 marked for removal\n", ""},
		"condor_rm 2.0":      {"", "Job 2.0 not found\n"},
		"condor_rm 3.0":      {"", "Job 3.0 already marked for removal\n"},
		"condor_hold 4.0":    {"", "Job 4.0 already held\n"},
		"condor_release 5.0": {"", "Job 5.0 not held to be released\n"},
		"condor_hold 6.0":    {"", "Job 6.0 not found\n"},
		"condor_rm 7.0":      {"", "Permission denied to remove job 7.0\n"},
	}
	r := &scriptRunner{answer: func(name string, args []string) (string, string, error) {
		a, ok := answers[name+" "+strings.Join(args, " ")]
		if !ok || strings.Contains(a.out, "marked for removal") {
			return a.out, "", nil
		}
		return a.out, a.errOut, errors.New("exit status 1")
	}}
	h := &HTCondor{Runner: r, Limiter: newLimiter(noLimits())}
	for _, c := range []struct {
		op, id string
		ok     bool
	}{
		{ctlCancel, "1.0", true}, {ctlCancel, "2.0", true}, {ctlCancel, "3.0", true}, {ctlHold, "4.0", true},
		{ctlRelease, "5.0", true}, {ctlHold, "6.0", false}, {ctlCancel, "7.0", false}, {ctlCancel, "8; rm -rf", false},
	} {
		if err := h.control(t.Context(), c.op, c.id); (err == nil) != c.ok {
			t.Errorf("%s %s: %v", c.op, c.id, err)
		}
	}
}

func TestCondorCommandEnv(t *testing.T) {
	env := []string{"CONDOR_CONFIG=/etc/condor/condor_config", "_CONDOR_SCHEDD_NAME=other@ap", "_condor_TOOL_DEBUG=D_ALL",
		"HOME=/home/u", "SQUEUE_FORMAT=%i"}
	got := commandEnv("condor_q", env)
	if !slices.Equal(got, []string{"CONDOR_CONFIG=/etc/condor/condor_config", "HOME=/home/u", "SQUEUE_FORMAT=%i"}) {
		t.Fatalf("condor_q env: %q", got)
	}
	if got := commandEnv("ls", env); !slices.Equal(got, env) {
		t.Fatalf("ls env: %q", got)
	}
}

// condorHost is an HTCondor access point: condor_submit and condor_status
// on PATH, no Slurm.
func condorHost() *fakeRunner {
	r := newFakeRunner("condor_submit", "condor_q", "condor_status", "condor_version", "uname")
	r.set("condor_version", "$CondorVersion: 25.0.1 2025-06-01 BuildID: 1 $\n$CondorPlatform: x86_64_AlmaLinux9 $\n")
	r.set("condor_status "+strings.Join(condorStatusArgs, " "), strings.Join([]string{
		"X86_64\tLINUX\t64\t257000\t400000000\t0\tundefined",
		"X86_64\tLINUX\t64\t257000\t300000000\t0\tundefined",
		"X86_64\tLINUX\t128\t1031000\t800000000\t4\tNVIDIA A100-SXM4-80GB",
		"\taarch64\tLINUX\t72\t480000\t100000000\t0\tundefined",
		"X86_64\tLINUX\t1\t2048\t1000000\tundefined\tundefined",
		"garbage line",
	}, "\n")+"\n")
	return r
}

func TestHTCondorProbe(t *testing.T) {
	rep := testProber(condorHost(), nil).Run(t.Context(), []string{"batch.detect", "batch.htcondor"})
	if rep.Platform.BatchSystem != siteagent.BatchSystemHTCondor {
		t.Fatalf("platform batch system = %q", rep.Platform.BatchSystem)
	}
	res := rep.Probes["batch.htcondor"]
	if !res.OK {
		t.Fatalf("batch.htcondor = %+v", res)
	}
	data := decode[struct {
		Present bool              `json:"present"`
		Version string            `json:"version"`
		Slots   int               `json:"slots"`
		Shapes  []CondorSlotShape `json:"slot_shapes"`
	}](t, res)
	if !data.Present || !strings.Contains(data.Version, "25.0.1") || data.Slots != 5 || len(data.Shapes) != 4 {
		t.Fatalf("data = %+v", data)
	}
	want := CondorSlotShape{Arch: "X86_64", OpSys: "LINUX", CPUs: 64, MemoryMB: 257000, DiskKB: 300000000, Count: 2}
	if data.Shapes[0] != want {
		t.Fatalf("first shape %+v, want %+v", data.Shapes[0], want)
	}
	gpu := data.Shapes[1]
	if gpu.CPUs != 128 || gpu.GPUs != 4 || gpu.GPUType != "NVIDIA A100-SXM4-80GB" {
		t.Fatalf("GPU shape %+v", gpu)
	}

	// Without HTCondor, the probe says so.
	rep = testProber(newFakeRunner(), nil).Run(t.Context(), []string{"batch.htcondor"})
	if res := rep.Probes["batch.htcondor"]; !res.OK || string(res.Data) != `{"present":false}` {
		t.Fatalf("no HTCondor: %+v", res)
	}
}

// --batch-system picks HTCondor on a login node that has Slurm too.
func TestBatchSystemOverride(t *testing.T) {
	r := slurmHost()
	r.onPath["condor_submit"] = true
	p := testProber(r, nil)
	if d := p.DetectBatch(t.Context()); d.Detected != siteagent.BatchSystemSlurm {
		t.Fatalf("detected %q", d.Detected)
	}
	p.BatchSystem = siteagent.BatchSystemHTCondor
	d := p.DetectBatch(t.Context())
	if d.Detected != siteagent.BatchSystemHTCondor || !strings.Contains(d.Note, "--batch-system") {
		t.Fatalf("with the override: %+v", d)
	}
}

// The submit description as the real condor_submit reads it, where
// HTCondor is installed: -dry-run needs no schedd.
func TestCondorSubmitDescriptionDryRun(t *testing.T) {
	if _, err := exec.LookPath("condor_submit"); err != nil {
		t.Skip("condor_submit is not on PATH")
	}
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{siteagent.WrapperName: 0o700, "glidein.sh": 0o755, "data/a.txt": 0o644} {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	d := &siteagent.JobDescription{Wrapper: "x", Inputs: []siteagent.InputFile{{Name: "glidein.sh"}, {Name: "data/a.txt"}},
		Outputs: siteagent.OutputSpec{Files: []string{"res/r.txt"}},
		Batch: siteagent.BatchDirectives{Queue: "x86_64", CPUsPerNode: 2, MemoryMB: 4000, GPUs: 1, GPUType: "a100",
			WalltimeMinutes: 60, SubmitLines: []string{`+ProjectName = "chtc"`, "requirements = HasSingularity"}}}
	text, err := condorSubmitDescription(dir, "job-key-0301", 1, "tok1", d)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, condorSubmitName)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "condor_submit", "-dry-run", "-", file) //nolint:gosec // the test's own file
	cmd.Env = commandEnv("condor_submit", os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("condor_submit -dry-run: %v\n%s", err, out)
	}
	for _, want := range []string{"AllowedExecuteDuration=3600", `SiteAgentKey="job-key-0301"`, `SiteAgentSubmitId="tok1"`,
		`ProjectName="chtc"`, `ShouldTransferFiles="IF_NEEDED"`, `TransferInput="glidein.sh,data"`, "RequestCpus=2",
		`RequireGPUs=regexp("a100",DeviceName,"i")`, `(TARGET.Arch == "x86_64") && (HasSingularity)`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("condor_submit's job ad has no %s:\n%s", want, out)
		}
	}
}

// What the real condor_status and condor_q print, where HTCondor is
// installed, read from ad files: no pool or schedd needed.
func TestCondorToolOutputs(t *testing.T) {
	for _, tool := range []string{"condor_status", "condor_q"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	dir := t.TempDir()
	slots := filepath.Join(dir, "slots.ads")
	jobs := filepath.Join(dir, "jobs.ads")
	if err := os.WriteFile(slots, []byte(`MyType = "Machine"
Name = "slot1@e1"
Arch = "X86_64"
OpSys = "LINUX"
Cpus = 10
TotalSlotCpus = 64
Memory = 1000
TotalSlotMemory = 257000
Disk = 100
TotalSlotDisk = 400000000
GPUs = 0
TotalSlotGPUs = 2
GPUs_DeviceName = "NVIDIA A100-SXM4-80GB"
PartitionableSlot = true

MyType = "Machine"
Name = "slot1_1@e1"
Arch = "X86_64"
OpSys = "LINUX"
Cpus = 4
Memory = 1000
DynamicSlot = true

MyType = "Machine"
Name = "slot2@e2"
Arch = "aarch64"
OpSys = "LINUX"
Cpus = 1
Memory = 2048
Disk = 100

`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobs, []byte(`MyType = "Job"
ClusterId = 7
ProcId = 0
JobStatus = 5
HoldReason = "The job exceeded allowed execute duration of 0:10:00"
HoldReasonCode = 47
ResidentSetSize = 3072
RemoteHost = "slot1_1@e7.example.org"
RequestMemory = ifThenElse(MemoryUsage =!= undefined, MemoryUsage, 1000)

MyType = "Job"
ClusterId = 8
ProcId = 0
JobStatus = 4
ExitBySignal = false
ExitCode = 3
RemoteWallClockTime = 61.0
RequestCpus = 2

`), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed tools, the test's own files
		cmd.Env = commandEnv(name, os.Environ())
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(out)
	}

	shapes, n, cut := parseCondorSlots(run("condor_status", append([]string{"-ads", slots}, condorStatusArgs...)...))
	want := []CondorSlotShape{
		{Arch: "X86_64", OpSys: "LINUX", CPUs: 64, MemoryMB: 257000, DiskKB: 400000000, GPUs: 2, GPUType: "NVIDIA A100-SXM4-80GB", Count: 1},
		{Arch: "aarch64", OpSys: "LINUX", CPUs: 1, MemoryMB: 2048, DiskKB: 100, Count: 1},
	}
	if n != 2 || cut || !slices.Equal(shapes, want) {
		t.Fatalf("slots %d (cut %v), shapes %+v", n, cut, shapes)
	}

	ads, err := parseCondorJSON(run("condor_q", "-jobads", jobs, "-json", "-attributes", condorAttrs, "7.0", "8.0"))
	if err != nil || len(ads) != 2 {
		t.Fatalf("condor_q: %+v %v", ads, err)
	}
	held, done := ads[0], ads[1]
	if id, _ := held.jobID(); id != "7.0" || held.integer("HoldReasonCode") != 47 || hostOf(held.str("RemoteHost")) != "e7.example.org" {
		t.Errorf("held job %+v", held)
	}
	if h := accountingOf("7.0", held); h.ReqMemMB != 0 {
		t.Errorf("RequestMemory as an expression was read as %d MB", h.ReqMemMB)
	}
	a := accountingOf("8.0", done)
	if a.State != "COMPLETED" || a.ExitCode != 3 || a.Elapsed != 61 || a.AllocCPUs != 2 || a.MaxRSS != -1 {
		t.Errorf("finished job %+v", a)
	}
	if out := run("condor_q", "-jobads", jobs, "-json", "-attributes", "ClusterId", "99.0"); out != "" {
		ads, err := parseCondorJSON(out)
		if err != nil || len(ads) != 0 {
			t.Errorf("no match: %q", out)
		}
	}
}

// The job's output and error are the HTCondor job's when they have
// HTCondor's sandbox names, as the GAHP gives them; those names are
// refused anywhere else.
func TestCondorStreams(t *testing.T) {
	for _, c := range []struct {
		o              siteagent.OutputSpec
		stdout, stderr string
		err            string
	}{
		{siteagent.OutputSpec{Stdout: "_condor_stdout", Stderr: "_condor_stderr"}, "/d/_condor_stdout", "/d/_condor_stderr", ""},
		{siteagent.OutputSpec{Stdout: "_condor_stdout"}, "/d/_condor_stdout", "/d/.htcondor_condor.err", ""},
		{siteagent.OutputSpec{Stdout: "out.txt", Stderr: "err.txt"}, "/d/.htcondor_condor.out", "/d/.htcondor_condor.err", ""},
		{siteagent.OutputSpec{Stdout: "_condor_stderr"}, "", "", "job's own output"},
		{siteagent.OutputSpec{Files: []string{"_condor_stdout"}}, "", "", "job's own output"},
	} {
		stdout, stderr, err := condorStreams("/d", c.o)
		if stdout != c.stdout || stderr != c.stderr || (c.err == "") != (err == nil) ||
			(err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%+v: %q %q %v", c.o, stdout, stderr, err)
		}
	}
}

// boundedFake is a fakeRunner that records the output bound asked of it.
type boundedFake struct {
	*fakeRunner
	max *int
}

func (b boundedFake) withMaxOutput(n int) Runner { *b.max = n; return b }

// condor_status gets a bound of its own, far past the probes' 64 KiB,
// and a last line cut at the bound is left out and said to be.
func TestHTCondorProbeOutputBound(t *testing.T) {
	r := condorHost()
	full := r.outputs["condor_status "+strings.Join(condorStatusArgs, " ")].stdout
	var got int
	p := testProber(r, nil)
	p.Runner = boundedFake{fakeRunner: r, max: &got}
	rep := p.Run(t.Context(), []string{"batch.htcondor"})
	if got != maxCondorStatusOutput || got <= siteagent.MaxProbeRawBytes {
		t.Fatalf("condor_status bound %d", got)
	}
	if res := rep.Probes["batch.htcondor"]; !res.OK || strings.Contains(string(res.Data), "truncated") {
		t.Fatalf("whole output: %+v", res)
	}
	if e, ok := (ExecRunner{}).withMaxOutput(maxCondorStatusOutput).(ExecRunner); !ok || e.MaxOutput != maxCondorStatusOutput {
		t.Fatalf("ExecRunner bound: %+v", e)
	}

	// Cut in the middle of the GPU slot's line: its "12" cores must not
	// be read as a slot of 12 cores.
	i := strings.Index(full, "128\t1031000")
	shapes, n, cut := parseCondorSlots(full[:i+2])
	if !cut || n != 2 || len(shapes) != 1 || shapes[0].CPUs != 64 {
		t.Fatalf("cut output: %d slots, cut %v, %+v", n, cut, shapes)
	}
	r.set("condor_status "+strings.Join(condorStatusArgs, " "), full[:i+2])
	rep = testProber(r, nil).Run(t.Context(), []string{"batch.htcondor"})
	if res := rep.Probes["batch.htcondor"]; !res.OK || !strings.Contains(string(res.Data), `"truncated":true`) {
		t.Fatalf("cut probe: %+v", res)
	}
	if _, n, cut := parseCondorSlots(""); n != 0 || cut {
		t.Fatalf("empty: %d %v", n, cut)
	}
}

// historyRunner answers condor_q with queue and condor_history with
// history's answer.
func historyRunner(mu *sync.Mutex, queue *string, history func() (string, string, error)) *scriptRunner {
	return &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "condor_q":
			return *queue, "", nil
		case "condor_history":
			return history()
		}
		return "", "", nil
	}}
}

// A schedd without history is errNoAccounting: jobs that left the queue
// are decided at once, from what condor_q showed of them and their
// directories, and condor_history is not asked again.
func TestCondorNoHistory(t *testing.T) {
	for _, said := range []string{
		"Error: No passed search file and configuration key HISTORY is unset.\n",
		"Error opening history file /var/lib/condor/spool/history: Permission denied\n",
	} {
		s := newJobsServer(t)
		base := t.TempDir()
		var mu sync.Mutex
		queue := `[{"ClusterId": 11, "ProcId": 0, "JobStatus": 4, "ExitCode": 0, "RemoteWallClockTime": 42},
  {"ClusterId": 12, "ProcId": 0, "JobStatus": 2}]`
		r := historyRunner(&mu, &queue, func() (string, string, error) { return "", said, errors.New("exit status 1") })
		m := condorManager(s.client(), r, base)
		for _, k := range []string{"job-key-0011", "job-key-0012"} {
			_ = os.MkdirAll(filepath.Join(base, k), 0o700)
			_ = os.WriteFile(filepath.Join(base, k, siteagent.ExitStatusName), []byte("0\n"), 0o600)
		}
		m.track(&tracked{key: "job-key-0011", batchID: "11.0", generation: 1})
		m.track(&tracked{key: "job-key-0012", batchID: "12.0", generation: 1})
		m.cycle(t.Context()) // 11 ended in the queue: its record is condor_q's
		mu.Lock()
		queue = ""
		mu.Unlock()
		m.cycle(t.Context()) // 12 left unseen: condor_history has no history
		byKey := map[string]siteagent.AgentJobUpdate{}
		for _, u := range s.updates() {
			byKey[u.Key] = u
		}
		if u := byKey["job-key-0011"]; u.State != siteagent.BatchFinished || u.Ad.WallClock == nil || *u.Ad.WallClock != 42 {
			t.Errorf("%q: 11 %+v", said, u)
		}
		if u := byKey["job-key-0012"]; u.State != siteagent.BatchFinished || *u.Ad.ExitCode != 0 {
			t.Errorf("%q: 12 %+v", said, u)
		}
		if !m.noAccounting.Load() || len(r.callsOf("condor_history")) != 1 {
			t.Errorf("%q: no accounting %v, condor_history ran %d times", said, m.noAccounting.Load(), len(r.callsOf("condor_history")))
		}
		if _, ok := m.batch.takeEnded("11.0"); ok {
			t.Errorf("%q: condor_q's record of 11 outlived its decision", said)
		}
		// A job dropped before it is decided takes its record with it.
		mu.Lock()
		queue = `[{"ClusterId": 14, "ProcId": 0, "JobStatus": 4}]`
		mu.Unlock()
		m.track(&tracked{key: "job-key-0014", batchID: "14.0", generation: 1})
		if _, err := m.batch.queue(t.Context(), []string{"14.0"}); err != nil {
			t.Fatal(err)
		}
		m.untrack("job-key-0014")
		if _, ok := m.batch.takeEnded("14.0"); ok {
			t.Errorf("%q: condor_q's record of 14 outlived the job", said)
		}
	}
}

// Any other condor_history failure counts as no record: after its tries
// the job is decided from its directory.
func TestCondorHistoryFailuresCountAsMisses(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	var mu sync.Mutex
	queue := ""
	r := historyRunner(&mu, &queue, func() (string, string, error) {
		return "", "Error: the history helper exited unexpectedly\n", errors.New("exit status 1")
	})
	m := condorManager(s.client(), r, base)
	_ = os.MkdirAll(filepath.Join(base, "job-key-0013"), 0o700)
	_ = os.WriteFile(filepath.Join(base, "job-key-0013", siteagent.ExitStatusName), []byte("3\n"), 0o600)
	m.track(&tracked{key: "job-key-0013", batchID: "13.0", generation: 1})
	for i := 1; i <= sacctTries; i++ {
		m.cycle(t.Context())
		if done := len(m.trackedKeys()) == 0; done != (i == sacctTries) {
			t.Fatalf("after %d failures, decided %v", i, done)
		}
	}
	ups := s.updates()
	if u := ups[len(ups)-1]; u.State != siteagent.BatchFinished || *u.Ad.ExitCode != 3 {
		t.Fatalf("decided %+v", u)
	}
	if m.noAccounting.Load() {
		t.Fatal("a failing condor_history was taken for no history")
	}
}

// The extra lines the agent refuses that a reader might take for inert
// do take effect in the real condor_submit, where it is installed.
func TestRefusedSubmitLinesTakeEffect(t *testing.T) {
	if _, err := exec.LookPath("condor_submit"); err != nil {
		t.Skip("condor_submit is not on PATH")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, siteagent.WrapperName)
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for line, attr := range map[string]string{
		"TransferOut = false": "TransferOut=false", "LeaveJobInQueue = true": "LeaveJobInQueue=true",
		"UserLog = /tmp/l": `UserLog="/tmp/l"`, "deferral_time = 1": "DeferralTime=1", "cron_minute = 5": `CronMinute="5"`,
		"job_iwd = /tmp": `Iwd="/tmp"`, "stdout = foo": `Out="foo"`, `arguments2 = "a b"`: `Arguments="a b"`,
	} {
		if _, _, err := siteagent.ParseSubmitLine(line); err == nil {
			t.Errorf("%q was accepted", line)
		}
		file := filepath.Join(dir, "x.sub")
		if err := os.WriteFile(file, []byte("executable = "+exe+"\n"+line+"\nqueue 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		cmd := exec.CommandContext(ctx, "condor_submit", "-dry-run", "-", file) //nolint:gosec // the test's own file
		cmd.Env = commandEnv("condor_submit", os.Environ())
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil || !strings.Contains(string(out), "\n"+attr+"\n") {
			t.Errorf("%q: condor_submit does not set %s (%v):\n%s", line, attr, err, out)
		}
	}
}

// Controls asked for while a command runs go together in the next one,
// each id given its own result from the line the command printed for it.
func TestCondorControlBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		r := &scriptRunner{answerCtx: func(ctx context.Context, name string, args []string) (string, string, error) {
			sorted := slices.Sorted(slices.Values(args)) // the order the requests came in
			switch strings.Join(append([]string{name}, sorted...), " ") {
			case "condor_rm 1.0":
				select {
				case <-release:
				case <-ctx.Done():
					return "", "", ctx.Err()
				}
				return "Job 1.0 marked for removal\n", "", nil
			case "condor_rm 2.0 3.0 4.0 5.0":
				return "Job 2.0 marked for removal\nJob 4.0 marked for removal\n",
					"Job 3.0 not found\nJob 5.0 cannot be removed: Permission denied\n", errors.New("exit status 1")
			case "condor_hold 6.0":
				return "Job 6.0 held\n", "", nil
			}
			return "", "unexpected", errors.New("exit status 1")
		}}
		h := &HTCondor{Runner: r, Limiter: newLimiter(noLimits())}
		results := map[string]chan error{}
		ask := func(op, id string) {
			ch := make(chan error, 1)
			results[id] = ch
			go func() { ch <- h.control(t.Context(), op, id) }()
		}
		ask(ctlCancel, "1.0")
		synctest.Wait() // condor_rm 1.0 is running
		for _, id := range []string{"2.0", "3.0", "4.0", "5.0"} {
			ask(ctlCancel, id)
		}
		ask(ctlHold, "6.0")
		synctest.Wait() // the cancels wait for the next command
		close(release)
		for id, ok := range map[string]bool{"1.0": true, "2.0": true, "3.0": true, "4.0": true, "5.0": false, "6.0": true} {
			if err := <-results[id]; (err == nil) != ok {
				t.Errorf("%s: %v", id, err)
			}
		}
		if rm := r.callsOf("condor_rm"); len(rm) != 2 || len(rm[1]) != 4 {
			t.Errorf("condor_rm calls: %q", rm)
		}
	})
}

// A job of this generation already in the queue -- submitted by an agent
// that stopped before recording it -- is taken, not submitted again.
func TestCondorSubmitAdoptsAnEarlierSubmit(t *testing.T) {
	for _, c := range []struct {
		name, queue, id, err string
	}{
		{"one", `[{"ClusterId": 77, "ProcId": 0}]`, "77.0", ""},
		{"two", `[{"ClusterId": 77, "ProcId": 0}, {"ClusterId": 79, "ProcId": 0}]`, "", "77.0, 79.0"},
		{"none", "", "80.0", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
				if name == "condor_submit" {
					return "80.0 - 80.0\n", "", nil
				}
				return c.queue, "", nil
			}}
			h := &HTCondor{Runner: r, Limiter: newLimiter(noLimits())}
			id, err := h.submit(t.Context(), &submission{args: []string{"-terse", "/d/x.sub"}, key: "job-key-0401",
				token: "tok1", generation: 2})
			if id != c.id || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("%q, %v; want %q, %q", id, err, c.id, c.err)
			}
			q := r.callsOf("condor_q")
			if len(q) != 1 || !slices.Contains(q[0],
				`SiteAgentKey == "job-key-0401" && SiteAgentGeneration == 2 && JobStatus != 3 && JobStatus != 4`) {
				t.Fatalf("condor_q calls: %q", q)
			}
			if n := len(r.callsOf("condor_submit")); (n == 1) != (c.name == "none") {
				t.Fatalf("condor_submit ran %d times", n)
			}
		})
	}
}

// condor_submit that fails but prints the job it made: that job is
// taken.
func TestCondorSubmitFailsWithAnID(t *testing.T) {
	r := &scriptRunner{answer: func(name string, _ []string) (string, string, error) {
		if name == "condor_submit" {
			return "81.0 - 81.0\n", "WARNING: something after the commit\n", errors.New("exit status 1")
		}
		return "", "", nil
	}}
	h := &HTCondor{Runner: r, Limiter: newLimiter(noLimits())}
	id, err := h.submit(t.Context(), &submission{args: []string{"-terse", "/d/x.sub"}, key: "job-key-0402", token: "tok1"})
	if id != "81.0" || err != nil {
		t.Fatalf("%q %v", id, err)
	}
	if len(r.callsOf("condor_q")) != 0 {
		t.Fatal("a job condor_submit named was looked for")
	}
}
