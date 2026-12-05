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

// HTCondor: the batch system of a login node that is an HTCondor
// access point. Each job becomes one vanilla-universe job of the login
// node's own schedd, as the blahp's HTCondor backend makes it. Every
// command runs from an argument list, never a shell, under the Limiter,
// which spaces and pauses HTCondor's commands as it does Slurm's.
//
// The job runs in its directory on execute nodes that share the login
// node's filesystem (the same FileSystemDomain); elsewhere HTCondor
// copies the directory's inputs to the execute node and the outputs
// back (should_transfer_files = IF_NEEDED).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// The agent's files for an HTCondor job, in the job's directory.
const (
	condorSubmitName = ".htcondor_condor.sub"
	condorOutName    = ".htcondor_condor.out"
	condorErrName    = ".htcondor_condor.err"
	condorLogName    = ".htcondor_condor.log"
)

// HTCondor's own names, in a job's sandbox, for its output and error,
// which the GAHP's wrapper writes the job's output and error to as well.
const (
	condorStdout = "_condor_stdout"
	condorStderr = "_condor_stderr"
)

// The attributes that mark the agent's jobs: the job's key, and a token
// for each submit, so a submit whose answer was lost finds its job.
const (
	condorKeyAttr   = siteagent.SiteAgentAttrPrefix + "Key"
	condorGenAttr   = siteagent.SiteAgentAttrPrefix + "Generation"
	condorTokenAttr = siteagent.SiteAgentAttrPrefix + "SubmitId"
)

// condorCommands are the HTCondor tools the agent runs.
var condorCommands = map[string]bool{
	"condor_submit": true, "condor_q": true, "condor_history": true, "condor_rm": true,
	"condor_hold": true, "condor_release": true, "condor_status": true, "condor_version": true,
}

// dropForCondor reports the variables the agent's HTCondor commands run
// without: every _CONDOR_ configuration override (HTCondor reads the
// prefix in any case). They would make the agent follow its jobs in a
// different schedd (_CONDOR_SCHEDD_NAME) or pool, or read different
// output, depending on the shell the agent was started from: an agent
// started by keepalive from cron has none of them. CONDOR_CONFIG, which
// says where the configuration is, is kept.
func dropForCondor(k string) bool {
	return len(k) >= 8 && strings.EqualFold(k[:8], "_condor_")
}

// condorHistoryScanLimit bounds the history condor_history reads for
// jobs that left the queue: they left in the last cycles, so they are
// among the newest.
const condorHistoryScanLimit = 20000

// condorIDPattern is an HTCondor job id, <cluster>.<proc>.
var condorIDPattern = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{1,9}$`)

// condorArchPattern is a queue that names an architecture (Arch).
var condorArchPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// condorTokenPattern is a submit's token.
var condorTokenPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

var (
	errCondorPaused = errors.New("HTCondor commands are paused after HTCondor timed out or did not answer")
	errCondorBusy   = errors.New("HTCondor is busy or not answering")
)

// condorBusyMarkers are what HTCondor's tools say when the schedd does
// not answer.
var condorBusyMarkers = []string{"Failed to connect to", "Failed to fetch ads", "Connection timed out",
	"Timeout reading", "SECMAN:2007"}

// HTCondor runs the batch commands for jobs on an HTCondor pool.
type HTCondor struct {
	Runner  Runner
	Limiter *Limiter

	// mu guards ended: what condor_q showed of jobs that had ended but
	// not yet left the queue, for accounting to answer from; and the
	// pending control requests, sent together.
	mu      sync.Mutex
	ended   map[string]Accounting
	pending map[string][]*controlReq
	flusher map[string]bool

	// token makes a submit's token; random when nil.
	token func() string
	// log says why condor_history failed; nil logs nothing.
	log *slog.Logger
}

// noHistoryError is a schedd whose history cannot be read: no HISTORY
// configured, or a history file condor_history cannot open. It is
// errNoAccounting, so jobs are decided from the queue and their
// directories.
type noHistoryError struct{ msg string }

func (e noHistoryError) Error() string {
	return "condor_history cannot read this schedd's job history: " + e.msg
}

func (e noHistoryError) Is(target error) bool { return target == errNoAccounting }

// noHistoryMarkers are what condor_history says when there is no
// history to read.
var noHistoryMarkers = []string{"configuration key HISTORY is unset", "Error opening history file"}

// takeEnded returns, and forgets, what condor_q showed of job id ended.
func (h *HTCondor) takeEnded(id string) (Accounting, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, ok := h.ended[id]
	delete(h.ended, id)
	return a, ok
}

func (h *HTCondor) name() string           { return "HTCondor" }
func (h *HTCondor) validID(id string) bool { return condorIDPattern.MatchString(id) }

// run runs an HTCondor command under the pause and the command timeout.
// A timeout, or a schedd that does not answer, pauses every batch
// command when pause is set.
func (h *HTCondor) run(ctx context.Context, pause bool, name string, args ...string) (stdout, stderr string, err error) {
	if d := h.Limiter.Paused(); pause && d > 0 {
		return "", "", fmt.Errorf("%w; they run again in %s", errCondorPaused, d.Round(time.Second))
	}
	path, err := h.Runner.LookPath(name)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", "", fmt.Errorf("%s is not on PATH on this login node", name)
		}
		return "", "", err
	}
	cctx, cancel := context.WithTimeout(ctx, h.Limiter.Limits().CommandTimeout)
	defer cancel()
	o, e, err := h.Runner.Run(cctx, path, args...)
	stdout, stderr = string(o), string(e)
	if err == nil {
		h.Limiter.SlurmOK()
		return stdout, stderr, nil
	}
	if ctx.Err() != nil {
		return stdout, stderr, ctx.Err()
	}
	msg := commandMessage(stderr)
	if msg == "" {
		msg = commandMessage(stdout)
	}
	if cctx.Err() != nil || containsAny(stderr, condorBusyMarkers) {
		if cctx.Err() != nil {
			msg = fmt.Sprintf("did not answer within %s", h.Limiter.Limits().CommandTimeout)
		}
		if !pause {
			return stdout, stderr, fmt.Errorf("%w: %s %s", errCondorBusy, name, msg)
		}
		d := h.Limiter.SlurmBusy()
		return stdout, stderr, fmt.Errorf("%w: %s %s; pausing HTCondor commands for %s", errCondorBusy, name, msg, d)
	}
	if msg != "" {
		return stdout, stderr, fmt.Errorf("%s: %s", name, msg)
	}
	return stdout, stderr, fmt.Errorf("%s: %w", name, err)
}

// ---- submit ----------------------------------------------------------------

func (h *HTCondor) prepare(_ context.Context, root *os.Root, dir, key string, gen int, d *siteagent.JobDescription) (*submission, error) {
	token := h.newToken()
	if !condorTokenPattern.MatchString(token) {
		return nil, errors.New("could not make a token for the submit")
	}
	text, err := condorSubmitDescription(dir, key, gen, token, d)
	if err != nil {
		return nil, err
	}
	if err := writeRootFile(root, condorSubmitName, []byte(text), 0o600); err != nil {
		return nil, fmt.Errorf("writing the job's submit description: %w", err)
	}
	args := []string{"-terse", dir + "/" + condorSubmitName}
	return &submission{command: append([]string{"condor_submit"}, args...), args: args, key: key, token: token, generation: gen,
		stale: []string{siteagent.ExitStatusName, condorOutName, condorErrName, condorLogName}}, nil
}

func (h *HTCondor) newToken() string {
	if h.token != nil {
		return h.token()
	}
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// CondorSubmitDescription is the submit description the agent writes
// for generation gen of job key in dir on an HTCondor cluster, with
// token as its submit's token.
func CondorSubmitDescription(dir, key string, gen int, token string, d *siteagent.JobDescription) (string, error) {
	return condorSubmitDescription(dir, key, gen, token, d)
}

// condorSubmitDescription is the submit description of a job: the
// wrapper as a vanilla job in dir, its resources and run time from the
// directives, the marks that find it again, and the job's extra lines.
func condorSubmitDescription(dir, key string, gen int, token string, d *siteagent.JobDescription) (string, error) {
	b := d.Batch
	switch {
	case len(b.ExtraArgs) > 0:
		return "", errors.New("this cluster runs HTCondor: batch_extra_submit_args takes submit lines (name = value), " +
			"not sbatch options")
	case b.Nodes > 1:
		return "", fmt.Errorf("this cluster runs HTCondor, which runs a job on one machine; the job asks for %d nodes", b.Nodes)
	case b.WholeNode:
		return "", errors.New("this cluster runs HTCondor, which has no whole-node jobs; ask for the cores and memory instead")
	case b.Project != "":
		return "", fmt.Errorf("this cluster runs HTCondor, which has no allocations; leave out batch_project %q, "+
			"and set an accounting group or a project attribute with batch_extra_submit_args "+
			"(accounting_group = ..., +ProjectName = ...)", b.Project)
	case strings.ContainsAny(dir, "$\n\r") || !strings.HasPrefix(dir, "/"):
		return "", fmt.Errorf("the job's directory %q cannot go into a submit description", dir)
	}
	var reqs []string
	if q := b.Queue; q != "" && !strings.EqualFold(q, "default") {
		if !condorArchPattern.MatchString(q) {
			return "", fmt.Errorf("queue %q: on an HTCondor cluster the queue names a CPU architecture "+
				"(x86_64, aarch64), or is default", q)
		}
		reqs = append(reqs, `TARGET.Arch == "`+q+`"`)
	}
	var extra []string
	for _, l := range b.SubmitLines {
		name, value, err := siteagent.ParseSubmitLine(l)
		if err != nil {
			return "", err
		}
		if strings.EqualFold(name, "requirements") {
			reqs = append(reqs, value)
			continue
		}
		extra = append(extra, name+" = "+value)
	}
	inputs, err := condorInputs(d.Inputs)
	if err != nil {
		return "", err
	}
	stdout, stderr, err := condorStreams(dir, d.Outputs)
	if err != nil {
		return "", err
	}
	name := b.JobName
	if name == "" {
		name = "htcondor-" + key
	}
	lines := []string{
		"# Written by htcondor-site-agent for job " + key + ".",
		"universe = vanilla",
		"executable = " + dir + "/" + siteagent.WrapperName,
		"initialdir = " + dir,
		"output = " + stdout,
		"error = " + stderr,
		"log = " + dir + "/" + condorLogName,
		"batch_name = " + name,
		"notification = never",
		// In place where the execute node shares this filesystem (its
		// FileSystemDomain is the login node's); copied elsewhere.
		"should_transfer_files = IF_NEEDED",
		"when_to_transfer_output = ON_EXIT",
	}
	if len(inputs) > 0 {
		lines = append(lines, "transfer_input_files = "+strings.Join(inputs, ", "))
	}
	if outs, err := condorOutputs(d.Outputs); err != nil {
		return "", err
	} else if len(outs) > 0 {
		lines = append(lines, "transfer_output_files = "+strings.Join(outs, ", "), "preserve_relative_paths = true")
	}
	cpus := b.CPUsPerNode
	if cpus == 0 {
		cpus = b.NTasks
	}
	if cpus > 0 {
		lines = append(lines, "request_cpus = "+strconv.Itoa(cpus))
	}
	if b.MemoryMB > 0 {
		lines = append(lines, "request_memory = "+strconv.FormatInt(b.MemoryMB, 10))
	}
	if b.GPUs > 0 {
		lines = append(lines, "request_gpus = "+strconv.Itoa(b.GPUs))
		if b.GPUType != "" {
			lines = append(lines, `require_gpus = regexp("`+regexpLiteral(b.GPUType)+`", DeviceName, "i")`)
		}
	}
	if b.WalltimeMinutes > 0 {
		// The starter's own limit: past it the job is held with
		// HoldReasonCode 47 (JobExecuteExceeded), the code the agent
		// reports for a Slurm job that ran out of time.
		lines = append(lines, "allowed_execute_duration = "+strconv.Itoa(b.WalltimeMinutes*60))
	}
	switch len(reqs) {
	case 0:
	case 1:
		lines = append(lines, "requirements = "+reqs[0])
	default:
		lines = append(lines, "requirements = ("+strings.Join(reqs, ") && (")+")")
	}
	lines = append(lines, extra...)
	lines = append(lines,
		"+"+condorKeyAttr+` = "`+key+`"`,
		"+"+condorGenAttr+" = "+strconv.Itoa(gen),
		"+"+condorTokenAttr+` = "`+token+`"`,
		"queue 1", "")
	return strings.Join(lines, "\n"), nil
}

// regexpLiteral is s, of letters, digits and _.+- (a GPU type), as a
// regular expression that matches it literally.
func regexpLiteral(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '.' || r == '+' {
			b.WriteString("[" + string(r) + "]")
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// condorStreams are the job's output and error: the agent's own files,
// except where the job's are HTCondor's sandbox names (_condor_stdout,
// as the GAHP names them). With file transfer, HTCondor writes a job's
// output to _condor_stdout in the sandbox and brings it back to output,
// so the job's and the wrapper's are one file, which must come back to
// the job's own. Those names anywhere else are refused.
func condorStreams(dir string, o siteagent.OutputSpec) (stdout, stderr string, err error) {
	stdout, stderr = dir+"/"+condorOutName, dir+"/"+condorErrName
	if o.Stdout == condorStdout {
		stdout = dir + "/" + condorStdout
	}
	if o.Stderr == condorStderr {
		stderr = dir + "/" + condorStderr
	}
	names := slices.Clone(o.Files)
	if o.Stdout != condorStdout {
		names = append(names, o.Stdout)
	}
	if o.Stderr != condorStderr {
		names = append(names, o.Stderr)
	}
	for _, n := range names {
		if n == condorStdout || n == condorStderr {
			return "", "", fmt.Errorf("output %q: on HTCondor, that name is the job's own output or error", n)
		}
	}
	return stdout, stderr, nil
}

// condorListable reports whether name can be in a file list of a submit
// description, which commas and spaces separate.
func condorListable(name string) bool {
	return !strings.ContainsAny(name, ", \t\"'$")
}

// condorInputs are the top-level entries of the job's inputs, for
// transfer_input_files: a directory goes whole.
func condorInputs(ins []siteagent.InputFile) ([]string, error) {
	var out []string
	for _, in := range ins {
		top, _, _ := strings.Cut(in.Name, "/")
		if top == condorStdout || top == condorStderr {
			return nil, fmt.Errorf("input %q: on HTCondor, that name is the job's own output or error", in.Name)
		}
		if !condorListable(in.Name) {
			return nil, fmt.Errorf("input %q: HTCondor cannot copy a file whose name has a comma, a space, a quote or a $", in.Name)
		}
		if !slices.Contains(out, top) {
			out = append(out, top)
		}
	}
	return out, nil
}

// condorOutputs are the files to copy back, for transfer_output_files:
// none, so HTCondor copies back every new top-level file, unless the
// job names one in a subdirectory, which only a list brings back.
func condorOutputs(o siteagent.OutputSpec) ([]string, error) {
	names := slices.Clone(o.Files)
	for _, s := range []string{o.Stdout, o.Stderr} {
		if s != "" && !slices.Contains(names, s) {
			names = append(names, s)
		}
	}
	if o.NewFiles || !slices.ContainsFunc(names, func(n string) bool { return strings.Contains(n, "/") }) {
		return nil, nil
	}
	for _, n := range names {
		if !condorListable(n) {
			return nil, fmt.Errorf("output %q: HTCondor cannot copy a file whose name has a comma, a space, a quote or a $", n)
		}
	}
	return append(names, siteagent.ExitStatusName), nil
}

// condorTersePattern is condor_submit -terse's answer: "<c>.<p> - <c>.<p>".
var condorTersePattern = regexp.MustCompile(`^([0-9]{1,20})\.([0-9]{1,9}) - ([0-9]{1,20})\.([0-9]{1,9})$`)

// condorSubmittedPattern is condor_submit's answer without -terse, as a
// site's wrapper may print it.
var condorSubmittedPattern = regexp.MustCompile(`\b([0-9]{1,9}) job\(s\) submitted to cluster ([0-9]{1,20})\.`)

// errNoCondorID is condor_submit succeeding without printing one job.
var errNoCondorID = errors.New("condor_submit succeeded but did not print one job id")

// parseCondorSubmit reads condor_submit's answer: the one job it made,
// among whatever else a site's wrapper prints.
func parseCondorSubmit(out string) (string, error) {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if m := condorTersePattern.FindStringSubmatch(line); m != nil {
			if m[1] != m[3] || m[2] != m[4] {
				return "", fmt.Errorf("condor_submit made more than one job (%s); the agent tracks one", line)
			}
			ids = appendNew(ids, m[1]+"."+m[2])
		} else if m := condorSubmittedPattern.FindStringSubmatch(line); m != nil {
			if m[1] != "1" {
				return "", fmt.Errorf("condor_submit made %s jobs; the agent tracks one", m[1])
			}
			ids = appendNew(ids, m[2]+".0")
		}
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return "", fmt.Errorf("%w (it printed %s)", errNoCondorID, excerpt(out))
	}
	return "", fmt.Errorf("%w (it printed more than one: %s)", errNoCondorID, strings.Join(ids, ", "))
}

func appendNew(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// submit runs condor_submit, unless a job of this generation is in the
// queue already: a submit whose answer an agent before this one never
// recorded. When condor_submit fails or finds the schedd busy but prints
// a job's id all the same, that id is taken. When it succeeds without
// printing one id, or times out or finds the schedd busy, the job may be
// in the queue all the same: it is looked for by its key and this
// submit's token, and a single match is taken as the one submitted.
func (h *HTCondor) submit(ctx context.Context, s *submission) (string, error) {
	release, err := h.Limiter.AcquireSubmit(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	if s.generation > 0 {
		ids, err := h.marked(ctx, true, fmt.Sprintf(`%s == "%s" && %s == %d && JobStatus != 3 && JobStatus != 4`,
			condorKeyAttr, s.key, condorGenAttr, s.generation))
		switch {
		case err != nil:
			return "", fmt.Errorf("looking for an earlier submit of this job: %w", err)
		case len(ids) == 1:
			return ids[0], nil
		case len(ids) > 1:
			return "", fmt.Errorf("condor_q shows %d jobs of this submission already (%s); remove all but one, "+
				"and release this job", len(ids), strings.Join(ids, ", "))
		}
	}
	out, _, err := h.run(ctx, true, "condor_submit", s.args...)
	id, perr := parseCondorSubmit(out)
	switch {
	case perr == nil:
		return id, nil
	case err == nil && !errors.Is(perr, errNoCondorID):
		return "", perr
	case err == nil:
		err = perr
	case !errors.Is(err, errCondorBusy):
		return "", err
	}
	id, lerr := h.findSubmitted(ctx, s.key, s.token)
	if lerr != nil {
		return "", fmt.Errorf("%w. The job may or may not have been submitted (%v): look for it with "+
			"condor_q -constraint '%s == \"%s\"', remove it if it is there, and release this job",
			err, lerr, condorKeyAttr, s.key)
	}
	return id, nil
}

// findSubmitted returns the one job marked with key and token. It runs
// even while the commands are paused, as part of the submit that paused
// them.
func (h *HTCondor) findSubmitted(ctx context.Context, key, token string) (string, error) {
	if !siteagent.ValidJobKey(key) || !condorTokenPattern.MatchString(token) {
		return "", errors.New("the submit has no marks to look for")
	}
	ids, err := h.marked(ctx, false, fmt.Sprintf(`%s == "%s" && %s == "%s"`, condorKeyAttr, key, condorTokenAttr, token))
	if err != nil {
		return "", err
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return "", errors.New("condor_q shows no job with this submit's marks")
	}
	return "", fmt.Errorf("condor_q shows %d jobs with this submit's marks: %s", len(ids), strings.Join(ids, ", "))
}

// marked returns the ids of the user's jobs in the queue that match
// constraint. pause says whether the commands' pause holds it back.
func (h *HTCondor) marked(ctx context.Context, pause bool, constraint string) ([]string, error) {
	out, _, err := h.run(ctx, pause, "condor_q", "-json", "-attributes", "ClusterId,ProcId", "-constraint", constraint)
	if err != nil {
		return nil, err
	}
	ads, err := parseCondorJSON(out)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, ad := range ads {
		if id, ok := ad.jobID(); ok {
			ids = appendNew(ids, id)
		}
	}
	return ids, nil
}

// ---- status ----------------------------------------------------------------

// condorAd is a job ad as condor_q -json and condor_history -json write
// it.
type condorAd map[string]any

// parseCondorJSON reads the ads of condor_q or condor_history -json:
// a JSON array, among whatever else is printed around it; nothing when
// there are no jobs.
func parseCondorJSON(out string) ([]condorAd, error) {
	start, end := strings.Index(out, "["), strings.LastIndex(out, "]")
	if start < 0 || end < start {
		if strings.TrimSpace(out) == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("HTCondor printed no job list: %s", excerpt(out))
	}
	dec := json.NewDecoder(strings.NewReader(out[start : end+1]))
	dec.UseNumber()
	var ads []condorAd
	if err := dec.Decode(&ads); err != nil {
		return nil, fmt.Errorf("reading HTCondor's job list: %w", err)
	}
	return ads, nil
}

func (a condorAd) num(k string) (float64, bool) {
	n, ok := a[k].(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func (a condorAd) integer(k string) int64 {
	f, _ := a.num(k)
	return int64(f)
}

func (a condorAd) str(k string) string {
	s, _ := a[k].(string)
	return s
}

func (a condorAd) boolean(k string) bool {
	b, _ := a[k].(bool)
	return b
}

func (a condorAd) jobID() (string, bool) {
	c, okc := a.num("ClusterId")
	p, okp := a.num("ProcId")
	if !okc || !okp || c < 0 || p < 0 {
		return "", false
	}
	return strconv.FormatInt(int64(c), 10) + "." + strconv.FormatInt(int64(p), 10), true
}

// condorStates are JobStatus's values, as the agent names them.
var condorStates = map[int64]string{
	1: "IDLE", 2: "RUNNING", 3: "REMOVED", 4: "COMPLETED", 5: "HELD", 6: "TRANSFERRING_OUTPUT", 7: "SUSPENDED",
}

// condorAttrs are what the agent reads of a job.
var condorAttrs = strings.Join([]string{"ClusterId", "ProcId", "JobStatus", "HoldReason", "HoldReasonCode",
	"HoldReasonSubCode", "RemoveReason", "RemoteHost", "LastRemoteHost", "ResidentSetSize", "ExitCode",
	"ExitBySignal", "ExitSignal", "RemoteWallClockTime", "RemoteUserCpu", "RemoteSysCpu", "CpusProvisioned",
	"MemoryProvisioned", "RequestCpus", "RequestMemory", condorKeyAttr}, ",")

// hostOf is the machine of a RemoteHost (slot1_1@node.example.org).
func hostOf(remote string) string {
	if _, after, ok := strings.Cut(remote, "@"); ok {
		return after
	}
	return remote
}

// accountingOf is what an ended job's ad records.
func accountingOf(id string, ad condorAd) Accounting {
	a := Accounting{ID: id, State: condorStates[ad.integer("JobStatus")], MaxRSS: -1,
		NodeList: hostOf(ad.str("LastRemoteHost")), Reason: ad.str("RemoveReason")}
	if a.NodeList == "" {
		a.NodeList = hostOf(ad.str("RemoteHost"))
	}
	if ad.boolean("ExitBySignal") {
		a.Signal = int(ad.integer("ExitSignal"))
	} else {
		a.ExitCode = int(ad.integer("ExitCode"))
	}
	a.Elapsed, _ = ad.num("RemoteWallClockTime")
	a.UserCPU, _ = ad.num("RemoteUserCpu")
	a.SysCPU, _ = ad.num("RemoteSysCpu")
	if r, ok := ad.num("ResidentSetSize"); ok && r > 0 {
		a.MaxRSS = int64(r) * 1024
	}
	a.AllocCPUs = int(ad.integer("CpusProvisioned"))
	if a.AllocCPUs == 0 {
		a.AllocCPUs = int(ad.integer("RequestCpus"))
	}
	a.ReqMemMB = ad.integer("MemoryProvisioned")
	if a.ReqMemMB == 0 {
		a.ReqMemMB = ad.integer("RequestMemory")
	}
	return a
}

// queue runs one condor_q for ids. A job that has ended but is still in
// the queue is kept for accounting, which answers for it from there.
func (h *HTCondor) queue(ctx context.Context, ids []string) (map[string]QueueEntry, error) {
	out := map[string]QueueEntry{}
	if len(ids) == 0 {
		return out, nil
	}
	args := []string{"-json", "-attributes", condorAttrs}
	for _, id := range ids {
		if condorIDPattern.MatchString(id) {
			args = append(args, id)
		}
	}
	stdout, _, err := h.run(ctx, true, "condor_q", args...)
	if err != nil {
		return nil, err
	}
	ads, err := parseCondorJSON(stdout)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ad := range ads {
		id, ok := ad.jobID()
		if !ok || !slices.Contains(ids, id) {
			continue
		}
		e := QueueEntry{ID: id, State: condorStates[ad.integer("JobStatus")], Reason: ad.str("HoldReason"),
			Nodes:    hostOf(ad.str("RemoteHost")),
			HoldCode: int(ad.integer("HoldReasonCode")), HoldSubCode: int(ad.integer("HoldReasonSubCode"))}
		if r, ok := ad.num("ResidentSetSize"); ok && r > 0 {
			e.RSS = int64(r) * 1024
		}
		if e.State == "" {
			e.State = "UNKNOWN"
		}
		out[id] = e
		if h.endedState(e.State) {
			if h.ended == nil {
				h.ended = map[string]Accounting{}
			}
			h.ended[id] = accountingOf(id, ad)
		}
	}
	return out, nil
}

// accounting answers for jobs condor_q showed ended from what it
// showed (decide forgets it), and for the rest from one condor_history.
// A schedd without history is errNoAccounting; when condor_history
// fails otherwise, short of HTCondor not answering, the rest have no
// record this time, which counts against them, so they are decided from
// their directories in the end.
func (h *HTCondor) accounting(ctx context.Context, ids []string) (map[string]Accounting, error) {
	out := map[string]Accounting{}
	var rest []string
	h.mu.Lock()
	for _, id := range ids {
		if a, ok := h.ended[id]; ok {
			out[id] = a
		} else if condorIDPattern.MatchString(id) {
			rest = append(rest, id)
		}
	}
	h.mu.Unlock()
	if len(rest) == 0 {
		return out, nil
	}
	clauses := make([]string, 0, len(rest))
	for _, id := range rest {
		c, p, _ := strings.Cut(id, ".")
		clauses = append(clauses, "(ClusterId == "+c+" && ProcId == "+p+")")
	}
	stdout, stderr, err := h.run(ctx, true, "condor_history", "-json", "-attributes", condorAttrs,
		"-limit", strconv.Itoa(len(rest)), "-scanlimit", strconv.Itoa(condorHistoryScanLimit),
		"-constraint", strings.Join(clauses, " || "))
	var ads []condorAd
	switch {
	case err != nil && containsAny(stderr+stdout, noHistoryMarkers):
		return out, noHistoryError{msg: commandMessage(stderr + "\n" + stdout)}
	case errors.Is(err, errCondorBusy) || errors.Is(err, errCondorPaused) || ctx.Err() != nil:
		return nil, err
	case err == nil:
		ads, err = parseCondorJSON(stdout)
	}
	if err != nil {
		if h.log != nil {
			h.log.Warn("condor_history failed; the jobs it was asked about count it as no record", "jobs", len(rest),
				"error", err)
		}
		return out, nil
	}
	for _, ad := range ads {
		if id, ok := ad.jobID(); ok && slices.Contains(rest, id) {
			out[id] = accountingOf(id, ad)
		}
	}
	return out, nil
}

// usage asks nothing: condor_q gives running jobs' memory.
func (h *HTCondor) usage(context.Context, []string) (map[string]int64, error) {
	return map[string]int64{}, nil
}

func (h *HTCondor) queueState(e QueueEntry) (string, string) {
	switch e.State {
	case "HELD":
		reason := "The cluster's HTCondor holds the job."
		if e.Reason != "" {
			reason = "The cluster's HTCondor holds the job: " + e.Reason
		}
		return siteagent.BatchHeld, reason
	case "RUNNING", "TRANSFERRING_OUTPUT", "SUSPENDED":
		return siteagent.BatchRunning, ""
	case "IDLE", "UNKNOWN":
		return siteagent.BatchQueued, ""
	}
	return "", ""
}

func (h *HTCondor) endedState(s string) bool { return s == "COMPLETED" || s == "REMOVED" }

// classifyEnd turns an HTCondor job's end into the state the agent
// reports, as classifyEnd does a Slurm job's. A job that ran out of
// time or memory is held by the pool, not ended, so it never gets here.
func (h *HTCondor) classifyEnd(f EndFacts) (string, siteagent.StatusAd) {
	var ad siteagent.StatusAd
	state, reason := f.QueueState, ""
	if a := f.Acct; a != nil {
		state, reason = a.State, a.Reason
		if a.Elapsed > 0 {
			ad.WallClock = ptr(a.Elapsed)
		}
		ad.UserCPU = ptr(a.UserCPU)
		ad.SysCPU = ptr(a.SysCPU)
		ad.CpusProvisioned = a.AllocCPUs
		ad.MemoryProvisioned = a.ReqMemMB
		if a.MaxRSS > 0 {
			ad.ResidentSetSize = kib(a.MaxRSS)
			ad.ImageSize = ad.ResidentSetSize
		}
		ad.WorkerNode = a.NodeList
	}
	hold := func(msg string) (string, siteagent.StatusAd) {
		ad.JobStatus = siteagent.StatusHeld
		ad.HoldReason = msg
		return siteagent.BatchStopped, ad
	}
	if state == "REMOVED" {
		ad.JobStatus = siteagent.StatusRemoved
		if f.CancelRequested {
			return siteagent.BatchCancelled, ad
		}
		ad.ExitReason = "Removed at the site, not through HTCondor's grid job"
		if reason != "" {
			ad.ExitReason += " (" + reason + ")"
		}
		ad.ExitReason += "."
		return siteagent.BatchRemoved, ad
	}
	if f.ExitStatus != nil {
		ad.JobStatus = siteagent.StatusCompleted
		ad.ExitCode = ptr(*f.ExitStatus)
		ad.ExitBySignal = ptr(false)
		return siteagent.BatchFinished, ad
	}
	if f.Acct != nil && f.Acct.Signal > 0 {
		ad.JobStatus = siteagent.StatusCompleted
		ad.ExitBySignal = ptr(true)
		ad.ExitSignal = ptr(f.Acct.Signal)
		return siteagent.BatchFinished, ad
	}
	if f.CancelRequested {
		ad.JobStatus = siteagent.StatusRemoved
		return siteagent.BatchCancelled, ad
	}
	switch {
	case f.Acct != nil:
		return hold(fmt.Sprintf("The cluster's HTCondor job ended (%s, exit code %d) without the job wrapper "+
			"recording an exit status, so the job may not have started. Releasing the job submits it again.",
			state, f.Acct.ExitCode))
	case state != "":
		return hold(fmt.Sprintf("The cluster's HTCondor job ended (%s) without the job wrapper recording an exit status, "+
			"so the job may not have started. Releasing the job submits it again.", state))
	}
	return hold("The cluster's HTCondor job left the queue, condor_history has no record of it, and the job wrapper " +
		"recorded no exit status. Releasing the job submits it again.")
}

// ---- control ---------------------------------------------------------------

// condorControlBatch is the most job ids one control command carries.
const condorControlBatch = 100

// condorControlNames are the commands of the control operations.
var condorControlNames = map[string]string{ctlCancel: "condor_rm", ctlHold: "condor_hold", ctlRelease: "condor_release"}

// condorDone are what the control commands say of a job when it is in
// the state asked for: done now, or already. The text follows
// "Job <cluster>.<proc> ".
var condorDone = map[string][]string{
	ctlCancel:  {"marked for removal", "not found", "already marked for removal", "removed locally"},
	ctlHold:    {"held", "already held"},
	ctlRelease: {"released", "not held to be released"},
}

// control asks for op (cancel, hold, release) on job id, and returns
// when the command that carried it has run. Requests are sent together,
// up to condorControlBatch ids a command, at most one command per
// control interval, like Slurm's. A job already in the state asked for
// counts as done: removed or gone for a cancel, held for a hold, not
// held for a release.
func (h *HTCondor) control(ctx context.Context, op, id string) error {
	if !condorIDPattern.MatchString(id) {
		return fmt.Errorf("%q is not an HTCondor job id", id)
	}
	if condorControlNames[op] == "" {
		return fmt.Errorf("no HTCondor command does %q", op)
	}
	req := &controlReq{id: id, done: make(chan error, 1)}
	h.mu.Lock()
	if h.pending == nil {
		h.pending = map[string][]*controlReq{}
		h.flusher = map[string]bool{}
	}
	h.pending[op] = append(h.pending[op], req)
	start := !h.flusher[op]
	h.flusher[op] = true
	h.mu.Unlock()
	if start {
		go h.flush(op) //nolint:gosec // G118: the flush serves every caller, so no one caller's context bounds it
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// flush sends the pending requests of op, in commands of up to
// condorControlBatch ids, each after the control interval and any pause.
func (h *HTCondor) flush(op string) {
	ctx := context.Background()
	for {
		_ = h.Limiter.WaitUnpaused(ctx)
		_ = h.Limiter.AllowOrWait(ctx, OpControl)
		h.mu.Lock()
		batch := h.pending[op]
		if len(batch) > condorControlBatch {
			h.pending[op] = slices.Clone(batch[condorControlBatch:])
			batch = batch[:condorControlBatch]
		} else {
			delete(h.pending, op)
		}
		if len(batch) == 0 {
			h.flusher[op] = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		var ids []string
		for _, r := range batch {
			ids = appendNew(ids, r.id)
		}
		stdout, stderr, err := h.run(ctx, true, condorControlNames[op], ids...)
		res := condorControlResults(op, ids, stdout+"\n"+stderr, err)
		for _, r := range batch {
			r.done <- res[r.id]
		}
	}
}

// condorControlResults gives each id its result from the command that
// carried them all, by the line it printed for the id ("Job 12.0 not
// found"). An id with no line has the command's own result; so does
// every id when HTCondor did not answer.
func condorControlResults(op string, ids []string, said string, err error) map[string]error {
	res := make(map[string]error, len(ids))
	busy := errors.Is(err, errCondorBusy) || errors.Is(err, errCondorPaused)
	lines := strings.Split(said, "\n")
	for _, id := range ids {
		res[id] = err
		if busy {
			continue
		}
		prefix := "Job " + id + " "
		for _, l := range lines {
			rest, ok := strings.CutPrefix(strings.TrimSpace(l), prefix)
			if !ok {
				continue
			}
			if slices.Contains(condorDone[op], strings.TrimSpace(rest)) {
				res[id] = nil
			} else {
				res[id] = fmt.Errorf("%s: %s", condorControlNames[op], strings.TrimSpace(l))
			}
			break
		}
	}
	return res
}
