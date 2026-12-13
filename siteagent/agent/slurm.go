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

// Slurm: the commands the agent runs for jobs, what it reads from
// them, and how a batch job's end becomes an HTCondor status. Every
// command runs from an argument list, never a shell, under the
// Limiter.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// maxSlurmOutput bounds what one job command may write: squeue for
// every one of a user's jobs fits many times over.
const maxSlurmOutput = 16 << 20

// errSlurmPaused is a command not run because Slurm commands are
// paused.
var errSlurmPaused = errors.New("Slurm commands are paused after Slurm timed out or said it was busy")

// errSlurmBusy wraps a failure that paused the Slurm commands.
var errSlurmBusy = errors.New("Slurm is busy or not answering")

// Slurm runs the batch commands for jobs.
type Slurm struct {
	Runner  Runner
	Limiter *Limiter

	// mu guards the pending control requests, which are sent together
	// at most once per ControlInterval, and what is known of the select
	// plugin.
	mu      sync.Mutex
	pending map[string][]*controlReq
	flusher map[string]bool
	// selectKnown says scontrol has said whether the select plugin
	// takes GPUs only as --gres (selectGres); selectFailed is when it
	// last failed to.
	selectKnown, selectGres bool
	selectFailed            time.Time

	// now is the clock; time.Now when nil.
	now func() time.Time
}

type controlReq struct {
	id   string
	done chan error
}

// busyMarkers are what Slurm's client commands say when slurmctld or
// slurmdbd is overloaded.
var busyMarkers = []string{"Socket timed out", "Resource temporarily unavailable"}

// run runs a Slurm command under the pause and the command timeout. A
// timeout or a busy answer pauses every Slurm command.
func (s *Slurm) run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error) {
	if d := s.Limiter.Paused(); d > 0 {
		return "", "", fmt.Errorf("%w; they run again in %s", errSlurmPaused, d.Round(time.Second))
	}
	return s.runNow(ctx, true, name, args...)
}

// runNow runs a Slurm command under the command timeout, paused or
// not. pause says whether a timeout or a busy answer pauses the Slurm
// commands.
func (s *Slurm) runNow(ctx context.Context, pause bool, name string, args ...string) (stdout, stderr string, err error) {
	path, err := s.Runner.LookPath(name)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", "", fmt.Errorf("%s is not on PATH on this login node", name)
		}
		return "", "", err
	}
	cctx, cancel := context.WithTimeout(ctx, s.Limiter.Limits().CommandTimeout)
	defer cancel()
	o, e, err := s.Runner.Run(cctx, path, args...)
	stdout, stderr = string(o), string(e)
	if err == nil {
		s.Limiter.SlurmOK()
		return stdout, stderr, nil
	}
	if ctx.Err() != nil {
		return stdout, stderr, ctx.Err()
	}
	msg := commandMessage(stderr)
	if cctx.Err() != nil || containsAny(stderr, busyMarkers) {
		if cctx.Err() != nil {
			msg = fmt.Sprintf("did not answer within %s", s.Limiter.Limits().CommandTimeout)
		}
		if !pause {
			return stdout, stderr, fmt.Errorf("%w: %s %s", errSlurmBusy, name, msg)
		}
		d := s.Limiter.SlurmBusy()
		return stdout, stderr, fmt.Errorf("%w: %s %s; pausing Slurm commands for %s", errSlurmBusy, name, msg, d)
	}
	switch {
	case strings.HasPrefix(msg, name+":"):
		return stdout, stderr, errors.New(msg)
	case msg != "":
		return stdout, stderr, fmt.Errorf("%s: %s", name, msg)
	}
	return stdout, stderr, fmt.Errorf("%s: %w", name, err)
}

// commandMessage is the part of a failed command's stderr worth reporting:
// the first line that says "error:", past any banner a site's
// job_submit plugin or wrapper prints first; else the start of stderr.
// Either is on one line and at most maxExcerpt bytes.
func commandMessage(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(strings.ToLower(line), "error:") {
			return oneLine(line)
		}
	}
	return oneLine(stderr)
}

// oneLine joins s's words with single spaces and cuts it to maxExcerpt
// bytes, on a character boundary.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxExcerpt {
		return s
	}
	cut := maxExcerpt
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// SubmitArgs are sbatch's arguments for a job in dir, its script last.
// memoryUnrecorded says the partition's nodes are recorded with 1 MB of
// memory (Vista), where only --mem=1 lets a job start.
func SubmitArgs(dir, key string, b siteagent.BatchDirectives, memoryUnrecorded bool) []string {
	return submitArgs(dir, key, b, submitOptions{memoryUnrecorded: memoryUnrecorded})
}

// submitOptions are what the agent knows of the cluster that changes
// sbatch's arguments.
type submitOptions struct {
	// memoryUnrecorded: see SubmitArgs.
	memoryUnrecorded bool
	// gresGPUs asks for GPUs with --gres, on a cluster whose select
	// plugin is not cons_tres and so does not know --gpus.
	gresGPUs bool
}

func submitArgs(dir, key string, b siteagent.BatchDirectives, o submitOptions) []string {
	name := b.JobName
	if name == "" {
		name = "htcondor-" + key
	}
	args := []string{"--parsable", "--job-name=" + name}
	if b.Queue != "" {
		args = append(args, "--partition="+b.Queue)
	}
	if b.Project != "" {
		args = append(args, "--account="+b.Project)
	}
	if b.Nodes > 0 {
		args = append(args, "--nodes="+strconv.Itoa(b.Nodes))
	}
	switch {
	case b.NTasks > 0:
		args = append(args, "--ntasks="+strconv.Itoa(b.NTasks))
	case b.CPUsPerNode > 0 && b.Nodes > 1:
		args = append(args, "--ntasks-per-node=1", "--cpus-per-task="+strconv.Itoa(b.CPUsPerNode))
	case b.CPUsPerNode > 0:
		args = append(args, "--ntasks=1", "--cpus-per-task="+strconv.Itoa(b.CPUsPerNode))
	}
	if b.MemoryMB > 0 {
		if o.memoryUnrecorded {
			args = append(args, "--mem=1")
		} else {
			args = append(args, "--mem="+strconv.FormatInt(b.MemoryMB, 10))
		}
	}
	if b.GPUs > 0 {
		args = append(args, gpuArg(b, o.gresGPUs))
	}
	if b.WholeNode {
		args = append(args, "--exclusive")
	}
	if b.WalltimeMinutes > 0 {
		args = append(args, "--time="+strconv.Itoa(b.WalltimeMinutes))
	}
	args = append(args,
		"--chdir="+dir,
		"--output="+dir+"/"+slurmOutName,
		"--error="+dir+"/"+slurmErrName)
	args = append(args, b.ExtraArgs...)
	return append(args, dir+"/"+siteagent.WrapperName)
}

// gpuArg asks for the job's GPUs: --gpus=[type:]N, the job's in all,
// or where Slurm does not know --gpus, --gres=gpu[:type]:N, which counts
// each node's, the GPUs shared out over the job's nodes.
func gpuArg(b siteagent.BatchDirectives, gres bool) string {
	n := b.GPUs
	if gres && b.Nodes > 1 {
		n = (n + b.Nodes - 1) / b.Nodes
	}
	spec := strconv.Itoa(n)
	if b.GPUType != "" {
		spec = b.GPUType + ":" + spec
	}
	if gres {
		return "--gres=gpu:" + spec
	}
	return "--gpus=" + spec
}

// selectRetry is how long after scontrol show config failed it is not
// asked again; GPU jobs take --gpus meanwhile.
const selectRetry = 5 * time.Minute

// gresGPUs reports whether this cluster's Slurm does not know --gpus:
// its select plugin is not cons_tres (the default from Slurm 23.02) but
// cons_res or linear, which take GPUs only as --gres. scontrol show
// config is asked once, and not again for selectRetry after it fails;
// until it answers, --gpus is used. Its failing does not pause the
// Slurm commands, so the submit it is part of goes on.
func (s *Slurm) gresGPUs(ctx context.Context) bool {
	s.mu.Lock()
	known, gres, failed := s.selectKnown, s.selectGres, s.selectFailed
	s.mu.Unlock()
	if known {
		return gres
	}
	if !failed.IsZero() && s.clock().Sub(failed) < selectRetry {
		return false
	}
	out, _, err := s.runNow(ctx, false, "scontrol", "show", "config")
	gres, ok := false, false
	if err == nil {
		gres, ok = parseSelectType(out)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok {
		s.selectFailed = s.clock()
		return false
	}
	s.selectKnown, s.selectGres = true, gres
	return gres
}

// parseSelectType reads scontrol show config's SelectType and
// SelectTypeParameters: gres is true for a select plugin other than
// cons_tres (a Cray's select/cray_aries counts as cons_tres with
// OTHER_CONS_TRES). ok is false when SelectType is missing.
func parseSelectType(out string) (gres, ok bool) {
	plugin, params := "", ""
	for _, line := range strings.Split(out, "\n") {
		k, v, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch strings.TrimSpace(k) {
		case "SelectType":
			plugin = strings.TrimSpace(v)
		case "SelectTypeParameters":
			params = strings.TrimSpace(v)
		}
	}
	if plugin == "" {
		return false, false
	}
	return plugin != "select/cons_tres" && !strings.Contains(params, "OTHER_CONS_TRES"), true
}

// batchIDPattern is a Slurm job id as sbatch --parsable prints it.
var batchIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

// otherClusterPattern is --parsable's answer for a job submitted to
// another cluster: "<id>;<cluster>".
var otherClusterPattern = regexp.MustCompile(`^([0-9]{1,20});([A-Za-z0-9_.-]{1,64})$`)

// submittedPattern is sbatch's answer without --parsable, as a site's
// wrapper of sbatch may print it: "Submitted batch job <id>", and " on
// cluster <name>" for a job on another cluster.
var submittedPattern = regexp.MustCompile(`Submitted batch job ([0-9]{1,20})\b(?: on cluster ([A-Za-z0-9_.-]{1,64}))?`)

// errNoJobID is sbatch succeeding without printing one job id: none,
// or more than one.
var errNoJobID = errors.New("sbatch succeeded but did not print one job id")

// parseSbatch reads sbatch's answer: a line that is the job id, as
// --parsable prints it, or "Submitted batch job <id>", among whatever
// else a site's wrapper of sbatch prints before or after. More than one
// id is an error, and so is a job sbatch put on another cluster: squeue
// and sacct on this cluster would never show it. No id, or more than
// one, is errNoJobID.
func parseSbatch(out string) (string, error) {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		id, cluster := "", ""
		if m := otherClusterPattern.FindStringSubmatch(line); m != nil {
			id, cluster = m[1], m[2]
		} else if m := submittedPattern.FindStringSubmatch(line); m != nil {
			id, cluster = m[1], m[2]
		} else if batchIDPattern.MatchString(line) {
			id = line
		}
		if cluster != "" {
			return "", fmt.Errorf("sbatch submitted batch job %s to Slurm cluster %s, not this login node's own cluster, "+
				"where the agent cannot follow it; cancel it with: scancel -M %s %s", id, cluster, cluster, id)
		}
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return "", fmt.Errorf("%w (it printed %s)", errNoJobID, excerpt(out))
	}
	return "", fmt.Errorf("%w (it printed more than one: %s)", errNoJobID, strings.Join(ids, ", "))
}

// excerpt is a command's output for a message: on one line, at most
// maxExcerpt bytes, quoted.
func excerpt(s string) string { return strconv.Quote(oneLine(s)) }

// maxExcerpt bounds a command's output quoted in a message.
const maxExcerpt = 512

// submitArg is the value of sbatch option opt ("--job-name=") in args,
// as SubmitArgs writes it.
func submitArg(args []string, opt string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, opt); ok {
			return v
		}
	}
	return ""
}

// submitSkew is how much earlier than the agent's clock slurmctld's may
// record a job's submit time, for findSubmitted.
const submitSkew = time.Minute

// Submit runs sbatch for the job in dir and returns its id. When sbatch
// succeeds without printing one id, or times out or finds Slurm busy,
// the job may be in the queue all the same: it is looked for by its
// name, directory and submit time (findSubmitted), and a single match
// is taken as the one submitted.
func (s *Slurm) Submit(ctx context.Context, args []string) (string, error) {
	release, err := s.Limiter.AcquireSubmit(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	started := s.clock()
	out, _, err := s.run(ctx, "sbatch", args...)
	if err == nil {
		id, perr := parseSbatch(out)
		if !errors.Is(perr, errNoJobID) {
			return id, perr
		}
		err = perr
	} else if !errors.Is(err, errSlurmBusy) {
		return "", err
	}
	name, dir := submitArg(args, "--job-name="), submitArg(args, "--chdir=")
	if name == "" || dir == "" {
		return "", err
	}
	id, lerr := s.findSubmitted(ctx, name, dir, started.Add(-submitSkew))
	if lerr != nil {
		return "", fmt.Errorf("%w. The job may or may not have been submitted (%v): look for a job named %s in squeue, "+
			"cancel it if it is there, and release this job", err, lerr, name)
	}
	return id, nil
}

func (s *Slurm) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// lookupFormat is what findSubmitted reads of a job: id, working
// directory, submit time.
const lookupFormat = "%i|%Z|%V"

// slurmTimeLayout is how squeue prints a time with SLURM_TIME_FORMAT
// unset ("standard"), which commandEnv sees to: local time.
const slurmTimeLayout = "2006-01-02T15:04:05"

// findSubmitted returns the one job of the user's that this submit
// made: named name, pending or running (not a job of an earlier
// submission still completing), working in dir -- the job's own
// directory, which no other job has -- and submitted at since or later,
// so not an earlier submission of the same job. It runs even while the
// Slurm commands are paused, as part of the submit that paused them.
func (s *Slurm) findSubmitted(ctx context.Context, name, dir string, since time.Time) (string, error) {
	out, _, err := s.runNow(ctx, false, "squeue", "--me", "-a", "--states=PENDING,RUNNING,CONFIGURING",
		"--name="+name, "-h", "-o", lookupFormat)
	if err != nil {
		return "", err
	}
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		id, rest, ok := strings.Cut(strings.TrimSpace(line), "|")
		i := strings.LastIndexByte(rest, '|')
		if !ok || i < 0 || !batchIDPattern.MatchString(id) || slices.Contains(ids, id) {
			continue
		}
		workDir, submitted := rest[:i], rest[i+1:]
		t, err := time.ParseInLocation(slurmTimeLayout, strings.TrimSpace(submitted), time.Local)
		if err != nil || t.Before(since) || filepath.Clean(workDir) != filepath.Clean(dir) {
			continue
		}
		ids = append(ids, id)
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return "", errors.New("squeue shows no job of that name in its directory submitted since")
	}
	return "", fmt.Errorf("squeue shows %d jobs of that name in its directory submitted since: %s", len(ids), strings.Join(ids, ", "))
}

// QueueEntry is a job as squeue shows it.
type QueueEntry struct {
	ID     string
	State  string
	Reason string
	Nodes  string
	// HoldCode and HoldSubCode are a held job's HTCondor hold codes, and
	// RSS its peak memory in bytes, where the queue says (HTCondor).
	HoldCode, HoldSubCode int
	RSS                   int64
}

const squeueFormat = "%i|%T|%r|%N"

// Queue runs one squeue for ids and returns the jobs still in the queue.
func (s *Slurm) Queue(ctx context.Context, ids []string) (map[string]QueueEntry, error) {
	if len(ids) == 0 {
		return map[string]QueueEntry{}, nil
	}
	// All states: a job that has ended stays in slurmctld's memory for
	// MinJobAge (300 s by default) and squeue shows how it ended, which
	// is all a site without accounting will say of it. -a: without it
	// squeue leaves out jobs in hidden partitions.
	out, stderr, err := s.run(ctx, "squeue", "--me", "-a", "--states=all", "--jobs="+strings.Join(ids, ","), "-h", "-o", squeueFormat)
	if err != nil {
		// squeue refuses a job id it no longer knows when it is asked
		// for that one alone: the job has left the queue.
		if !errors.Is(err, errSlurmBusy) && !errors.Is(err, errSlurmPaused) && strings.Contains(stderr, "Invalid job id") {
			return map[string]QueueEntry{}, nil
		}
		return nil, err
	}
	return parseSqueue(out), nil
}

func parseSqueue(out string) map[string]QueueEntry {
	m := map[string]QueueEntry{}
	for _, line := range strings.Split(out, "\n") {
		c := strings.Split(strings.TrimSpace(line), "|")
		if len(c) < 4 || !batchIDPattern.MatchString(c[0]) {
			continue
		}
		m[c[0]] = QueueEntry{ID: c[0], State: c[1], Reason: c[2], Nodes: c[3]}
	}
	return m
}

// Accounting is a finished job as sacct records it.
type Accounting struct {
	ID       string
	State    string // the first word: "CANCELLED by 123" is CANCELLED
	ExitCode int
	Signal   int
	Elapsed  float64 // seconds
	UserCPU  float64
	SysCPU   float64
	// MaxRSS is the peak over the job's steps, in bytes; -1 when no
	// step recorded one.
	MaxRSS    int64
	AllocCPUs int
	ReqMemMB  int64
	NodeList  string
	// Reason is why the job ended, where the batch system says
	// (HTCondor's RemoveReason).
	Reason string
	// ExitStatus is the job's own exit status, where the batch system
	// carries the wrapper's record of it (Kubernetes: the job
	// container's termination message).
	ExitStatus *int
}

const sacctFields = "JobID,State,ExitCode,Elapsed,UserCPU,SystemCPU,MaxRSS,AllocCPUS,ReqMem,NodeList"

// Accounting runs sacct for up to SacctMaxJobs ids and returns what it
// recorded.
func (s *Slurm) Accounting(ctx context.Context, ids []string) (map[string]Accounting, error) {
	if len(ids) == 0 {
		return map[string]Accounting{}, nil
	}
	out, stderr, err := s.run(ctx, "sacct", "--noconvert", "-P", "-n", "--jobs="+strings.Join(ids, ","), "-o", sacctFields)
	if err != nil {
		if strings.Contains(stderr, "accounting storage is disabled") {
			return nil, errNoAccounting
		}
		return nil, err
	}
	return parseSacct(out), nil
}

// errNoAccounting is a site that keeps no job accounting (no slurmdbd):
// sacct will never know how a job ended.
var errNoAccounting = errors.New("Slurm keeps no job accounting here (sacct: accounting storage is disabled)")

func parseSacct(out string) map[string]Accounting {
	m := map[string]Accounting{}
	rss := map[string]int64{}
	for _, line := range strings.Split(out, "\n") {
		c := strings.Split(strings.TrimSpace(line), "|")
		if len(c) < 10 {
			continue
		}
		jobID, step, _ := strings.Cut(c[0], ".")
		if !batchIDPattern.MatchString(jobID) {
			continue
		}
		if r, ok := parseSlurmBytes(c[6], 1); ok {
			if cur, seen := rss[jobID]; !seen || r > cur {
				rss[jobID] = r
			}
		}
		if step != "" {
			continue
		}
		a := Accounting{ID: jobID, State: firstWord(c[1]), NodeList: c[9]}
		a.ExitCode, a.Signal = parseExitCode(c[2])
		a.Elapsed = parseSlurmDuration(c[3])
		a.UserCPU = parseSlurmDuration(c[4])
		a.SysCPU = parseSlurmDuration(c[5])
		a.AllocCPUs, _ = strconv.Atoi(c[7])
		a.ReqMemMB = parseReqMem(c[8], a.AllocCPUs)
		m[jobID] = a
	}
	for id, a := range m {
		a.MaxRSS = -1
		if r, ok := rss[id]; ok {
			a.MaxRSS = r
		}
		m[id] = a
	}
	return m
}

// Usage runs sstat for running jobs and returns each one's peak memory
// in bytes.
func (s *Slurm) Usage(ctx context.Context, ids []string) (map[string]int64, error) {
	if len(ids) == 0 {
		return map[string]int64{}, nil
	}
	out, _, err := s.run(ctx, "sstat", "--noconvert", "-P", "-n", "-a", "--jobs="+strings.Join(ids, ","), "-o", "JobID,MaxRSS")
	if err != nil {
		return nil, err
	}
	return parseSstat(out), nil
}

func parseSstat(out string) map[string]int64 {
	m := map[string]int64{}
	for _, line := range strings.Split(out, "\n") {
		c := strings.Split(strings.TrimSpace(line), "|")
		if len(c) < 2 {
			continue
		}
		jobID, _, _ := strings.Cut(c[0], ".")
		if !batchIDPattern.MatchString(jobID) {
			continue
		}
		if r, ok := parseSlurmBytes(c[1], 1); ok && r > m[jobID] {
			m[jobID] = r
		}
	}
	return m
}

// Control commands: one call per ControlInterval, carrying every id
// asked for since the last one.
const (
	ctlCancel  = "cancel"
	ctlHold    = "hold"
	ctlRelease = "release"
)

func controlCommand(op string, ids []string) (string, []string) {
	list := strings.Join(ids, ",")
	switch op {
	case ctlCancel:
		return "scancel", slices.Clone(ids)
	case ctlHold:
		return "scontrol", []string{"hold", list}
	default:
		return "scontrol", []string{"release", list}
	}
}

// Control asks for op (cancel, hold, release) on batch job id, and
// returns when the call that carried it has run.
func (s *Slurm) Control(ctx context.Context, op, id string) error {
	if !batchIDPattern.MatchString(id) {
		return fmt.Errorf("%q is not a Slurm job id", id)
	}
	req := &controlReq{id: id, done: make(chan error, 1)}
	s.mu.Lock()
	if s.pending == nil {
		s.pending = map[string][]*controlReq{}
		s.flusher = map[string]bool{}
	}
	s.pending[op] = append(s.pending[op], req)
	start := !s.flusher[op]
	s.flusher[op] = true
	s.mu.Unlock()
	if start {
		go s.flush(op) //nolint:gosec // G118: the flush serves every caller, so no one caller's context bounds it
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// flush sends the pending requests of op, in calls of up to 100 ids,
// each after the control interval and any pause.
func (s *Slurm) flush(op string) {
	ctx := context.Background()
	for {
		_ = s.Limiter.WaitUnpaused(ctx)
		_ = s.Limiter.AllowOrWait(ctx, OpControl)
		s.mu.Lock()
		batch := s.pending[op]
		if len(batch) > 100 {
			s.pending[op] = slices.Clone(batch[100:])
			batch = batch[:100]
		} else {
			delete(s.pending, op)
		}
		if len(batch) == 0 {
			s.flusher[op] = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		ids := make([]string, 0, len(batch))
		for _, r := range batch {
			if !slices.Contains(ids, r.id) {
				ids = append(ids, r.id)
			}
		}
		name, args := controlCommand(op, ids)
		_, stderr, err := s.run(ctx, name, args...)
		res := s.settle(ctx, op, ids, stderr, err)
		for _, r := range batch {
			r.done <- res[r.id]
		}
	}
}

// settle gives each id its result from the call that carried them all.
// When the call failed, only the ids its stderr names failed; the others
// went through. Those, or every id when stderr names none, are tried
// again alone, so one bad id does not fail the rest. That rests on
// scancel and scontrol hold/release going on to the next id after one
// fails and naming the one that failed, which is how they behave but
// which Slurm's documentation does not promise. The retries take turns
// at the control interval like any control call; once Slurm is busy or
// paused, the ids not yet tried fail with that.
func (s *Slurm) settle(ctx context.Context, op string, ids []string, stderr string, err error) map[string]error {
	res := make(map[string]error, len(ids))
	switch {
	case len(ids) == 1:
		res[ids[0]] = s.settleOne(ctx, op, ids[0], stderr, err)
	case err == nil || (op == ctlCancel && alreadyGone(stderr)):
		for _, id := range ids {
			res[id] = nil
		}
	case errors.Is(err, errSlurmBusy) || errors.Is(err, errSlurmPaused) || ctx.Err() != nil:
		for _, id := range ids {
			res[id] = err
		}
	default:
		named := slices.ContainsFunc(ids, func(id string) bool { return mentionsID(stderr, id) })
		var stop error
		for _, id := range ids {
			if named && !mentionsID(stderr, id) {
				res[id] = nil
				continue
			}
			if stop == nil {
				if werr := s.Limiter.AllowOrWait(ctx, OpControl); werr != nil {
					stop = werr
				}
			}
			if stop != nil {
				res[id] = stop
				continue
			}
			name, args := controlCommand(op, []string{id})
			_, e1, err1 := s.run(ctx, name, args...)
			res[id] = s.settleOne(ctx, op, id, e1, err1)
			if errors.Is(res[id], errSlurmBusy) || errors.Is(res[id], errSlurmPaused) {
				stop = res[id]
			}
		}
	}
	return res
}

// settleOne is the result of op on id from the call that carried it
// alone. A cancel of a job already gone succeeds; a hold of a job that
// has started, which scontrol hold refuses as no longer pending, is
// done with scontrol requeuehold, which requeues the job held.
func (s *Slurm) settleOne(ctx context.Context, op, id, stderr string, err error) error {
	switch {
	case err == nil:
		return nil
	case op == ctlCancel && alreadyGone(stderr):
		return nil
	case op == ctlHold && strings.Contains(strings.ToLower(stderr), "no longer pending"):
		_, _, err = s.run(ctx, "scontrol", "requeuehold", id)
		return err
	}
	return err
}

// mentionsID reports whether s names job id, as a whole number.
func mentionsID(s, id string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], id)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(id)
		if (start == 0 || !isDigit(s[start-1])) && (end == len(s) || !isDigit(s[end])) {
			return true
		}
		i = start + 1
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// alreadyGone reports whether scancel failed only because the jobs had
// already ended, which is what a cancel wanted.
func alreadyGone(stderr string) bool {
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if !strings.Contains(line, "Invalid job id") && !strings.Contains(line, "already completing or completed") &&
			!strings.Contains(line, "Job/step already completing") {
			return false
		}
	}
	return true
}

// parseExitCode reads sacct's "N:S": exit code N, signal S.
func parseExitCode(s string) (code, signal int) {
	a, b, _ := strings.Cut(strings.TrimSpace(s), ":")
	code, _ = strconv.Atoi(a)
	signal, _ = strconv.Atoi(b)
	return code, signal
}

// parseSlurmDuration reads [D-]HH:MM:SS, MM:SS or MM:SS.mmm, as sacct
// prints elapsed and CPU times, into seconds.
func parseSlurmDuration(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "INVALID" || s == "UNLIMITED" {
		return 0
	}
	days := 0.0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0
		}
		days, s = float64(n), rest
	}
	parts := strings.Split(s, ":")
	total := 0.0
	for _, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v < 0 {
			return 0
		}
		total = total*60 + v
	}
	return days*86400 + total
}

// parseSlurmBytes reads a size as sacct --noconvert prints it: a
// number, in units of unit bytes, or with a K, M, G, T or P suffix
// (powers of 1024).
func parseSlurmBytes(s string, unit int64) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	mult := float64(unit)
	if i := strings.IndexAny(s, "KMGTP"); i >= 0 {
		switch s[i] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		case 'P':
			mult = 1 << 50
		}
		s = s[:i]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || math.IsInf(v, 0) {
		return 0, false
	}
	return int64(v * mult), true
}

// parseReqMem reads sacct's ReqMem into MB: "4000M", or the older
// "4000Mn" (per node) and "4000Mc" (per CPU).
func parseReqMem(s string, cpus int) int64 {
	s = strings.TrimSpace(s)
	perCPU := strings.HasSuffix(s, "c")
	s = strings.TrimRight(s, "nc")
	b, ok := parseSlurmBytes(s, 1<<20)
	if !ok {
		return 0
	}
	mb := b >> 20
	if perCPU && cpus > 0 {
		mb *= int64(cpus)
	}
	return mb
}

func firstWord(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return strings.TrimSuffix(f[0], "+")
}

// kib rounds bytes up to KiB, as HTCondor's ResidentSetSize counts.
func kib(b int64) int64 {
	if b <= 0 {
		return 0
	}
	return (b + 1023) / 1024
}

// queueState is what a job still in squeue is, for HTCondor.
func queueState(e QueueEntry) (state, holdReason string) {
	st := firstWord(e.State)
	switch {
	case e.Reason == "JobHeldUser" || e.Reason == "JobHeldAdmin" ||
		strings.Contains(e.Reason, "held"):
		return siteagent.BatchHeld, fmt.Sprintf("Slurm holds the job (%s).", e.Reason)
	case st == "REQUEUE_HOLD" || st == "SPECIAL_EXIT":
		return siteagent.BatchHeld, fmt.Sprintf("Slurm holds the job (%s).", st)
	case st == "RUNNING" || st == "COMPLETING" || st == "SUSPENDED" || st == "STOPPED" ||
		st == "SIGNALING" || st == "STAGE_OUT" || st == "RESIZING":
		return siteagent.BatchRunning, ""
	case st == "PENDING" || st == "CONFIGURING" || st == "REQUEUED" || st == "REQUEUE_FED" ||
		st == "RESV_DEL_HOLD" || st == "POWER_UP_NODE":
		return siteagent.BatchQueued, ""
	}
	// A terminal state shows briefly before the job leaves the queue;
	// sacct has the rest.
	return "", ""
}

// EndFacts are what the agent knows of a batch job that left the
// queue.
type EndFacts struct {
	// Acct is sacct's record, nil when it has none.
	Acct *Accounting
	// ExitStatus is the wrapper's record of the job's exit code; nil
	// when there is none, or it is not a number.
	ExitStatus *int
	// QueueState is the end squeue showed before the job left the
	// queue (COMPLETED, TIMEOUT, ...), for when sacct has no record.
	QueueState string
	// CancelRequested says HTCondor asked for the cancel.
	CancelRequested bool
	WalltimeMinutes int
	MemoryMB        int64
	// EndedBy names, for messages, what ends a job at its limits:
	// "Slurm" when empty.
	EndedBy string
}

func ptr[T any](v T) *T { return &v }

// classifyEnd turns a batch job's end into the state the agent reports
// and the job's status attributes, as HTCondor would report a vanilla
// job its starter stopped (design_notes/SITE_AGENT.md, "Walltime and
// memory"). Outputs are the caller's: a finished job's missing outputs
// make it held.
func classifyEnd(f EndFacts) (string, siteagent.StatusAd) {
	var ad siteagent.StatusAd
	by := f.EndedBy
	if by == "" {
		by = "Slurm"
	}
	state := f.QueueState
	if a := f.Acct; a != nil {
		state = a.State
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
		if a.NodeList != "" && a.NodeList != "None assigned" {
			ad.WorkerNode = a.NodeList
		}
	}
	hold := func(reason string, code, sub int) (string, siteagent.StatusAd) {
		ad.JobStatus = siteagent.StatusHeld
		ad.HoldReason = reason
		ad.HoldReasonCode = code
		ad.HoldReasonSubCode = sub
		return siteagent.BatchStopped, ad
	}
	switch state {
	case "TIMEOUT", "DEADLINE":
		limit := "its time limit"
		if f.WalltimeMinutes > 0 {
			limit = fmt.Sprintf("its batch_runtime of %d minute", f.WalltimeMinutes)
			if f.WalltimeMinutes != 1 {
				limit += "s"
			}
		}
		return hold(fmt.Sprintf("Ran past %s; %s ended it (%s).", limit, by, state),
			siteagent.HoldCodeJobExecuteExceeded, 0)
	case "OUT_OF_MEMORY":
		given := "the memory it was given"
		if f.MemoryMB > 0 {
			given = fmt.Sprintf("the %d MB it was given", f.MemoryMB)
		}
		peak := ""
		if f.Acct != nil && f.Acct.MaxRSS > 0 {
			peak = fmt.Sprintf(" (peak %d MB)", (f.Acct.MaxRSS+(1<<20)-1)>>20)
		}
		return hold(fmt.Sprintf("Used more than %s%s; %s ended it (OUT_OF_MEMORY).", given, peak, by),
			siteagent.HoldCodeJobOutOfResources, siteagent.HoldSubCodeMemory)
	case "PREEMPTED", "NODE_FAIL", "BOOT_FAIL":
		return hold(fmt.Sprintf("%s ended the job before it finished (%s). Releasing the job submits it again.",
			upperFirst(by), state), 0, 0)
	case localLost:
		return hold("The job's process is gone, and the job wrapper recorded no exit status: the host restarted, "+
			"or something other than HTCondor ended it. Releasing the job submits it again.", 0, 0)
	case "CANCELLED", "REVOKED":
		if f.CancelRequested {
			ad.JobStatus = siteagent.StatusRemoved
			return siteagent.BatchCancelled, ad
		}
		ad.JobStatus = siteagent.StatusRemoved
		ad.ExitReason = "Cancelled at the site, not through HTCondor (" + state + ")."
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
		return hold(fmt.Sprintf("The batch job ended (%s, exit code %d) without the job wrapper recording an exit status, "+
			"so the job may not have started. Releasing the job submits it again.", state, f.Acct.ExitCode), 0, 0)
	case state != "":
		return hold(fmt.Sprintf("The batch job ended (%s) without the job wrapper recording an exit status, "+
			"so the job may not have started. Releasing the job submits it again.", state), 0, 0)
	}
	return hold("The batch job left the queue, and "+by+" has no accounting record of it and the job wrapper recorded no exit status. "+
		"Releasing the job submits it again.", 0, 0)
}

// upperFirst capitalizes s's first letter, for a name that starts a
// sentence ("the site agent").
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
