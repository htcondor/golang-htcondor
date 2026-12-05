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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/siteagent"
)

// fakeCondor is the login node's schedd and collector, for the agent's
// HTCondor backend: its queue and history answer queries by evaluating
// the query's constraint against each ad, as the schedd does.
type fakeCondor struct {
	mu      sync.Mutex
	queue   []*classad.ClassAd
	hist    []*classad.ClassAd
	histErr error
	slotAds []*classad.ClassAd
	check   scheddCheck
	pingErr error
	// submitFn answers a submit; the next cluster id from 100 when nil.
	submitFn func(ctx context.Context, description string) (int, error)
	// actFn answers a job action; every id done when nil.
	actFn     func(ctx context.Context, action htcondor.JobAction, ids []string) (map[string]htcondor.ActionResult, error)
	next      int
	calls     []string
	submitted []string
}

func ads(t *testing.T, texts ...string) []*classad.ClassAd {
	t.Helper()
	out := make([]*classad.ClassAd, 0, len(texts))
	for _, s := range texts {
		ad, err := classad.Parse(s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		out = append(out, ad)
	}
	return out
}

func (f *fakeCondor) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeCondor) callsOf(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeCondor) setQueue(q []*classad.ClassAd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = q
}

func matching(t []*classad.ClassAd, constraint string) ([]*classad.ClassAd, error) {
	var out []*classad.ClassAd
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	for _, ad := range t {
		v := ad.EvaluateExprWithTarget(expr, nil)
		if b, err := v.BoolValue(); err == nil && b {
			out = append(out, ad)
		}
	}
	return out, nil
}

func (f *fakeCondor) params() htcondor.SubmitParams {
	return htcondor.SubmitParamMap{"FILESYSTEM_DOMAIN": "login.example.org"}
}

func (f *fakeCondor) submit(ctx context.Context, description string) (int, error) {
	f.record("submit")
	f.mu.Lock()
	f.submitted = append(f.submitted, description)
	fn := f.submitFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, description)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	return 99 + f.next, nil
}

func (f *fakeCondor) jobs(_ context.Context, constraint string, _ []string) ([]*classad.ClassAd, error) {
	f.record("jobs " + constraint)
	f.mu.Lock()
	defer f.mu.Unlock()
	return matching(f.queue, constraint)
}

func (f *fakeCondor) history(_ context.Context, constraint string, _ []string, limit, scanLimit int) ([]*classad.ClassAd, error) {
	f.record(fmt.Sprintf("history %s limit=%d scan=%d", constraint, limit, scanLimit))
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.histErr != nil {
		return nil, f.histErr
	}
	return matching(f.hist, constraint)
}

func (f *fakeCondor) act(ctx context.Context, action htcondor.JobAction, ids []string, _ string) (map[string]htcondor.ActionResult, error) {
	f.record(fmt.Sprintf("act %d %s", action, strings.Join(slices.Sorted(slices.Values(ids)), " ")))
	if f.actFn != nil {
		return f.actFn(ctx, action, ids)
	}
	out := map[string]htcondor.ActionResult{}
	for _, id := range ids {
		out[id] = htcondor.AR_SUCCESS
	}
	return out, nil
}

func (f *fakeCondor) slots(_ context.Context, constraint string, _ []string, each func(*classad.ClassAd)) error {
	f.record("slots " + constraint)
	got, err := matching(f.slotAds, constraint)
	if err != nil {
		return err
	}
	for _, ad := range got {
		each(ad)
	}
	return nil
}

func (f *fakeCondor) ping(context.Context) (scheddCheck, error) { return f.check, f.pingErr }

// condorManager is a job manager whose batch system is a fake HTCondor,
// its submits' tokens fixed.
func condorManager(cl *siteagent.Client, base string, f *fakeCondor) *jobManager {
	m := testManager(cl, &scriptRunner{}, base)
	m.useBatchSystem(siteagent.BatchSystemHTCondor)
	h := m.batch.(*HTCondor)
	h.Client = f
	h.token = func() string { return "tok1" }
	return m
}

func newCondorBackend(f *fakeCondor, lim Limits) *HTCondor {
	return &HTCondor{Client: f, Limiter: newLimiter(lim), token: func() string { return "tok1" }}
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

// The submit description as the library's submit parser, the one that
// submits it, reads it: every command the agent writes takes effect.
func TestCondorSubmitDescriptionParses(t *testing.T) {
	d := &siteagent.JobDescription{Wrapper: "x", Inputs: []siteagent.InputFile{{Name: "glidein.sh"}, {Name: "data/a.txt"}},
		Outputs: siteagent.OutputSpec{Stdout: "_condor_stdout", Files: []string{"res/r.txt"}},
		Batch: siteagent.BatchDirectives{Queue: "x86_64", CPUsPerNode: 2, MemoryMB: 4000, GPUs: 1, GPUType: "a100",
			WalltimeMinutes: 60, SubmitLines: []string{`+ProjectName = "chtc"`, "requirements = HasSingularity",
				"accounting_group = group_physics"}}}
	text, err := condorSubmitDescription("/scratch/u/jobs/job-key-0301", "job-key-0301", 3, "tok1", d)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCondor{}
	if err := checkCondorSubmit(text, f.params()); err != nil {
		t.Fatal(err)
	}
	sf, err := htcondor.ParseSubmitFileWithOptions(strings.NewReader(text), htcondor.SubmitParseOptions{Params: f.params()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sf.Submit(1)
	if err != nil {
		t.Fatal(err)
	}
	ad := res.ProcAds[0]
	for k, want := range map[string]string{
		"Cmd": "/scratch/u/jobs/job-key-0301/.htcondor_job.sh", "Iwd": "/scratch/u/jobs/job-key-0301",
		"Out": "/scratch/u/jobs/job-key-0301/_condor_stdout", "ShouldTransferFiles": "IF_NEEDED",
		"WhenToTransferOutput": "ON_EXIT", "TransferInput": "glidein.sh,data",
		"TransferOutput": "res/r.txt,_condor_stdout,.htcondor_exit_status", "SiteAgentKey": "job-key-0301",
		"SiteAgentSubmitId": "tok1", "ProjectName": "chtc", "AcctGroup": "group_physics",
		"FileSystemDomain": "login.example.org", "JobBatchName": "htcondor-job-key-0301",
	} {
		if got := adStr(ad, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for k, want := range map[string]int64{"AllowedExecuteDuration": 3600, "RequestCpus": 2, "RequestMemory": 4000,
		"RequestGpus": 1, "SiteAgentGeneration": 3, "JobUniverse": 5} {
		if got := adInt(ad, k); got != want {
			t.Errorf("%s = %d, want %d", k, got, want)
		}
	}
	if !adBool(ad, "PreserveRelativePaths") {
		t.Error("PreserveRelativePaths is not true")
	}
	for k, want := range map[string]string{"RequireGPUs": `regexp("a100", DeviceName, "i")`,
		"Requirements": `(TARGET.Arch == "x86_64") && HasSingularity`} {
		if e, ok := ad.Lookup(k); !ok || !strings.Contains(e.String(), want) {
			t.Errorf("%s = %v, want it to hold %s", k, e, want)
		}
	}
}

// Lines the agent refuses that a reader might take for inert do take
// effect in the submit parser that submits the job. (condor_submit also
// takes TransferOut and TransferErr bare, which this parser does not;
// the agent refuses them all the same.)
func TestRefusedSubmitLinesTakeEffect(t *testing.T) {
	for line, attr := range map[string]string{
		"LeaveJobInQueue = true": "LeaveJobInQueue", "UserLog = /tmp/l": "UserLog",
		"deferral_time = 1": "DeferralTime", "job_iwd = /tmp": "Iwd", "stdout = foo": "Out",
		`arguments2 = "a b"`: "Arguments",
	} {
		if _, _, err := siteagent.ParseSubmitLine(line); err == nil {
			t.Errorf("%q was accepted", line)
		}
		sf, err := htcondor.ParseSubmitFile(strings.NewReader("executable = /bin/true\n" + line + "\nqueue\n"))
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		plain, err := htcondor.ParseSubmitFile(strings.NewReader("executable = /bin/true\nqueue\n"))
		if err != nil {
			t.Fatal(err)
		}
		with, err1 := sf.Submit(1)
		without, err2 := plain.Submit(1)
		if err1 != nil || err2 != nil {
			t.Fatalf("%q: %v %v", line, err1, err2)
		}
		a, _ := with.ProcAds[0].Lookup(attr)
		b, _ := without.ProcAds[0].Lookup(attr)
		if a == nil || (b != nil && a.String() == b.String()) {
			t.Errorf("%q: %s is %v with it and %v without", line, attr, a, b)
		}
	}
}

// A line the agent's rules let through but the submit parser refuses is
// the job's error at prepare, before anything reaches the schedd.
func TestCondorPrepareRefusesWhatTheParserRefuses(t *testing.T) {
	base := t.TempDir()
	f := &fakeCondor{}
	m := condorManager(nil, base, f)
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\n", Batch: siteagent.BatchDirectives{
		SubmitLines: []string{"request_disk = 10 parsecs"}}}
	res := m.handle(t.Context(), submitTask(t, "job-key-0501", 1, desc))
	if res.OK || !strings.Contains(res.Error, "submit description") {
		t.Fatalf("%+v", res)
	}
	if len(f.callsOf("submit")) != 0 {
		t.Fatal("a refused job reached the schedd")
	}
}

// A submit through the job manager writes the submit description in the
// job's directory, submits it to the schedd, records it, and tracks the
// job by its id.
func TestCondorSubmitThroughManager(t *testing.T) {
	base := t.TempDir()
	f := &fakeCondor{submitFn: func(context.Context, string) (int, error) { return 123, nil }}
	m := condorManager(nil, base, f)
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\n", Batch: siteagent.BatchDirectives{CPUsPerNode: 2, WalltimeMinutes: 10}}
	if id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-0101", 1, desc))); id != "123.0" {
		t.Fatalf("batch id %q", id)
	}
	dir := filepath.Join(base, "job-key-0101")
	text, err := os.ReadFile(filepath.Join(dir, condorSubmitName)) //nolint:gosec // the test's own directory
	if err != nil || !strings.Contains(string(text), "\nallowed_execute_duration = 600\n") {
		t.Fatalf("submit description: %s %v", text, err)
	}
	if len(f.submitted) != 1 || f.submitted[0] != string(text) {
		t.Fatalf("submitted %q", f.submitted)
	}
	if keys := m.trackedKeys(); !slices.Equal(keys, []string{"job-key-0101"}) {
		t.Fatalf("tracked %v", keys)
	}
	// sbatch options are refused on an HTCondor cluster, before any call.
	desc.Batch.ExtraArgs = []string{"--qos=low"}
	if res := m.handle(t.Context(), submitTask(t, "job-key-0102", 1, desc)); res.OK || !strings.Contains(res.Error, "runs HTCondor") {
		t.Fatalf("sbatch options: %+v", res)
	}
	if len(f.callsOf("submit")) != 1 {
		t.Fatal("refused job reached the schedd")
	}
}

// When a submit's answer is lost -- it timed out, or the schedd could
// not be reached -- the job is looked for by its key and this submit's
// token. A submit the schedd refused is not looked for.
func TestCondorSubmitFindsJobByMarks(t *testing.T) {
	timeout := func(ctx context.Context, _ string) (int, error) { <-ctx.Done(); return 0, ctx.Err() }
	for _, c := range []struct {
		name   string
		submit func(context.Context, string) (int, error)
		queue  []string
		id     string
		err    string
	}{
		{"timeout", timeout, []string{`[ClusterId = 56; ProcId = 0; SiteAgentKey = "job-key-0201"; SiteAgentSubmitId = "tok9"]`}, "56.0", ""},
		{"unreachable", func(context.Context, string) (int, error) {
			return 0, fmt.Errorf("failed to connect: %w", syscall.ECONNREFUSED)
		}, []string{`[ClusterId = 57; ProcId = 0; SiteAgentKey = "job-key-0201"; SiteAgentSubmitId = "tok9"]`}, "57.0", ""},
		{"not there", timeout, []string{`[ClusterId = 58; ProcId = 0; SiteAgentKey = "job-key-0201"; SiteAgentSubmitId = "other"]`},
			"", "may or may not have been submitted"},
		{"refused", func(context.Context, string) (int, error) { return 0, errors.New("permission denied to submit") },
			[]string{`[ClusterId = 59; ProcId = 0; SiteAgentKey = "job-key-0201"; SiteAgentSubmitId = "tok9"]`}, "", "permission denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lim := noLimits()
			lim.CommandTimeout = 100 * time.Millisecond
			f := &fakeCondor{submitFn: c.submit, queue: ads(t, c.queue...)}
			h := newCondorBackend(f, lim)
			id, err := h.submit(t.Context(), &submission{description: "x", key: "job-key-0201", token: "tok9"})
			if id != c.id || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("%q, %v; want %q, %q", id, err, c.id, c.err)
			}
			if looked := len(f.callsOf("jobs ")); (looked == 1) != (c.name != "refused") {
				t.Fatalf("looked %d times", looked)
			}
		})
	}
}

// A job of this generation already in the queue -- submitted by an agent
// that stopped before recording it -- is taken, not submitted again.
func TestCondorSubmitAdoptsAnEarlierSubmit(t *testing.T) {
	for _, c := range []struct {
		name  string
		queue []string
		id    string
		err   string
	}{
		{"one", []string{`[ClusterId = 77; ProcId = 0; SiteAgentKey = "job-key-0401"; SiteAgentGeneration = 2; JobStatus = 1]`,
			`[ClusterId = 76; ProcId = 0; SiteAgentKey = "job-key-0401"; SiteAgentGeneration = 1; JobStatus = 5]`,
			`[ClusterId = 75; ProcId = 0; SiteAgentKey = "job-key-0401"; SiteAgentGeneration = 2; JobStatus = 3]`}, "77.0", ""},
		{"two", []string{`[ClusterId = 77; ProcId = 0; SiteAgentKey = "job-key-0401"; SiteAgentGeneration = 2; JobStatus = 1]`,
			`[ClusterId = 79; ProcId = 0; SiteAgentKey = "job-key-0401"; SiteAgentGeneration = 2; JobStatus = 2]`}, "", "77.0, 79.0"},
		{"none", []string{`[ClusterId = 76; ProcId = 0; SiteAgentKey = "job-key-0401"; SiteAgentGeneration = 1; JobStatus = 5]`}, "100.0", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeCondor{queue: ads(t, c.queue...)}
			h := newCondorBackend(f, noLimits())
			id, err := h.submit(t.Context(), &submission{description: "x", key: "job-key-0401", token: "tok1", generation: 2})
			if id != c.id || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("%q, %v; want %q, %q", id, err, c.id, c.err)
			}
			if n := len(f.callsOf("submit")); (n == 1) != (c.name == "none") {
				t.Fatalf("submitted %d times", n)
			}
		})
	}
}

// condorQueueAds are the queue's jobs: idle, running, held, completed in
// the queue, removed in the queue, and one not asked about.
func condorQueueAds(t *testing.T) []*classad.ClassAd {
	return ads(t,
		`[ClusterId = 101; ProcId = 0; JobStatus = 1; RequestMemory = ifThenElse(MemoryUsage =!= undefined, MemoryUsage, 1000)]`,
		`[ClusterId = 102; ProcId = 0; JobStatus = 2; RemoteHost = "slot1_3@e1001.chtc.wisc.edu"; ResidentSetSize = 2048]`,
		`[ClusterId = 103; ProcId = 0; JobStatus = 5; HoldReason = "The job exceeded allowed execute duration of 1:00:00"; HoldReasonCode = 47; HoldReasonSubCode = 0]`,
		`[ClusterId = 104; ProcId = 0; JobStatus = 4; ExitBySignal = false; ExitCode = 0; RemoteWallClockTime = 61.0;
		  RemoteUserCpu = 30.0; RemoteSysCpu = 1.0; ResidentSetSize = 4096; CpusProvisioned = 2; MemoryProvisioned = 2048;
		  LastRemoteHost = "slot1_1@e1002.chtc.wisc.edu"]`,
		`[ClusterId = 105; ProcId = 0; JobStatus = 3; RemoveReason = "via condor_rm (by user alice)"]`,
		`[ClusterId = 999; ProcId = 0; JobStatus = 2]`)
}

var condorQueueIDs = []string{"101.0", "102.0", "103.0", "104.0", "105.0", "106.0"}

func TestCondorQueue(t *testing.T) {
	f := &fakeCondor{queue: condorQueueAds(t)}
	h := newCondorBackend(f, noLimits())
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
	if c := f.callsOf("jobs "); len(c) != 1 || !strings.Contains(c[0], "(ClusterId == 106 && ProcId == 0)") {
		t.Errorf("queries: %q", c)
	}
	if a := accountingOf("101.0", condorQueueAds(t)[0]); a.ReqMemMB != 0 {
		t.Errorf("RequestMemory as an expression was read as %d MB", a.ReqMemMB)
	}
}

// Jobs the queue showed ended are answered from what it showed; the
// rest from the schedd's history.
func TestCondorAccounting(t *testing.T) {
	f := &fakeCondor{queue: condorQueueAds(t), hist: ads(t,
		`[ClusterId = 106; ProcId = 0; JobStatus = 4; ExitBySignal = true; ExitSignal = 9; RequestCpus = 1;
		  RequestMemory = 1000; LastRemoteHost = "slot1@e1003"]`)}
	h := newCondorBackend(f, noLimits())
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
	hist := f.callsOf("history ")
	if len(hist) != 1 || hist[0] != "history (ClusterId == 106 && ProcId == 0) limit=1 scan=20000" {
		t.Fatalf("history queries: %q", hist)
	}
	// What the queue showed is kept until the job is decided.
	if a, ok := h.takeEnded("104.0"); !ok || a.State != "COMPLETED" {
		t.Fatalf("taken: %+v %v", a, ok)
	}
	if _, ok := h.takeEnded("104.0"); ok {
		t.Fatal("taken twice")
	}
}

// A job's life through the status cycle: running with its memory, then
// held by the pool for its run time, then finished.
func TestCondorStatusCycle(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	f := &fakeCondor{queue: ads(t, `[ClusterId = 7; ProcId = 0; JobStatus = 2; RemoteHost = "slot1_1@e7"; ResidentSetSize = 3072]`)}
	m := condorManager(s.client(), base, f)
	m.track(&tracked{key: "job-key-0007", batchID: "7.0", generation: 1, outputs: siteagent.OutputSpec{Files: []string{"result"}}})
	m.cycle(t.Context())
	ups := s.updates()
	if len(ups) != 1 || ups[0].State != siteagent.BatchRunning || ups[0].Ad.WorkerNode != "e7" || ups[0].Ad.ResidentSetSize != 3072 {
		t.Fatalf("running: %+v", ups)
	}
	f.setQueue(ads(t, `[ClusterId = 7; ProcId = 0; JobStatus = 5; HoldReason = "The job exceeded allowed execute duration of 0:10:00"; HoldReasonCode = 47]`))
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
	f.setQueue(ads(t, `[ClusterId = 7; ProcId = 0; JobStatus = 4; ExitCode = 0; ExitBySignal = false; RemoteWallClockTime = 30]`))
	m.cycle(t.Context())
	ups = s.updates()
	u := ups[len(ups)-1]
	if u.State != siteagent.BatchFinished || *u.Ad.ExitCode != 0 || len(u.Outputs) != 1 || u.Ad.ResidentSetSize != 3072 ||
		*u.Ad.WallClock != 30 || u.Ad.BatchJobID != "7.0" {
		t.Fatalf("finished: %+v", u)
	}
	if len(f.callsOf("history ")) != 0 {
		t.Fatal("the history was asked of a job the queue showed ended")
	}
	if keys := m.trackedKeys(); len(keys) != 0 {
		t.Fatalf("tracked: %v", keys)
	}
}

// Each job's result is the schedd's answer for it: a job already in the
// state asked for counts as done.
func TestCondorControlResults(t *testing.T) {
	f := &fakeCondor{actFn: func(_ context.Context, _ htcondor.JobAction, ids []string) (map[string]htcondor.ActionResult, error) {
		out := map[string]htcondor.ActionResult{}
		for _, id := range ids {
			out[id] = map[string]htcondor.ActionResult{"1.0": htcondor.AR_SUCCESS, "2.0": htcondor.AR_NOT_FOUND,
				"3.0": htcondor.AR_ALREADY_DONE, "4.0": htcondor.AR_ALREADY_DONE, "5.0": htcondor.AR_BAD_STATUS,
				"6.0": htcondor.AR_NOT_FOUND, "7.0": htcondor.AR_PERMISSION_DENIED}[id]
		}
		return out, nil
	}}
	h := newCondorBackend(f, noLimits())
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
	if acts := f.callsOf("act 3 "); len(acts) != 4 { // JA_REMOVE_JOBS
		t.Errorf("removes: %q", acts)
	}
	// A schedd that cannot be reached fails them all.
	f.actFn = func(context.Context, htcondor.JobAction, []string) (map[string]htcondor.ActionResult, error) {
		return nil, fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	}
	if err := h.control(t.Context(), ctlHold, "9.0"); !errors.Is(err, errCondorBusy) {
		t.Errorf("unreachable: %v", err)
	}
}

// Controls asked for while an action runs go together in the next one.
func TestCondorControlBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		f := &fakeCondor{actFn: func(ctx context.Context, _ htcondor.JobAction, ids []string) (map[string]htcondor.ActionResult, error) {
			out := map[string]htcondor.ActionResult{}
			for _, id := range ids {
				out[id] = htcondor.AR_SUCCESS
				if id == "1.0" {
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if id == "5.0" {
					out[id] = htcondor.AR_PERMISSION_DENIED
				}
			}
			return out, nil
		}}
		h := newCondorBackend(f, noLimits())
		results := map[string]chan error{}
		ask := func(op, id string) {
			ch := make(chan error, 1)
			results[id] = ch
			go func() { ch <- h.control(t.Context(), op, id) }()
		}
		ask(ctlCancel, "1.0")
		synctest.Wait() // the remove of 1.0 is under way
		for _, id := range []string{"2.0", "3.0", "4.0", "5.0"} {
			ask(ctlCancel, id)
		}
		ask(ctlHold, "6.0")
		synctest.Wait() // the removes wait for the next action
		close(release)
		for id, ok := range map[string]bool{"1.0": true, "2.0": true, "3.0": true, "4.0": true, "5.0": false, "6.0": true} {
			if err := <-results[id]; (err == nil) != ok {
				t.Errorf("%s: %v", id, err)
			}
		}
		if rm := f.callsOf("act 3 "); !slices.Equal(rm, []string{"act 3 1.0", "act 3 2.0 3.0 4.0 5.0"}) {
			t.Errorf("removes: %q", rm)
		}
	})
}

func condorSlotAds(t *testing.T) []*classad.ClassAd {
	return ads(t,
		`[Arch = "X86_64"; OpSys = "LINUX"; Cpus = 10; TotalSlotCpus = 64; Memory = 1000; TotalSlotMemory = 257000;
		  Disk = 100; TotalSlotDisk = 400000000; GPUs = 0; TotalSlotGPUs = 0; PartitionableSlot = true]`,
		`[Arch = "X86_64"; OpSys = "LINUX"; TotalSlotCpus = 64; TotalSlotMemory = 257000; TotalSlotDisk = 300000000;
		  TotalSlotGPUs = 0; PartitionableSlot = true]`,
		`[Arch = "X86_64"; OpSys = "LINUX"; Cpus = 4; Memory = 1000; DynamicSlot = true]`,
		`[Arch = "X86_64"; OpSys = "LINUX"; TotalSlotCpus = 128; TotalSlotMemory = 1031000; TotalSlotDisk = 800000000;
		  TotalSlotGPUs = 4; GPUs_DeviceName = "NVIDIA A100-SXM4-80GB"]`,
		`[Arch = "aarch64"; OpSys = "LINUX"; Cpus = 72; Memory = 480000; Disk = 100000000]`,
		`[Arch = "X86_64"; OpSys = "LINUX"; Cpus = 1; Memory = 2048; Disk = 1000000]`,
		`[OpSys = "LINUX"; Cpus = 1]`)
}

func TestHTCondorProbe(t *testing.T) {
	f := &fakeCondor{slotAds: condorSlotAds(t), check: scheddCheck{Name: "ap2002.chtc.wisc.edu",
		Address: "<128.104.100.1:9618>", User: "alice@chtc.wisc.edu", Method: "FS"}}
	p := testProber(newFakeRunner("condor_submit"), nil)
	p.Condor = f
	rep := p.Run(t.Context(), []string{"batch.detect", "batch.htcondor"})
	if rep.Platform.BatchSystem != siteagent.BatchSystemHTCondor {
		t.Fatalf("platform batch system = %q", rep.Platform.BatchSystem)
	}
	res := rep.Probes["batch.htcondor"]
	if !res.OK {
		t.Fatalf("batch.htcondor = %+v", res)
	}
	data := decode[struct {
		Present  bool              `json:"present"`
		NotReady string            `json:"not_ready"`
		Schedd   scheddCheck       `json:"schedd"`
		Slots    int               `json:"slots"`
		Shapes   []CondorSlotShape `json:"slot_shapes"`
	}](t, res)
	if !data.Present || data.NotReady != "" || data.Schedd.User != "alice@chtc.wisc.edu" || data.Slots != 5 || len(data.Shapes) != 4 {
		t.Fatalf("data = %+v", data)
	}
	want := CondorSlotShape{Arch: "X86_64", OpSys: "LINUX", CPUs: 64, MemoryMB: 257000, DiskKB: 300000000, Count: 2}
	if data.Shapes[0] != want {
		t.Fatalf("first shape %+v, want %+v", data.Shapes[0], want)
	}
	if gpu := data.Shapes[1]; gpu.CPUs != 128 || gpu.GPUs != 4 || gpu.GPUType != "NVIDIA A100-SXM4-80GB" {
		t.Fatalf("GPU shape %+v", gpu)
	}
	if !strings.Contains(res.Raw, "aarch64\tLINUX\t72\t480000") {
		t.Fatalf("raw %q", res.Raw)
	}

	// A schedd the agent cannot use makes the probe say why.
	f.pingErr = errors.New("cannot authenticate to the schedd at <128.104.100.1:9618>: FS authentication failed")
	rep = p.Run(t.Context(), []string{"batch.htcondor"})
	res = rep.Probes["batch.htcondor"]
	if got := decode[struct {
		NotReady string `json:"not_ready"`
	}](t, res).NotReady; !res.OK || got != "cannot authenticate to the schedd at <128.104.100.1:9618>: FS authentication failed" {
		t.Fatalf("not ready: %+v", res)
	}

	// Without HTCondor, the probe says so and asks nothing.
	p = testProber(newFakeRunner(), nil)
	p.Condor = &fakeCondor{}
	rep = p.Run(t.Context(), []string{"batch.htcondor"})
	if res := rep.Probes["batch.htcondor"]; !res.OK || string(res.Data) != `{"present":false}` {
		t.Fatalf("no HTCondor: %+v", res)
	}
}

// historyFailure is a fake whose history fails with err.
func historyFailure(t *testing.T, queue []string, err error) *fakeCondor {
	return &fakeCondor{queue: ads(t, queue...), histErr: err}
}

// A schedd without history is errNoAccounting: jobs that left the queue
// are decided at once, from what the queue showed of them and their
// directories, and the history is not asked again.
func TestCondorNoHistory(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	f := historyFailure(t, []string{`[ClusterId = 11; ProcId = 0; JobStatus = 4; ExitCode = 0; RemoteWallClockTime = 42]`,
		`[ClusterId = 12; ProcId = 0; JobStatus = 2]`},
		&htcondor.HistoryQueryError{Code: 5, Message: "HISTORY undefined in remote configuration."})
	m := condorManager(s.client(), base, f)
	for _, k := range []string{"job-key-0011", "job-key-0012"} {
		_ = os.MkdirAll(filepath.Join(base, k), 0o700)
		_ = os.WriteFile(filepath.Join(base, k, siteagent.ExitStatusName), []byte("0\n"), 0o600)
	}
	m.track(&tracked{key: "job-key-0011", batchID: "11.0", generation: 1})
	m.track(&tracked{key: "job-key-0012", batchID: "12.0", generation: 1})
	m.cycle(t.Context()) // 11 ended in the queue: its record is the queue's
	f.setQueue(nil)
	m.cycle(t.Context()) // 12 left unseen: there is no history
	byKey := map[string]siteagent.AgentJobUpdate{}
	for _, u := range s.updates() {
		byKey[u.Key] = u
	}
	if u := byKey["job-key-0011"]; u.State != siteagent.BatchFinished || u.Ad.WallClock == nil || *u.Ad.WallClock != 42 {
		t.Errorf("11 %+v", u)
	}
	if u := byKey["job-key-0012"]; u.State != siteagent.BatchFinished || *u.Ad.ExitCode != 0 {
		t.Errorf("12 %+v", u)
	}
	if !m.noAccounting.Load() || len(f.callsOf("history ")) != 1 {
		t.Errorf("no accounting %v, history asked %d times", m.noAccounting.Load(), len(f.callsOf("history ")))
	}
	if _, ok := m.batch.takeEnded("11.0"); ok {
		t.Error("the queue's record of 11 outlived its decision")
	}
	// A job dropped before it is decided takes its record with it.
	f.setQueue(ads(t, `[ClusterId = 14; ProcId = 0; JobStatus = 4]`))
	m.track(&tracked{key: "job-key-0014", batchID: "14.0", generation: 1})
	if _, err := m.batch.queue(t.Context(), []string{"14.0"}); err != nil {
		t.Fatal(err)
	}
	m.untrack("job-key-0014")
	if _, ok := m.batch.takeEnded("14.0"); ok {
		t.Error("the queue's record of 14 outlived the job")
	}
}

// Any other history failure counts as no record: after its tries the job
// is decided from its directory.
func TestCondorHistoryFailuresCountAsMisses(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	f := historyFailure(t, nil, &htcondor.HistoryQueryError{Code: 4, Message: "Failed to launch history helper process"})
	m := condorManager(s.client(), base, f)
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
		t.Fatal("a failing history query was taken for no history")
	}
}

// The library client reads the configuration's files alone, and finds
// the schedd SCHEDD_HOST names, else the one whose address file is
// here.
func TestLibCondorFindsTheSchedd(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".schedd_address"), []byte("<10.0.0.5:9618?sock=schedd_1>\n$CondorVersion: 25.0 $\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(root, []byte("SPOOL = "+dir+"\nLOG = "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_CONFIG", root)
	t.Setenv("_CONDOR_SCHEDD_HOST", "elsewhere.example.org:9618")
	l := newLibCondor(nil)
	s, err := l.schedd(t.Context())
	if err != nil || s.Address() != "<10.0.0.5:9618?sock=schedd_1>" {
		t.Fatalf("schedd %+v %v", s, err)
	}
	if _, ok := l.params().Get("FILESYSTEM_DOMAIN"); !ok {
		t.Error("no FILESYSTEM_DOMAIN in the submit params")
	}

	// SCHEDD_HOST in the files is followed.
	if err := os.WriteFile(root, []byte("SPOOL = "+dir+"\nSCHEDD_HOST = other.example.org:9619\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := newLibCondor(nil).schedd(t.Context()); err != nil || s.Address() != "other.example.org:9619" {
		t.Fatalf("SCHEDD_HOST: %+v %v", s, err)
	}

	// A configuration given is used as it is, the files unread.
	given, err := config.NewFromReader(strings.NewReader("SCHEDD_HOST = given.example.org:9620\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s, err := newLibCondor(given).schedd(t.Context()); err != nil || s.Address() != "given.example.org:9620" {
		t.Fatalf("given configuration: %+v %v", s, err)
	}

	// No address file and no collector: a clear error.
	if err := os.WriteFile(root, []byte("SPOOL = "+filepath.Join(dir, "none")+"\nCOLLECTOR_HOST =\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newLibCondor(nil).schedd(t.Context()); err == nil || !strings.Contains(err.Error(), "COLLECTOR_HOST") {
		t.Fatalf("nothing to find: %v", err)
	}
}
