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
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

type fakeOut struct {
	stdout, stderr string
	err            error
}

// fakeRunner answers for the commands it knows; anything else is not
// on PATH.
type fakeRunner struct {
	mu        sync.Mutex
	onPath    map[string]bool
	outputs   map[string]fakeOut // "name arg arg"
	calls     []string
	deadlines map[string]time.Duration
}

func newFakeRunner(onPath ...string) *fakeRunner {
	f := &fakeRunner{onPath: map[string]bool{}, outputs: map[string]fakeOut{}, deadlines: map[string]time.Duration{}}
	for _, n := range onPath {
		f.onPath[n] = true
	}
	return f
}

func (f *fakeRunner) set(cmd, stdout string) { f.outputs[cmd] = fakeOut{stdout: stdout} }

func (f *fakeRunner) LookPath(name string) (string, error) {
	if f.onPath[name] {
		return "/usr/bin/" + name, nil
	}
	return "", exec.ErrNotFound
}

func (f *fakeRunner) Run(ctx context.Context, path string, args ...string) ([]byte, []byte, error) {
	key := strings.Join(append([]string{filepath.Base(path)}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, key)
	if dl, ok := ctx.Deadline(); ok {
		f.deadlines[key] = time.Until(dl)
	}
	o, ok := f.outputs[key]
	f.mu.Unlock()
	if !ok {
		return nil, []byte("not faked"), errors.New("exit status 1")
	}
	return []byte(o.stdout), []byte(o.stderr), o.err
}

func (f *fakeRunner) called(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func testProber(r *fakeRunner, env map[string]string) *Prober {
	return &Prober{
		Runner:    r,
		LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		ReadFile: func(p string) ([]byte, error) {
			if p == "/etc/os-release" {
				return []byte("NAME=\"Rocky Linux\"\nID=\"rocky\"\nVERSION_ID=\"9.4\"\n"), nil
			}
			return nil, os.ErrNotExist
		},
		Hostname: func() (string, error) { return "login03", nil },
		UserName: func() string { return "x-alice" },
		Version:  "1.2.3",
	}
}

// slurmHost is a Slurm login node like Vista: one partition whose
// nodes Slurm records with RealMemory=1.
func slurmHost() *fakeRunner {
	r := newFakeRunner("sbatch", "sinfo", "squeue", "scontrol", "sacctmgr", "hostname", "uname", "df")
	r.set("hostname -f", "login03.anvil.rcac.purdue.edu\n")
	r.set("uname -r", "5.14.0-427.13.1.el9_4.x86_64\n")
	r.set("uname -srm", "Linux 5.14.0-427.13.1.el9_4.x86_64 x86_64\n")
	r.set("sinfo --version", "slurm 23.11.4\n")
	r.set("sinfo -a -h -o "+sinfoFormat, strings.Join([]string{
		"shared*|up|4-00:00:00|750|128|257000|(null)",
		"shared*|up|4-00:00:00|10|128|1031000+|(null)",
		"gpu|up|2-00:00:00|16|128|515000|gpu:a100:4",
		"gh|up|2-00:00:00|552|72|1|gpu:gh200:1",
	}, "\n")+"\n")
	r.set("sacctmgr -P -n show user x-alice format=User,DefaultAccount", "x-alice|abc123\n")
	r.set("sacctmgr -P -n show assoc user=x-alice format=Account,Cluster,Partition,DefaultQOS,QOS,MaxJobs,MaxSubmitJobs,MaxWallDurationPerJob",
		"abc123|anvil||normal|normal,debug||500|4-00:00:00\nxyz789|anvil|gpu|gpu|gpu|8|100|\n")
	return r
}

func decode[T any](t *testing.T, res siteagent.ProbeResult) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(res.Data, &v); err != nil {
		t.Fatalf("decoding %s: %v", res.Data, err)
	}
	return v
}

func TestSlurmProbes(t *testing.T) {
	r := slurmHost()
	rep := testProber(r, map[string]string{"HOME": "/home/x-alice"}).Run(context.Background(), nil)

	det := decode[BatchDetection](t, rep.Probes["batch.detect"])
	if det.Detected != "slurm" || det.Systems["slurm"].Version != "slurm 23.11.4" {
		t.Fatalf("detection = %+v", det)
	}
	if rep.Platform.BatchSystem != "slurm" {
		t.Fatalf("platform batch system = %q", rep.Platform.BatchSystem)
	}

	sl := rep.Probes["batch.slurm"]
	if !sl.OK || !strings.Contains(sl.Raw, "gh|up") {
		t.Fatalf("batch.slurm = %+v", sl)
	}
	parts := decode[struct {
		Partitions []SlurmPartition `json:"partitions"`
	}](t, sl).Partitions
	if len(parts) != 3 {
		t.Fatalf("partitions = %+v", parts)
	}
	shared, gpu, gh := parts[0], parts[1], parts[2]
	if shared.Name != "shared" || !shared.Default || shared.Nodes != 760 || shared.NodeMemoryMBMin != 257000 || shared.NodeMemoryMBMax != 1031000 || shared.MemoryUnrecorded {
		t.Errorf("shared = %+v", shared)
	}
	if gpu.Default || gpu.NodeGroups[0].Gres != "gpu:a100:4" || gpu.NodeGroups[0].CPUs != 128 {
		t.Errorf("gpu = %+v", gpu)
	}
	// Vista's RealMemory=1.
	if !gh.MemoryUnrecorded || gh.NodeMemoryMBMax != 1 {
		t.Errorf("gh should be flagged as memory unrecorded: %+v", gh)
	}

	acc := decode[struct {
		DefaultAccount string             `json:"default_account"`
		Accounts       []string           `json:"accounts"`
		Associations   []SlurmAssociation `json:"associations"`
	}](t, rep.Probes["batch.slurm.accounts"])
	if acc.DefaultAccount != "abc123" || strings.Join(acc.Accounts, ",") != "abc123,xyz789" ||
		acc.Associations[0].MaxSubmitJobs != "500" || acc.Associations[1].Partition != "gpu" || acc.Associations[1].MaxJobs != "8" {
		t.Errorf("accounts = %+v", acc)
	}

	// Slurm commands get the Slurm timeout, not the 5 s probe default.
	for _, cmd := range []string{"sinfo -a -h -o " + sinfoFormat, "sacctmgr -P -n show user x-alice format=User,DefaultAccount"} {
		d := r.deadlines[cmd]
		if d < SlurmCommandTimeout-5*time.Second || d > SlurmCommandTimeout {
			t.Errorf("%s ran with %v left, want about %v", cmd, d, SlurmCommandTimeout)
		}
	}
	// PBS's probe does not run qstat on a host without PBS.
	if r.called("qstat") {
		t.Error("qstat ran on a Slurm host")
	}
}

func TestDetectPBSFromSGE(t *testing.T) {
	cases := []struct {
		name   string
		onPath []string
		out    map[string]string
		env    map[string]string
		want   string
		note   bool
	}{
		{
			name:   "pbs pro",
			onPath: []string{"qsub", "qstat", "pbsnodes", "qmgr"},
			out:    map[string]string{"qstat --version": "pbs_version = 2022.1.3\n", "qstat -Q": "Queue  Max Tot Ena\n----- --- --- ---\nworkq    0   3 yes\nlong     0   0 yes\n"},
			want:   "pbs",
		},
		{
			name:   "torque by version alone",
			onPath: []string{"qsub", "qstat"},
			out:    map[string]string{"qstat --version": "Version: 6.1.3\nCommit: abc\n"},
			want:   "pbs",
		},
		{
			name:   "grid engine",
			onPath: []string{"qsub", "qstat", "qconf", "qhost"},
			out:    map[string]string{"qstat -help": "SGE 8.1.9\nusage: qstat [options]\n"},
			want:   "sge",
		},
		{
			name:   "grid engine by SGE_ROOT and banner",
			onPath: []string{"qsub", "qstat"},
			env:    map[string]string{"SGE_ROOT": "/opt/sge"},
			out:    map[string]string{"qstat -help": "UGE 8.6.18\nusage: qstat\n"},
			want:   "sge",
		},
		{
			name:   "grid engine by banner alone",
			onPath: []string{"qsub", "qstat"},
			out:    map[string]string{"qstat -help": "SGE 8.1.9\nusage: qstat [options]\n"},
			want:   "sge",
		},
		{
			name:   "qsub alone",
			onPath: []string{"qsub"},
			want:   "",
			note:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newFakeRunner(tc.onPath...)
			for k, v := range tc.out {
				r.set(k, v)
			}
			rep := testProber(r, tc.env).Run(context.Background(), []string{"batch.detect", "batch.pbs"})
			det := decode[BatchDetection](t, rep.Probes["batch.detect"])
			if det.Detected != tc.want {
				t.Fatalf("detected %q, want %q (%+v)", det.Detected, tc.want, det)
			}
			if tc.note != (det.Note != "") {
				t.Fatalf("note = %q", det.Note)
			}
			pbs := decode[map[string]any](t, rep.Probes["batch.pbs"])
			if (tc.want == "pbs") != (pbs["present"] == true) {
				t.Fatalf("batch.pbs = %v", pbs)
			}
			if tc.want != "pbs" && r.called("qstat -Q") {
				t.Fatal("qstat -Q ran without PBS")
			}
			if tc.name == "pbs pro" && strings.Join(toStrings(pbs["queues"]), ",") != "workq,long" {
				t.Fatalf("queues = %v", pbs["queues"])
			}
		})
	}
}

func toStrings(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// TestRawTruncated: a probe's raw output is cut to MaxProbeRawBytes,
// marked, and stays valid UTF-8.
func TestRawTruncated(t *testing.T) {
	r := slurmHost()
	line := "shared|up|1:00:00|1|128|257000|gpu:é\n" // a two-byte rune
	r.set("sinfo -a -h -o "+sinfoFormat, strings.Repeat(line, 3*siteagent.MaxProbeRawBytes/len(line)))
	rep := testProber(r, nil).Run(context.Background(), []string{"batch.slurm"})
	raw := rep.Probes["batch.slurm"].Raw
	if len(raw) > siteagent.MaxProbeRawBytes || !strings.HasSuffix(raw, truncMark) {
		t.Fatalf("raw is %d bytes (limit %d), ends %q", len(raw), siteagent.MaxProbeRawBytes, raw[len(raw)-20:])
	}
	if !json.Valid([]byte(`"` + strings.ReplaceAll(raw, "\n", `\n`) + `"`)) {
		t.Fatal("truncated raw is not valid text")
	}
}

// TestBoundedBuffer: writes past the limit are cut at it exactly,
// and reported as written so the command is not stopped by an error.
func TestBoundedBuffer(t *testing.T) {
	b := &boundedBuffer{max: 100}
	for range 3 {
		if n, err := b.Write(make([]byte, 40)); n != 40 || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if len(b.Bytes()) != 100 {
		t.Fatalf("kept %d bytes, want 100", len(b.Bytes()))
	}
}

// TestExecRunnerBoundsOutput runs a real command that writes more than
// the limit.
func TestExecRunnerBoundsOutput(t *testing.T) {
	head, err := exec.LookPath("head")
	if err != nil {
		t.Skip("no head command")
	}
	out, _, err := ExecRunner{}.Run(context.Background(), head, "-c", "300000", "/dev/zero")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != siteagent.MaxProbeRawBytes {
		t.Fatalf("kept %d bytes, want %d", len(out), siteagent.MaxProbeRawBytes)
	}
}

func TestUnknownProbe(t *testing.T) {
	rep := testProber(newFakeRunner(), nil).Run(context.Background(), []string{"env", "rm -rf /"})
	if rep.Probes["rm -rf /"].OK || rep.Probes["rm -rf /"].Error == "" || !rep.Probes["env"].OK {
		t.Fatalf("probes = %+v", rep.Probes)
	}
	if len(rep.Probes) != 2 {
		t.Fatalf("ran %d probes, want 2", len(rep.Probes))
	}
}

func TestEnvAllowList(t *testing.T) {
	rep := testProber(newFakeRunner(), map[string]string{"HOME": "/home/a", "AWS_SECRET_ACCESS_KEY": "s3cr3t"}).Run(context.Background(), []string{"env"})
	env := decode[map[string]string](t, rep.Probes["env"])
	if env["HOME"] != "/home/a" || env["AWS_SECRET_ACCESS_KEY"] != "" {
		t.Fatalf("env = %v", env)
	}
}

// The agent's queries run without the variables that filter or
// reformat their output; sbatch runs without the allocation of a job
// the agent may run inside, and with the user's SBATCH_* defaults.
func TestCommandEnv(t *testing.T) {
	environ := []string{
		"PATH=/usr/bin", "HOME=/home/a", "SLURM_CONF=/etc/slurm/slurm.conf",
		"SQUEUE_FORMAT=%i", "SQUEUE_STATES=R", "SQUEUE_PARTITION=debug", "SACCT_FORMAT=JobID", "SINFO_FORMAT=%P",
		"SSTAT_FORMAT=x", "SCONTROL_FEDERATION=1", "SCANCEL_INTERACTIVE=1", "SLURM_CLUSTERS=other", "SLURM_TIME_FORMAT=relative",
		"SLURM_JOB_ID=99", "SLURM_JOBID=99", "SLURM_JOB_NODELIST=c001", "SLURM_STEP_ID=0", "SLURM_MEM_PER_CPU=2000",
		"SLURM_MEM_PER_NODE=4000", "SLURM_MEM_PER_GPU=1000", "SLURM_NODELIST=c001", "SLURM_TASKS_PER_NODE=1",
		"SLURM_NTASKS=4", "SLURM_NPROCS=4", "SLURM_CPUS_ON_NODE=4", "SLURM_CPUS_PER_TASK=4", "SLURM_GPUS_ON_NODE=1",
		"SLURM_ARRAY_TASK_ID=3", "SBATCH_ACCOUNT=abc123", "SBATCH_PARTITION=shared", "SBATCH_CLUSTERS=other",
		"SBATCH_ARRAY_INX=1-3", "SBATCH_WAIT=1", "SLURM_EXIT_ERROR=3", "SSHARE_FORMAT=x", "SPRIO_FORMAT=x",
	}
	keep := func(name string) map[string]bool {
		m := map[string]bool{}
		for _, kv := range commandEnv(name, environ) {
			k, _, _ := strings.Cut(kv, "=")
			m[k] = true
		}
		return m
	}
	for _, q := range []string{"squeue", "sacct", "sstat", "sinfo", "scontrol", "scancel", "sshare", "sprio"} {
		got := keep(q)
		for _, k := range []string{"SSHARE_FORMAT", "SPRIO_FORMAT", "SQUEUE_FORMAT", "SQUEUE_STATES", "SQUEUE_PARTITION", "SACCT_FORMAT", "SINFO_FORMAT",
			"SSTAT_FORMAT", "SCONTROL_FEDERATION", "SCANCEL_INTERACTIVE", "SLURM_CLUSTERS", "SLURM_TIME_FORMAT"} {
			if got[k] {
				t.Errorf("%s keeps %s", q, k)
			}
		}
		for _, k := range []string{"PATH", "HOME", "SLURM_CONF", "SBATCH_ACCOUNT"} {
			if !got[k] {
				t.Errorf("%s drops %s", q, k)
			}
		}
	}
	got := keep("sbatch")
	for _, k := range []string{"SLURM_JOB_ID", "SLURM_JOBID", "SLURM_JOB_NODELIST", "SLURM_STEP_ID", "SLURM_MEM_PER_CPU",
		"SLURM_MEM_PER_NODE", "SLURM_MEM_PER_GPU", "SLURM_NODELIST", "SLURM_TASKS_PER_NODE", "SLURM_NTASKS", "SLURM_NPROCS",
		"SLURM_CPUS_ON_NODE", "SLURM_CPUS_PER_TASK", "SLURM_GPUS_ON_NODE", "SLURM_ARRAY_TASK_ID", "SLURM_CLUSTERS",
		"SBATCH_CLUSTERS", "SBATCH_ARRAY_INX", "SBATCH_WAIT"} {
		if got[k] {
			t.Errorf("sbatch keeps %s", k)
		}
	}
	for _, k := range []string{"PATH", "HOME", "SLURM_CONF", "SBATCH_ACCOUNT", "SBATCH_PARTITION", "SLURM_EXIT_ERROR", "SQUEUE_FORMAT"} {
		if !got[k] {
			t.Errorf("sbatch drops %s", k)
		}
	}
	if got := commandEnv("df", environ); len(got) != len(environ) {
		t.Errorf("df's environment was filtered: %q", got)
	}
}

// ExecRunner runs a real command named squeue or sbatch with the
// filtered environment.
func TestExecRunnerFiltersSlurmEnv(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	for _, n := range []string{"squeue", "sbatch"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\nenv\n"), 0o755); err != nil { //nolint:gosec // a fake command, executable
			t.Fatal(err)
		}
	}
	t.Setenv("SQUEUE_FORMAT", "%i")
	t.Setenv("SLURM_JOB_ID", "99")
	t.Setenv("SBATCH_ACCOUNT", "abc123")
	r := ExecRunner{SlurmBinDir: dir}
	run := func(name string) string {
		p, err := r.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := r.Run(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		return "\n" + string(out)
	}
	if env := run("squeue"); strings.Contains(env, "\nSQUEUE_FORMAT=") || !strings.Contains(env, "\nLC_ALL=C\n") {
		t.Errorf("squeue ran with:%s", env)
	}
	if env := run("sbatch"); strings.Contains(env, "\nSLURM_JOB_ID=") || !strings.Contains(env, "\nSBATCH_ACCOUNT=abc123\n") {
		t.Errorf("sbatch ran with:%s", env)
	}
}

// With --slurm-bin-dir naming a directory without Slurm, the Slurm
// probes fail naming it, rather than reporting no Slurm or PATH.
func TestProbeSlurmBinDirWrong(t *testing.T) {
	dir := t.TempDir()
	p := testProber(newFakeRunner(), nil)
	p.Runner = ExecRunner{SlurmBinDir: dir}
	rep := p.Run(t.Context(), []string{"batch.slurm"})
	res := rep.Probes["batch.slurm"]
	if res.OK || !strings.Contains(res.Error, "sinfo is not an executable in "+dir) {
		t.Fatalf("batch.slurm: %+v", res)
	}
	if _, _, err := p.run(t.Context(), "sbatch", "--version"); err == nil || !strings.Contains(err.Error(), dir) {
		t.Fatalf("run: %v", err)
	}
}
