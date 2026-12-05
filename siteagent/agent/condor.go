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
// node's own schedd, as the blahp's HTCondor backend makes it, submitted
// and followed through the golang-htcondor library (condorClient), under
// the Limiter, which spaces and pauses these calls as it does Slurm's
// commands.
//
// The job runs in its directory on execute nodes that share the login
// node's filesystem (the same FileSystemDomain); elsewhere HTCondor
// copies the directory's inputs to the execute node and the outputs
// back (should_transfer_files = IF_NEEDED).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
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

// The attributes that mark the agent's jobs: the job's key and
// generation, and a token for each submit, so a submit whose answer was
// lost finds its job.
const (
	condorKeyAttr   = siteagent.SiteAgentAttrPrefix + "Key"
	condorGenAttr   = siteagent.SiteAgentAttrPrefix + "Generation"
	condorTokenAttr = siteagent.SiteAgentAttrPrefix + "SubmitId"
)

// condorHistoryScanLimit bounds the history records the schedd reads for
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
	errCondorPaused = errors.New("HTCondor calls are paused after the schedd timed out or could not be reached")
	errCondorBusy   = errors.New("the schedd is busy or not answering")
)

// HTCondor runs the batch operations for jobs on an HTCondor pool.
type HTCondor struct {
	// Client is the login node's HTCondor; the shared defaultCondor
	// when nil.
	Client  condorClient
	Limiter *Limiter

	// mu guards ended: what the queue showed of jobs that had ended but
	// not yet left it, for accounting to answer from; and the pending
	// control requests, sent together.
	mu      sync.Mutex
	ended   map[string]Accounting
	pending map[string][]*controlReq
	flusher map[string]bool

	// token makes a submit's token; random when nil.
	token func() string
	// log says why a history query failed; nil logs nothing.
	log *slog.Logger
}

func (h *HTCondor) client() condorClient {
	if h.Client != nil {
		return h.Client
	}
	return defaultCondor()
}

// noHistoryError is a schedd with no job history to query. It is
// errNoAccounting, so jobs are decided from the queue and their
// directories.
type noHistoryError struct{ err error }

func (e noHistoryError) Error() string {
	return "this schedd keeps no job history: " + e.err.Error()
}

func (e noHistoryError) Unwrap() error { return e.err }

func (e noHistoryError) Is(target error) bool { return target == errNoAccounting }

// takeEnded returns, and forgets, what the queue showed of job id ended.
func (h *HTCondor) takeEnded(id string) (Accounting, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, ok := h.ended[id]
	delete(h.ended, id)
	return a, ok
}

func (h *HTCondor) name() string           { return "HTCondor" }
func (h *HTCondor) validID(id string) bool { return condorIDPattern.MatchString(id) }

// call makes one call to the schedd or collector, under the pause and
// the command timeout. A timeout, or a schedd that cannot be reached,
// pauses every batch call when pause is set.
func (h *HTCondor) call(ctx context.Context, pause bool, what string, fn func(context.Context) error) error {
	if d := h.Limiter.Paused(); pause && d > 0 {
		return fmt.Errorf("%w; they run again in %s", errCondorPaused, d.Round(time.Second))
	}
	cctx, cancel := context.WithTimeout(ctx, h.Limiter.Limits().CommandTimeout)
	defer cancel()
	err := fn(cctx)
	if err == nil {
		h.Limiter.SlurmOK()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cctx.Err() != nil || unreachable(err) {
		msg := err.Error()
		if cctx.Err() != nil {
			msg = fmt.Sprintf("did not answer within %s", h.Limiter.Limits().CommandTimeout)
		}
		if !pause {
			return fmt.Errorf("%w: %s: %s", errCondorBusy, what, msg)
		}
		d := h.Limiter.SlurmBusy()
		return fmt.Errorf("%w: %s: %s; pausing HTCondor calls for %s", errCondorBusy, what, msg, d)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// unreachable reports an error that is the schedd or collector not
// answering, not refusing: a refused or reset connection, or a timeout.
func unreachable(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) || (errors.As(err, &ne) && ne.Timeout())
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
	// The submit parser that will submit it reads it first, so a line it
	// refuses is the job's error now, before anything reaches the schedd.
	if err := checkCondorSubmit(text, h.client().params()); err != nil {
		return nil, err
	}
	if err := writeRootFile(root, condorSubmitName, []byte(text), 0o600); err != nil {
		return nil, fmt.Errorf("writing the job's submit description: %w", err)
	}
	return &submission{command: []string{"Schedd.Submit", dir + "/" + condorSubmitName}, description: text,
		key: key, token: token, generation: gen,
		stale: []string{siteagent.ExitStatusName, condorOutName, condorErrName, condorLogName}}, nil
}

// checkCondorSubmit reads a submit description as Schedd.Submit will,
// and makes its job ad: it must be one job.
func checkCondorSubmit(text string, params htcondor.SubmitParams) error {
	sf, err := htcondor.ParseSubmitFileWithOptions(strings.NewReader(text), htcondor.SubmitParseOptions{Params: params})
	if err != nil {
		return fmt.Errorf("the job's submit description: %w", err)
	}
	res, err := sf.Submit(1)
	if err != nil {
		return fmt.Errorf("the job's submit description: %w", err)
	}
	if len(res.ProcAds) != 1 {
		return fmt.Errorf("the job's submit description makes %d jobs; the agent tracks one", len(res.ProcAds))
	}
	return nil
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

func appendNew(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// submit submits the job, unless a job of this generation is in the
// queue already: a submit whose answer an agent before this one never
// recorded. When the submit times out or the schedd cannot be reached,
// the job may be in the queue all the same: it is looked for by its key
// and this submit's token, and a single match is taken as the one
// submitted.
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
			return "", fmt.Errorf("the queue holds %d jobs of this submission already (%s); remove all but one, "+
				"and release this job", len(ids), strings.Join(ids, ", "))
		}
	}
	var cluster int
	err = h.call(ctx, true, "submitting to the schedd", func(ctx context.Context) error {
		var err error
		cluster, err = h.client().submit(ctx, s.description)
		return err
	})
	if err == nil {
		return strconv.Itoa(cluster) + ".0", nil
	}
	if !errors.Is(err, errCondorBusy) {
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
// even while the calls are paused, as part of the submit that paused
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
		return "", errors.New("the queue holds no job with this submit's marks")
	}
	return "", fmt.Errorf("the queue holds %d jobs with this submit's marks: %s", len(ids), strings.Join(ids, ", "))
}

// marked returns the ids of the user's jobs in the queue that match
// constraint. pause says whether the calls' pause holds it back.
func (h *HTCondor) marked(ctx context.Context, pause bool, constraint string) ([]string, error) {
	var ads []*classad.ClassAd
	err := h.call(ctx, pause, "querying the schedd", func(ctx context.Context) error {
		var err error
		ads, err = h.client().jobs(ctx, constraint, []string{"ClusterId", "ProcId"})
		return err
	})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, ad := range ads {
		if id, ok := jobIDOf(ad); ok {
			ids = appendNew(ids, id)
		}
	}
	return ids, nil
}

// ---- status ----------------------------------------------------------------

// literalInt is ad's attribute k when it is a number in the ad itself,
// not an expression to evaluate (RequestMemory often is one).
func literalInt(ad *classad.ClassAd, k string) int64 {
	e, ok := ad.Lookup(k)
	if !ok {
		return 0
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(e.String()), 64)
	if err != nil {
		return 0
	}
	return int64(v)
}

func adInt(ad *classad.ClassAd, k string) int64 {
	v, _ := ad.EvaluateAttrInt(k)
	return v
}

func adNum(ad *classad.ClassAd, k string) (float64, bool) {
	return ad.EvaluateAttrNumber(k)
}

func adStr(ad *classad.ClassAd, k string) string {
	v, _ := ad.EvaluateAttrString(k)
	return v
}

func adBool(ad *classad.ClassAd, k string) bool {
	v, _ := ad.EvaluateAttrBool(k)
	return v
}

func jobIDOf(ad *classad.ClassAd) (string, bool) {
	c, okc := ad.EvaluateAttrInt("ClusterId")
	p, okp := ad.EvaluateAttrInt("ProcId")
	if !okc || !okp || c < 0 || p < 0 {
		return "", false
	}
	return strconv.FormatInt(c, 10) + "." + strconv.FormatInt(p, 10), true
}

// condorStates are JobStatus's values, as the agent names them.
var condorStates = map[int64]string{
	1: "IDLE", 2: "RUNNING", 3: "REMOVED", 4: "COMPLETED", 5: "HELD", 6: "TRANSFERRING_OUTPUT", 7: "SUSPENDED",
}

// condorAttrs are what the agent reads of a job.
var condorAttrs = []string{"ClusterId", "ProcId", "JobStatus", "HoldReason", "HoldReasonCode",
	"HoldReasonSubCode", "RemoveReason", "RemoteHost", "LastRemoteHost", "ResidentSetSize", "ExitCode",
	"ExitBySignal", "ExitSignal", "RemoteWallClockTime", "RemoteUserCpu", "RemoteSysCpu", "CpusProvisioned",
	"MemoryProvisioned", "RequestCpus", "RequestMemory", condorKeyAttr}

// hostOf is the machine of a RemoteHost (slot1_1@node.example.org).
func hostOf(remote string) string {
	if _, after, ok := strings.Cut(remote, "@"); ok {
		return after
	}
	return remote
}

// accountingOf is what an ended job's ad records.
func accountingOf(id string, ad *classad.ClassAd) Accounting {
	a := Accounting{ID: id, State: condorStates[adInt(ad, "JobStatus")], MaxRSS: -1,
		NodeList: hostOf(adStr(ad, "LastRemoteHost")), Reason: adStr(ad, "RemoveReason")}
	if a.NodeList == "" {
		a.NodeList = hostOf(adStr(ad, "RemoteHost"))
	}
	if adBool(ad, "ExitBySignal") {
		a.Signal = int(adInt(ad, "ExitSignal"))
	} else {
		a.ExitCode = int(adInt(ad, "ExitCode"))
	}
	a.Elapsed, _ = adNum(ad, "RemoteWallClockTime")
	a.UserCPU, _ = adNum(ad, "RemoteUserCpu")
	a.SysCPU, _ = adNum(ad, "RemoteSysCpu")
	if r, ok := adNum(ad, "ResidentSetSize"); ok && r > 0 {
		a.MaxRSS = int64(r) * 1024
	}
	a.AllocCPUs = int(literalInt(ad, "CpusProvisioned"))
	if a.AllocCPUs == 0 {
		a.AllocCPUs = int(literalInt(ad, "RequestCpus"))
	}
	a.ReqMemMB = literalInt(ad, "MemoryProvisioned")
	if a.ReqMemMB == 0 {
		a.ReqMemMB = literalInt(ad, "RequestMemory")
	}
	return a
}

// idsConstraint selects the jobs of ids.
func idsConstraint(ids []string) string {
	clauses := make([]string, 0, len(ids))
	for _, id := range ids {
		if c, p, ok := strings.Cut(id, "."); ok && condorIDPattern.MatchString(id) {
			clauses = append(clauses, "(ClusterId == "+c+" && ProcId == "+p+")")
		}
	}
	if len(clauses) == 0 {
		return "false"
	}
	return strings.Join(clauses, " || ")
}

// queue asks the schedd once for the jobs of ids. A job that has ended
// but is still in the queue is kept for accounting, which answers for
// it from there.
func (h *HTCondor) queue(ctx context.Context, ids []string) (map[string]QueueEntry, error) {
	out := map[string]QueueEntry{}
	if len(ids) == 0 {
		return out, nil
	}
	var ads []*classad.ClassAd
	err := h.call(ctx, true, "querying the schedd", func(ctx context.Context) error {
		var err error
		ads, err = h.client().jobs(ctx, idsConstraint(ids), condorAttrs)
		return err
	})
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ad := range ads {
		id, ok := jobIDOf(ad)
		if !ok || !slices.Contains(ids, id) {
			continue
		}
		e := QueueEntry{ID: id, State: condorStates[adInt(ad, "JobStatus")], Reason: adStr(ad, "HoldReason"),
			Nodes:    hostOf(adStr(ad, "RemoteHost")),
			HoldCode: int(adInt(ad, "HoldReasonCode")), HoldSubCode: int(adInt(ad, "HoldReasonSubCode"))}
		if r, ok := adNum(ad, "ResidentSetSize"); ok && r > 0 {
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

// accounting answers for jobs the queue showed ended from what it
// showed (decide forgets it), and for the rest from one history query.
// A schedd without history is errNoAccounting; when the query fails
// otherwise, short of the schedd not answering, the rest have no record
// this time, which counts against them, so they are decided from their
// directories in the end.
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
	var ads []*classad.ClassAd
	err := h.call(ctx, true, "querying the schedd's history", func(ctx context.Context) error {
		var err error
		ads, err = h.client().history(ctx, idsConstraint(rest), condorAttrs, len(rest), condorHistoryScanLimit)
		return err
	})
	switch {
	case errors.Is(err, htcondor.ErrHistoryNotConfigured):
		return out, noHistoryError{err: err}
	case errors.Is(err, errCondorBusy) || errors.Is(err, errCondorPaused) || ctx.Err() != nil:
		return nil, err
	case err != nil:
		if h.log != nil {
			h.log.Warn("the history query failed; the jobs it was asked about count it as no record", "jobs", len(rest),
				"error", err)
		}
		return out, nil
	}
	for _, ad := range ads {
		if id, ok := jobIDOf(ad); ok && slices.Contains(rest, id) {
			out[id] = accountingOf(id, ad)
		}
	}
	return out, nil
}

// usage asks nothing: the queue gives running jobs' memory.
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
	return hold("The cluster's HTCondor job left the queue, the schedd's history has no record of it, and the job wrapper " +
		"recorded no exit status. Releasing the job submits it again.")
}

// ---- control ---------------------------------------------------------------

// condorControlBatch is the most job ids one action carries.
const condorControlBatch = 100

// condorActions are the schedd's job actions of the control operations.
var condorActions = map[string]htcondor.JobAction{ctlCancel: htcondor.JA_REMOVE_JOBS, ctlHold: htcondor.JA_HOLD_JOBS,
	ctlRelease: htcondor.JA_RELEASE_JOBS}

// control asks for op (cancel, hold, release) on job id, and returns
// when the action that carried it has run. Requests are sent together,
// up to condorControlBatch ids an action, at most one action per
// control interval, like Slurm's. A job already in the state asked for
// counts as done: removed or gone for a cancel, held for a hold, not
// held for a release.
func (h *HTCondor) control(ctx context.Context, op, id string) error {
	if !condorIDPattern.MatchString(id) {
		return fmt.Errorf("%q is not an HTCondor job id", id)
	}
	if condorActions[op] == 0 {
		return fmt.Errorf("no HTCondor job action does %q", op)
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

// flush sends the pending requests of op, in actions of up to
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
		var got map[string]htcondor.ActionResult
		err := h.call(ctx, true, op+" of HTCondor jobs", func(ctx context.Context) error {
			var err error
			got, err = h.client().act(ctx, condorActions[op], ids, condorReason)
			return err
		})
		res := condorControlResults(op, ids, got, err)
		for _, r := range batch {
			r.done <- res[r.id]
		}
	}
}

// condorControlResults gives each id its result from the schedd's
// answer for it. A job already in the state asked for counts as done:
// removed or gone for a cancel, held for a hold, not held for a release.
// An id the schedd did not answer for has the call's own result.
func condorControlResults(op string, ids []string, got map[string]htcondor.ActionResult, err error) map[string]error {
	res := make(map[string]error, len(ids))
	for _, id := range ids {
		r, ok := got[id]
		switch {
		case err != nil:
			res[id] = err
		case !ok:
			res[id] = fmt.Errorf("the schedd said nothing of job %s", id)
		case r == htcondor.AR_SUCCESS || r == htcondor.AR_ALREADY_DONE,
			op == ctlCancel && r == htcondor.AR_NOT_FOUND,
			op == ctlRelease && r == htcondor.AR_BAD_STATUS:
			res[id] = nil
		default:
			res[id] = fmt.Errorf("the schedd did not %s job %s: %s", op, id, actionResultText(r))
		}
	}
	return res
}

// actionResultText is a job action's result in words.
func actionResultText(r htcondor.ActionResult) string {
	switch r {
	case htcondor.AR_NOT_FOUND:
		return "no such job"
	case htcondor.AR_BAD_STATUS:
		return "the job is not in a state that allows it"
	case htcondor.AR_PERMISSION_DENIED:
		return "permission denied"
	case htcondor.AR_LIMIT_EXCEEDED:
		return "a limit on such actions was reached"
	}
	return "error " + strconv.Itoa(int(r))
}
