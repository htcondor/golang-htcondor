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

package httpserver

// Annexes: glideins on a user's clusters, which attach to the user's
// own schedd for the user's jobs only. See webapi/annex for what a
// glidein is, and docs/user/annex.md.
//
// Everything here acts as the caller. The glideins and the test job are
// submitted, spooled, read and removed with the caller's own credential
// (scheddFor on the request's authenticated context); the schedd's ad is
// read from the collector with it too. What this server signs for the
// caller is what the job IDTOKEN feature (job_idtoken.go) and the
// connector credd export (connectors_credd.go) already sign -- the
// glidein's IDTOKEN, under HTTP_API_JOB_IDTOKEN_*, and, for a TACC
// cluster, the short-lived credential that stores the caller's own Tapis
// token in the credd as the caller -- and, for an HTCondor-CE, the
// glidein's SciToken for the CE (annex_ce.go). None is the daemon's
// credential.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// Paths.
const (
	annexPath         = "/api/v1/annexes"
	annexClustersPath = annexPath + "/clusters"
	annexTestPath     = annexPath + "/test"
)

const (
	// annexBodyMax holds the largest customization a request can carry:
	// its attributes and configuration with every byte JSON-escaped as
	// \u00XX (Go's encoder writes <, > and & so), and room for the rest.
	annexBodyMax = 6*(annex.MaxJobAttributes*(annex.MaxAttributeName+annex.MaxAttributeValue)+
		annex.MaxExecuteConfig+annex.MaxBatchArgs) + 16<<10
	// annexStderrReads is how many failed glideins' stderr one listing
	// reads.
	annexStderrReads = 10
	// annexReadMax is the most of a glidein's stderr, or a test job's
	// output, that is read.
	annexReadMax = 64 << 10
	// annexListMax is the most glideins one listing returns.
	annexListMax = 500
	// annexPoolTimeout bounds a listing's look in the collector for
	// the glideins' nodes.
	annexPoolTimeout = 5 * time.Second
	// annexJobRunning is JobStatus Running.
	annexJobRunning = 2
)

// AnnexCluster is a cluster the caller can launch an annex on, of
// either kind, with what a launch form needs.
type AnnexCluster struct {
	// ID names the cluster in a launch: "agent:<name>", "tapis:<name>"
	// or "ce:<name>".
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Title string `json:"title"`
	// Arch is HTCondor's Arch of the cluster's nodes, when known. For an
	// agent cluster it is the compute nodes' when every partition's
	// share one, none when they differ, and the login node's until the
	// agent reports them (applyComputeArch).
	Arch string `json:"arch,omitempty"`
	// Ready is whether a launch can go ahead now; NotReady says why not.
	Ready    bool   `json:"ready"`
	NotReady string `json:"not_ready,omitempty"`

	Queues       []annex.Queue `json:"queues"`
	DefaultQueue string        `json:"default_queue,omitempty"`
	// Accounts are the allocations the batch system lists for the
	// caller, when known: from the agent on an agent cluster, where a
	// launch's project must be one of them, and from the newest account
	// lookup on one of TACC's. DefaultAccount is the agent's default, or
	// a lookup's only allocation.
	Accounts       []string `json:"accounts,omitempty"`
	DefaultAccount string   `json:"default_account,omitempty"`
	// Allocations are a TACC cluster's Accounts with the SUs left and the
	// expiry the lookup found.
	Allocations []annex.Allocation `json:"allocations,omitempty"`

	DefaultAnnexName string `json:"default_annex_name"`

	Agent *AnnexAgentStatus `json:"agent,omitempty"`
	Tapis *AnnexTapisStatus `json:"tapis,omitempty"`
	CE    *AnnexCEStatus    `json:"ce,omitempty"`
}

// AnnexAgentStatus is an agent cluster's agent.
type AnnexAgentStatus struct {
	Online   bool       `json:"online"`
	LastSeen *time.Time `json:"last_seen,omitempty"`
	Host     string     `json:"host,omitempty"`
	ProbedAt *time.Time `json:"probed_at,omitempty"`
	// BatchSystem is what the agent found on the login node (slurm,
	// htcondor, ...), empty until it reports.
	BatchSystem string `json:"batch_system,omitempty"`
}

// AnnexTapisStatus is a TACC cluster's connector and the caller's
// connection to it.
type AnnexTapisStatus struct {
	Connector    string `json:"connector"`
	Connected    bool   `json:"connected"`
	ConnectURL   string `json:"connect_url"`
	CreddService string `json:"credd_service"`
	Tenant       string `json:"tenant"`
	// System is the public Tapis system the caller's own is copied from.
	System string `json:"system"`
	// TokenStored and TokenExpiresAt are what the credd holds for the
	// caller, when it could be read. A launch stores a fresh token.
	TokenStored    *bool      `json:"token_stored,omitempty"`
	TokenExpiresAt *time.Time `json:"token_expires_at,omitempty"`
	// Scratch is the caller's $SCRATCH on the cluster, and
	// AccountCheckedAt when it and the allocations were looked up: the
	// newest account lookup that finished. AccountLookup is the newest
	// lookup, finished or not.
	Scratch          string              `json:"scratch,omitempty"`
	AccountCheckedAt *time.Time          `json:"account_checked_at,omitempty"`
	AccountLookup    *AnnexAccountLookup `json:"account_lookup,omitempty"`
}

// AnnexClusterList answers GET /api/v1/annexes/clusters.
type AnnexClusterList struct {
	Clusters []AnnexCluster `json:"clusters"`
	// Notes say why a kind of cluster is not listed.
	Notes []AnnexNote `json:"notes,omitempty"`
	// Limits are the annex's own, whatever the cluster allows.
	Limits AnnexLimits `json:"limits"`
	// Version names this list: pass it back as ?after=, with ?wait=, to
	// be answered when the list changes (annex_clusters_wait.go).
	Version string `json:"version,omitempty"`
}

// AnnexNote says why a kind of cluster is not listed. Code is stable
// for a program to act on; Text is for a person.
type AnnexNote struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// The AnnexNote codes.
const (
	// AnnexNoteSiteAgentsOff: this server does not offer site agents,
	// so no cluster of the caller's own is listed.
	AnnexNoteSiteAgentsOff = "site_agents_off"
	// AnnexNoteTapisNeedsBrowser: TACC's clusters are listed only for a
	// signed-in browser session.
	AnnexNoteTapisNeedsBrowser = "tapis_needs_browser"
	// AnnexNoteTapisConnectorUnknown: the connector the request named is
	// not one open to the caller.
	AnnexNoteTapisConnectorUnknown = "tapis_connector_unknown"
	// AnnexNoteNoTapisConnector: no Tapis connector is open to the caller.
	AnnexNoteNoTapisConnector = "no_tapis_connector"
)

// AnnexLimits are the bounds every launch is held to.
type AnnexLimits struct {
	MaxNodes       int `json:"max_nodes"`
	MaxIdleMinutes int `json:"max_idle_minutes"`
	MaxHours       int `json:"max_hours"`
	// MaxTokenLifetimeSeconds is HTTP_API_JOB_IDTOKEN_MAX_LIFETIME: a
	// glidein's token covers its hours plus queue wait, and a launch
	// whose hours it cannot cover is refused.
	MaxTokenLifetimeSeconds int64 `json:"max_token_lifetime_seconds"`
}

// AnnexLaunchRequest is POST /api/v1/annexes.
type AnnexLaunchRequest struct {
	// Cluster is a cluster's ID from the listing; a bare name is taken
	// when only one cluster has it.
	Cluster string `json:"cluster"`
	// Connector picks the Tapis connector, when there are several.
	Connector   string `json:"connector,omitempty"`
	Queue       string `json:"queue,omitempty"`
	Nodes       int    `json:"nodes,omitempty"`
	Hours       int    `json:"hours,omitempty"`
	IdleMinutes int    `json:"idle_minutes,omitempty"`
	Project     string `json:"project,omitempty"`
	AnnexName   string `json:"annex_name,omitempty"`
	// RequireTarget runs only jobs that name this annex
	// (TargetAnnexName); otherwise also jobs that name none.
	RequireTarget bool `json:"require_target,omitempty"`
	// Cores overrides what each glidein asks for.
	Cores int `json:"cores,omitempty"`
	// GPUs is what each glidein asks for on its node, at most the
	// queue's max_gpus; none when zero. On a whole-node queue the node's
	// GPUs come with it, and more than it has is refused.
	GPUs       int    `json:"gpus,omitempty"`
	TarballURL string `json:"tarball_url,omitempty"`
	// Indefinite keeps the glideins running until they are removed: no
	// hours, and no idle limit unless idle_minutes sets one. Only a
	// queue marked indefinite (a host that runs jobs directly) has it.
	Indefinite bool `json:"indefinite,omitempty"`
	// Scratch and TapisSystem are for TACC's clusters only: the $SCRATCH
	// directory to make the caller's Tapis system with, when Tapis cannot
	// find it, and the public Tapis system to copy in place of the
	// cluster's.
	Scratch     string `json:"scratch,omitempty"`
	TapisSystem string `json:"tapis_system,omitempty"`
	// Customize is the annex's customization: checked, saved for the
	// annex in place of what was, and used. Without it the launch uses
	// what is saved for the annex, if anything.
	Customize *annex.Customization `json:"customize,omitempty"`
}

// AnnexLaunchResponse answers a launch.
type AnnexLaunchResponse struct {
	ClusterID int      `json:"cluster_id"`
	JobIDs    []string `json:"job_ids"`
	Cluster   string   `json:"cluster"`
	AnnexName string   `json:"annex_name"`
	Queue     string   `json:"queue"`
	Nodes     int      `json:"nodes"`
	Hours     int      `json:"hours"`
	// Indefinite glideins run until they are removed; Hours is zero.
	Indefinite bool `json:"indefinite,omitempty"`
	Cores      int  `json:"cores"`
	// GPUs is what each glidein has on its node.
	GPUs int `json:"gpus,omitempty"`
	// TokenExpiresAt is when the glideins' IDTOKENs expire; TokenScopes
	// what they carry. The tokens themselves are only in the sandboxes.
	TokenExpiresAt time.Time `json:"token_expires_at"`
	TokenScopes    []string  `json:"token_scopes"`
	// TokenRenewed says the glideins ask the cluster's agent to keep
	// their tokens current while they are queued or running, which the
	// server decides when the GAHP creates each one: TokenExpiresAt is
	// the token they are launched with.
	TokenRenewed bool `json:"token_renewed,omitempty"`
	// Customize is the customization the glideins were launched with:
	// the request's, or the one saved for the annex. Absent when none.
	Customize *annex.Customization `json:"customize,omitempty"`
	Warnings  []string             `json:"warnings,omitempty"`
}

// AnnexGlidein is one of the caller's glideins.
type AnnexGlidein struct {
	JobID       string     `json:"job_id"`
	AnnexName   string     `json:"annex_name,omitempty"`
	Cluster     string     `json:"cluster"`
	Kind        string     `json:"kind"`
	Title       string     `json:"title"`
	Queue       string     `json:"queue,omitempty"`
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
	JobStatus   int64      `json:"job_status"`
	// Message is the glidein's state in words; Error is why a failed
	// glidein failed, from its stderr.
	Message    string `json:"message"`
	Error      string `json:"error,omitempty"`
	HoldReason string `json:"hold_reason,omitempty"`
	// Launcher is "server" for a glidein this server launched, and
	// "site-app" for one the TACC Annex site app did.
	Launcher string `json:"launcher"`
	// Joined is whether a running glidein's node is in the pool, and
	// Machine its name there. Absent when not known: the glidein is not
	// running, predates this, or the collector could not be read.
	Joined  *bool  `json:"joined,omitempty"`
	Machine string `json:"machine,omitempty"`
}

// AnnexGlideinList answers GET /api/v1/annexes.
type AnnexGlideinList struct {
	Glideins []AnnexGlidein `json:"glideins"`
}

// AnnexTestRequest is POST /api/v1/annexes/test.
type AnnexTestRequest struct {
	Cluster   string `json:"cluster"`
	AnnexName string `json:"annex_name,omitempty"`
}

// AnnexTestJob is a test job's state.
type AnnexTestJob struct {
	JobID     string `json:"job_id"`
	AnnexName string `json:"annex_name,omitempty"`
	Cluster   string `json:"cluster,omitempty"`
	JobStatus int64  `json:"job_status"`
	// Done is set once it finished, was held or was removed; Output is
	// what it printed, when it finished.
	Done    bool   `json:"done"`
	Message string `json:"message"`
	Output  string `json:"output,omitempty"`
	// Existing is set when a launch found a test job already running
	// rather than submitting another.
	Existing bool `json:"existing,omitempty"`
}

// annexError is a refusal: the status and the message.
type annexError struct {
	status int
	msg    string
}

func (e *annexError) Error() string { return e.msg }

func annexRefusal(status int, format string, args ...any) *annexError {
	return &annexError{status: status, msg: fmt.Sprintf(format, args...)}
}

// annexCaller is an authenticated caller of the annex endpoints.
type annexCaller struct {
	ctx   context.Context
	actor string
	owner string
	// session is the caller's browser session, when the request is
	// carried by one for the same user.
	session *SessionData
}

// annexUser authenticates a request to the annex endpoints. A
// state-changing request carried only by a browser session must come
// from this origin, and a POST must be JSON, as the cluster endpoints
// require.
func (h *Handler) annexUser(w http.ResponseWriter, r *http.Request) (*annexCaller, bool) {
	if !h.annexEnabled {
		h.writeError(w, http.StatusServiceUnavailable,
			"Annexes are not enabled on this server ("+knobs.Annex.Name()+")")
		return nil, false
	}
	if h.multi != nil {
		h.writeError(w, http.StatusNotImplemented,
			"Annexes are not available in multi-AP mode: a glidein's token is signed by this server's key")
		return nil, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !hasBearerCredential(r) {
		if err := h.requireSameOrigin(r); err != nil {
			h.writeError(w, http.StatusForbidden, err.Error())
			return nil, false
		}
		if (r.Method == http.MethodPost || r.Method == http.MethodPut) &&
			!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			h.writeError(w, http.StatusUnsupportedMediaType, "Send application/json")
			return nil, false
		}
	}
	ctx, _, err := h.requireAuthentication(r)
	if err != nil {
		h.writeError(w, http.StatusUnauthorized, "Authentication required: "+err.Error())
		return nil, false
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		h.writeError(w, http.StatusUnauthorized, "Authentication required")
		return nil, false
	}
	// A condor_placementd account's Owner can be a local user's, and its
	// glideins could have no token minted for them in any case.
	if ownerscope.UserScoped(ctx) {
		h.writeError(w, http.StatusForbidden, "Annexes are not available to an account assigned by condor_placementd")
		return nil, false
	}
	c := &annexCaller{ctx: ctx, actor: actor, owner: ownerFromActor(actor)}
	if s, ok := h.getSessionFromRequest(r); ok && s.Username == actor {
		c.session = s
	}
	return c, true
}

// handleAnnexes serves /api/v1/annexes: GET lists the caller's
// glideins, POST launches.
func (h *Handler) handleAnnexes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		c, ok := h.annexUser(w, r)
		if ok {
			h.listGlideins(w, c)
		}
	case http.MethodPost:
		c, ok := h.annexUser(w, r)
		if ok {
			h.launchAnnex(w, r, c)
		}
	default:
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// handleAnnexPath serves /api/v1/annexes/clusters, /api/v1/annexes/test,
// /api/v1/annexes/account, /api/v1/annexes/customize and
// /api/v1/annexes/{job}.
func (h *Handler) handleAnnexPath(w http.ResponseWriter, r *http.Request) {
	switch rest := strings.Trim(strings.TrimPrefix(r.URL.Path, annexPath+"/"), "/"); {
	case r.URL.Path == annexClustersPath:
		if r.Method != http.MethodGet {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if c, ok := h.annexUser(w, r); ok {
			h.listAnnexClusters(w, r, c)
		}
	case r.URL.Path == annexTestPath:
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		c, ok := h.annexUser(w, r)
		if !ok {
			return
		}
		if r.Method == http.MethodPost {
			h.submitAnnexTest(w, r, c)
		} else {
			h.followAnnexTest(w, r, c)
		}
	case r.URL.Path == annexAccountPath:
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if c, ok := h.annexUser(w, r); ok {
			h.handleAnnexAccount(w, r, c)
		}
	case r.URL.Path == annexCustomizePath:
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if c, ok := h.annexUser(w, r); ok {
			h.handleAnnexCustomize(w, r, c)
		}
	case !strings.Contains(rest, "/") && rest != "":
		if r.Method != http.MethodDelete {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if c, ok := h.annexUser(w, r); ok {
			h.removeGlidein(w, c, rest)
		}
	default:
		h.writeError(w, http.StatusNotFound, "Not found")
	}
}

// ---- clusters ----

// annexTarget is a cluster a launch or a test job is aimed at.
type annexTarget struct {
	view AnnexCluster
	// def is a Tapis cluster's connector.
	def *connectors.Definition
	// row is an agent cluster.
	row *siteClusterRow
	// ce is an HTCondor-CE.
	ce *annex.CE
	// nodes are an agent cluster's node groups per queue, for the
	// memory of a launch.
	nodes map[string][]annex.NodeSize
}

// The agent's probe data this needs, as siteagent/agent writes it
// (batch.slurm and batch.slurm.accounts).
type annexSlurmProbe struct {
	Partitions []struct {
		Name             string            `json:"name"`
		Default          bool              `json:"default"`
		Available        string            `json:"available"`
		TimeLimit        string            `json:"time_limit"`
		Nodes            int               `json:"nodes"`
		MemoryUnrecorded bool              `json:"memory_unrecorded"`
		NodeGroups       []annexSlurmNodes `json:"node_groups"`
	} `json:"partitions"`
}

type annexSlurmNodes struct {
	Nodes    int    `json:"nodes"`
	CPUs     int    `json:"cpus"`
	MemoryMB int64  `json:"memory_mb"`
	Gres     string `json:"gres"`
}

// annexArchProbe is batch.slurm.arch: each partition's compute-node
// architectures, as uname -m names them.
type annexArchProbe struct {
	Partitions []struct {
		Name  string   `json:"name"`
		Archs []string `json:"archs"`
	} `json:"partitions"`
}

type annexAccountsProbe struct {
	DefaultAccount string   `json:"default_account"`
	Accounts       []string `json:"accounts"`
}

// applyComputeArch sets each queue's Arch from its compute nodes, and
// the cluster's: the one Arch every partition's nodes share, or none
// when they differ. Without the probe the cluster keeps the login
// node's.
func applyComputeArch(v *AnnexCluster, data annexArchProbe) {
	byPart := map[string][]string{}
	all := map[string]bool{}
	for _, p := range data.Partitions {
		for _, a := range p.Archs {
			if ha := annex.HTCondorArch(a); ha != "" {
				byPart[p.Name] = append(byPart[p.Name], ha)
				all[ha] = true
			}
		}
	}
	for i := range v.Queues {
		if a := byPart[v.Queues[i].Name]; len(a) == 1 {
			v.Queues[i].Arch = a[0]
		}
	}
	switch len(all) {
	case 0:
	case 1:
		for a := range all {
			v.Arch = a
		}
	default:
		v.Arch = ""
	}
}

// agentTarget makes a launch target of an agent cluster from its probe
// report.
func agentTarget(row *siteClusterRow, owner string, now time.Time) *annexTarget {
	t := &annexTarget{row: row, nodes: map[string][]annex.NodeSize{}}
	v := AnnexCluster{
		ID: annex.ClusterID(annex.KindAgent, row.Name), Kind: annex.KindAgent, Name: row.Name, Title: row.Name,
		DefaultAnnexName: annex.DefaultAnnexName(row.Name, owner), Queues: []annex.Queue{},
		Agent: &AnnexAgentStatus{Online: row.online(now), LastSeen: row.LastSeen, Host: row.AgentHost, ProbedAt: row.ProbedAt,
			BatchSystem: row.BatchSystem},
	}
	var report siteagent.ProbeReport
	haveReport := row.ProbeReport != "" && json.Unmarshal([]byte(row.ProbeReport), &report) == nil
	arch := ""
	if haveReport {
		arch = report.Platform.Arch
	}
	if arch == "" && row.EnrollmentReport != "" {
		var er siteagent.EnrollmentReport
		if json.Unmarshal([]byte(row.EnrollmentReport), &er) == nil {
			arch = er.Platform.Arch
		}
	}
	v.Arch = annex.HTCondorArch(arch)

	condor := row.BatchSystem == siteagent.BatchSystemHTCondor
	local := row.BatchSystem == siteagent.BatchSystemLocal
	host := row.AgentHost
	if host == "" && haveReport {
		host = report.Platform.Host
	}
	condorNotReady := ""
	if haveReport && local {
		applyLocalProbes(t, &v, report, host)
	}
	if haveReport && condor {
		// A login node with Slurm too reports its partitions and accounts;
		// jobs go to the HTCondor pool, so they are not offered.
		condorNotReady = applyCondorProbe(t, &v, report)
	}
	if haveReport && !condor && !local {
		applySlurmProbes(t, &v, report)
	}
	if host == "" {
		host = "its host"
	}
	switch {
	case row.BatchSystem != "" && row.BatchSystem != siteagent.BatchSystemSlurm && row.BatchSystem != siteagent.BatchSystemHTCondor && !local:
		v.NotReady = fmt.Sprintf("Annexes need Slurm or HTCondor, or a host that runs jobs directly, and cluster %s runs %s.",
			row.Name, row.BatchSystem)
	case haveReport && row.BatchSystem == "" && report.Platform.BatchSystem == "":
		v.NotReady = fmt.Sprintf("The agent of cluster %s found no batch system on %s. If the cluster has one, make its "+
			"commands available to the agent and enroll it again; if %s is yours to run jobs on directly, enroll the "+
			"agent again with --batch-system local.", row.Name, host, host)
	case len(v.Queues) == 0 && local:
		v.NotReady = fmt.Sprintf("The agent has not reported the cores of %s; probe it "+
			"(POST /api/v1/clusters/%s/probe) once its agent is running.", host, row.Name)
	case condorNotReady != "":
		v.NotReady = fmt.Sprintf("The agent on cluster %s cannot use its HTCondor: %s", row.Name, condorNotReady)
	case len(v.Queues) == 0 && row.BatchSystem == siteagent.BatchSystemHTCondor:
		v.NotReady = fmt.Sprintf("The agent has not reported the slots of cluster %s's HTCondor pool; probe it "+
			"(POST /api/v1/clusters/%s/probe) once its agent is running.", row.Name, row.Name)
	case len(v.Queues) == 0:
		v.NotReady = fmt.Sprintf("The agent has not reported cluster %s's partitions; probe it "+
			"(POST /api/v1/clusters/%s/probe) once its agent is running.", row.Name, row.Name)
	default:
		v.Ready = true
	}
	t.view = v
	return t
}

// applySlurmProbes sets the cluster's queues, architectures and
// accounts from batch.slurm, batch.slurm.arch and batch.slurm.accounts.
func applySlurmProbes(t *annexTarget, v *AnnexCluster, report siteagent.ProbeReport) {
	if p, ok := report.Probes["batch.slurm"]; ok && p.OK && len(p.Data) > 0 {
		var data annexSlurmProbe
		if json.Unmarshal(p.Data, &data) == nil {
			for _, part := range data.Partitions {
				q, nodes := slurmQueue(part.Name, part.Default, part.Available, part.TimeLimit, part.Nodes,
					part.MemoryUnrecorded, part.NodeGroups)
				v.Queues = append(v.Queues, q)
				t.nodes[q.Name] = nodes
				if q.Default {
					v.DefaultQueue = q.Name
				}
			}
		}
	}
	if p, ok := report.Probes["batch.slurm.arch"]; ok && p.OK && len(p.Data) > 0 {
		var data annexArchProbe
		if json.Unmarshal(p.Data, &data) == nil {
			applyComputeArch(v, data)
		}
	}
	if p, ok := report.Probes["batch.slurm.accounts"]; ok && p.OK && len(p.Data) > 0 {
		var data annexAccountsProbe
		if json.Unmarshal(p.Data, &data) == nil {
			v.Accounts = data.Accounts
			v.DefaultAccount = data.DefaultAccount
		}
	}
}

// slurmQueue is a Slurm partition as a launch sees it.
func slurmQueue(name string, isDefault bool, available, timeLimit string, nodeCount int, memoryUnrecorded bool,
	groups []annexSlurmNodes) (annex.Queue, []annex.NodeSize) {
	q := annex.Queue{Name: name, Default: isDefault, Available: available, MemoryUnrecorded: memoryUnrecorded}
	var nodes []annex.NodeSize
	var typical annex.NodeSize
	var gpuTypes []string
	for _, g := range groups {
		if g.CPUs <= 0 {
			continue
		}
		n := annex.NodeSize{Count: g.Nodes, CPUs: g.CPUs, MemoryMB: g.MemoryMB, Gres: g.Gres}
		gpus, types := annex.GresGPUs(g.Gres)
		n.GPUs, n.GPUType = gpus, strings.Join(types, ",")
		nodes = append(nodes, n)
		if n.Count > typical.Count || (n.Count == typical.Count && n.CPUs > typical.CPUs) {
			typical = n
		}
		q.MaxCores = max(q.MaxCores, n.CPUs)
		q.MaxGPUs = max(q.MaxGPUs, n.GPUs)
		for _, k := range types {
			if !slices.Contains(gpuTypes, k) {
				gpuTypes = append(gpuTypes, k)
			}
		}
		if n.MemoryMB <= 1 {
			q.MemoryUnrecorded = true
		}
	}
	q.Nodes = nodes
	q.Cores = typical.CPUs
	q.GPUs = typical.GPUs
	q.GPUType = strings.Join(gpuTypes, ",")
	if !q.MemoryUnrecorded {
		q.MemoryMB = typical.MemoryMB
	}
	minutes, unlimited, ok := annex.SlurmMinutes(timeLimit)
	switch {
	case unlimited || !ok:
		q.MaxHours = annex.MaxHours
	default:
		q.MaxHours = min(minutes/60, annex.MaxHours)
	}
	q.MaxNodes = annex.MaxNodes
	if nodeCount > 0 {
		q.MaxNodes = min(q.MaxNodes, nodeCount)
	}
	q.Label = fmt.Sprintf("%s: %d nodes, %d cores each", name, nodeCount, q.Cores)
	if q.MemoryMB > 0 {
		q.Label += fmt.Sprintf(", %d GB", q.MemoryMB/1024)
	}
	if q.MaxGPUs > 0 {
		q.Label += gpuLabel(nodes, q.MaxGPUs, q.GPUType)
	}
	if !unlimited && ok {
		q.Label += fmt.Sprintf(", at most %d hours", minutes/60)
	}
	return q, nodes
}

// gpuLabel is a queue label's GPUs: ", 4 GPUs each (a100)", or ", up to
// 4 GPUs" when its nodes differ.
func gpuLabel(nodes []annex.NodeSize, maxGPUs int, gpuType string) string {
	same := true
	for _, n := range nodes {
		same = same && n.GPUs == maxGPUs
	}
	label := ", up to " + gpuCount(maxGPUs)
	if same {
		label = ", " + gpuCount(maxGPUs) + " each"
	}
	if gpuType != "" {
		label += " (" + gpuType + ")"
	}
	return label
}

// gpuCount is "1 GPU" or "4 GPUs".
func gpuCount(n int) string {
	if n == 1 {
		return "1 GPU"
	}
	return strconv.Itoa(n) + " GPUs"
}

// tapisConnectors are the connectors a TACC cluster can use for this
// session: OAuth2, Tapis token responses, kept in the credd, and open to
// the session's groups.
func (h *Handler) tapisConnectors(session *SessionData) []connectors.Definition {
	var out []connectors.Definition
	for _, d := range h.connectorDefinitions() {
		if d.Enabled && d.Kind == connectors.KindOAuth2 && d.Credd && d.TokenFormat == connectors.TokenFormatTapis &&
			d.Permits(session.Groups) {
			out = append(out, d)
		}
	}
	return out
}

var taccLikeConnector = regexp.MustCompile(`(?i)tacc|tapis`)

// chooseTapisConnector is the connector named, or the one that looks
// like TACC's, or the first.
func chooseTapisConnector(defs []connectors.Definition, want string) (*connectors.Definition, bool) {
	if want != "" {
		for i := range defs {
			if defs[i].ID.String() == want {
				return &defs[i], true
			}
		}
		return nil, false
	}
	for i := range defs {
		if taccLikeConnector.MatchString(defs[i].ID.String()) {
			return &defs[i], true
		}
	}
	if len(defs) > 0 {
		return &defs[0], true
	}
	return nil, false
}

// tapisTargets are TACC's clusters for this caller through def.
func (h *Handler) tapisTargets(ctx context.Context, c *annexCaller, def *connectors.Definition, readToken bool) []*annexTarget {
	status := AnnexTapisStatus{
		Connector: def.ID.String(), ConnectURL: connectURL(def.ID), CreddService: def.Service,
		Tenant: annex.TapisTenantOf(def.TokenURL),
	}
	if _, found, err := h.connectorStore().Credential(ctx, c.session.Username, def.ID); err == nil && found {
		status.Connected = true
	}
	if status.Connected && readToken && h.getCredd() != nil {
		if actx, err := h.actAsOwner(ctx, c.session.Username, creddAuthz, creddActLifetime); err == nil {
			doc, found, err := h.readCreddToken(actx, *def)
			if err == nil || found {
				status.TokenStored = &found
				if found && doc.ExpiresAt > 0 {
					at := time.Unix(int64(doc.ExpiresAt), 0).UTC()
					status.TokenExpiresAt = &at
				}
			}
		}
	}
	var out []*annexTarget
	for _, tc := range annex.TapisClusters {
		st := status
		st.System = tc.From
		v := AnnexCluster{
			ID: annex.ClusterID(annex.KindTapis, tc.Name), Kind: annex.KindTapis, Name: tc.Name, Title: tc.Title,
			Arch: tc.Arch, Queues: tc.Queues, DefaultQueue: tc.Queue,
			DefaultAnnexName: annex.DefaultAnnexName(tc.Name, c.owner), Tapis: &st,
		}
		if status.Connected {
			v.Ready = true
		} else {
			v.NotReady = "Your TACC account is not connected to this access point: connect it at " + st.ConnectURL + "."
		}
		out = append(out, &annexTarget{view: v, def: def})
	}
	return out
}

// annexTargets are every cluster the caller can launch on, and notes on
// any kind left out.
func (h *Handler) annexTargets(ctx context.Context, c *annexCaller, connector string, readToken bool) ([]*annexTarget, []AnnexNote, error) {
	var out []*annexTarget
	var notes []AnnexNote
	if h.siteAgent.Enabled && h.db != nil {
		rows, err := h.siteAgents().list(ctx, c.owner)
		if err != nil {
			return nil, nil, err
		}
		now := time.Now()
		for _, row := range rows {
			out = append(out, agentTarget(row, c.owner, now))
		}
	} else {
		notes = append(notes, AnnexNote{AnnexNoteSiteAgentsOff,
			"Your own clusters need site agents, which this server does not offer (" + knobs.SiteAgent.Name() + ")."})
	}
	ces, ceNotes := h.ceTargets(c)
	out = append(out, ces...)
	notes = append(notes, ceNotes...)
	if c.session == nil {
		notes = append(notes, AnnexNote{AnnexNoteTapisNeedsBrowser,
			"TACC's clusters are offered to a browser session only: a launch there stores your " +
				"TACC token, which this server hands on only for a signed-in browser."})
		return out, notes, nil
	}
	defs := h.tapisConnectors(c.session)
	switch def, ok := chooseTapisConnector(defs, connector); {
	case ok:
		out = append(out, h.tapisTargets(ctx, c, def, readToken)...)
	case connector != "":
		notes = append(notes, AnnexNote{AnnexNoteTapisConnectorUnknown,
			"No Tapis connector " + strconv.Quote(connector) + " is open to you."})
	default:
		notes = append(notes, AnnexNote{AnnexNoteNoTapisConnector,
			"This access point has no Tapis connector open to you, so TACC's clusters are not offered."})
	}
	// No queue offers more hours than a glidein's token can cover.
	limit := h.annexMaxHours()
	for _, t := range out {
		queues := make([]annex.Queue, len(t.view.Queues))
		copy(queues, t.view.Queues)
		for i := range queues {
			queues[i].MaxHours = min(queues[i].MaxHours, limit)
		}
		t.view.Queues = queues
	}
	return out, notes, nil
}

// annexMaxHours is the most hours a launch may ask for: annex.MaxHours,
// or less where the job IDTOKEN lifetime limit cannot cover the hours
// plus the hour annexTokenPlan requires beyond them.
func (h *Handler) annexMaxHours() int {
	return max(0, min(annex.MaxHours, int(h.jobIDTokenMaxLifetimeOrDefault()/time.Hour)-1))
}

func (h *Handler) annexLimits() AnnexLimits {
	return AnnexLimits{
		MaxNodes: annex.MaxNodes, MaxIdleMinutes: annex.MaxIdleMinutes, MaxHours: h.annexMaxHours(),
		MaxTokenLifetimeSeconds: int64(h.jobIDTokenMaxLifetimeOrDefault() / time.Second),
	}
}

func (h *Handler) jobIDTokenMaxLifetimeOrDefault() time.Duration {
	if h.jobIDTokenMaxLifetime > 0 {
		return h.jobIDTokenMaxLifetime
	}
	return DefaultJobIDTokenMaxLifetime
}

// findAnnexTarget is the cluster a request names: an ID, or a bare name
// only one cluster has.
func (h *Handler) findAnnexTarget(c *annexCaller, id, connector string) (*annexTarget, *annexError) {
	if strings.TrimSpace(id) == "" {
		return nil, annexRefusal(http.StatusBadRequest, "Name the cluster (cluster), as GET %s lists them", annexClustersPath)
	}
	targets, notes, err := h.annexTargets(c.ctx, c, connector, false)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Listing annex clusters failed", "owner", c.owner, "error", err)
		return nil, annexRefusal(http.StatusInternalServerError, "Could not read your clusters")
	}
	kind, name := annex.ParseClusterID(id)
	var found []*annexTarget
	for _, t := range targets {
		if t.view.Name == name && (kind == "" || t.view.Kind == kind) {
			found = append(found, t)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		msg := fmt.Sprintf("You have no cluster %s to launch on.", strconv.Quote(id))
		for _, n := range notes {
			msg += " " + n.Text
		}
		return nil, annexRefusal(http.StatusNotFound, "%s", msg)
	}
	return nil, annexRefusal(http.StatusBadRequest,
		"More than one cluster is named %s; name it by its id (%s or %s)", strconv.Quote(name),
		found[0].view.ID, found[1].view.ID)
}

// ---- launch ----

// planLaunch checks a launch request against the cluster's limits and
// fills in the defaults.
func planLaunch(t *annexTarget, req AnnexLaunchRequest, owner string) (*annex.Launch, *annexError) {
	v := t.view
	if !v.Ready {
		return nil, annexRefusal(http.StatusConflict, "%s", v.NotReady)
	}
	if !annex.ValidOwner(owner) {
		return nil, annexRefusal(http.StatusBadRequest, "Your user name %q cannot be passed to a glidein", owner)
	}
	q, refusal := pickQueue(v, req.Queue)
	if refusal != nil {
		return nil, refusal
	}
	condor := v.Agent != nil && v.Agent.BatchSystem == siteagent.BatchSystemHTCondor
	l := &annex.Launch{
		Kind: v.Kind, Cluster: v.Name, ClusterID: v.ID, Title: v.Title, Queue: q.Name, Owner: owner,
		Nodes: req.Nodes, Hours: req.Hours, IdleMinutes: req.IdleMinutes, Project: strings.TrimSpace(req.Project),
		AnnexName: strings.TrimSpace(req.AnnexName), RequireTarget: req.RequireTarget,
		TarballURL: strings.TrimSpace(req.TarballURL),
	}
	if l.Nodes == 0 {
		l.Nodes = annex.DefaultNodes
	}
	if refusal := launchDuration(l, q, req); refusal != nil {
		return nil, refusal
	}
	if l.AnnexName == "" {
		l.AnnexName = v.DefaultAnnexName
	}
	if refusal := checkLaunchLimits(l, q); refusal != nil {
		return nil, refusal
	}
	if refusal := launchAllocation(v, l); refusal != nil {
		return nil, refusal
	}

	if v.Kind == annex.KindCE && req.GPUs != 0 {
		return nil, annexRefusal(http.StatusBadRequest, "GPUs cannot be asked of %s: a CE routes a glidein as it chooses", v.Title)
	}
	if refusal := checkGPUs(q, req.GPUs); refusal != nil {
		return nil, refusal
	}
	maxCores := q.MaxCores
	if maxCores <= 0 {
		maxCores = annex.MaxCores
	}
	cores := req.Cores
	if cores == 0 {
		cores = q.Cores
		if req.GPUs > 0 && !q.WholeNode && nodeFor(t.nodes[q.Name], cores, req.GPUs) == nil {
			// The typical node has too few GPUs: the whole of a typical
			// node that has enough.
			cores = typicalNodeWith(t.nodes[q.Name], req.GPUs).CPUs
		}
	}
	if cores < 1 || cores > maxCores {
		return nil, annexRefusal(http.StatusBadRequest, "Cores per glidein on %s must be a whole number from 1 to %d", q.Name, maxCores)
	}
	l.Cores = cores
	if q.WholeNode {
		// The node's GPUs come with it; nothing to ask for.
		l.GPUs = 0
	} else {
		l.GPUs = req.GPUs
	}
	if l.TapisSetupRoot, l.TapisFrom, refusal = launchTapisOverrides(v, req); refusal != nil {
		return nil, refusal
	}
	if v.Kind == annex.KindAgent {
		if l.GPUs > 0 && nodeFor(t.nodes[q.Name], cores, l.GPUs) == nil {
			where := "node of partition"
			if condor {
				where = "slot of queue"
			}
			return nil, annexRefusal(http.StatusBadRequest, "No %s %s on %s has %d cores and %d GPUs",
				where, q.Name, v.Title, cores, l.GPUs)
		}
		// The batch system gives the glidein these cores, GPUs and
		// memory, not the node; the glidein offers what it was given.
		l.GlideinCPUs = cores
		if !q.MemoryUnrecorded {
			if mem := nodeMemoryFor(t.nodes[q.Name], cores, l.GPUs); mem > 1 {
				l.MemoryMB = mem
				l.GlideinMemoryMB = mem * 9 / 10
			}
		}
	}
	if t.ce != nil {
		// The CE is asked for these cores and memory; the glidein offers
		// them, not the node's.
		l.CESchedd, l.CECollector = t.ce.Schedd, t.ce.Collector
		l.GlideinCPUs = cores
		l.MemoryMB = int64(cores) * annex.CEMemoryPerCoreMB
		l.GlideinMemoryMB = l.MemoryMB * 9 / 10
	}
	return l, nil
}

// launchDuration sets how long the launch's glideins run: hours, or
// until removed where the queue allows it, idle too unless the request
// sets an idle limit.
func launchDuration(l *annex.Launch, q *annex.Queue, req AnnexLaunchRequest) *annexError {
	switch {
	case req.Indefinite && !q.Indefinite:
		return annexRefusal(http.StatusBadRequest, "Glideins on %s cannot run until removed: its batch system "+
			"limits their time. Give hours instead.", q.Name)
	case req.Indefinite && req.Hours != 0:
		return annexRefusal(http.StatusBadRequest, "A launch that runs until removed takes no hours")
	case req.Indefinite:
		l.Indefinite = true
		return nil
	}
	if l.Hours == 0 {
		l.Hours = min(annex.DefaultHours, q.MaxHours)
	}
	if l.IdleMinutes == 0 {
		l.IdleMinutes = annex.DefaultIdleMinutes
	}
	return nil
}

// launchAllocation sets the launch's batch system and allocation: the
// agent's default when it names none, one the batch system lists for the
// caller, and none on an HTCondor pool.
func launchAllocation(v AnnexCluster, l *annex.Launch) *annexError {
	if v.Agent != nil {
		l.BatchSystem = v.Agent.BatchSystem
	}
	if v.Kind == annex.KindCE {
		if l.Project != "" {
			return annexRefusal(http.StatusBadRequest, "%s is an HTCondor-CE, which takes no allocation: leave it out", v.Title)
		}
		return nil
	}
	if l.BatchSystem == siteagent.BatchSystemLocal {
		if l.Project != "" {
			return annexRefusal(http.StatusBadRequest, "%s runs jobs on its own host, which has no allocations: "+
				"leave out the allocation", v.Title)
		}
		return nil
	}
	if l.BatchSystem == siteagent.BatchSystemHTCondor {
		if l.Project != "" {
			return annexRefusal(http.StatusBadRequest, "%s runs HTCondor, which has no allocations: leave out the allocation, "+
				"and set an accounting group or project in the extra submit lines (accounting_group = ..., +ProjectName = ...)", v.Title)
		}
		return nil
	}
	if l.Project == "" && v.Kind == annex.KindAgent {
		l.Project = v.DefaultAccount
	}
	if l.Project != "" && len(v.Accounts) > 0 &&
		!slices.ContainsFunc(v.Accounts, func(a string) bool { return strings.EqualFold(a, l.Project) }) {
		return annexRefusal(http.StatusBadRequest, "%s lists no allocation %s for you; it lists %s",
			v.Title, strconv.Quote(l.Project), strings.Join(v.Accounts, ", "))
	}
	return nil
}

// checkGPUs holds a launch's GPUs per glidein to what the queue's nodes
// have.
func checkGPUs(q *annex.Queue, gpus int) *annexError {
	switch {
	case gpus == 0:
		return nil
	case q.MaxGPUs <= 0:
		return annexRefusal(http.StatusBadRequest, "The nodes of %s have no GPUs", q.Name)
	case gpus < 0 || gpus > q.MaxGPUs:
		if q.WholeNode {
			return annexRefusal(http.StatusBadRequest,
				"Each node of %s comes with %s, whatever a launch asks for; ask for at most %d", q.Name, gpuCount(q.MaxGPUs), q.MaxGPUs)
		}
		return annexRefusal(http.StatusBadRequest, "GPUs per glidein on %s must be a whole number from 0 to %d", q.Name, q.MaxGPUs)
	}
	return nil
}

// nodeFor is the smallest kind of node with cores and gpus, or nil.
func nodeFor(nodes []annex.NodeSize, cores, gpus int) *annex.NodeSize {
	var best *annex.NodeSize
	for i := range nodes {
		n := &nodes[i]
		if n.CPUs >= cores && n.GPUs >= gpus && (best == nil || n.CPUs < best.CPUs ||
			(n.CPUs == best.CPUs && n.GPUs < best.GPUs)) {
			best = n
		}
	}
	return best
}

// typicalNodeWith is the most common kind of node with at least gpus,
// the larger on a tie; zero when none has.
func typicalNodeWith(nodes []annex.NodeSize, gpus int) annex.NodeSize {
	var typical annex.NodeSize
	for _, n := range nodes {
		if n.GPUs >= gpus && (n.Count > typical.Count || (n.Count == typical.Count && n.CPUs > typical.CPUs)) {
			typical = n
		}
	}
	return typical
}

// pickQueue is the queue a launch names, or the cluster's default,
// refused when it is not one a glidein can use.
func pickQueue(v AnnexCluster, queue string) (*annex.Queue, *annexError) {
	if queue == "" {
		queue = v.DefaultQueue
	}
	if queue == "" && len(v.Queues) == 1 {
		queue = v.Queues[0].Name
	}
	var q *annex.Queue
	for i := range v.Queues {
		if v.Queues[i].Name == queue {
			q = &v.Queues[i]
		}
	}
	if q == nil {
		names := make([]string, 0, len(v.Queues))
		for _, x := range v.Queues {
			names = append(names, x.Name)
		}
		if queue == "" {
			return nil, annexRefusal(http.StatusBadRequest, "Name the queue: one of %s", strings.Join(names, ", "))
		}
		return nil, annexRefusal(http.StatusBadRequest, "%s has no queue %s; it has %s", v.Title, strconv.Quote(queue),
			strings.Join(names, ", "))
	}
	if q.Available != "" && !strings.EqualFold(q.Available, "up") {
		return nil, annexRefusal(http.StatusConflict, "Partition %s on %s is %s, not up", q.Name, v.Title, q.Available)
	}
	if q.MaxHours < 1 {
		return nil, annexRefusal(http.StatusBadRequest, "Partition %s on %s allows less than an hour", q.Name, v.Title)
	}
	return q, nil
}

// checkLaunchLimits holds a launch to its queue's limits and the
// annex's own.
func checkLaunchLimits(l *annex.Launch, q *annex.Queue) *annexError {
	switch {
	case l.Nodes < 1 || l.Nodes > q.MaxNodes:
		return annexRefusal(http.StatusBadRequest, "Glideins on %s must be a whole number from 1 to %d", q.Name, q.MaxNodes)
	case !l.Indefinite && (l.Hours < 1 || l.Hours > q.MaxHours):
		return annexRefusal(http.StatusBadRequest, "Hours on %s must be a whole number from 1 to %d", q.Name, q.MaxHours)
	case (l.IdleMinutes < 1 && !l.Indefinite) || l.IdleMinutes < 0 || l.IdleMinutes > annex.MaxIdleMinutes:
		return annexRefusal(http.StatusBadRequest, "Idle minutes must be a whole number from 1 to %d", annex.MaxIdleMinutes)
	case !annex.ValidAnnexName(l.AnnexName):
		return annexRefusal(http.StatusBadRequest,
			"The annex name %q is not valid: 1 to 64 letters, digits, '.', '_' or '-'", l.AnnexName)
	case !annex.ValidProject(l.Project):
		return annexRefusal(http.StatusBadRequest, "The allocation %q is not valid", l.Project)
	case !annex.ValidTarballURL(l.TarballURL):
		return annexRefusal(http.StatusBadRequest, "The tarball URL %q is not an http(s) URL this can pass on", l.TarballURL)
	}
	return nil
}

// nodeMemoryFor is the memory to ask for with cores and gpus: the share
// of the smallest kind of node that has that many, or zero when none
// does or the memory is unknown.
func nodeMemoryFor(nodes []annex.NodeSize, cores, gpus int) int64 {
	best := nodeFor(nodes, cores, gpus)
	if best == nil || best.MemoryMB <= 1 {
		return 0
	}
	return best.MemoryMB * int64(cores) / int64(best.CPUs)
}

// annexLifetimeRefusal refuses a launch of hours the job IDTOKEN
// lifetime limit cannot cover, with an hour to spare.
func (h *Handler) annexLifetimeRefusal(hours int) *annexError {
	maxLifetime := int64(h.jobIDTokenMaxLifetimeOrDefault() / time.Second)
	return annexRefusal(http.StatusBadRequest,
		"A glidein of %d hours needs an IDTOKEN valid for at least %d seconds, and this access point's limit "+
			"is %d seconds (%s); ask for fewer hours", hours, hours*3600+3600, maxLifetime, knobs.JobIDTokenMaxLifetime.Name())
}

// annexRenews reports whether the cluster's agent is to keep a
// launch's token current: one that may outlive a token (it runs until
// removed, or its hours and a queue wait are past the IDTOKEN limit), on
// an agent cluster that is not an HTCondor pool, whose grant the GAHP
// can be given when it creates the jobs.
func (h *Handler) annexRenews(c *annexCaller, l *annex.Launch) bool {
	maxLifetime := int64(h.jobIDTokenMaxLifetimeOrDefault() / time.Second)
	return l.Kind == annex.KindAgent && l.BatchSystem != siteagent.BatchSystemHTCondor &&
		(l.Indefinite || maxLifetime < int64(l.Hours*3600+annex.QueueWaitSeconds)) &&
		h.siteJobGrantReadable(c.ctx, c.owner)
}

// annexTokenPlan is the glideins' IDTOKEN, refused as the job IDTOKEN
// feature refuses it, with the setting that refused it named. A glidein
// that runs until removed gets the longest the limit allows.
func (h *Handler) annexTokenPlan(c *annexCaller, r *http.Request, hours int, indefinite bool) (*jobIDTokenPlan, *annexError) {
	maxLifetime := int64(h.jobIDTokenMaxLifetimeOrDefault() / time.Second)
	if maxLifetime < int64(hours*3600+3600) {
		return nil, h.annexLifetimeRefusal(hours)
	}
	lifetime := min(int64(hours*3600+annex.QueueWaitSeconds), maxLifetime)
	if indefinite {
		lifetime = maxLifetime
	}
	refusal := h.jobIDTokenPolicy(c.ctx, r)
	var plan *jobIDTokenPlan
	if refusal == nil {
		plan, refusal = h.planJobIDTokenRequest(c.ctx, r, jobIDTokenRequest{
			Name: annex.TokenFile, Scopes: annex.TokenScopes, Lifetime: lifetime,
		}, []string{annex.ExecutableName})
	}
	if refusal != nil {
		msg := "A glidein needs an IDTOKEN for this access point, and this server will not mint one: " + refusal.msg
		if refusal.setting != "" && !strings.Contains(refusal.msg, refusal.setting) {
			msg += " (" + refusal.setting + ")"
		}
		return nil, annexRefusal(refusal.status, "%s", msg)
	}
	return plan, nil
}

// annexSchedd is the Name and CollectorHost of the schedd this server
// submits to, read from the collector as the caller.
func (h *Handler) annexSchedd(ctx context.Context) (name, collectorHost string, err *annexError) {
	if h.collector == nil {
		return "", "", annexRefusal(http.StatusServiceUnavailable,
			"This server has no collector to find its schedd's name and collectors in, which a glidein needs")
	}
	addr := ""
	if s := h.scheddFor(ctx); s != nil {
		addr = s.Address()
	}
	var terms []string
	if addr != "" {
		terms = append(terms, "MyAddress == "+classadString(addr))
	}
	if h.scheddName != "" {
		terms = append(terms, "Name == "+classadString(h.scheddName))
	}
	if len(terms) == 0 {
		return "", "", annexRefusal(http.StatusServiceUnavailable, "This server does not know its schedd")
	}
	qctx, cancel := context.WithTimeout(ctx, scheddNameTimeout)
	defer cancel()
	ads, _, qerr := h.collector.QueryAdsWithOptions(qctx, "ScheddAd", strings.Join(terms, " || "), &htcondor.QueryOptions{
		Limit: -1, Projection: []string{"Name", "MyAddress", "CollectorHost"},
	})
	if qerr != nil {
		h.logger.Warn(logging.DestinationHTTP, "Reading the schedd's ad for an annex failed", "error", qerr)
		return "", "", annexRefusal(http.StatusBadGateway, "Could not read this access point's schedd from the collector: %v", qerr)
	}
	var byName *classad.ClassAd
	for _, ad := range ads {
		n, _ := ad.EvaluateAttrString("Name")
		if a, _ := ad.EvaluateAttrString("MyAddress"); addr != "" && a == addr {
			byName = ad
			break
		}
		if byName == nil && strings.EqualFold(n, h.scheddName) {
			byName = ad
		}
	}
	if byName == nil {
		return "", "", annexRefusal(http.StatusServiceUnavailable,
			"The collector does not list this access point's schedd, so a glidein could not find it")
	}
	name, _ = byName.EvaluateAttrString("Name")
	collectorHost, _ = byName.EvaluateAttrString("CollectorHost")
	if name == "" || strings.TrimSpace(collectorHost) == "" {
		return "", "", annexRefusal(http.StatusServiceUnavailable,
			"This access point's schedd does not advertise its Name and CollectorHost, which a glidein needs")
	}
	return name, collectorHost, nil
}

// readAnnexJSON decodes a request body, refusing unknown fields.
func (h *Handler) readAnnexJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	setBodyLimit(w, r, annexBodyMax)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		h.writeError(w, http.StatusBadRequest, "Could not read the request body: "+err.Error())
		return false
	}
	return true
}

func (h *Handler) launchAnnex(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	var req AnnexLaunchRequest
	if !h.readAnnexJSON(w, r, &req) {
		return
	}
	target, refusal := h.findAnnexTarget(c, req.Cluster, req.Connector)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	// The queues' hours are capped by the token lifetime limit; a launch
	// over that cap is refused naming the setting, not the queue.
	if hours := max(req.Hours, 1); hours > h.annexMaxHours() && !req.Indefinite {
		refusal := h.annexLifetimeRefusal(hours)
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	if refusal := h.ceLaunchRefusal(target, req); refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	launch, refusal := planLaunch(target, req, c.owner)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	custom, saveCustom, err := h.launchCustomization(c, req, launch)
	if err != nil {
		var ce *annex.CustomizeError
		switch {
		case errors.As(err, &ce) && saveCustom:
			h.writeCustomizeError(w, err, "")
		case errors.As(err, &ce):
			h.writeCustomizeError(w, err, fmt.Sprintf("The customization saved for annex %s: ", launch.AnnexName))
		default:
			h.logger.Error(logging.DestinationHTTP, "Reading an annex customization failed", "owner", c.owner, "error", err)
			h.writeError(w, http.StatusInternalServerError, "Could not read the annex's saved customization")
		}
		return
	}
	launch.Customize = custom
	renews := h.annexRenews(c, launch)
	plan, refusal := h.annexTokenPlan(c, r, launch.Hours, launch.Indefinite)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	if renews {
		launch.RenewedLevels = plan.Scopes
	}
	launch.Schedd, launch.CollectorHost, refusal = h.annexSchedd(c.ctx)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	if launch.Kind == annex.KindAgent && h.httpBaseURL != "" {
		// The glidein names this server by HTTP_API_BASE_URL. Without
		// it, the glidein names none and goes to the access point's
		// first site server.
		if u, err := siteagent.NormalizeServerURL(h.httpBaseURL); err == nil {
			launch.SiteServer = u
		} else {
			h.logger.Warn(logging.DestinationHTTP, "HTTP_API_BASE_URL cannot name this server to an annex glidein",
				"url", h.httpBaseURL, "error", err)
		}
	}
	launch.RequestID = "annex-" + strconv.FormatInt(time.Now().UnixMilli(), 36) + "-" + strconv.FormatUint(uint64(rand.Uint32()), 36) //nolint:gosec // tells launches apart; not a secret
	if target.def != nil {
		launch.TapisTenant = target.view.Tapis.Tenant
		launch.CreddService = target.def.Service
	}
	submitFile, err := launch.SubmitFile()
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// TACC's glideins read the caller's Tapis token from the credd:
	// stored, fresh, before the jobs exist, as the site app stored it.
	if target.def != nil {
		if refusal := h.storeTapisToken(c, *target.def); refusal != nil {
			h.writeError(w, refusal.status, refusal.msg)
			return
		}
	}

	ctx, err := withIdempotencyKey(c.ctx, r)
	if err != nil {
		h.writeIdempotencyFailure(w, err)
		return
	}
	clusterID, procAds, err := h.submitJob(ctx, submitFile)
	if err != nil {
		h.writeSubmitFailure(ctx, w, err)
		return
	}
	jobIDs := make([]string, len(procAds))
	var expires time.Time
	for i, ad := range procAds {
		jobIDs[i] = jobIDOf(ad)
		var ceTok func() (*ceToken, error)
		if target.ce != nil {
			ce, jobID := *target.ce, jobIDs[i]
			ceTok = func() (*ceToken, error) { return h.mintCEToken(ce, c.owner, jobID, plan.Lifetime) }
		}
		tok, err := h.spoolGlidein(ctx, ad, plan, launch.Customize.ExecuteConfig, ceTok)
		if err != nil {
			h.removeAnnexCluster(ctx, c, clusterID, "the glidein could not be given its executable and token")
			h.logger.Error(logging.DestinationHTTP, "Spooling a glidein failed; its cluster was removed",
				"owner", c.owner, "job", jobIDs[i], "error", err)
			h.writeError(w, http.StatusBadGateway, fmt.Sprintf(
				"Could not give glidein %s its executable and token (%v); the glidein jobs were removed", jobIDs[i], err))
			return
		}
		expires = tok.ExpiresAt
	}
	h.logger.Info(logging.DestinationHTTP, "Annex launched", "owner", c.owner, "cluster", launch.ClusterID,
		"queue", launch.Queue, "nodes", launch.Nodes, "hours", launch.Hours, "annex", launch.AnnexName,
		"job_cluster", clusterID, "customized", !launch.Customize.Empty())
	resp := AnnexLaunchResponse{
		ClusterID: clusterID, JobIDs: jobIDs, Cluster: launch.ClusterID, AnnexName: launch.AnnexName,
		Queue: launch.Queue, Nodes: launch.Nodes, Hours: launch.Hours, Indefinite: launch.Indefinite, Cores: launch.Cores,
		GPUs:           launchGPUs(target, launch),
		TokenExpiresAt: expires.UTC(), TokenScopes: plan.Scopes, TokenRenewed: renews,
	}
	if !launch.Customize.Empty() {
		resp.Customize = &launch.Customize
	}
	if saveCustom {
		// The glideins are in the queue: a client gone now does not undo
		// the save.
		if err := h.annexCustomizations().put(context.WithoutCancel(c.ctx), c.owner, launch.ClusterID, launch.AnnexName, launch.Customize, time.Now()); err != nil {
			if !errors.Is(err, errNoCustomizeStore) {
				h.logger.Warn(logging.DestinationHTTP, "Saving an annex customization failed", "owner", c.owner, "error", err)
			}
			resp.Warnings = append(resp.Warnings, "The glideins were launched with the customization, but it could not be saved for the annex: "+err.Error())
		}
	}
	h.writeJSON(w, http.StatusCreated, resp)
}

// launchGPUs is what each glidein of a launch has on its node: what it
// asked for, or a whole node's.
func launchGPUs(t *annexTarget, l *annex.Launch) int {
	if q, refusal := pickQueue(t.view, l.Queue); refusal == nil && q.WholeNode {
		return q.GPUs
	}
	return l.GPUs
}

// storeTapisToken stores the caller's Tapis token in the credd, as the
// caller, as POST /api/v1/connect/{id}/credd does.
func (h *Handler) storeTapisToken(c *annexCaller, def connectors.Definition) *annexError {
	if c.session == nil {
		return annexRefusal(http.StatusForbidden, "Launching on TACC's clusters needs a signed-in browser session")
	}
	user := c.session.Username
	actx, err := h.actAsOwner(c.ctx, user, creddAuthz, creddActLifetime)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "could not act as the user for the credd",
			"connector", def.ID.String(), "user", user, "error", err)
		return annexRefusal(http.StatusServiceUnavailable, "Could not reach the credd as you")
	}
	unlock, err := h.connectorGrantLocks.lock(c.ctx, user, def.ID)
	if err != nil {
		return annexRefusal(http.StatusServiceUnavailable, "Your TACC credential is busy; try again")
	}
	defer unlock()
	if _, err := h.exportToCredd(actx, def, user, true); err != nil {
		switch {
		case errors.Is(err, errNotConnected):
			return annexRefusal(http.StatusConflict, "Your TACC account is not connected: connect it at %s, then launch again",
				connectURL(def.ID))
		case errors.Is(err, connectors.ErrNeedsConsent):
			return annexRefusal(http.StatusConflict, "TACC wants you to approve this access point again: connect at %s, "+
				"then launch again", connectURL(def.ID))
		case errors.Is(err, errCreddUnavailable):
			return annexRefusal(http.StatusServiceUnavailable,
				"The credential service (credd) is not available, so your TACC token cannot be stored for the glideins")
		case errors.Is(err, errSecretUnreadable):
			return annexRefusal(http.StatusServiceUnavailable, "Connector %q is not usable; its client secret could not be read", def.ID)
		}
		h.logger.Warn(logging.DestinationHTTP, "storing a Tapis token for an annex failed",
			"connector", def.ID.String(), "user", user, "error", err)
		return annexRefusal(http.StatusBadGateway, "Could not store your TACC token; try again")
	}
	return nil
}

// spoolGlidein gives one glidein job its executable, a freshly minted
// IDTOKEN, its execute-point configuration, if any, and, for a CE, the
// SciToken ceTok mints, as the caller.
func (h *Handler) spoolGlidein(ctx context.Context, ad *classad.ClassAd, plan *jobIDTokenPlan, config string,
	ceTok func() (*ceToken, error)) (*jobIDToken, error) {
	if refusal := checkJobIDTokenAllowSet(annex.TokenFile, []*classad.ClassAd{ad}); refusal != nil {
		return nil, refusal
	}
	if ceTok != nil {
		if refusal := checkJobIDTokenAllowSet(annex.CETokenFile, []*classad.ClassAd{ad}); refusal != nil {
			return nil, refusal
		}
	}
	tok, err := h.mintJobIDToken(plan, jobIDOf(ad))
	if err != nil {
		return nil, err
	}
	entries := []spoolTarEntry{{Name: annex.ExecutableName, Mode: 0o755, Content: annex.Glidein}, tok.tarEntry()}
	if config != "" {
		entries = append(entries, spoolTarEntry{Name: annex.ConfigFile, Mode: 0o600, Content: []byte(config)})
	}
	if ceTok != nil {
		ct, err := ceTok()
		if err != nil {
			return nil, err
		}
		entries = append(entries, ct.tarEntry())
	}
	data, err := tarOf(entries...)
	if err != nil {
		return nil, err
	}
	if err := h.scheddFor(ctx).SpoolJobFilesFromTar(ctx, []*classad.ClassAd{ad}, bytes.NewReader(data)); err != nil {
		return nil, err
	}
	return tok, nil
}

// tarOf is a tar of entries, in memory.
func tarOf(entries ...spoolTarEntry) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.Name, Size: int64(len(e.Content)), Mode: e.Mode, ModTime: time.Now()}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.Content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// removeAnnexCluster removes the caller's jobs of a job cluster.
func (h *Handler) removeAnnexCluster(ctx context.Context, c *annexCaller, clusterID int, why string) {
	// A launch that failed because its client went away still has to
	// take back what it submitted.
	ctx = context.WithoutCancel(ctx)
	constraint, err := scopeToActor(ctx, c.actor, fmt.Sprintf("ClusterId == %d", clusterID))
	if err != nil {
		return
	}
	if _, err := h.scheddFor(ctx).RemoveJobs(ctx, constraint, "Annex launch failed: "+why); err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Removing a failed annex launch's jobs failed",
			"owner", c.owner, "job_cluster", clusterID, "error", err)
	}
}

// ---- the caller's glideins ----

var annexListProjection = []string{
	"ClusterId", "ProcId", "JobStatus", "HoldReason", "HoldReasonCode", "QDate", "GridJobId", "ExitCode",
	"BatchQueue", "Owner", "Err",
	annex.Marker, annex.MarkerName, annex.MarkerCluster, annex.MarkerKind, annex.MarkerRequestID,
	annex.TapisMarker, annex.TapisMarkerName, annex.TapisMarkerCluster,
}

// glideinOf reads a glidein's ad, of either marker.
func (h *Handler) glideinOf(ad *classad.ClassAd) (AnnexGlidein, annex.Job) {
	str := func(n string) string { v, _ := ad.EvaluateAttrString(n); return v }
	num := func(n string) int64 { v, _ := ad.EvaluateAttrInt(n); return v }
	g := AnnexGlidein{JobID: jobIDOf(ad), Queue: str("BatchQueue"), JobStatus: num("JobStatus"), Launcher: "server"}
	if q := num("QDate"); q > 0 {
		at := time.Unix(q, 0).UTC()
		g.SubmittedAt = &at
	}
	if mine, _ := ad.EvaluateAttrBool(annex.Marker); mine {
		g.AnnexName = str(annex.MarkerName)
		g.Cluster = str(annex.MarkerCluster)
		g.Kind = str(annex.MarkerKind)
	} else {
		g.Launcher = "site-app"
		g.AnnexName = str(annex.TapisMarkerName)
		g.Kind = annex.KindTapis
		g.Cluster = annex.ClusterID(annex.KindTapis, annex.TapisClusterOfOldGlidein(str(annex.TapisMarkerCluster)))
	}
	_, name := annex.ParseClusterID(g.Cluster)
	g.Title = name
	if tc := annex.TapisClusterByName(name); tc != nil && g.Kind == annex.KindTapis {
		g.Title = tc.Title
	}
	if g.Kind == annex.KindCE {
		g.Title = h.ceTitle(name)
	}
	j := annex.Job{
		Kind: g.Kind, ClusterTitle: g.Title, JobStatus: g.JobStatus, HoldReason: str("HoldReason"),
		HoldReasonCode: num("HoldReasonCode"), GridJobID: str("GridJobId"),
	}
	j.ExitCode, j.HasExitCode = ad.EvaluateAttrInt("ExitCode")
	if g.JobStatus == 5 {
		g.HoldReason = j.HoldReason
	}
	return g, j
}

func (h *Handler) listGlideins(w http.ResponseWriter, c *annexCaller) {
	constraint, err := scopeToActor(c.ctx, c.actor, annex.GlideinConstraint)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	schedd := h.scheddFor(c.ctx)
	ads, _, err := schedd.QueryWithOptions(c.ctx, constraint, &htcondor.QueryOptions{
		Projection: annexListProjection, Limit: annexListMax,
	})
	if err != nil {
		if isAuthenticationError(err) {
			h.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
			return
		}
		h.logger.Error(logging.DestinationHTTP, "Listing glideins failed", "owner", c.owner, "error", err)
		h.writeError(w, http.StatusBadGateway, "Could not list your glideins")
		return
	}
	out := AnnexGlideinList{Glideins: make([]AnnexGlidein, 0, len(ads))}
	reads := 0
	// The running glideins whose nodes can be looked for in the pool,
	// by the request id their slots carry.
	byNode := map[string]int{}
	for _, ad := range ads {
		g, j := h.glideinOf(ad)
		if req, _ := ad.EvaluateAttrString(annex.MarkerRequestID); req != "" && g.JobStatus == annexJobRunning {
			byNode[annex.NodeRequestID(req, adIntOf(ad, "ProcId"))] = len(out.Glideins)
		}
		if j.Failed() && reads < annexStderrReads {
			reads++
			errFile, _ := ad.EvaluateAttrString("Err")
			if errFile == "" {
				errFile = annex.StderrFile
			}
			jc, err := scopeToActor(c.ctx, c.actor, fmt.Sprintf("ClusterId == %d && ProcId == %d",
				adIntOf(ad, "ClusterId"), adIntOf(ad, "ProcId")))
			if err == nil {
				if text, err := h.readSandboxFile(c.ctx, jc, errFile, annexReadMax); err == nil {
					j.Error = annex.GlideinError(text)
					g.Error = j.Error
				}
			}
		}
		g.Message = annex.Status(j)
		out.Glideins = append(out.Glideins, g)
	}
	if machines, ok := h.annexNodesInPool(c.ctx, byNode); ok {
		for node, i := range byNode {
			m, joined := machines[node]
			out.Glideins[i].Joined = &joined
			out.Glideins[i].Machine = m
		}
	}
	slices.SortStableFunc(out.Glideins, func(a, b AnnexGlidein) int {
		if a.SubmittedAt != nil && b.SubmittedAt != nil && !a.SubmittedAt.Equal(*b.SubmittedAt) {
			return b.SubmittedAt.Compare(*a.SubmittedAt)
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	h.writeJSON(w, http.StatusOK, out)
}

// annexNodesInPool reads from the collector the glidein reports to, as
// the caller, which of nodes (hpc_annex_request_id values) have slots
// there, and the machine of each. ok is false when it could not tell.
func (h *Handler) annexNodesInPool(ctx context.Context, nodes map[string]int) (machines map[string]string, ok bool) {
	if len(nodes) == 0 || h.collector == nil {
		return nil, false
	}
	// A glidein joins the access point's annex collector when its schedd
	// lists one (feature:HPC_ANNEX), not the pool's: ask where it went.
	coll := h.collector
	if _, collectorHost, refusal := h.annexSchedd(ctx); refusal == nil {
		if pool, _ := annex.GlideinCollectors(collectorHost); pool != "" {
			if h.annexCollector != nil {
				coll = h.annexCollector(pool)
			} else {
				coll = htcondor.NewCollector(pool)
			}
		}
	}
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	// Request ids are [A-Za-z0-9._-], so no list separator or quote.
	constraint := "IsAnnex =?= true && stringListMember(hpc_annex_request_id, " + classadString(strings.Join(ids, ",")) + ")"
	qctx, cancel := context.WithTimeout(ctx, annexPoolTimeout)
	defer cancel()
	ads, _, err := coll.QueryAdsWithOptions(qctx, "StartdAd", constraint, &htcondor.QueryOptions{
		Limit: -1, Projection: []string{"hpc_annex_request_id", "Machine"},
	})
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Reading annex nodes from the collector failed", "error", err)
		return nil, false
	}
	machines = map[string]string{}
	for _, ad := range ads {
		id, _ := ad.EvaluateAttrString("hpc_annex_request_id")
		if _, want := nodes[id]; !want {
			continue
		}
		if m, _ := ad.EvaluateAttrString("Machine"); m != "" || machines[id] == "" {
			machines[id] = m
		}
	}
	return machines, true
}

func adIntOf(ad *classad.ClassAd, name string) int64 {
	v, _ := ad.EvaluateAttrInt(name)
	return v
}

// readSandboxFile reads one file, at most limit bytes, from the sandbox
// of the jobs constraint matches, as the context's caller.
func (h *Handler) readSandboxFile(ctx context.Context, constraint, name string, limit int64) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pr, pw := io.Pipe()
	done := h.scheddFor(ctx).ReceiveJobSandbox(ctx, constraint, pw)
	go func() {
		err := <-done
		_ = pw.CloseWithError(err)
	}()
	defer func() { _ = pr.Close() }()
	tr := tar.NewReader(pr)
	for {
		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", fmt.Errorf("%s is not in the sandbox", name)
			}
			return "", err
		}
		if hdr.Name != name && !strings.HasSuffix(hdr.Name, "/"+name) {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, limit))
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

// jobIDPattern is "cluster.proc".
var annexJobIDPattern = regexp.MustCompile(`^[0-9]{1,10}\.[0-9]{1,10}$`)

// removeGlidein removes, or clears, one of the caller's glideins, test
// jobs or account lookups.
func (h *Handler) removeGlidein(w http.ResponseWriter, c *annexCaller, id string) {
	if !annexJobIDPattern.MatchString(id) {
		h.writeError(w, http.StatusBadRequest, "A glidein is named by its job id, cluster.proc")
		return
	}
	cluster, proc, _ := parseJobID(id)
	constraint, err := scopeToActor(c.ctx, c.actor, fmt.Sprintf("ClusterId == %d && ProcId == %d && (%s || %s)",
		cluster, proc, annex.GlideinConstraint, annex.TestConstraint+" || "+annex.AccountConstraint))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	schedd := h.scheddFor(c.ctx)
	ads, _, err := schedd.QueryWithOptions(c.ctx, constraint, &htcondor.QueryOptions{Projection: []string{"ClusterId", "ProcId"}})
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "Could not find the glidein: "+err.Error())
		return
	}
	if len(ads) == 0 {
		h.writeError(w, http.StatusNotFound, "You have no glidein, annex test job or account lookup "+id)
		return
	}
	if _, err := schedd.RemoveJobs(c.ctx, constraint, "Removed through the annex API"); err != nil {
		if isAuthenticationError(err) {
			h.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
			return
		}
		h.writeError(w, http.StatusBadGateway, "Could not remove "+id+": "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- the test job ----

var annexTestProjection = []string{
	"ClusterId", "ProcId", "JobStatus", "HoldReason", "HoldReasonCode", "QDate", "RemoteHost", "TargetAnnexName",
	annex.MarkerCluster, annex.TapisMarkerCluster, "Out",
}

// annexTestJobs are the caller's test jobs, newest first.
func (h *Handler) annexTestJobs(c *annexCaller) ([]*classad.ClassAd, error) {
	constraint, err := scopeToActor(c.ctx, c.actor, annex.TestConstraint)
	if err != nil {
		return nil, err
	}
	ads, _, err := h.scheddFor(c.ctx).QueryWithOptions(c.ctx, constraint, &htcondor.QueryOptions{
		Projection: annexTestProjection, Limit: 50,
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(ads, func(a, b *classad.ClassAd) int {
		if d := adIntOf(b, "QDate") - adIntOf(a, "QDate"); d != 0 {
			return int(d)
		}
		return int(adIntOf(b, "ClusterId") - adIntOf(a, "ClusterId"))
	})
	return ads, nil
}

func (h *Handler) submitAnnexTest(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	var req AnnexTestRequest
	if !h.readAnnexJSON(w, r, &req) {
		return
	}
	target, refusal := h.findAnnexTarget(c, req.Cluster, "")
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	name := strings.TrimSpace(req.AnnexName)
	if name == "" {
		name = target.view.DefaultAnnexName
	}
	submitFile, err := annex.TestSubmitFile(name, target.view.ID, target.view.Arch)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	jobs, err := h.annexTestJobs(c)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "Could not list your test jobs: "+err.Error())
		return
	}
	for _, ad := range jobs {
		if st := adIntOf(ad, "JobStatus"); st != 3 && st != 4 {
			t := h.testJobView(c, ad)
			t.Existing = true
			h.writeJSON(w, http.StatusOK, t)
			return
		}
	}
	// Finished test jobs stay in the queue until their output is
	// fetched; a new test clears them.
	for _, ad := range jobs {
		if adIntOf(ad, "JobStatus") == 4 {
			h.removeAnnexCluster(c.ctx, c, int(adIntOf(ad, "ClusterId")), "a new test job replaces it")
		}
	}
	clusterID, procAds, err := h.submitJob(c.ctx, submitFile)
	if err != nil {
		h.writeSubmitFailure(c.ctx, w, err)
		return
	}
	if len(procAds) != 1 {
		h.writeError(w, http.StatusInternalServerError, "The test job was not submitted as one job")
		return
	}
	data, err := tarOf(spoolTarEntry{Name: annex.TestExecutableName, Mode: 0o755, Content: []byte(annex.TestScript)})
	if err == nil {
		err = h.scheddFor(c.ctx).SpoolJobFilesFromTar(c.ctx, procAds, bytes.NewReader(data))
	}
	if err != nil {
		h.removeAnnexCluster(c.ctx, c, clusterID, "its executable could not be sent")
		h.writeError(w, http.StatusBadGateway, "Could not send the test job its executable ("+err.Error()+"); it was removed")
		return
	}
	h.writeJSON(w, http.StatusCreated, AnnexTestJob{
		JobID: jobIDOf(procAds[0]), AnnexName: name, Cluster: target.view.ID, JobStatus: 1,
		Message: fmt.Sprintf("Test job %s is waiting for a glidein of annex %s on %s to take it", jobIDOf(procAds[0]),
			name, target.view.Title),
	})
}

// testJobView is a test job's state, with its output once it finished.
func (h *Handler) testJobView(c *annexCaller, ad *classad.ClassAd) AnnexTestJob {
	str := func(n string) string { v, _ := ad.EvaluateAttrString(n); return v }
	id := jobIDOf(ad)
	cluster := str(annex.MarkerCluster)
	if cluster == "" {
		cluster = annex.ClusterID(annex.KindTapis, annex.TapisClusterOfOldGlidein(str(annex.TapisMarkerCluster)))
	}
	_, title := annex.ParseClusterID(cluster)
	t := AnnexTestJob{JobID: id, AnnexName: str("TargetAnnexName"), Cluster: cluster, JobStatus: adIntOf(ad, "JobStatus")}
	switch t.JobStatus {
	case 1:
		t.Message = fmt.Sprintf("Test job %s is waiting for a glidein of annex %s on %s to take it", id, t.AnnexName, title)
	case 2:
		host := str("RemoteHost")
		if host == "" {
			host = "your annex"
		}
		t.Message = fmt.Sprintf("Test job %s is running on %s", id, host)
	case 3:
		t.Done, t.Message = true, fmt.Sprintf("Test job %s was removed", id)
	case 4:
		t.Done = true
		out := str("Out")
		if out == "" {
			out = annex.TestOutputFile
		}
		jc, err := scopeToActor(c.ctx, c.actor, fmt.Sprintf("ClusterId == %d && ProcId == %d",
			adIntOf(ad, "ClusterId"), adIntOf(ad, "ProcId")))
		var text string
		if err == nil {
			text, err = h.readSandboxFile(c.ctx, jc, out, annexReadMax)
		}
		if err != nil {
			t.Message = fmt.Sprintf("Test job %s finished, but its output could not be read: %v", id, err)
			break
		}
		t.Output = strings.TrimSpace(text)
		t.Message = fmt.Sprintf("Test job %s ran on your annex", id)
	case 5:
		if adIntOf(ad, "HoldReasonCode") == 16 {
			t.Message = fmt.Sprintf("Sending test job %s", id)
			break
		}
		reason := str("HoldReason")
		if reason == "" {
			reason = "no reason given"
		}
		t.Done, t.Message = true, fmt.Sprintf("Test job %s was held: %s", id, reason)
	default:
		t.Message = fmt.Sprintf("Test job %s is in state %d", id, t.JobStatus)
	}
	return t
}

func (h *Handler) followAnnexTest(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	want := r.URL.Query().Get("job")
	if want != "" && !annexJobIDPattern.MatchString(want) {
		h.writeError(w, http.StatusBadRequest, "job is a job id, cluster.proc")
		return
	}
	jobs, err := h.annexTestJobs(c)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "Could not list your test jobs: "+err.Error())
		return
	}
	for _, ad := range jobs {
		if want == "" || jobIDOf(ad) == want {
			h.writeJSON(w, http.StatusOK, h.testJobView(c, ad))
			return
		}
	}
	if want != "" {
		h.writeError(w, http.StatusNotFound, "You have no annex test job "+want)
		return
	}
	h.writeError(w, http.StatusNotFound, "You have no annex test job")
}
