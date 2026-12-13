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

// Package annex is what the API server needs to launch an annex: a set
// of glideins, batch jobs on an HPC cluster that each start an HTCondor
// execute point attached directly to the user's own schedd, for that
// user's jobs only.
//
// It holds the glidein script, the glidein's and the test job's submit
// files, TACC's clusters, the HTCondor-CEs' settings, and how a
// glidein's state reads to a person.
// It does no I/O; the HTTP handlers in httpserver do. What it writes is
// what tapis-gahp's TACC Annex site app (siteapp/web/app.js) wrote, for
// the clusters of a Tapis connector and for a user's site-agent
// clusters both.
package annex

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Kinds of cluster.
const (
	// KindAgent is a cluster the user reaches through their site agent:
	// grid_resource = batch site.
	KindAgent = "agent"
	// KindTapis is one of TACC's clusters, reached through Tapis with the
	// user's token from a Tapis connector: grid_resource = batch tapis.
	KindTapis = "tapis"
	// KindCE is an HTCondor-CE the operator configured, reached through
	// the gridmanager with a SciToken this server signs for the user:
	// grid_resource = condor.
	KindCE = "ce"
)

// Names in the glidein's sandbox.
const (
	// ExecutableName is the glidein's executable.
	ExecutableName = "glidein.sh"
	// TokenFile is the IDTOKEN minted into the sandbox.
	TokenFile = "idtoken"
	// RenewedTokenFile is where the cluster's agent keeps a renewed
	// IDTOKEN, apart from TokenFile: its presence says renewal was
	// granted.
	RenewedTokenFile = "renewed.idtoken"
	// LogFile is HTCondor's logs, brought back when the glidein ends.
	LogFile = "glidein-logs.tar.gz"
	// StdoutFile and StderrFile are the glidein's output and error.
	StdoutFile = "glidein.out"
	StderrFile = "glidein.err"
)

// Job attributes that mark glideins and test jobs.
const (
	// Marker is set on every glidein this server launches, of either
	// kind; MarkerName, MarkerCluster and MarkerKind say which annex,
	// which cluster (a cluster ID, below) and which kind.
	Marker        = "SiteAnnex"
	MarkerName    = "SiteAnnexName"
	MarkerCluster = "SiteAnnexCluster"
	MarkerKind    = "SiteAnnexKind"
	// MarkerRequestID is the launch's request id; each node's slots
	// carry NodeRequestID of it as their hpc_annex_request_id.
	MarkerRequestID = "SiteAnnexRequestId"
	// TestMarker is set on a test job.
	TestMarker = "SiteAnnexTest"

	// The TACC Annex site app's markers. Its glideins ran on TACC's
	// clusters through Tapis; one without a cluster ran on Stampede3.
	TapisMarker        = "TapisAnnex"
	TapisMarkerName    = "TapisAnnexName"
	TapisMarkerCluster = "TapisAnnexCluster"
	TapisTestMarker    = "TapisAnnexTest"
	tapisFirstCluster  = "stampede3"
)

// GlideinConstraint matches the glideins of both markers.
var GlideinConstraint = "(" + Marker + " =?= true || " + TapisMarker + " =?= true)"

// TestConstraint matches the test jobs of both markers.
var TestConstraint = "(" + TestMarker + " =?= true || " + TapisTestMarker + " =?= true)"

// TokenScopes are the authorization levels a glidein's IDTOKEN needs at
// the access point: READ to find the schedd in the collector, WRITE for
// DIRECT_ATTACH, ADVERTISE_STARTD for the startd's ads and CCB.
var TokenScopes = []string{"READ", "WRITE", "ADVERTISE_STARTD"}

// Limits that are the annex's own, whatever the cluster allows.
const (
	// QueueWaitSeconds is how long a glidein may wait in the batch
	// queue before it first uses its token: the token covers it on top
	// of the glidein's hours, as far as the server's limit allows.
	QueueWaitSeconds = 3 * 24 * 3600
	// MaxNodes is the most glideins one launch makes.
	MaxNodes = 32
	// MaxIdleMinutes is the longest a glidein may sit unclaimed.
	MaxIdleMinutes = 1440
	// MaxHours is the longest a glidein may run on a partition that
	// sets no time limit.
	MaxHours = 7 * 24
	// MaxCores is the most cores a glidein may ask for on a cluster
	// whose node sizes are unknown.
	MaxCores = 4096
	// DefaultHours, DefaultIdleMinutes and DefaultNodes are what a
	// launch that names none gets; the TACC Annex site app's form had
	// the same.
	DefaultHours       = 4
	DefaultIdleMinutes = 10
	DefaultNodes       = 1
)

// Shapes of every value that goes into a submit file or the glidein's
// arguments: none can carry a quote, a space, a newline or a $ macro.
var (
	annexNamePattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	projectPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]{0,64}$`)
	queuePattern       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	tarballPattern     = regexp.MustCompile(`^(https?://[A-Za-z0-9._~:/?#@!&()*+,;=%-]+)?$`)
	scheddPattern      = regexp.MustCompile(`^[A-Za-z0-9._@:-]{1,255}$`)
	poolPattern        = regexp.MustCompile(`^[\[\]A-Za-z0-9._:<>?&=,-]+$`)
	ownerPattern       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	servicePattern     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	tenantPattern      = regexp.MustCompile(`^https://[A-Za-z0-9.-]{1,253}(:[0-9]{1,5})?$`)
	systemPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	requestIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	archPattern        = regexp.MustCompile(`^[A-Za-z0-9_]{0,32}$`)
	clusterPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	siteServerPattern  = regexp.MustCompile(`^(https?://[A-Za-z0-9._\[\]:-]{1,300}(/[A-Za-z0-9._~%/-]*)?)?$`)
	batchSystemPattern = regexp.MustCompile(`^[a-z]{1,16}$`)
	levelPattern       = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)
)

// ValidAnnexName reports whether name can name an annex.
func ValidAnnexName(name string) bool { return annexNamePattern.MatchString(name) }

// ValidProject reports whether p can be an allocation (empty is none).
func ValidProject(p string) bool { return projectPattern.MatchString(p) }

// ValidTarballURL reports whether u can be the glidein's tarball (empty
// is the default).
func ValidTarballURL(u string) bool { return tarballPattern.MatchString(u) }

// ValidClusterName reports whether name can be a cluster's name.
func ValidClusterName(name string) bool { return clusterPattern.MatchString(name) }

// ValidOwner reports whether owner can be passed to the glidein.
func ValidOwner(owner string) bool { return ownerPattern.MatchString(owner) }

// DefaultAnnexName is a launch's annex name when it names none:
// <cluster>-<owner>. One name per cluster, so a job's TargetAnnexName,
// and the test job, choose the cluster as well as the annex, and the
// glideins of two clusters (often of two architectures) are never one
// annex by accident.
func DefaultAnnexName(cluster, owner string) string {
	return cluster + "-" + owner
}

// ClusterID is how the API names a cluster: its kind and its name,
// "agent:anvil" or "tapis:stampede3", so a user's own cluster and one
// of TACC's may have the same name.
func ClusterID(kind, name string) string { return kind + ":" + name }

// ParseClusterID splits a cluster ID. A bare name has no kind.
func ParseClusterID(id string) (kind, name string) {
	if k, n, ok := strings.Cut(id, ":"); ok {
		return k, n
	}
	return "", id
}

// HTCondorArch is HTCondor's Arch for a Go GOARCH or a uname -m
// machine name, or "" when unknown.
func HTCondorArch(goarch string) string {
	switch goarch {
	case "amd64", "x86_64":
		return "X86_64"
	case "arm64", "aarch64":
		return "aarch64"
	case "ppc64le":
		return "ppc64le"
	}
	return ""
}

// Queue is a batch queue (a Slurm partition) as a launch sees it.
type Queue struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	// MaxHours is the longest a glidein may run there.
	MaxHours int `json:"max_hours"`
	// MaxNodes is the most glideins one launch may put there.
	MaxNodes int `json:"max_nodes"`
	// Cores is what a glidein asks for when the launch names none:
	// the whole of a typical node. MaxCores is the most it may ask.
	Cores    int `json:"cores"`
	MaxCores int `json:"max_cores"`
	// MemoryMB is the memory of the node Cores is from, as the batch
	// system records it; zero when it records none.
	MemoryMB int64 `json:"memory_mb,omitempty"`
	// MemoryUnrecorded is a queue whose nodes the batch system records
	// with 1 MB of memory: it does not track memory there.
	MemoryUnrecorded bool `json:"memory_unrecorded,omitempty"`
	// GPUs is the GPUs of the node Cores is from; MaxGPUs is the most
	// any node has, and the most a glidein may ask for. GPUType is the
	// kinds of GPU, as the batch system names them ("a100", or
	// "a100,v100"), when it says.
	GPUs    int    `json:"gpus,omitempty"`
	MaxGPUs int    `json:"max_gpus,omitempty"`
	GPUType string `json:"gpu_type,omitempty"`
	// WholeNode is a queue where a glidein gets the whole node, its cores
	// and GPUs, whatever it asks for.
	WholeNode bool `json:"whole_node,omitempty"`
	// GPUsNotAdvertised is a queue whose GPUs the glidein does not offer
	// to jobs: a job that requests GPUs does not match there, though a
	// job that runs there may use them.
	GPUsNotAdvertised bool `json:"gpus_not_advertised,omitempty"`
	// Nodes are the kinds of node, when known.
	Nodes []NodeSize `json:"nodes,omitempty"`
	// Default is the batch system's default queue.
	Default bool `json:"default,omitempty"`
	// Available is the batch system's word for the queue's state
	// ("up"), when it says.
	Available string `json:"available,omitempty"`
	// Arch is the HTCondor Arch of the queue's nodes, when they share
	// one and it is known.
	Arch string `json:"arch,omitempty"`
	// Indefinite is a queue with no time limit, where a launch may keep
	// its glideins running until they are removed (Launch.Indefinite).
	Indefinite bool `json:"indefinite,omitempty"`
}

// NodeSize is one kind of node in a queue.
type NodeSize struct {
	Count    int    `json:"count"`
	CPUs     int    `json:"cpus"`
	MemoryMB int64  `json:"memory_mb"`
	Gres     string `json:"gres,omitempty"`
	// GPUs and GPUType are what Gres says of the node's GPUs.
	GPUs    int    `json:"gpus,omitempty"`
	GPUType string `json:"gpu_type,omitempty"`
}

// TapisCluster is one of TACC's clusters: the public Tapis system the
// user's own is copied from, HTCondor's Arch for its nodes, and its
// queues. Queue limits are those of the Tapis system, which Tapis
// enforces: Cores is its maxCoresPerNode (the glidein takes the whole
// node whatever it asks for), MaxHours its maxMinutes, and MaxNodes its
// maxJobsPerUser, a cap on nodes since each node is one job. GPUs are
// those of each node, which come with it.
type TapisCluster struct {
	Name   string
	Title  string
	From   string
	Arch   string
	Queue  string
	Queues []Queue
}

// TapisClusters are TACC's clusters, as the TACC Annex site app has
// them.
var TapisClusters = []TapisCluster{
	{
		Name: "stampede3", Title: "Stampede3", From: "stampede3-tapis", Arch: "X86_64", Queue: "skx",
		Queues: []Queue{
			{Name: "skx", Cores: 48, MaxHours: 24, MaxNodes: 20, Label: "skx: Skylake, 48 cores"},
			{Name: "skx-dev", Cores: 48, MaxHours: 2, MaxNodes: 3, Label: "skx-dev: Skylake, 48 cores, at most 2 hours, starts quickly"},
			{Name: "icx", Cores: 80, MaxHours: 24, MaxNodes: 20, Label: "icx: Ice Lake, 80 cores"},
			{Name: "spr", Cores: 112, MaxHours: 24, MaxNodes: 36, Label: "spr: Sapphire Rapids, 112 cores"},
			// The glidein finds NVIDIA GPUs only: pvc's Intel GPUs are
			// there for a job to use, but no job matches them.
			{Name: "pvc", Cores: 96, MaxHours: 48, MaxNodes: 4, GPUs: 4, GPUType: "Intel Max 1550", GPUsNotAdvertised: true,
				Label: "pvc: 96 cores and 4 Intel GPUs"},
		},
	},
	{
		Name: "vista", Title: "Vista", From: "vista-tapis", Arch: "aarch64", Queue: "gh",
		Queues: []Queue{
			{Name: "gh", Cores: 72, MaxHours: 48, MaxNodes: 20, GPUs: 1, GPUType: "H100",
				Label: "gh: Grace Hopper, 72 Arm cores and an NVIDIA GPU"},
			{Name: "gh-dev", Cores: 16, MaxHours: 2, MaxNodes: 60, GPUs: 1, GPUType: "H100",
				Label: "gh-dev: Grace Hopper, an NVIDIA GPU, at most 2 hours, starts quickly"},
			{Name: "gg", Cores: 144, MaxHours: 48, MaxNodes: 20, Label: "gg: Grace Grace, 144 Arm cores"},
		},
	},
}

func init() {
	// A Tapis queue's cores are its maxCoresPerNode: also the most a
	// launch may ask for. Nodes per launch are capped at MaxNodes.
	for i := range TapisClusters {
		for j := range TapisClusters[i].Queues {
			q := &TapisClusters[i].Queues[j]
			q.MaxCores = q.Cores
			q.MaxGPUs = q.GPUs
			q.WholeNode = true
			q.MaxNodes = min(q.MaxNodes, MaxNodes)
			q.Default = q.Name == TapisClusters[i].Queue
			// Tapis asks Slurm for 1 MB: Vista's Slurm records its
			// nodes so, and the glidein takes the whole node anyway.
			q.MemoryUnrecorded = true
		}
	}
}

// TapisClusterByName is one of TapisClusters, or nil.
func TapisClusterByName(name string) *TapisCluster {
	for i := range TapisClusters {
		if TapisClusters[i].Name == name {
			return &TapisClusters[i]
		}
	}
	return nil
}

// DefaultTapisTenant is TACC's Tapis tenant.
const DefaultTapisTenant = "https://tacc.tapis.io"

// TapisTenantOf is the Tapis tenant a connector's token URL is at
// (https://tacc.tapis.io/v3/oauth2/tokens), or DefaultTapisTenant.
func TapisTenantOf(tokenURL string) string {
	u := strings.TrimSpace(tokenURL)
	rest, ok := strings.CutPrefix(u, "https://")
	if !ok {
		return DefaultTapisTenant
	}
	host, _, _ := strings.Cut(rest, "/")
	tenant := "https://" + host
	if !tenantPattern.MatchString(tenant) {
		return DefaultTapisTenant
	}
	return tenant
}

// Collectors is the schedd's CollectorHost as a list: a schedd
// advertises its collectors space- or comma-separated.
func Collectors(collectorHost string) []string {
	return strings.FieldsFunc(collectorHost, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
}

var annexCollectorSock = regexp.MustCompile(`[?&]sock=ap_collector(&|>|$)`)

// CollectorOf is the access point's annex collector among the
// schedd's collectors, or "". HTCondor's feature:HPC_ANNEX adds it
// (ANNEX_COLLECTOR) to the collectors its schedd reports to, and always
// names it with ?sock=ap_collector.
func CollectorOf(collectorHost string) string {
	for _, c := range Collectors(collectorHost) {
		if annexCollectorSock.MatchString(c) {
			return c
		}
	}
	return ""
}

// GlideinCollectors are the glidein's --pool and --ccb. An annex
// collector accepts the glidein's token, so it is both; without one,
// the glidein uses all of the schedd's collectors and no --ccb (it
// defaults to the pool).
func GlideinCollectors(collectorHost string) (pool, ccb string) {
	if c := CollectorOf(collectorHost); c != "" {
		return c, c
	}
	return strings.Join(Collectors(collectorHost), ","), ""
}

// Launch is everything a glidein's submit file says.
type Launch struct {
	Kind string
	// Cluster is the cluster's name; ClusterID its ID.
	Cluster   string
	ClusterID string
	// Title is the cluster's name for people ("Stampede3").
	Title string

	Queue   string
	Project string
	// BatchSystem is an agent cluster's batch system, as the agent found
	// it: siteagent.BatchSystemHTCondor, or "" or slurm for Slurm.
	BatchSystem string
	Nodes       int
	Hours       int
	// IdleMinutes is how long a glidein stays up with no claim.
	IdleMinutes int
	// Indefinite glideins run until they are removed: no lifetime, no
	// time limit in the batch system, and no idle limit when IdleMinutes
	// is zero. Only an agent cluster that runs jobs on its own host
	// (siteagent.BatchSystemLocal) has none to impose.
	Indefinite bool
	// RenewedLevels, when set, has the cluster's agent keep the
	// glidein's token current with these levels, in RenewedTokenFile,
	// while it is queued or running (the job's SiteCredential), and the
	// glidein stop once that has expired with no new one. Asked as
	// optional: where the server refuses it when the GAHP creates the
	// job, there is no such file and the glidein keeps TokenFile. Agent
	// clusters only, and not those that send jobs to an HTCondor pool.
	RenewedLevels []string
	// Cores is what each glidein asks the batch system for.
	Cores int
	// GPUs is what each glidein asks the batch system for, on one node.
	// An agent glidein offers these and no others; a Tapis glidein has
	// the whole node and finds its GPUs itself.
	GPUs int
	// MemoryMB is what each glidein asks the batch system for; zero or
	// one is the whole node where memory is not recorded. GlideinMemoryMB
	// is what the glidein offers to jobs, zero for the node's own.
	MemoryMB        int64
	GlideinCPUs     int
	GlideinMemoryMB int64

	AnnexName     string
	RequireTarget bool
	TarballURL    string
	// RequestID is the slots' hpc_annex_request_id.
	RequestID string

	// Schedd is the schedd's Name; CollectorHost its collectors.
	Schedd        string
	CollectorHost string
	// Owner is the job owner the glidein runs jobs for.
	Owner string
	// SiteServer is this server's public base URL, which an agent
	// glidein names as its SiteServer; empty names none.
	SiteServer string

	// CE only: the CE's schedd name and its collector, host:port.
	CESchedd    string
	CECollector string

	// Tapis only: the tenant, the credd service the token is in, the
	// public system to copy, and the $SCRATCH to make the user's system
	// with (empty lets Tapis find it).
	TapisTenant    string
	CreddService   string
	TapisFrom      string
	TapisSetupRoot string

	// Customize is the user's own additions: checked by Validate, as
	// Customization.Check leaves them.
	Customize Customization
}

// Validate checks every value against its shape. The handler checks
// them against the cluster's limits; this is the last word on what can
// go into a submit file.
func (l *Launch) Validate() error {
	pool, ccb := GlideinCollectors(l.CollectorHost)
	type check struct {
		ok   bool
		what string
	}
	checks := []check{
		{l.Kind == KindAgent || l.Kind == KindTapis || l.Kind == KindCE, "kind " + strconv.Quote(l.Kind)},
		{clusterPattern.MatchString(l.Cluster), "cluster " + strconv.Quote(l.Cluster)},
		{queuePattern.MatchString(l.Queue), "queue " + strconv.Quote(l.Queue)},
		{projectPattern.MatchString(l.Project), "allocation " + strconv.Quote(l.Project)},
		{l.Nodes >= 1 && l.Nodes <= MaxNodes, fmt.Sprintf("nodes %d", l.Nodes)},
		{(l.Indefinite && l.Hours == 0) || (!l.Indefinite && l.Hours >= 1 && l.Hours <= MaxHours), fmt.Sprintf("hours %d", l.Hours)},
		{(l.Indefinite && l.IdleMinutes == 0) || (l.IdleMinutes >= 1 && l.IdleMinutes <= MaxIdleMinutes),
			fmt.Sprintf("idle minutes %d", l.IdleMinutes)},
		{!l.Indefinite || (l.Kind == KindAgent && l.BatchSystem == siteagent.BatchSystemLocal),
			"indefinite run on a batch system with time limits"},
		{len(l.RenewedLevels) == 0 || (l.Kind == KindAgent && l.BatchSystem != siteagent.BatchSystemHTCondor),
			"renewed token on a cluster whose agent cannot renew it"},
		{!slices.ContainsFunc(l.RenewedLevels, func(s string) bool { return !levelPattern.MatchString(s) }),
			"renewed token levels " + strings.Join(l.RenewedLevels, " ")},
		{l.Cores >= 1 && l.Cores <= MaxCores, fmt.Sprintf("cores %d", l.Cores)},
		{l.GPUs >= 0 && l.GPUs <= MaxGPUs, fmt.Sprintf("GPUs %d", l.GPUs)},
		{l.MemoryMB >= 0 && l.GlideinMemoryMB >= 0 && l.GlideinCPUs >= 0, "memory or cores"},
		{annexNamePattern.MatchString(l.AnnexName), "annex name " + strconv.Quote(l.AnnexName)},
		{tarballPattern.MatchString(l.TarballURL), "tarball URL " + strconv.Quote(l.TarballURL)},
		{requestIDPattern.MatchString(l.RequestID), "request id " + strconv.Quote(l.RequestID)},
		{scheddPattern.MatchString(l.Schedd), "schedd name " + strconv.Quote(l.Schedd)},
		{poolPattern.MatchString(pool), "collector " + strconv.Quote(pool)},
		{ccb == "" || poolPattern.MatchString(ccb), "CCB " + strconv.Quote(ccb)},
		{ownerPattern.MatchString(l.Owner), "owner " + strconv.Quote(l.Owner)},
		{siteServerPattern.MatchString(l.SiteServer), "server URL " + strconv.Quote(l.SiteServer)},
	}
	condor := l.BatchSystem == siteagent.BatchSystemHTCondor
	checks = append(checks,
		check{l.BatchSystem == "" || (l.Kind == KindAgent && batchSystemPattern.MatchString(l.BatchSystem)),
			"batch system " + strconv.Quote(l.BatchSystem)},
		check{!condor || l.Project == "", "allocation " + strconv.Quote(l.Project) + " on an HTCondor pool"})
	if l.Kind == KindTapis {
		checks = append(checks,
			check{tenantPattern.MatchString(l.TapisTenant), "Tapis tenant " + strconv.Quote(l.TapisTenant)},
			check{servicePattern.MatchString(l.CreddService), "credd service " + strconv.Quote(l.CreddService)},
			check{systemPattern.MatchString(l.TapisFrom), "Tapis system " + strconv.Quote(l.TapisFrom)},
			check{ValidScratch(l.TapisSetupRoot), "$SCRATCH directory " + strconv.Quote(l.TapisSetupRoot)})
	} else {
		checks = append(checks, check{l.TapisSetupRoot == "", "$SCRATCH directory " + strconv.Quote(l.TapisSetupRoot)})
	}
	if l.Kind == KindCE {
		// A CE routes the glidein to a batch system of its choosing:
		// no allocation and no GPUs to ask it for.
		checks = append(checks,
			check{scheddPattern.MatchString(l.CESchedd), "CE schedd " + strconv.Quote(l.CESchedd)},
			check{ceCollectorPattern.MatchString(l.CECollector), "CE collector " + strconv.Quote(l.CECollector)},
			check{l.Project == "", "allocation " + strconv.Quote(l.Project) + " on a CE"},
			check{l.GPUs == 0, fmt.Sprintf("GPUs %d on a CE", l.GPUs)})
	} else {
		checks = append(checks, check{l.CESchedd == "" && l.CECollector == "", "CE schedd or collector"})
	}
	for _, c := range checks {
		if !c.ok {
			return fmt.Errorf("the %s cannot be passed to a glidein", c.what)
		}
	}
	checked, err := l.Customize.CheckFor(l.Kind, l.BatchSystem)
	if err != nil {
		return err
	}
	if !customizationEqual(checked, l.Customize) {
		return errors.New("the customization was not checked")
	}
	return nil
}

func customizationEqual(a, b Customization) bool {
	return maps.Equal(a.JobAttributes, b.JobAttributes) && a.BatchArgs == b.BatchArgs && a.ExecuteConfig == b.ExecuteConfig
}

// arg is one argument of arguments = "..." (the new syntax): single
// quotes group it. Every value was shape-checked, so none holds a quote.
func arg(v string) string { return "'" + v + "'" }

// NodeRequestID is the hpc_annex_request_id of the slots of proc proc
// of the launch whose request id is requestID.
func NodeRequestID(requestID string, proc int64) string {
	return requestID + "." + strconv.FormatInt(proc, 10)
}

// adString is a ClassAd string literal.
func adString(v string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`) + `"`
}

// Arguments are the glidein's arguments.
func (l *Launch) Arguments() []string {
	pool, ccb := GlideinCollectors(l.CollectorHost)
	args := []string{
		"--schedd", arg(l.Schedd),
		// An annex collector knows the schedd too, as HTCondor's own
		// annex assumes (ANNEX_COLLECTOR).
		"--pool", arg(pool),
		"--owner", arg(l.Owner),
		"--token", TokenFile,
		"--annex-name", arg(l.AnnexName),
		// One request id per node: the job's own proc, so a slot in the
		// pool names the glidein job it came from (NodeRequestID).
		"--request-id", arg(l.RequestID + ".$(Process)"),
		"--idle", strconv.Itoa(l.IdleMinutes * 60),
	}
	if !l.Indefinite {
		args = append(args, "--lifetime", strconv.Itoa(l.Hours*3600))
	}
	if ccb != "" {
		args = append(args, "--ccb", arg(ccb))
	}
	if l.GlideinCPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(l.GlideinCPUs))
	}
	if l.GlideinMemoryMB > 0 {
		args = append(args, "--memory", strconv.FormatInt(l.GlideinMemoryMB, 10))
	}
	if l.Kind == KindAgent || l.Kind == KindCE {
		// The batch system gives the glidein these GPUs and no others,
		// even on a node that has more; zero is none.
		args = append(args, "--gpus", strconv.Itoa(l.GPUs))
	}
	if l.TarballURL != "" {
		args = append(args, "--tarball-url", arg(l.TarballURL))
	}
	if l.RequireTarget {
		args = append(args, "--require-target")
	}
	if len(l.RenewedLevels) > 0 {
		args = append(args, "--renewed-token", RenewedTokenFile)
	}
	if l.Customize.ExecuteConfig != "" {
		args = append(args, "--config", ConfigFile)
	}
	return args
}

// SubmitFile is the glidein's submit file: one job per node. Validate
// first.
func (l *Launch) SubmitFile() (string, error) {
	if err := l.Validate(); err != nil {
		return "", err
	}
	if l.Kind == KindCE {
		return l.ceSubmitFile()
	}
	lines := []string{"# An annex glidein on " + l.Title + ", from the HTCondor API server.", "universe = grid"}
	if l.Kind == KindTapis {
		lines = append(lines, "grid_resource = batch tapis")
	} else {
		lines = append(lines, "grid_resource = batch site")
		if l.SiteServer != "" {
			lines = append(lines, "+remote_SiteServer = "+adString(l.SiteServer))
		}
		lines = append(lines, "+remote_SiteCluster = "+adString(l.Cluster))
		if len(l.RenewedLevels) > 0 {
			lines = append(lines, "+remote_SiteCredential = "+adString(RenewedTokenFile),
				"+remote_SiteCredentialLevels = "+adString(strings.Join(l.RenewedLevels, " ")),
				"+remote_SiteCredentialOptional = true")
		}
	}
	inputs := TokenFile
	if l.Customize.ExecuteConfig != "" {
		inputs += ", " + ConfigFile
	}
	lines = append(lines,
		"executable = "+ExecutableName,
		`arguments = "`+strings.Join(l.Arguments(), " ")+`"`,
		"transfer_input_files = "+inputs,
		"transfer_output_files = "+LogFile,
		"output = "+StdoutFile,
		"error = "+StderrFile,
		"log = glidein.log",
		"batch_name = "+l.AnnexName,
		"batch_queue = "+l.Queue,
	)
	if !l.Indefinite {
		lines = append(lines, "batch_runtime = "+strconv.Itoa(l.Hours*3600))
	}
	if l.Project != "" {
		lines = append(lines, "batch_project = "+l.Project)
	}
	condor := l.BatchSystem == siteagent.BatchSystemHTCondor
	switch {
	case l.Customize.BatchArgs != "" && condor:
		// HTCondor submit lines, \n between them, as siteagent_gahp
		// splits BatchExtraSubmitArgs; checked to hold no backslash.
		lines = append(lines, "batch_extra_submit_args = "+strings.ReplaceAll(l.Customize.BatchArgs, "\n", `\n`))
	case l.Customize.BatchArgs != "":
		// siteagent_gahp's sbatch options (BatchExtraSubmitArgs).
		lines = append(lines, "batch_extra_submit_args = "+l.Customize.BatchArgs)
	}
	memory := l.MemoryMB
	if memory <= 0 && !condor {
		// Slurm's --mem. Where memory is not recorded (Vista records its
		// nodes as 1 MB, and refuses more) the glidein takes the whole
		// node whatever this asks.
		memory = 1
	}
	lines = append(lines, "+remote_RequestCpus = "+strconv.Itoa(l.Cores))
	if memory > 0 {
		// An HTCondor pool with no memory to go on gets its own default.
		lines = append(lines, "+remote_RequestMemory = "+strconv.FormatInt(memory, 10))
	}
	if l.GPUs > 0 {
		lines = append(lines, "+remote_RequestGPUs = "+strconv.Itoa(l.GPUs))
	}
	if l.Kind == KindTapis {
		lines = append(lines,
			"+remote_TapisBaseUrl = "+adString(l.TapisTenant),
			"+remote_TapisCreddService = "+adString(l.CreddService),
			"+remote_TapisSetupFrom = "+adString(l.TapisFrom),
		)
		if l.TapisSetupRoot != "" {
			lines = append(lines, "+remote_TapisSetupRoot = "+adString(l.TapisSetupRoot))
		}
	}
	return joinSubmit(append(lines, l.closingLines()...))
}

// closingLines end every glidein's submit file: the user's own
// attributes, none of which is one the file sets, the markers, and one
// job per node.
func (l *Launch) closingLines() []string {
	lines := attributeLines(l.Customize.JobAttributes)
	return append(lines,
		"+"+Marker+" = true",
		"+"+MarkerName+" = "+adString(l.AnnexName),
		"+"+MarkerCluster+" = "+adString(l.ClusterID),
		"+"+MarkerKind+" = "+adString(l.Kind),
		"+"+MarkerRequestID+" = "+adString(l.RequestID),
		"queue "+strconv.Itoa(l.Nodes),
		"",
	)
}

// joinSubmit is a submit file of lines, refused when a line ends with
// a backslash: submit would join the next line to it.
func joinSubmit(lines []string) (string, error) {
	for _, line := range lines {
		if strings.HasSuffix(line, `\`) {
			return "", fmt.Errorf("the submit file line %q ends with a backslash", line)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// TestScript is the test job's executable: it reports where it ran and
// the slot it had.
const TestScript = `#!/bin/sh
# A test job for an annex, from the HTCondor API server.
echo "Ran on $(hostname -f 2>/dev/null || hostname) ($(uname -m)) as $(id -un) at $(date -u +%Y-%m-%dT%H:%M:%SZ)."
echo "The node has $(nproc 2>/dev/null || echo some) cores."
if command -v nvidia-smi >/dev/null 2>&1; then
    nvidia-smi -L 2>/dev/null
fi
if [ -r "${_CONDOR_MACHINE_AD:-}" ]; then
    grep -i -E '^(AnnexName|Arch|Cpus|GPUs|DetectedGPUs|TotalGPUs|Memory) ' "$_CONDOR_MACHINE_AD"
fi
exit 0
`

// Test job file names.
const (
	TestExecutableName = "annex-test.sh"
	TestOutputFile     = "annex-test.out"
)

// TestSubmitFile is a one-core job only the annex named annexName, on
// nodes of arch, can run. It names an Arch, which also stops submit
// from adding the access point's own; an unknown arch only requires
// that the slot has one.
func TestSubmitFile(annexName, clusterID, arch string) (string, error) {
	if !annexNamePattern.MatchString(annexName) {
		return "", fmt.Errorf("the annex name %q is not valid", annexName)
	}
	if !archPattern.MatchString(arch) {
		return "", fmt.Errorf("the architecture %q is not valid", arch)
	}
	archClause := "TARGET.Arch =!= undefined"
	if arch != "" {
		archClause = "TARGET.Arch == " + adString(arch)
	}
	return strings.Join([]string{
		"# A test job for annex " + annexName + ", from the HTCondor API server.",
		"universe = vanilla",
		"executable = " + TestExecutableName,
		"output = " + TestOutputFile,
		"error = annex-test.err",
		"log = annex-test.log",
		"request_cpus = 1",
		"request_memory = 128MB",
		"request_disk = 64MB",
		"+" + TestMarker + " = true",
		"+TargetAnnexName = " + adString(annexName),
		"+" + MarkerCluster + " = " + adString(clusterID),
		// Also for an access point without HTCondor's annex job transform.
		// Glideins are Linux; naming OpSys also keeps submit from adding
		// the server's own.
		"requirements = TARGET.AnnexName =?= " + adString(annexName) + " && " + archClause + ` && TARGET.OpSys == "LINUX"`,
		"batch_name = annex-test",
		"queue",
		"",
	}, "\n"), nil
}

// GlideinError is why a glidein failed, from its stderr: its last ERROR
// line, or its last line, at most 300 characters.
func GlideinError(stderr string) string {
	var lines []string
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	line := ""
	for _, l := range lines {
		if _, after, ok := strings.Cut(l, " ERROR: "); ok {
			line = after
		}
	}
	if line == "" && len(lines) > 0 {
		line = lines[len(lines)-1]
	}
	if r := []rune(line); len(r) > 300 {
		line = string(r[:300]) + "…"
	}
	return line
}

// Job is what a status message is made from.
type Job struct {
	Kind           string
	ClusterTitle   string
	JobStatus      int64
	ExitCode       int64
	HasExitCode    bool
	HoldReason     string
	HoldReasonCode int64
	GridJobID      string
	// Error is GlideinError of its stderr, for a failed glidein.
	Error string
}

// Failed reports whether the glidein ended with a non-zero exit.
func (j Job) Failed() bool {
	return j.JobStatus == 4 && j.HasExitCode && j.ExitCode != 0
}

// Status is a glidein's state in words, as the TACC Annex site app put
// it.
func Status(j Job) string {
	where := j.ClusterTitle
	switch j.JobStatus {
	case 1:
		if j.GridJobID != "" {
			return "In " + where + "’s queue"
		}
		if j.Kind == KindTapis {
			return "Setting up TACC and submitting"
		}
		return "Submitting to " + where
	case 2:
		return "Running on " + where
	case 3:
		return "Being removed"
	case 4:
		if !j.Failed() {
			return "Finished"
		}
		msg := fmt.Sprintf("Glidein failed (exit %d)", j.ExitCode)
		if j.Error != "" {
			msg += ": " + j.Error
		}
		return msg
	case 5:
		if j.HoldReasonCode == 16 {
			return "Uploading the glidein"
		}
		r := j.HoldReason
		if r == "" {
			r = "no reason given"
		}
		switch {
		case strings.Contains(r, "log in once over SSH"):
			return "Stopped: log in to " + where + " over SSH once, then remove this and launch again. (" + r + ")"
		case strings.Contains(r, "asking Tapis for your $SCRATCH"):
			return "Stopped: your $SCRATCH on " + where + " could not be found. Run echo $SCRATCH on a login node, " +
				"then remove this and launch again. (" + r + ")"
		}
		return "Stopped: " + r
	case 6:
		return "Copying logs back"
	case 7:
		return "Suspended"
	}
	return "Unknown"
}

// TapisClusterOfOldGlidein is the cluster of a site app glidein, by its
// TapisAnnexCluster: Stampede3 when it names none.
func TapisClusterOfOldGlidein(name string) string {
	if name == "" {
		return tapisFirstCluster
	}
	return name
}

// SlurmMinutes reads a Slurm time limit ("2-00:00:00", "48:00:00",
// "30", "infinite"): the minutes, whether it is unlimited, and whether
// it could be read.
func SlurmMinutes(s string) (minutes int, unlimited, ok bool) {
	s = strings.TrimSpace(strings.ToLower(s))
	switch s {
	case "infinite", "unlimited":
		return 0, true, true
	case "", "n/a", "none":
		return 0, false, false
	}
	days := 0
	if d, rest, found := strings.Cut(s, "-"); found {
		n, err := strconv.Atoi(d)
		if err != nil || n < 0 {
			return 0, false, false
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return 0, false, false
		}
		nums[i] = n
	}
	var h, m int
	switch {
	case days > 0 && len(nums) == 1: // D-HH
		h = nums[0]
	case days > 0 && len(nums) >= 2: // D-HH:MM[:SS]
		h, m = nums[0], nums[1]
	case len(nums) == 1: // MM
		m = nums[0]
	case len(nums) == 2: // MM:SS
		m = nums[0]
	case len(nums) == 3: // HH:MM:SS
		h, m = nums[0], nums[1]
	default:
		return 0, false, false
	}
	return days*24*60 + h*60 + m, false, true
}
