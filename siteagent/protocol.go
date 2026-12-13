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

// Package siteagent is the protocol between the HTCondor API server and
// the site agent: a program a user runs on the login node of a cluster
// that the access point cannot reach, which connects back to the server
// over HTTPS and does work there on the user's behalf.
//
// The server, the agent and the GAHP all use these types, so a request
// and its response are defined once. See design_notes/SITE_AGENT.md.
package siteagent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// OAuth2 client and scope the agent signs in with.
const (
	// ClientID is the built-in public client the agent runs the device
	// grant as. The server creates it; it has no secret.
	ClientID = "htcondor-site-agent"

	// Scope is the agent's scope. A token with it works on the agent
	// endpoints and nowhere else.
	Scope = "site-agent"

	// OfflineScope is asked for alongside Scope: without it, the
	// authorization server will not refresh the grant.
	OfflineScope = "offline_access"

	// ReportFormField carries the agent's EnrollmentReport, as JSON, in
	// the device authorization request. The approval screen shows it.
	ReportFormField = "site_agent_report"
)

// Scopes are what the agent asks for, and all it may be granted.
var Scopes = []string{Scope, OfflineScope}

// Paths the agent and the user call. The server routes these; clients
// join them to the server's base URL.
const (
	PathInstallScript = "/agent/install.sh"
	PathManifest      = "/agent/manifest"
	PathDownload      = "/agent/download"

	PathAgentSession = "/api/v1/agent/session"
	PathAgentProbe   = "/api/v1/agent/probe"
	PathAgentClaim   = "/api/v1/agent/tasks/claim"
	// PathAgentResult is followed by "/<task id>/result".
	PathAgentTasks = "/api/v1/agent/tasks"

	PathClusters = "/api/v1/clusters"
	// PathEnrollments is followed by "/<user code>".
	PathEnrollments = "/api/v1/clusters/enrollments"
)

// Limits on what the agent sends. The server enforces them; the agent
// keeps within them.
const (
	MaxReportBytes      = 4 << 10  // EnrollmentReport, in the device request
	MaxProbeReportBytes = 4 << 20  // ProbeReport
	MaxProbeRawBytes    = 64 << 10 // ProbeResult.Raw, per probe
	MaxTaskResultBytes  = 1 << 20  // TaskResult
)

// Platform is what an agent says about where it runs.
type Platform struct {
	// Host is the login node's fully qualified name.
	Host string `json:"host"`
	// User is the account the agent runs as there.
	User string `json:"user"`
	// OS and Arch are Go's names (linux, amd64).
	OS   string `json:"os"`
	Arch string `json:"arch"`
	// Distro is os-release's ID and VERSION_ID ("rocky 9.4").
	Distro string `json:"distro,omitempty"`
	// Kernel is `uname -r`.
	Kernel string `json:"kernel,omitempty"`
	// BatchSystem is the batch system the agent found: one of
	// BatchSystems, or empty.
	BatchSystem string `json:"batch_system,omitempty"`
	// AgentVersion is the agent's own version.
	AgentVersion string `json:"agent_version"`
}

// BatchSystems the agent can name in Platform.BatchSystem.
var BatchSystems = []string{"slurm", "pbs", "lsf", "sge", "htcondor", "local", "kubernetes"}

// EnrollmentReport is sent with the device authorization request, and
// shown to the person approving it.
type EnrollmentReport struct {
	Platform Platform `json:"platform"`
	// SuggestedCluster is the name the agent proposes, from the login
	// node's domain ("anvil" for login03.anvil.rcac.purdue.edu). The
	// person approving may choose another.
	SuggestedCluster string `json:"suggested_cluster,omitempty"`
}

var (
	hostPattern    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252}[A-Za-z0-9])?$`)
	userPattern    = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,63}$`)
	clusterPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	tokenPattern   = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	textPattern    = regexp.MustCompile(`^[ -~]{0,128}$`) // printable ASCII
)

// ValidClusterName reports whether name can name a cluster: lowercase
// letters, digits and dashes, 1 to 32 characters, not starting or
// ending with a dash, and not one of reservedClusterNames. It appears in
// job attributes, job ids and the paths under PathClusters.
func ValidClusterName(name string) bool {
	return clusterPattern.MatchString(name) && !contains(reservedClusterNames, name)
}

// reservedClusterNames are path segments under PathClusters that are not
// clusters: /api/v1/clusters/jobs/status, /transfers/wanted and
// /enrollments/<code>.
var reservedClusterNames = []string{"enrollments", "jobs", "transfers"}

// Validate checks a platform report from an agent. Every field is
// shown to a person and stored, and the agent is not trusted, so each
// has a shape.
func (p Platform) Validate() error {
	switch {
	case !hostPattern.MatchString(p.Host):
		return fmt.Errorf("host %q is not a host name", p.Host)
	case !userPattern.MatchString(p.User):
		return fmt.Errorf("user %q is not a user name", p.User)
	case !tokenPattern.MatchString(p.OS), !tokenPattern.MatchString(p.Arch):
		return fmt.Errorf("platform %q/%q is not valid", p.OS, p.Arch)
	case !tokenPattern.MatchString(p.AgentVersion):
		return fmt.Errorf("agent version %q is not valid", p.AgentVersion)
	case !textPattern.MatchString(p.Distro), !textPattern.MatchString(p.Kernel):
		return fmt.Errorf("distribution or kernel is not printable text")
	}
	if p.BatchSystem != "" && !contains(BatchSystems, p.BatchSystem) {
		return fmt.Errorf("batch system %q is not one of %s", p.BatchSystem, strings.Join(BatchSystems, ", "))
	}
	return nil
}

// Validate checks an enrollment report.
func (r EnrollmentReport) Validate() error {
	if err := r.Platform.Validate(); err != nil {
		return err
	}
	if r.SuggestedCluster != "" && !ValidClusterName(r.SuggestedCluster) {
		return fmt.Errorf("suggested cluster %q is not a valid cluster name", r.SuggestedCluster)
	}
	return nil
}

// ParseEnrollmentReport reads a report from the device authorization
// request: at most MaxReportBytes, no unknown fields, every field
// valid.
func ParseEnrollmentReport(raw string) (EnrollmentReport, error) {
	var r EnrollmentReport
	if len(raw) > MaxReportBytes {
		return r, fmt.Errorf("the report is %d bytes; at most %d", len(raw), MaxReportBytes)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, fmt.Errorf("reading the report: %w", err)
	}
	return r, r.Validate()
}

// ProbeReport is everything the agent's probes found.
type ProbeReport struct {
	GeneratedAt time.Time              `json:"generated_at"`
	Platform    Platform               `json:"platform"`
	Probes      map[string]ProbeResult `json:"probes"`
}

// ProbeResult is one probe's finding.
type ProbeResult struct {
	OK         bool            `json:"ok"`
	Error      string          `json:"error,omitempty"`
	DurationMS int64           `json:"duration_ms"`
	Data       json.RawMessage `json:"data,omitempty"`
	// Raw is the command output the data came from, at most
	// MaxProbeRawBytes, for a person reading the report.
	Raw string `json:"raw,omitempty"`
}

// SessionRequest opens or renews an agent's session.
type SessionRequest struct {
	// SessionID is chosen by the agent process, once, at random. The
	// server's lease is held by one session at a time.
	SessionID string   `json:"session_id"`
	Platform  Platform `json:"platform"`
	// UpdateError says why an agent older than the server's minimum
	// version could not update itself (no build for its platform, a
	// directory it cannot write, a failed download), so its user sees
	// it on the cluster. At most MaxUpdateErrorBytes; empty once it
	// has updated or no longer needs to.
	UpdateError string `json:"update_error,omitempty"`
}

// MaxUpdateErrorBytes bounds SessionRequest.UpdateError.
const MaxUpdateErrorBytes = 1024

// SessionResponse is the server's answer: whose agent this is, how long
// the lease lasts, and the settings to run with.
type SessionResponse struct {
	Owner   string `json:"owner"`
	Cluster string `json:"cluster"`
	// LeaseSeconds is how long the lease lasts without a renewal;
	// RenewSeconds is how often to renew it.
	LeaseSeconds int      `json:"lease_seconds"`
	RenewSeconds int      `json:"renew_seconds"`
	Settings     Settings `json:"settings"`
}

// Settings the server sends with each session. The agent may run with
// lower limits than these, never higher.
type Settings struct {
	// MinAgentVersion is the oldest agent the server accepts. An older
	// agent updates itself.
	MinAgentVersion string `json:"min_agent_version,omitempty"`
	// ClaimWaitSeconds is how long a task claim may wait for work.
	ClaimWaitSeconds int `json:"claim_wait_seconds"`
	// ProbeRequested asks for a fresh probe report.
	ProbeRequested bool `json:"probe_requested,omitempty"`
	// CacheLimitBytes, when positive, lowers the agent's input cache
	// limit to this many bytes on disk. It never raises it.
	CacheLimitBytes int64 `json:"cache_limit_bytes,omitempty"`
	// MaxInputBytes is the largest input file the server relays, and
	// so the largest the agent fetches from a URL. Zero leaves the
	// agent's own default (DefaultMaxInputBytes).
	MaxInputBytes int64 `json:"max_input_bytes,omitempty"`
}

// DefaultMaxInputBytes is the largest URL input an agent fetches when
// the server does not say (the server's own default limit).
const DefaultMaxInputBytes = 1 << 30

// SessionConflict is the body of a 409 answer to a session request:
// another agent holds the cluster's lease.
type SessionConflict struct {
	Message string    `json:"message"`
	Host    string    `json:"host"`
	Since   time.Time `json:"since"`
	Expires time.Time `json:"expires"`
}

// Task kinds.
const (
	TaskProbe = "probe"
)

// Task is one operation the server asks of an agent.
type Task struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload,omitempty"`
	// Attempt counts from 1; a task whose lease ran out is offered
	// again with the next attempt.
	Attempt int `json:"attempt"`
	// LeaseExpires is when the server offers the task again if no
	// result has come.
	LeaseExpires time.Time `json:"lease_expires"`
}

// ProbeTask is the payload of a TaskProbe: which probes to run, or all
// when empty.
type ProbeTask struct {
	Names []string `json:"names,omitempty"`
}

// ClaimRequest asks for tasks, waiting up to WaitSeconds for one.
type ClaimRequest struct {
	SessionID   string   `json:"session_id"`
	Kinds       []string `json:"kinds"`
	Max         int      `json:"max"`
	WaitSeconds int      `json:"wait_seconds"`
}

// ClaimResponse carries the tasks claimed; none when the wait ran out.
type ClaimResponse struct {
	Tasks []Task `json:"tasks"`
}

// TaskResult is an agent's answer to one task.
type TaskResult struct {
	SessionID string          `json:"session_id"`
	OK        bool            `json:"ok"`
	Error     string          `json:"error,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// AgentStatus is the user's view of a cluster's agent.
type AgentStatus struct {
	Online   bool      `json:"online"`
	LastSeen time.Time `json:"last_seen"`
	// Host, User and Version are from the agent's last session.
	Host    string `json:"host,omitempty"`
	User    string `json:"user,omitempty"`
	Version string `json:"version,omitempty"`
	// UpdateError is why the agent, older than the server's minimum
	// version, could not update itself. It does no work until it does.
	UpdateError string `json:"update_error,omitempty"`
}

// Cluster is the user's view of one of their clusters.
type Cluster struct {
	Name string `json:"name"`
	// Kind is "agent" (the only kind so far).
	Kind        string       `json:"kind"`
	Owner       string       `json:"owner"`
	CreatedAt   time.Time    `json:"created_at"`
	BatchSystem string       `json:"batch_system,omitempty"`
	Agent       *AgentStatus `json:"agent,omitempty"`
	// ProbedAt is when the probe report was received; Probe is the
	// report itself, only when a single cluster is asked for.
	ProbedAt *time.Time   `json:"probed_at,omitempty"`
	Probe    *ProbeReport `json:"probe,omitempty"`
}

// ClusterList answers GET PathClusters.
type ClusterList struct {
	Clusters []Cluster `json:"clusters"`
}

// Enrollment is a pending agent sign-in, as the person approving it sees
// it.
type Enrollment struct {
	UserCode  string           `json:"user_code"`
	Report    EnrollmentReport `json:"report"`
	ExpiresAt time.Time        `json:"expires_at"`
	// Existing is set when the suggested cluster name is already one
	// of the approver's clusters: approving replaces that cluster's
	// agent.
	Existing bool `json:"existing,omitempty"`
}

// EnrollmentDecision approves or denies an enrollment.
type EnrollmentDecision struct {
	// Action is "approve" or "deny".
	Action string `json:"action"`
	// Cluster names the cluster the agent serves. Empty takes the
	// agent's suggestion.
	Cluster string `json:"cluster,omitempty"`
}

// EnrollmentResult answers an EnrollmentDecision.
type EnrollmentResult struct {
	Approved bool   `json:"approved"`
	Cluster  string `json:"cluster,omitempty"`
	// Replaced is set when an earlier agent of the same cluster was
	// signed out by this approval.
	Replaced bool `json:"replaced,omitempty"`
}

// Build is one platform's agent build in the manifest.
type Build struct {
	Platform string `json:"platform"` // "linux-amd64"
	Version  string `json:"version"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	// Command is how to run it: "htcondor-site-agent", or
	// "htcondor-api site-agent" when the build is the server itself.
	Command []string `json:"command"`
}

// Manifest answers GET PathManifest.
type Manifest struct {
	Builds []Build `json:"builds"`
}

// Error is the body of every error answer, as the server writes it.
type Error struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Code    int    `json:"code"`
}

// The 409 an agent endpoint answers when the caller's session does not
// hold the cluster's lease: Error is ErrorSessionNotHeld. An agent whose
// lease lapsed reopens its session and goes again; any other 409 is
// final.
const (
	ErrorSessionNotHeld   = "session_not_held"
	SessionNotHeldMessage = "This session does not hold the cluster; open a session first"
)

// VersionAtLeast compares dotted numeric versions ("1.2.10"), ignoring
// a leading "v" and anything after a "-" or "+". An empty minimum
// accepts anything; a version that is not numeric is older than any
// minimum, so a development build is accepted only where no minimum is
// set.
func VersionAtLeast(have, minimum string) bool {
	if minimum == "" {
		return true
	}
	h, okH := parseVersion(have)
	m, okM := parseVersion(minimum)
	if !okM {
		return true
	}
	if !okH {
		return false
	}
	for i := 0; i < max(len(h), len(m)); i++ {
		var a, b int
		if i < len(h) {
			a = h[i]
		}
		if i < len(m) {
			b = m[i]
		}
		if a != b {
			return a > b
		}
	}
	return true
}

func parseVersion(v string) ([]int, bool) {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out []int
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, len(out) > 0
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
