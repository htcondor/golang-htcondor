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

package siteagent

// Remote jobs: what the GAHP asks the server for, what the server asks
// the agent for, and what the agent reports back. The protocol carries
// no HTCondor ClassAds: the GAHP translates the job into a
// JobDescription, and the status it reads back is StatusAd, whose JSON
// names are the job attributes it sets.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// Paths of the job endpoints. Clients join them to the server's base
// URL.
const (
	// PathClusterJobsStatus takes up to MaxBulkStatus job ids at once.
	PathClusterJobsStatus = "/api/v1/clusters/jobs/status"
	// PathTransfersWanted is the GAHP's long-poll for inputs an agent
	// is waiting for.
	PathTransfersWanted = "/api/v1/clusters/transfers/wanted"

	// PathAgentJobs lists the cluster's active jobs (GET); followed by
	// "/<key>/inputs/<n>" or "/<key>/outputs/<n>" it streams a file.
	PathAgentJobs = "/api/v1/agent/jobs"
	// PathAgentJobsStatus takes the agent's status reports.
	PathAgentJobsStatus = "/api/v1/agent/jobs/status"
)

// JobPath is the path of one remote job: PathClusters/<cluster>/jobs/<key>.
func JobPath(cluster, key string) string {
	return PathClusters + "/" + url.PathEscape(cluster) + "/jobs/" + url.PathEscape(key)
}

// JobID is the server's id for a remote job: site/<cluster>/<key>.
func JobID(cluster, key string) string { return "site/" + cluster + "/" + key }

// ParseJobID splits an id made by JobID.
func ParseJobID(id string) (cluster, key string, ok bool) {
	parts := strings.Split(id, "/")
	if len(parts) != 3 || parts[0] != "site" || !ValidClusterName(parts[1]) || !ValidJobKey(parts[2]) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// GridJobID is the GAHP's id for a remote job, which the gridmanager
// keeps in GridJobId: site/<server>/<cluster>/<key>, server being the
// API server's host[:port], lowercase.
func GridJobID(server, cluster, key string) string {
	return "site/" + server + "/" + cluster + "/" + key
}

// ParseGridJobID splits an id made by GridJobID. It also takes an id
// made by JobID, of a job submitted before ids named the server, with
// server empty.
func ParseGridJobID(id string) (server, cluster, key string, ok bool) {
	parts := strings.Split(id, "/")
	switch {
	case len(parts) == 3:
		cluster, key, ok = ParseJobID(id)
		return "", cluster, key, ok
	case len(parts) != 4 || parts[0] != "site" || !ValidServerHost(parts[1]) ||
		!ValidClusterName(parts[2]) || !ValidJobKey(parts[3]):
		return "", "", "", false
	}
	return parts[1], parts[2], parts[3], true
}

// ValidServerHost reports whether host can be the server of a GridJobID:
// a lowercase host[:port], the host with a letter or digit.
func ValidServerHost(host string) bool {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	return serverHostPattern.MatchString(host) && strings.ContainsAny(name, "abcdefghijklmnopqrstuvwxyz0123456789")
}

// Limits on jobs. The server enforces them; clients keep within them.
const (
	// MaxJobDescriptionBytes bounds a JobDescription as JSON.
	MaxJobDescriptionBytes = 256 << 10
	// MaxBulkStatus is the most job ids one status call takes, and the
	// most updates one agent report carries.
	MaxBulkStatus = 1000
	// MaxWaitSeconds is the longest any request here waits.
	MaxWaitSeconds = 60
	// MaxInputs and MaxOutputFiles bound a description's file lists.
	MaxInputs      = 1000
	MaxOutputFiles = 1000
	// MaxExtraArgs bounds BatchDirectives.ExtraArgs.
	MaxExtraArgs = 32
)

// Names the agent keeps in a job's directory. A job's own files may not
// use them, nor anything else starting with InternalPrefix.
const (
	InternalPrefix = ".htcondor_"
	// WrapperName is where the description's wrapper is written; it
	// is the script the batch system runs.
	WrapperName = ".htcondor_job.sh"
	// ExitStatusName is where the wrapper writes the job's exit code.
	ExitStatusName = ".htcondor_exit_status"
)

var (
	jobKeyPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	serverHostPattern = regexp.MustCompile(`^[a-z0-9._\[\]:-]{1,300}$`)
	sha256Pattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	batchWordRegexp   = regexp.MustCompile(`^[A-Za-z0-9_.+-]{1,64}$`)
	// imagePattern is a container image reference: registry, path, tag
	// and digest, with no spaces or shell characters.
	imagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]{0,511}$`)
)

// ValidJobKey reports whether key can name a remote job: 8 to 64
// letters, digits, '-' or '_'. It becomes a directory name on the
// cluster and part of URLs and job ids.
func ValidJobKey(key string) bool { return jobKeyPattern.MatchString(key) }

// JobDescription is a remote job, as the GAHP sends it: everything the
// agent needs to run it, normalized from the job's ClassAd.
type JobDescription struct {
	// Wrapper is the script the batch job runs, from the job's
	// directory. It runs the job and writes the job's exit code to
	// ExitStatusName, then exits 0, so the batch system's verdict says
	// only whether the wrapper finished.
	Wrapper string `json:"wrapper"`
	// Inputs are put in the job's directory before it is submitted.
	Inputs []InputFile `json:"inputs,omitempty"`
	// Outputs are the files to bring back when the job finishes.
	Outputs OutputSpec `json:"outputs"`
	// Batch says what to ask the batch system for.
	Batch BatchDirectives `json:"batch"`
	// Credential, when set, asks for an IDTOKEN for the access point,
	// which the agent keeps in the job's directory while the job is
	// queued or running. It is a request, and public: the server decides
	// at creation whether to grant it, and the agent obtains each token
	// by token exchange (ExchangeJobCredential).
	Credential *CredentialRequest `json:"credential,omitempty"`
}

// InputFile is one input. Its contents come from the GAHP through the
// server, or, when URL is set, from the URL.
type InputFile struct {
	// Name is the file's path relative to the job's directory.
	Name string `json:"name"`
	// Size and SHA256 are the file's; the agent checks both. Neither
	// is known in advance for a URL.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
	// Mode is the file's permission bits (0755 for an executable);
	// zero is 0644.
	Mode uint32 `json:"mode,omitempty"`
	// URL is an http or https URL the agent fetches the file from
	// itself.
	URL string `json:"url,omitempty"`
}

// OutputSpec says which files to bring back.
type OutputSpec struct {
	// Stdout and Stderr are where the wrapper sends the job's output
	// streams. Missing, they are skipped, as HTCondor's starter does.
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	// Files must all exist when the job ends, or the job is held.
	Files []string `json:"files,omitempty"`
	// NewFiles brings back every regular file at the top of the job's
	// directory that is not an input, as HTCondor does when
	// transfer_output_files is not set.
	NewFiles bool `json:"new_files,omitempty"`
}

// BatchDirectives are what the job asks of the batch system. Zero
// values are left to the batch system's defaults.
type BatchDirectives struct {
	// Queue is a Slurm partition; on HTCondor, the CPU architecture
	// to run on (x86_64), or "default".
	Queue string `json:"queue,omitempty"`
	// Project is a Slurm account; HTCondor has none.
	Project string `json:"project,omitempty"`
	Nodes   int    `json:"nodes,omitempty"`
	// CPUsPerNode is the cores the job uses on each node, as one task;
	// NTasks asks for that many tasks instead. Give one or neither.
	CPUsPerNode int   `json:"cpus_per_node,omitempty"`
	NTasks      int   `json:"ntasks,omitempty"`
	MemoryMB    int64 `json:"memory_mb,omitempty"`
	// GPUs are the job's in all. GPUType, when set, is the GPU model
	// to ask for, as the cluster names it (a100); it needs GPUs.
	GPUs            int    `json:"gpus,omitempty"`
	GPUType         string `json:"gpu_type,omitempty"`
	WalltimeMinutes int    `json:"walltime_minutes,omitempty"`
	// WholeNode asks for the job's nodes to itself, shared with no
	// other job.
	WholeNode bool `json:"whole_node,omitempty"`
	// ExtraArgs are appended to the submit command as given, each one
	// a separate argument (batch_extra_submit_args).
	ExtraArgs []string `json:"extra_args,omitempty"`
	JobName   string   `json:"job_name,omitempty"`
	// SubmitLines are added to the submit description of a job on a
	// cluster that runs HTCondor, each "name = value"
	// (batch_extra_submit_args there; see ParseSubmitLine). Give these
	// or ExtraArgs, not both.
	SubmitLines []string `json:"submit_lines,omitempty"`
	// DiskMB is the scratch space the job asks for, in MB; a
	// Kubernetes pod gets it as ephemeral storage. Other batch systems
	// ignore it.
	DiskMB int64 `json:"disk_mb,omitempty"`
	// Image is the container image a Kubernetes pod runs the job in
	// (k8s_image); the agent's default image when empty. Other batch
	// systems ignore it.
	Image string `json:"image,omitempty"`
}

// ValidJobPath checks a file name in a job's directory: relative, no
// "." or ".." element, no empty element, not one of the agent's own
// names, printable.
func ValidJobPath(name string) error {
	switch {
	case name == "":
		return errors.New("a file name is empty")
	case len(name) > 1024:
		return fmt.Errorf("file name %.40q... is longer than 1024 bytes", name)
	case strings.HasPrefix(name, "/") || strings.Contains(name, `\`):
		return fmt.Errorf("file name %q is not a relative path", name)
	case strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return fmt.Errorf("file name %q contains a control character", name)
	}
	for _, el := range strings.Split(name, "/") {
		switch el {
		case "", ".":
			return fmt.Errorf("file name %q is not a clean path", name)
		case "..":
			return fmt.Errorf("file name %q leaves the job's directory", name)
		}
	}
	if path.Clean(name) != name {
		return fmt.Errorf("file name %q is not a clean path", name)
	}
	if strings.HasPrefix(name, InternalPrefix) {
		return fmt.Errorf("file name %q is reserved for the agent (it starts with %s)", name, InternalPrefix)
	}
	return nil
}

// Validate checks a description: shapes and bounds only. The server
// also checks input sizes against its own limit.
func (d *JobDescription) Validate() error {
	if strings.TrimSpace(d.Wrapper) == "" {
		return errors.New("the job has no wrapper script")
	}
	if strings.ContainsRune(d.Wrapper, 0) {
		return errors.New("the wrapper script contains a NUL byte")
	}
	if len(d.Inputs) > MaxInputs {
		return fmt.Errorf("the job has %d inputs; at most %d", len(d.Inputs), MaxInputs)
	}
	seen := map[string]bool{}
	for i, in := range d.Inputs {
		if err := ValidJobPath(in.Name); err != nil {
			return fmt.Errorf("input %d: %w", i, err)
		}
		if seen[in.Name] {
			return fmt.Errorf("input %q is listed twice", in.Name)
		}
		seen[in.Name] = true
		if in.Mode&^0o777 != 0 {
			return fmt.Errorf("input %q: mode %o is more than permission bits", in.Name, in.Mode)
		}
		if in.URL != "" {
			u, err := url.Parse(in.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("input %q: %q is not an http or https URL", in.Name, in.URL)
			}
			continue
		}
		if in.Size < 0 {
			return fmt.Errorf("input %q has a negative size", in.Name)
		}
		if !sha256Pattern.MatchString(in.SHA256) {
			return fmt.Errorf("input %q: sha256 must be 64 lowercase hex digits", in.Name)
		}
	}
	o := d.Outputs
	if len(o.Files) > MaxOutputFiles {
		return fmt.Errorf("the job lists %d output files; at most %d", len(o.Files), MaxOutputFiles)
	}
	names := o.Files
	for _, s := range []string{o.Stdout, o.Stderr} {
		if s != "" {
			names = append(names[:len(names):len(names)], s)
		}
	}
	for _, name := range names {
		if err := ValidJobPath(name); err != nil {
			return fmt.Errorf("output: %w", err)
		}
	}
	if d.Credential != nil {
		if err := d.Credential.Check(names); err != nil {
			return err
		}
	}
	return d.Batch.Validate()
}

// Validate checks batch directives.
func (b *BatchDirectives) Validate() error {
	for _, f := range []struct{ name, v string }{{"queue", b.Queue}, {"project", b.Project}, {"job_name", b.JobName},
		{"gpu_type", b.GPUType}} {
		if f.v != "" && !batchWordRegexp.MatchString(f.v) {
			return fmt.Errorf("%s %q: use 1 to 64 letters, digits, '.', '_', '+' or '-'", f.name, f.v)
		}
	}
	for _, f := range []struct {
		name   string
		v, max int64
	}{
		{"nodes", int64(b.Nodes), 100000},
		{"cpus_per_node", int64(b.CPUsPerNode), 1 << 20},
		{"ntasks", int64(b.NTasks), 1 << 24},
		{"memory_mb", b.MemoryMB, 1 << 40},
		{"gpus", int64(b.GPUs), 1 << 16},
		{"walltime_minutes", int64(b.WalltimeMinutes), 1 << 24},
		{"disk_mb", b.DiskMB, 1 << 40},
	} {
		if f.v < 0 || f.v > f.max {
			return fmt.Errorf("%s %d is out of range (0 to %d)", f.name, f.v, f.max)
		}
	}
	if b.Image != "" && !imagePattern.MatchString(b.Image) {
		return fmt.Errorf("image %q is not a container image reference", b.Image)
	}
	if b.CPUsPerNode > 0 && b.NTasks > 0 {
		return errors.New("give cpus_per_node or ntasks, not both")
	}
	if b.GPUType != "" && b.GPUs == 0 {
		return fmt.Errorf("gpu_type %q without gpus", b.GPUType)
	}
	if len(b.ExtraArgs) > MaxExtraArgs {
		return fmt.Errorf("%d extra arguments; at most %d", len(b.ExtraArgs), MaxExtraArgs)
	}
	for _, a := range b.ExtraArgs {
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" || len(a) > 256 ||
			strings.ContainsFunc(a, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("extra argument %q: each must be an option (starting with -), printable, at most 256 bytes", a)
		}
		if err := RefusedExtraArg(a); err != nil {
			return err
		}
	}
	if len(b.ExtraArgs) > 0 && len(b.SubmitLines) > 0 {
		return errors.New("give extra arguments or extra submit lines, not both")
	}
	return CheckSubmitLines(b.SubmitLines)
}

// refusedOption is an sbatch option the agent does not pass on, and
// why.
type refusedOption struct {
	long  string
	short byte
	why   string
}

// refusedOptions break the agent's tracking of the batch job, or set
// what the agent sets itself.
var refusedOptions = []refusedOption{
	{"clusters", 'M', "it sends the job to another Slurm cluster, where the agent cannot follow it"},
	{"array", 'a', "it makes many batch jobs of one, and the agent tracks one"},
	{"wait", 'W', "it makes sbatch wait for the job to end"},
	{"chdir", 'D', "the agent runs the job in its own directory"},
	{"workdir", 0, "the agent runs the job in its own directory"},
	{"output", 'o', "the agent sets where the batch job's output goes"},
	{"error", 'e', "the agent sets where the batch job's output goes"},
	{"job-name", 'J', "the agent names the batch job, to find it again"},
	{"wrap", 0, "it replaces the job's script"},
	{"test-only", 0, "it submits nothing"},
	{"quiet", 'Q', "sbatch then prints no job id"},
	{"help", 'h', "it submits nothing"},
	{"usage", 'u', "it submits nothing"},
	{"version", 'V', "it submits nothing"},
}

// sbatchShortWithValue are sbatch's short options that take a value,
// so that what follows one in the same argument is its value, not more
// options. k takes an optional value, attached.
const sbatchShortWithValue = "aAbBcCdDeFGiJkLmMnNopqStwx"

// RefusedExtraArg says why an extra argument (batch_extra_submit_args)
// is not passed to sbatch, or returns nil. It reads the argument as
// sbatch's getopt does: a long option by any prefix of its name, with
// "=value" or without; short options bundled ("-HM foo") or with their
// value attached ("-Mfoo").
func RefusedExtraArg(a string) error {
	if long, ok := strings.CutPrefix(a, "--"); ok {
		name, _, _ := strings.Cut(long, "=")
		if name == "" {
			return nil
		}
		for _, o := range refusedOptions {
			// getopt takes any unambiguous prefix: --clust is --clusters.
			// A prefix that is ambiguous sbatch refuses itself.
			if strings.HasPrefix(o.long, name) {
				return refusal(a, o)
			}
		}
		return nil
	}
	for i := 1; i < len(a); i++ {
		c := a[i]
		for _, o := range refusedOptions {
			if o.short != 0 && o.short == c {
				return refusal(a, o)
			}
		}
		if strings.IndexByte(sbatchShortWithValue, c) >= 0 {
			return nil // the rest is c's value
		}
	}
	return nil
}

func refusal(a string, o refusedOption) error {
	opt := "--" + o.long
	if o.short != 0 {
		opt = "-" + string(o.short) + "/" + opt
	}
	return fmt.Errorf("extra argument %q: sbatch option %s is not allowed: %s", a, opt, o.why)
}

// Digest is the SHA-256 of the description's canonical JSON. Two
// requests to create a job with one key are the same request when
// their digests match.
func (d *JobDescription) Digest() string {
	raw, _ := json.Marshal(d)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ParseJobDescription reads a description: at most
// MaxJobDescriptionBytes, no unknown fields, valid.
func ParseJobDescription(raw []byte) (*JobDescription, error) {
	if len(raw) > MaxJobDescriptionBytes {
		return nil, fmt.Errorf("the job description is %d bytes; at most %d", len(raw), MaxJobDescriptionBytes)
	}
	var d JobDescription
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("reading the job description: %w", err)
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

// Remote job states, as the server keeps them (design_notes/SITE_AGENT.md,
// "Remote job states").
const (
	JobCreated    = "created"    // waiting for the agent to take the submit
	JobSubmitting = "submitting" // the agent is fetching inputs and submitting
	JobQueued     = "queued"
	JobRunning    = "running"
	// JobHeld is held: by the batch system, or because the batch job
	// ended without finishing (walltime, memory, node failure). Status
	// 5 with the reason.
	JobHeld = "held"
	// JobRefused is a submit the agent or the batch system refused.
	JobRefused = "refused"
	// JobFinished has ended and lists its outputs; it is completed once
	// every output has been fetched.
	JobFinished        = "finished"
	JobCompleted       = "completed"
	JobCancelRequested = "cancel_requested"
	JobCancelled       = "cancelled"
	// JobRemoved was cancelled at the site, not through HTCondor.
	JobRemoved  = "removed"
	JobCleaning = "cleaning"
	JobCleaned  = "cleaned"
)

// JobStatus values, as HTCondor's.
const (
	StatusIdle      = 1
	StatusRunning   = 2
	StatusRemoved   = 3
	StatusCompleted = 4
	StatusHeld      = 5
)

// HTCondor hold codes the agent and server report.
const (
	HoldCodeTransferOutputError = 12
	HoldCodeTransferInputError  = 13
	HoldCodeJobOutOfResources   = 34
	HoldCodeJobExecuteExceeded  = 47
	// HoldCodeAgentAway holds a job whose cluster's agent has been
	// silent too long. HTCondor has no code for a grid resource that
	// cannot be reached; 40 (EC2ConnectionProblem) is the gridmanager's
	// code for a remote service it cannot contact, the nearest in
	// meaning, so a periodic_release written for unreachable grid
	// resources fits these holds too.
	HoldCodeAgentAway = 40
	// HoldSubCodeMemory goes with HoldCodeJobOutOfResources.
	HoldSubCodeMemory = 102
)

// StatusAd is a remote job's status in the attributes the GAHP reports
// to the gridmanager; the JSON names are the attribute names. Absent
// values are unknown, not zero.
type StatusAd struct {
	JobStatus         int      `json:"JobStatus"`
	BatchJobID        string   `json:"BatchJobId,omitempty"`
	ExitCode          *int     `json:"ExitCode,omitempty"`
	ExitBySignal      *bool    `json:"ExitBySignal,omitempty"`
	ExitSignal        *int     `json:"ExitSignal,omitempty"`
	ExitReason        string   `json:"ExitReason,omitempty"`
	HoldReason        string   `json:"HoldReason,omitempty"`
	HoldReasonCode    int      `json:"HoldReasonCode,omitempty"`
	HoldReasonSubCode int      `json:"HoldReasonSubCode,omitempty"`
	WallClock         *float64 `json:"RemoteWallClockTime,omitempty"`
	UserCPU           *float64 `json:"RemoteUserCpu,omitempty"`
	SysCPU            *float64 `json:"RemoteSysCpu,omitempty"`
	CpusProvisioned   int      `json:"CpusProvisioned,omitempty"`
	// MemoryProvisioned is in MB.
	MemoryProvisioned int64 `json:"MemoryProvisioned,omitempty"`
	// ResidentSetSize and ImageSize are the peak, in KiB.
	ResidentSetSize int64  `json:"ResidentSetSize,omitempty"`
	ImageSize       int64  `json:"ImageSize,omitempty"`
	WorkerNode      string `json:"WorkerNode,omitempty"`
}

// OutputFile is one file to bring back from a finished job. N is its
// place in the job's output list, and names it in the output URL.
type OutputFile struct {
	N      int    `json:"n"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Fetched is set once the file has been read through in full.
	Fetched bool `json:"fetched,omitempty"`
}

// JobView is a remote job as its owner sees it.
type JobView struct {
	ID         string     `json:"id"`
	Cluster    string     `json:"cluster"`
	Key        string     `json:"key"`
	State      string     `json:"state"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ReportedAt *time.Time `json:"reported_at,omitempty"`
	// Error says why the last operation on the job failed.
	Error string   `json:"error,omitempty"`
	Ad    StatusAd `json:"ad"`
	// Outputs are listed once the job has finished.
	Outputs []OutputFile `json:"outputs,omitempty"`
}

// JobsStatusRequest asks for up to MaxBulkStatus jobs by JobID.
type JobsStatusRequest struct {
	IDs []string `json:"ids"`
}

// JobsStatusResponse answers it. Missing are ids the caller has no job
// by.
type JobsStatusResponse struct {
	Jobs    []JobView `json:"jobs"`
	Missing []string  `json:"missing,omitempty"`
}

// WantedRequest is the GAHP's long-poll for inputs to send.
type WantedRequest struct {
	WaitSeconds int `json:"wait_seconds"`
}

// WantedInput is an input an agent is waiting for. The GAHP sends it
// with PUT JobPath(Cluster, Key)/inputs/<N>?transfer=<Transfer>, only
// when it matches the job's own manifest.
type WantedInput struct {
	Transfer string    `json:"transfer"`
	Cluster  string    `json:"cluster"`
	Key      string    `json:"key"`
	N        int       `json:"n"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	SHA256   string    `json:"sha256"`
	Expires  time.Time `json:"expires"`
}

// WantedResponse answers a WantedRequest; empty when the wait ran out.
type WantedResponse struct {
	Transfers []WantedInput `json:"transfers"`
}

// Job task kinds.
const (
	TaskJobSubmit     = "job.submit"
	TaskJobCancel     = "job.cancel"
	TaskJobHold       = "job.hold"
	TaskJobRelease    = "job.release"
	TaskJobSendOutput = "job.send_output"
	TaskJobCleanup    = "job.cleanup"
)

// JobTaskKinds are the job task kinds, in the order the agent claims
// them.
var JobTaskKinds = []string{TaskJobSubmit, TaskJobCancel, TaskJobHold, TaskJobRelease, TaskJobSendOutput, TaskJobCleanup}

// JobSubmitTask is the payload of TaskJobSubmit.
type JobSubmitTask struct {
	Key string `json:"key"`
	// Generation counts the job's submissions from 1. Releasing a job
	// whose batch job ended submits it again with the next one; the
	// agent submits again only for a generation newer than the one it
	// recorded.
	Generation  int            `json:"generation"`
	Description JobDescription `json:"description"`
}

// JobSubmitResult is the Data of a submit's TaskResult.
type JobSubmitResult struct {
	BatchJobID string `json:"batch_job_id,omitempty"`
	Generation int    `json:"generation,omitempty"`
	// HoldReasonCode goes with a failed submit's error when it has an
	// HTCondor hold code: an input that changed is
	// HoldCodeTransferInputError.
	HoldReasonCode int `json:"hold_reason_code,omitempty"`
}

// JobTask is the payload of TaskJobCancel, TaskJobHold, TaskJobRelease
// and TaskJobCleanup.
type JobTask struct {
	Key        string `json:"key"`
	BatchJobID string `json:"batch_job_id,omitempty"`
}

// JobSendOutputTask is the payload of TaskJobSendOutput: send Output
// with PUT PathAgentJobs/<key>/outputs/<n>?transfer=<Transfer>.
type JobSendOutputTask struct {
	Key      string     `json:"key"`
	Transfer string     `json:"transfer"`
	Output   OutputFile `json:"output"`
}

// AgentJob is an active job of the agent's cluster, for an agent that
// starts to resume tracking it.
type AgentJob struct {
	Key        string `json:"key"`
	State      string `json:"state"`
	BatchJobID string `json:"batch_job_id,omitempty"`
	Generation int    `json:"generation"`
	// Inputs are the input names, so new output files can be told
	// from them.
	Inputs          []string   `json:"inputs,omitempty"`
	Outputs         OutputSpec `json:"outputs"`
	WalltimeMinutes int        `json:"walltime_minutes,omitempty"`
	MemoryMB        int64      `json:"memory_mb,omitempty"`
	// CancelRequested says a cancel is queued, so the batch job's end
	// is the cancel's and not the site's.
	CancelRequested bool `json:"cancel_requested,omitempty"`
	// Credential is the file the description's credential is kept in;
	// empty when it asks for none.
	Credential string `json:"credential,omitempty"`
}

// AgentJobList answers GET PathAgentJobs. Next, when set, is passed as
// ?after= for the next page.
type AgentJobList struct {
	Jobs []AgentJob `json:"jobs"`
	Next string     `json:"next,omitempty"`
}

// What an agent says of a batch job, in AgentJobUpdate.State.
const (
	BatchQueued  = "queued"
	BatchRunning = "running"
	// BatchHeld is held in the batch system; it is still queued.
	BatchHeld = "held"
	// BatchStopped ended without finishing: walltime, memory, node
	// failure, no exit status, missing outputs. The job is held, and
	// releasing it submits it again.
	BatchStopped = "stopped"
	// BatchFinished ended with an exit status; Outputs lists what to
	// bring back.
	BatchFinished = "finished"
	// BatchRemoved was cancelled at the site.
	BatchRemoved = "removed"
	// BatchCancelled was cancelled through HTCondor.
	BatchCancelled = "cancelled"
)

// AgentJobUpdate is what changed for one job.
type AgentJobUpdate struct {
	Key        string       `json:"key"`
	Generation int          `json:"generation"`
	State      string       `json:"state"`
	Ad         StatusAd     `json:"ad"`
	Outputs    []OutputFile `json:"outputs,omitempty"`
	// OutputsFromPod, with State BatchFinished, says the job's pod
	// lists its outputs itself (PodOutputs): the server takes the list
	// from there, and holds the update back (Waiting) until it has it.
	OutputsFromPod bool `json:"outputs_from_pod,omitempty"`
	// OutputsLost, with State BatchStopped, says a finished job's pod,
	// which held its outputs, is gone before they were all fetched: the
	// server holds the finished job with the update's reason.
	OutputsLost bool `json:"outputs_lost,omitempty"`
}

// JobStatusReport is the agent's report of its jobs' changes, up to
// MaxBulkStatus at once.
type JobStatusReport struct {
	SessionID string           `json:"session_id"`
	Jobs      []AgentJobUpdate `json:"jobs"`
}

// JobStatusReportResponse answers it. Forget names jobs the server no
// longer counts as active (cancelled, cleaned, unknown): the agent
// stops tracking them.
type JobStatusReportResponse struct {
	Accepted int      `json:"accepted"`
	Forget   []string `json:"forget,omitempty"`
	// Waiting names jobs whose end (OutputsFromPod) waits for their
	// pod's list of outputs: the agent sends the update again.
	Waiting []string `json:"waiting,omitempty"`
}

// Transfer headers. The server sends the size and digest of every file
// it relays, and checks the digest before the last bytes go out, so a
// receiver that reads the whole body has the file the manifest names.
const (
	HeaderContentSHA256 = "X-Content-Sha256"
)
