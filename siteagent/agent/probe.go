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

// The agent's probes: a fixed registry of Go functions. The server
// chooses among them by name and cannot make the agent run anything
// else. Each probe has its own timeout, every command runs from an
// argument list (never a shell) with bounded output, and the server
// gets structured data plus the raw output it came from, for a person
// to read.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// defaultProbeTimeout bounds a probe that runs only local commands.
const defaultProbeTimeout = 5 * time.Second

// Runner runs commands for the probes. Tests replace it with a fake.
type Runner interface {
	// LookPath finds a command on PATH, as exec.LookPath does.
	LookPath(name string) (string, error)
	// Run runs path with args, no shell, and returns what it wrote.
	// Each stream is cut at a bound (siteagent.MaxProbeRawBytes for
	// the probes).
	Run(ctx context.Context, path string, args ...string) (stdout, stderr []byte, err error)
}

// ExecRunner runs real commands.
type ExecRunner struct {
	// MaxOutput bounds each stream; zero is siteagent.MaxProbeRawBytes.
	MaxOutput int
	// SlurmBinDir, when set, is where the Slurm commands are, in place
	// of PATH: it passes over a site's wrapper of sbatch that breaks
	// the agent (--slurm-bin-dir).
	SlurmBinDir string
}

// LookPath implements Runner.
func (r ExecRunner) LookPath(name string) (string, error) {
	if r.SlurmBinDir == "" || !slurmCommands[name] {
		return exec.LookPath(name)
	}
	p := filepath.Join(r.SlurmBinDir, name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return "", &binDirError{name: name, dir: r.SlurmBinDir}
	}
	return p, nil
}

// binDirError is a Slurm command missing from --slurm-bin-dir.
type binDirError struct{ name, dir string }

func (e *binDirError) Error() string {
	return fmt.Sprintf("%s is not an executable in %s, the Slurm commands' directory (--slurm-bin-dir)", e.name, e.dir)
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, path string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // path is from LookPath of a fixed name; args are fixed or validated
	// Fixed output formats (df, sinfo) regardless of the user's locale.
	cmd.Env = append(commandEnv(filepath.Base(path), os.Environ()), "LC_ALL=C")
	// A command that leaves a child holding its pipes must not hang
	// the probe after the deadline kills it.
	cmd.WaitDelay = 2 * time.Second
	limit := r.MaxOutput
	if limit <= 0 {
		limit = siteagent.MaxProbeRawBytes
	}
	stdout := &boundedBuffer{max: limit}
	stderr := &boundedBuffer{max: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// commandEnv is the environment command name runs with: environ less
// the variables that would change what the agent reads from a Slurm
// command, or what sbatch submits.
func commandEnv(name string, environ []string) []string {
	if !slurmCommands[name] {
		return environ
	}
	drop := dropForQuery
	if name == "sbatch" {
		drop = dropForSbatch
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !drop(k) {
			out = append(out, kv)
		}
	}
	return out
}

// dropForQuery reports the variables that make squeue, sacct, sstat,
// sinfo, scontrol, scancel, sacctmgr, sshare and sprio filter, reformat or retarget what they
// print: their own input variables (SQUEUE_FORMAT, SACCT_FORMAT,
// SQUEUE_STATES, SQUEUE_PARTITION, ...), the cluster to ask, and the
// time format.
func dropForQuery(k string) bool {
	for _, p := range []string{"SQUEUE_", "SACCT_", "SINFO_", "SSTAT_", "SCONTROL_", "SCANCEL_", "SACCTMGR_", "SSHARE_", "SPRIO_"} {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return k == "SLURM_CLUSTERS" || k == "SLURM_TIME_FORMAT"
}

// sbatchDropPrefixes and sbatchDrop are what Slurm sets in a batch job
// or an salloc shell (sbatch's and salloc's OUTPUT ENVIRONMENT
// VARIABLES, and srun's for a step): the agent run from inside a job
// would otherwise hand that job's allocation to the job it submits.
// Also dropped: the input variables that send the job to another
// cluster, make it an array, or make sbatch wait, which the agent
// refuses as options. The user's other SBATCH_* defaults are kept.
var sbatchDropPrefixes = []string{"SLURM_JOB_", "SLURM_STEP_", "SLURM_ARRAY_", "SLURM_HET_", "SLURM_PACK_",
	"SLURM_CPU_BIND", "SLURM_MEM_BIND", "SLURM_GPUS", "SLURM_NTASKS", "SLURM_TOPOLOGY_", "SLURM_SRUN_"}

var sbatchDrop = map[string]bool{
	"SLURM_JOBID": true, "SLURM_CLUSTERS": true, "SLURM_CLUSTER_NAME": true,
	"SLURM_NODELIST": true, "SLURM_NNODES": true, "SLURM_NODEID": true, "SLURM_NODE_ALIASES": true,
	"SLURM_TASKS_PER_NODE": true, "SLURM_NPROCS": true, "SLURM_CPUS_ON_NODE": true,
	"SLURM_CPUS_PER_TASK": true, "SLURM_CPUS_PER_GPU": true, "SLURM_TRES_PER_TASK": true,
	"SLURM_MEM_PER_CPU": true, "SLURM_MEM_PER_GPU": true, "SLURM_MEM_PER_NODE": true,
	"SLURM_GPU_BIND": true, "SLURM_GPU_FREQ": true, "SLURM_SHARDS_ON_NODE": true,
	"SLURM_DISTRIBUTION": true, "SLURM_DIST_PLANESIZE": true, "SLURM_THREADS_PER_CORE": true,
	"SLURM_OVERCOMMIT": true, "SLURM_RESTART_COUNT": true, "SLURM_PRIO_PROCESS": true,
	"SLURM_PROCID": true, "SLURM_LOCALID": true, "SLURM_GTIDS": true, "SLURM_TASK_PID": true,
	"SLURM_SUBMIT_DIR": true, "SLURM_SUBMIT_HOST": true, "SLURM_LAUNCH_NODE_IPADDR": true,
	"SLURM_EXPORT_ENV": true, "SLURM_PROFILE": true, "SLURM_CPU_FREQ_REQ": true,
	"SBATCH_CLUSTERS": true, "SBATCH_ARRAY_INX": true, "SBATCH_WAIT": true,
}

func dropForSbatch(k string) bool {
	if sbatchDrop[k] {
		return true
	}
	for _, p := range sbatchDropPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// boundedBuffer keeps the first max bytes written to it and drops the
// rest, so a runaway command cannot fill the agent's memory. The
// buffer is a field, not embedded: an embedded bytes.Buffer's ReadFrom
// would let io.Copy go around Write and its bound.
type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte { return b.buf.Bytes() }

// Prober runs probes. Its fields are the outside world, so tests can
// replace each.
type Prober struct {
	Runner    Runner
	LookupEnv func(string) (string, bool)
	ReadFile  func(string) ([]byte, error)
	Hostname  func() (string, error)
	// UserName returns the account the agent runs as.
	UserName func() string
	// Version is the agent's version, for the report's platform.
	Version string
	// BatchSystem, when set, is the batch system jobs go to, whatever
	// else is found (--batch-system).
	BatchSystem string
	// Condor is the login node's HTCondor for batch.htcondor; the
	// shared client when nil.
	Condor condorClient
}

// NewProber returns a prober for the real host.
func NewProber() *Prober {
	return &Prober{
		Runner:    ExecRunner{},
		LookupEnv: os.LookupEnv,
		ReadFile:  os.ReadFile,
		Hostname:  os.Hostname,
		UserName:  currentUser,
		Version:   Version,
	}
}

func currentUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return strconv.Itoa(os.Getuid())
}

func (p *Prober) getenv(k string) string {
	v, _ := p.LookupEnv(k)
	return v
}

// run finds name on PATH and runs it with args, under name's own
// command timeout (Slurm commands get SlurmCommandTimeout) within ctx.
func (p *Prober) run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error) {
	path, err := p.Runner.LookPath(name)
	var bde *binDirError
	switch {
	case errors.As(err, &bde):
		return "", "", err
	case err != nil:
		return "", "", fmt.Errorf("%s is not on PATH", name)
	}
	if d := commandTimeout(name); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	o, e, err := p.Runner.Run(ctx, path, args...)
	if err != nil {
		msg := commandMessage(string(e))
		switch {
		case ctx.Err() != nil:
			err = fmt.Errorf("%s timed out", name)
		case msg != "":
			err = fmt.Errorf("%s: %w: %s", name, err, msg)
		default:
			err = fmt.Errorf("%s: %w", name, err)
		}
	}
	return string(o), string(e), err
}

// has finds name on PATH. A Slurm command missing from --slurm-bin-dir
// counts as there, at the path it should have, so that running it
// reports the directory rather than Slurm reading as absent.
func (p *Prober) has(name string) (string, bool) {
	path, err := p.Runner.LookPath(name)
	var bde *binDirError
	if errors.As(err, &bde) {
		return filepath.Join(bde.dir, bde.name), true
	}
	return path, err == nil
}

// probeFn returns the probe's data, the raw output it came from, and
// an error when the probe failed. A probe for something absent (no
// Slurm here) succeeds and says so in its data.
type probeFn func(ctx context.Context, r *probeRun) (data any, raw string, err error)

type probeDef struct {
	name    string
	timeout time.Duration
	fn      probeFn
}

// probeDefs is the registry. Slurm probes may run two Slurm commands
// of SlurmCommandTimeout each.
var probeDefs = []probeDef{
	{"host", defaultProbeTimeout, probeHost},
	{"cpu", defaultProbeTimeout, probeCPU},
	{"memory", defaultProbeTimeout, probeMemory},
	{"filesystem", 15 * time.Second, probeFilesystem},
	{"env", defaultProbeTimeout, probeEnv},
	{"gpu.nvidia", 15 * time.Second, probeNvidiaGPU},
	{"batch.detect", defaultProbeTimeout, probeBatchDetect},
	{"batch.slurm", 2*SlurmCommandTimeout + 5*time.Second, probeSlurm},
	{"batch.slurm.accounts", 2*SlurmCommandTimeout + 5*time.Second, probeSlurmAccounts},
	{"batch.slurm.arch", 2*SlurmCommandTimeout + 5*time.Second, probeSlurmArch},
	{"batch.pbs", defaultProbeTimeout, probePBS},
	{"batch.htcondor", 2*SlurmCommandTimeout + 5*time.Second, probeHTCondor},
}

// ProbeNames lists the probes, sorted.
func ProbeNames() []string {
	out := make([]string, 0, len(probeDefs))
	for _, d := range probeDefs {
		out = append(out, d.name)
	}
	sort.Strings(out)
	return out
}

// probeRun is one run of the probes: it remembers the batch system
// detection, which several probes and the platform need.
type probeRun struct {
	*Prober
	detection *BatchDetection
}

func (r *probeRun) detect(ctx context.Context) *BatchDetection {
	if r.detection == nil {
		r.detection = r.DetectBatch(ctx)
	}
	return r.detection
}

// Run runs the named probes, or all of them when names is empty, one
// after another, and returns the report with the platform.
func (p *Prober) Run(ctx context.Context, names []string) siteagent.ProbeReport {
	r := &probeRun{Prober: p}
	report := siteagent.ProbeReport{
		GeneratedAt: time.Now().UTC(),
		Probes:      map[string]siteagent.ProbeResult{},
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, d := range probeDefs {
		if len(want) > 0 && !want[d.name] {
			continue
		}
		delete(want, d.name)
		report.Probes[d.name] = runOne(ctx, r, d)
	}
	unknown := 0
	for n := range want {
		if unknown++; unknown > 16 {
			break // a server asking for many unknown names gets a few back
		}
		report.Probes[sanitizeText(n, 64)] = siteagent.ProbeResult{Error: "the agent has no probe of that name"}
	}
	report.Platform = r.platform(ctx)
	fitReport(&report)
	return report
}

func runOne(parent context.Context, r *probeRun, d probeDef) siteagent.ProbeResult {
	ctx, cancel := context.WithTimeout(parent, d.timeout)
	defer cancel()
	start := time.Now()
	data, raw, err := d.fn(ctx, r)
	res := siteagent.ProbeResult{
		OK:         err == nil,
		DurationMS: time.Since(start).Milliseconds(),
		Raw:        truncRaw(raw),
	}
	if err != nil {
		res.Error = err.Error()
	}
	if data != nil {
		b, merr := json.Marshal(data)
		if merr != nil {
			res.OK = false
			res.Error = "encoding the probe's data: " + merr.Error()
		} else {
			res.Data = b
		}
	}
	return res
}

const truncMark = "\n[truncated]\n"

// truncRaw cuts s to at most siteagent.MaxProbeRawBytes, at a UTF-8
// boundary, marking the cut. Invalid UTF-8 is replaced first, since
// JSON encoding would replace it anyway and could grow it.
func truncRaw(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= siteagent.MaxProbeRawBytes {
		return s
	}
	cut := siteagent.MaxProbeRawBytes - len(truncMark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncMark
}

// fitReport keeps the report under siteagent.MaxProbeReportBytes: first
// without raw output, then without the largest probes' data.
func fitReport(r *siteagent.ProbeReport) {
	size := func() int {
		b, _ := json.Marshal(r)
		return len(b)
	}
	if size() <= siteagent.MaxProbeReportBytes {
		return
	}
	for k, v := range r.Probes {
		v.Raw = ""
		r.Probes[k] = v
	}
	for size() > siteagent.MaxProbeReportBytes {
		var big string
		for k, v := range r.Probes {
			if big == "" || len(v.Data) > len(r.Probes[big].Data) {
				big = k
			}
		}
		if big == "" || len(r.Probes[big].Data) == 0 {
			return
		}
		v := r.Probes[big]
		v.Data, v.OK, v.Error = nil, false, "the probe's findings were too large to send"
		r.Probes[big] = v
	}
}

// ---- host ----------------------------------------------------------------

func probeHost(ctx context.Context, r *probeRun) (any, string, error) {
	hostname, _ := r.Hostname()
	data := map[string]any{
		"hostname": hostname,
		"fqdn":     r.fqdn(ctx),
		"goos":     runtime.GOOS,
		"goarch":   runtime.GOARCH,
		"ncpu":     runtime.NumCPU(),
	}
	out, _, err := r.run(ctx, "uname", "-srm")
	if err == nil {
		data["uname"] = strings.TrimSpace(out)
	}
	if b, err := r.ReadFile("/etc/os-release"); err == nil {
		data["os_release"] = parseOSRelease(string(b))
	}
	return data, "", nil
}

func parseOSRelease(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

func probeCPU(ctx context.Context, r *probeRun) (any, string, error) {
	data := map[string]any{"ncpu": runtime.NumCPU()}
	if b, err := r.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				data["model"] = strings.TrimSpace(v)
				break
			}
		}
		return data, "", nil
	}
	if out, _, err := r.run(ctx, "sysctl", "-n", "machdep.cpu.brand_string"); err == nil && strings.TrimSpace(out) != "" {
		data["model"] = strings.TrimSpace(out)
	}
	return data, "", nil
}

func probeMemory(ctx context.Context, r *probeRun) (any, string, error) {
	if b, err := r.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				if f := strings.Fields(line); len(f) >= 2 {
					kb, err := strconv.ParseInt(f[1], 10, 64)
					if err == nil {
						return map[string]any{"total_kb": kb}, "", nil
					}
				}
			}
		}
	}
	out, _, err := r.run(ctx, "sysctl", "-n", "hw.memsize")
	if err != nil {
		return nil, "", errors.New("found neither /proc/meminfo nor sysctl hw.memsize")
	}
	b, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return nil, out, fmt.Errorf("reading sysctl hw.memsize: %w", err)
	}
	return map[string]any{"total_kb": b / 1024}, "", nil
}

// filesystemVars are the variables that name the places a job can
// write; sites set some of them.
var filesystemVars = []string{"HOME", "SCRATCH", "WORK", "WORKDIR", "PROJECT", "TMPDIR"}

func probeFilesystem(ctx context.Context, r *probeRun) (any, string, error) {
	type fs struct {
		Path       string `json:"path"`
		Filesystem string `json:"filesystem,omitempty"`
		Mount      string `json:"mount,omitempty"`
		TotalKB    int64  `json:"total_kb,omitempty"`
		AvailKB    int64  `json:"avail_kb,omitempty"`
		Error      string `json:"error,omitempty"`
	}
	out := map[string]fs{}
	var raw strings.Builder
	for _, v := range filesystemVars {
		path := r.getenv(v)
		if path == "" || !strings.HasPrefix(path, "/") {
			continue
		}
		f := fs{Path: path}
		// One df per path, each bounded: a hung network mount
		// should cost that path, not the others.
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		o, _, err := r.run(dctx, "df", "-P", "-k", path)
		cancel()
		raw.WriteString(o)
		if err != nil {
			f.Error = err.Error()
		} else if lines := strings.Split(strings.TrimSpace(o), "\n"); len(lines) >= 2 {
			if c := strings.Fields(lines[len(lines)-1]); len(c) >= 6 {
				f.Filesystem = c[0]
				f.TotalKB, _ = strconv.ParseInt(c[1], 10, 64)
				f.AvailKB, _ = strconv.ParseInt(c[3], 10, 64)
				f.Mount = c[5]
			}
		}
		out[strings.ToLower(v)] = f
	}
	return out, raw.String(), nil
}

// envAllowList is every environment variable the agent reports. The
// environment often holds secrets, so it is never sent whole.
var envAllowList = []string{
	"HOME", "USER", "LOGNAME", "SHELL", "PATH",
	"TMPDIR", "SCRATCH", "WORK", "WORKDIR", "PROJECT",
	"LMOD_VERSION", "MODULEPATH", "MODULESHOME",
	"SLURM_CONF", "SGE_ROOT", "SGE_CELL", "PBS_HOME", "PBS_EXEC", "LSF_ENVDIR",
	"CONDOR_CONFIG",
}

func probeEnv(_ context.Context, r *probeRun) (any, string, error) {
	out := map[string]string{}
	for _, k := range envAllowList {
		if v, ok := r.LookupEnv(k); ok {
			out[k] = v
		}
	}
	return out, "", nil
}

func probeNvidiaGPU(ctx context.Context, r *probeRun) (any, string, error) {
	if _, ok := r.has("nvidia-smi"); !ok {
		return map[string]any{"available": false}, "", nil
	}
	out, _, err := r.run(ctx, "nvidia-smi", "--query-gpu=name,memory.total,compute_cap", "--format=csv,noheader")
	if err != nil {
		return map[string]any{"available": false}, out, err
	}
	var devices []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		devices = append(devices, map[string]string{
			"name":        strings.TrimSpace(f[0]),
			"memory":      strings.TrimSpace(f[1]),
			"compute_cap": strings.TrimSpace(f[2]),
		})
	}
	return map[string]any{"available": len(devices) > 0, "devices": devices}, out, nil
}

// ---- batch systems ---------------------------------------------------------

// BatchDetection is what batch.detect found.
type BatchDetection struct {
	// Detected is the batch system jobs would go to: one of
	// siteagent.BatchSystems, or empty.
	Detected string                   `json:"detected,omitempty"`
	Systems  map[string]BatchEvidence `json:"systems"`
	// Note explains an ambiguous finding.
	Note string `json:"note,omitempty"`
}

// BatchEvidence is why the agent thinks one batch system is here.
type BatchEvidence struct {
	Present  bool              `json:"present"`
	Binaries map[string]string `json:"binaries,omitempty"`
	Version  string            `json:"version,omitempty"`
	Evidence []string          `json:"evidence,omitempty"`
}

// detectOrder is the preference when more than one batch system is
// present: the order the agent supports them in.
var detectOrder = []string{"slurm", "pbs", "lsf", "sge", "htcondor"}

var (
	pbsVersionPattern = regexp.MustCompile(`(?m)^\s*pbs_version\s*=\s*(\S+)`)
	torqueVersion     = regexp.MustCompile(`(?m)^\s*Version:\s*(\S+)`)
	sgeBanner         = regexp.MustCompile(`(?m)^\s*((SGE|UGE|OGS/GE|GE|Son of Grid Engine|Altair Grid Engine|Univa Grid Engine)\s+[0-9][^\n]*)`)
)

// DetectBatch finds the batch systems whose tools are on PATH. qsub
// alone says nothing: PBS Pro, Torque and Grid Engine all have one. PBS
// is told by pbsnodes, qmgr or `qstat --version`; Grid Engine by
// qconf, qhost, $SGE_ROOT or the banner of `qstat -help`.
func (p *Prober) DetectBatch(ctx context.Context) *BatchDetection {
	d := &BatchDetection{Systems: map[string]BatchEvidence{}}
	found := func(names ...string) map[string]string {
		m := map[string]string{}
		for _, n := range names {
			if path, ok := p.has(n); ok {
				m[n] = path
			}
		}
		return m
	}

	slurm := BatchEvidence{Binaries: found("sbatch", "sinfo", "squeue", "scontrol")}
	if slurm.Binaries["sbatch"] != "" || slurm.Binaries["sinfo"] != "" {
		slurm.Present = true
		if slurm.Binaries["sinfo"] != "" {
			// --version reads no state from slurmctld.
			if out, _, err := p.run(ctx, "sinfo", "--version"); err == nil {
				slurm.Version = strings.TrimSpace(firstLine(out))
			}
		}
	}
	d.Systems["slurm"] = slurm

	lsf := BatchEvidence{Binaries: found("bsub", "bjobs", "lsid")}
	lsf.Present = lsf.Binaries["bsub"] != ""
	d.Systems["lsf"] = lsf

	condor := BatchEvidence{Binaries: found("condor_submit", "condor_q")}
	condor.Present = condor.Binaries["condor_submit"] != ""
	d.Systems["htcondor"] = condor

	qtools := found("qsub", "qstat", "pbsnodes", "qmgr", "qconf", "qhost")
	pbs := BatchEvidence{Binaries: pick(qtools, "qsub", "qstat", "pbsnodes", "qmgr")}
	sge := BatchEvidence{Binaries: pick(qtools, "qsub", "qstat", "qconf", "qhost")}
	if qtools["pbsnodes"] != "" {
		pbs.Evidence = append(pbs.Evidence, "pbsnodes is on PATH")
	}
	if qtools["qmgr"] != "" {
		pbs.Evidence = append(pbs.Evidence, "qmgr is on PATH")
	}
	if qtools["qconf"] != "" {
		sge.Evidence = append(sge.Evidence, "qconf is on PATH")
	}
	if qtools["qhost"] != "" {
		sge.Evidence = append(sge.Evidence, "qhost is on PATH")
	}
	if v := p.getenv("SGE_ROOT"); v != "" {
		sge.Evidence = append(sge.Evidence, "SGE_ROOT is set")
	}
	if qtools["qstat"] != "" {
		// Grid Engine's qstat refuses --version and prints its
		// usage, banner first, so one call can tell both apart.
		out, errOut, _ := p.run(ctx, "qstat", "--version")
		both := out + "\n" + errOut
		switch {
		case pbsVersionPattern.MatchString(both):
			pbs.Version = pbsVersionPattern.FindStringSubmatch(both)[1]
			pbs.Evidence = append(pbs.Evidence, "qstat --version reports pbs_version")
		case torqueVersion.MatchString(both) && !sgeBanner.MatchString(both):
			pbs.Version = "torque " + torqueVersion.FindStringSubmatch(both)[1]
			pbs.Evidence = append(pbs.Evidence, "qstat --version reports a Torque version")
		}
		if len(pbs.Evidence) == 0 {
			if !sgeBanner.MatchString(both) {
				o, e, _ := p.run(ctx, "qstat", "-help")
				both = o + "\n" + e
			}
			if m := sgeBanner.FindStringSubmatch(both); m != nil {
				sge.Version = strings.TrimSpace(m[1])
				sge.Evidence = append(sge.Evidence, "qstat names Grid Engine")
			}
		}
	}
	pbs.Present = len(pbs.Evidence) > 0
	sge.Present = len(sge.Evidence) > 0
	d.Systems["pbs"] = pbs
	d.Systems["sge"] = sge

	switch {
	case pbs.Present && sge.Present:
		d.Note = "tools of both PBS and Grid Engine were found"
	case qtools["qsub"] != "" && !pbs.Present && !sge.Present:
		d.Note = "qsub is on PATH, but neither PBS nor Grid Engine could be confirmed"
	}
	for _, name := range detectOrder {
		if d.Systems[name].Present {
			d.Detected = name
			break
		}
	}
	if p.BatchSystem != "" && p.BatchSystem != d.Detected {
		d.Detected = p.BatchSystem
		why := "the batch system was chosen with --batch-system"
		if p.BatchSystem == siteagent.BatchSystemLocal {
			why = "jobs run on this host directly (--batch-system local)"
		}
		d.Note = strings.TrimPrefix(d.Note+"; ", "; ") + why
	}
	return d
}

func pick(m map[string]string, names ...string) map[string]string {
	out := map[string]string{}
	for _, n := range names {
		if v, ok := m[n]; ok {
			out[n] = v
		}
	}
	return out
}

func probeBatchDetect(ctx context.Context, r *probeRun) (any, string, error) {
	return r.detect(ctx), "", nil
}

// SlurmPartition is one partition as sinfo reports it.
type SlurmPartition struct {
	Name      string `json:"name"`
	Default   bool   `json:"default,omitempty"`
	Available string `json:"available,omitempty"`
	TimeLimit string `json:"time_limit,omitempty"`
	Nodes     int    `json:"nodes"`
	// NodeGroups are the partition's kinds of node.
	NodeGroups []SlurmNodeGroup `json:"node_groups"`
	// NodeMemoryMBMin and NodeMemoryMBMax are node memory as Slurm
	// records it (RealMemory), in MB.
	NodeMemoryMBMin int64 `json:"node_memory_mb_min"`
	NodeMemoryMBMax int64 `json:"node_memory_mb_max"`
	// MemoryUnrecorded is set when Slurm records some nodes with 1 MB
	// of memory (RealMemory=1, as on TACC's Vista): it does not track
	// memory there, and a job asking for more than 1 MB with --mem
	// never starts.
	MemoryUnrecorded bool `json:"memory_unrecorded,omitempty"`
}

// SlurmNodeGroup is a set of a partition's nodes alike in CPUs, memory
// and GRES.
type SlurmNodeGroup struct {
	Nodes    int    `json:"nodes"`
	CPUs     int    `json:"cpus"`
	MemoryMB int64  `json:"memory_mb"`
	Gres     string `json:"gres,omitempty"`
}

// sinfoFormat: partition, availability, time limit, node count, CPUs,
// memory (MB), GRES. sinfo prints one line per distinct combination
// within a partition.
const sinfoFormat = "%P|%a|%l|%D|%c|%m|%G"

func probeSlurm(ctx context.Context, r *probeRun) (any, string, error) {
	if _, ok := r.has("sinfo"); !ok {
		return map[string]any{"present": false}, "", nil
	}
	// -a: hidden partitions too, where a site may put its users' queues.
	out, _, err := r.run(ctx, "sinfo", "-a", "-h", "-o", sinfoFormat)
	if err != nil {
		return map[string]any{"present": true}, out, err
	}
	data := map[string]any{"present": true, "partitions": parseSinfo(out)}
	if v := r.detect(ctx).Systems["slurm"].Version; v != "" {
		data["version"] = v
	}
	return data, out, nil
}

func parseSinfo(out string) []SlurmPartition {
	var order []string
	parts := map[string]*SlurmPartition{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		c := strings.Split(strings.TrimSpace(line), "|")
		if len(c) < 7 || c[0] == "" {
			continue
		}
		name := strings.TrimSuffix(c[0], "*")
		sp := parts[name]
		if sp == nil {
			sp = &SlurmPartition{Name: name, Default: strings.HasSuffix(c[0], "*"), Available: c[1], TimeLimit: c[2], NodeMemoryMBMin: -1}
			parts[name] = sp
			order = append(order, name)
		}
		g := SlurmNodeGroup{
			Nodes:    int(leadingInt(c[3])),
			CPUs:     int(leadingInt(c[4])),
			MemoryMB: leadingInt(c[5]),
		}
		if c[6] != "(null)" {
			g.Gres = c[6]
		}
		sp.Nodes += g.Nodes
		sp.NodeGroups = append(sp.NodeGroups, g)
		if sp.NodeMemoryMBMin < 0 || g.MemoryMB < sp.NodeMemoryMBMin {
			sp.NodeMemoryMBMin = g.MemoryMB
		}
		if g.MemoryMB > sp.NodeMemoryMBMax {
			sp.NodeMemoryMBMax = g.MemoryMB
		}
		if g.MemoryMB <= 1 {
			sp.MemoryUnrecorded = true
		}
	}
	out2 := make([]SlurmPartition, 0, len(order))
	for _, n := range order {
		out2 = append(out2, *parts[n])
	}
	return out2
}

// leadingInt reads the number at the start of s; sinfo writes "128+"
// for a range of values.
func leadingInt(s string) int64 {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	n, _ := strconv.ParseInt(s[:end], 10, 64)
	return n
}

// safeUser is a user name that can go in a sacctmgr argument.
var safeUser = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,63}$`)

// SlurmAssociation is one (account, cluster, partition) the user may
// charge, with its limits; an empty limit is none.
type SlurmAssociation struct {
	Account       string `json:"account"`
	Cluster       string `json:"cluster,omitempty"`
	Partition     string `json:"partition,omitempty"`
	DefaultQOS    string `json:"default_qos,omitempty"`
	QOS           string `json:"qos,omitempty"`
	MaxJobs       string `json:"max_jobs,omitempty"`
	MaxSubmitJobs string `json:"max_submit_jobs,omitempty"`
	MaxWall       string `json:"max_wall,omitempty"`
}

func probeSlurmAccounts(ctx context.Context, r *probeRun) (any, string, error) {
	if _, ok := r.has("sacctmgr"); !ok {
		return map[string]any{"present": false}, "", nil
	}
	u := r.UserName()
	if !safeUser.MatchString(u) {
		return map[string]any{"present": true}, "", fmt.Errorf("the user name %q cannot be passed to sacctmgr", u)
	}
	data := map[string]any{"present": true, "user": u}

	rawDef, _, err := r.run(ctx, "sacctmgr", "-P", "-n", "show", "user", u, "format=User,DefaultAccount")
	if err != nil {
		return data, rawDef, err
	}
	for _, line := range strings.Split(strings.TrimSpace(rawDef), "\n") {
		c := strings.Split(line, "|")
		if len(c) >= 2 && strings.EqualFold(strings.TrimSpace(c[0]), u) {
			data["default_account"] = strings.TrimSpace(c[1])
			break
		}
	}

	rawAssoc, _, err := r.run(ctx, "sacctmgr", "-P", "-n", "show", "assoc", "user="+u,
		"format=Account,Cluster,Partition,DefaultQOS,QOS,MaxJobs,MaxSubmitJobs,MaxWallDurationPerJob")
	raw := rawDef + "---\n" + rawAssoc
	if err != nil {
		return data, raw, err
	}
	var assocs []SlurmAssociation
	accounts := []string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(rawAssoc), "\n") {
		c := strings.Split(line, "|")
		if len(c) < 8 || strings.TrimSpace(c[0]) == "" {
			continue
		}
		for i := range c {
			c[i] = strings.TrimSpace(c[i])
		}
		assocs = append(assocs, SlurmAssociation{
			Account: c[0], Cluster: c[1], Partition: c[2], DefaultQOS: c[3], QOS: c[4],
			MaxJobs: c[5], MaxSubmitJobs: c[6], MaxWall: c[7],
		})
		if !seen[c[0]] {
			seen[c[0]] = true
			accounts = append(accounts, c[0])
		}
	}
	data["accounts"] = accounts
	data["associations"] = assocs
	return data, raw, nil
}

func probePBS(ctx context.Context, r *probeRun) (any, string, error) {
	det := r.detect(ctx).Systems["pbs"]
	if !det.Present {
		// Running qstat on a Grid Engine host would answer a
		// different question.
		return map[string]any{"present": false}, "", nil
	}
	out, _, err := r.run(ctx, "qstat", "-Q")
	data := map[string]any{"present": true}
	if det.Version != "" {
		data["version"] = det.Version
	}
	if err != nil {
		return data, out, err
	}
	data["queues"] = parseQstatQ(out)
	return data, out, nil
}

// parseQstatQ reads queue names from `qstat -Q`: the first column of
// each line after the dashes under the header.
func parseQstatQ(out string) []string {
	queues := []string{}
	pastHeader := false
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "---") {
			pastHeader = true
			continue
		}
		if pastHeader && t != "" {
			queues = append(queues, strings.Fields(t)[0])
		}
	}
	return queues
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
