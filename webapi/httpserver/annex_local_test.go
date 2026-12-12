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

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

// addHostCluster gives alice an agent cluster on host, whose agent
// found batchSystem ("" for none) and reported probes.
func (f *annexFixture) addHostCluster(t *testing.T, name, host, batchSystem string, probes map[string]string) {
	t.Helper()
	store := f.s.siteAgents()
	enroll, _ := json.Marshal(testReport(host, name))
	if _, err := store.bindGrant(t.Context(), "alice", name, "grant-alice-"+name, string(enroll), time.Now()); err != nil {
		t.Fatal(err)
	}
	row, err := store.get(t.Context(), "alice", name)
	if err != nil || row == nil {
		t.Fatalf("the cluster: %v %v", row, err)
	}
	report := siteagent.ProbeReport{
		GeneratedAt: time.Now(),
		Platform: siteagent.Platform{Host: host, User: "alice", OS: "linux", Arch: "amd64",
			BatchSystem: batchSystem, AgentVersion: "1.0.0"},
		Probes: map[string]siteagent.ProbeResult{},
	}
	for k, v := range probes {
		report.Probes[k] = siteagent.ProbeResult{OK: true, Data: json.RawMessage(v)}
	}
	raw, _ := json.Marshal(report)
	if err := store.saveProbe(t.Context(), row.ID, raw, batchSystem, time.Now()); err != nil {
		t.Fatal(err)
	}
}

var workstationProbes = map[string]string{
	"cpu":        `{"ncpu":32}`,
	"memory":     `{"total_kb":134217728}`,
	"gpu.nvidia": `{"devices":[{"index":0},{"index":1}]}`,
}

// A host whose agent runs jobs directly is offered as one queue, the
// host, which may run until removed.
func TestAnnexClusterOnALocalHost(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addHostCluster(t, "bench", "bench.example.edu", siteagent.BatchSystemLocal, workstationProbes)
	c := condorClusterOf(t, f, "agent:bench")
	if !c.Ready || c.DefaultQueue != "local" || len(c.Queues) != 1 || c.Agent.BatchSystem != "local" {
		t.Fatalf("cluster %+v", c)
	}
	q := c.Queues[0]
	if q.Name != "local" || !q.Indefinite || q.MaxNodes != 1 || q.Cores != 32 || q.MaxCores != 32 || q.MemoryMB != 131072 ||
		q.GPUs != 2 || q.MaxGPUs != 2 || !q.Default || !strings.Contains(q.Label, "bench") {
		t.Errorf("queue %+v", q)
	}
}

// A host with no batch system, and an agent not told to run jobs
// directly, is not ready, and says how to make it so.
func TestAnnexClusterWithNoBatchSystem(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addHostCluster(t, "box", "box.example.edu", "", workstationProbes)
	c := condorClusterOf(t, f, "agent:box")
	if c.Ready || !strings.Contains(c.NotReady, "found no batch system") || !strings.Contains(c.NotReady, "--batch-system local") {
		t.Fatalf("cluster %+v", c)
	}
	// One not probed for its cores yet is not ready either.
	f.addHostCluster(t, "new", "new.example.edu", siteagent.BatchSystemLocal, nil)
	if c := condorClusterOf(t, f, "agent:new"); c.Ready || !strings.Contains(c.NotReady, "cores of new.example.edu") {
		t.Fatalf("unprobed %+v", c)
	}
}

// A glidein on a local host may run until it is removed: no lifetime,
// no time limit, no idle limit.
func TestAnnexLaunchUntilRemoved(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addHostCluster(t, "bench", "bench.example.edu", siteagent.BatchSystemLocal, workstationProbes)
	alice := f.session(t, "alice", "users")
	resp := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:bench", Indefinite: true, Cores: 8, GPUs: 1})
	if !resp.Indefinite || resp.Hours != 0 || resp.Queue != "local" {
		t.Fatalf("response %+v", resp)
	}
	ad := submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	if ad == nil {
		t.Fatalf("no job %s", resp.JobIDs[0])
	}
	if _, ok := ad.Lookup("BatchRuntime"); ok {
		t.Error("a glidein that runs until removed has a time limit")
	}
	if _, ok := ad.Lookup("BatchProject"); ok {
		t.Error("a local glidein names an allocation")
	}
	// Its token is the longest the limit allows, and the agent keeps
	// it current: the job asks for its credential in the glidein's
	// token file, and the glidein stops once it has expired.
	if want := time.Now().Add(f.s.jobIDTokenMaxLifetimeOrDefault()); resp.TokenExpiresAt.Sub(want).Abs() > time.Minute {
		t.Errorf("token expires %v, want about %v", resp.TokenExpiresAt, want)
	}
	if !resp.TokenRenewed || annexAdStr(ad, "remote_SiteCredential") != annex.RenewedTokenFile ||
		annexAdStr(ad, "remote_SiteCredentialLevels") != strings.Join(resp.TokenScopes, " ") {
		t.Errorf("renewed %v, credential %q levels %q", resp.TokenRenewed, annexAdStr(ad, "remote_SiteCredential"),
			annexAdStr(ad, "remote_SiteCredentialLevels"))
	}
	if _, ok := glideinArgs(t, ad)["--renewed-token"]; !ok {
		t.Errorf("glidein args %v", glideinArgs(t, ad))
	}
	if got := annexAdStr(ad, "BatchQueue"); got != "local" {
		t.Errorf("BatchQueue = %q", got)
	}
	args := glideinArgs(t, ad)
	if _, ok := args["--lifetime"]; ok || args["--idle"] != "0" || args["--cpus"] != "8" || args["--gpus"] != "1" {
		t.Errorf("glidein args %v", args)
	}
	// Four of the host's 128 GB per core, of 32 cores.
	if got := annexAdNum(ad, "remote_RequestMemory"); got != 131072*8/32 {
		t.Errorf("memory %d", got)
	}

	// An idle limit still applies when asked for, and hours are a launch
	// like any other.
	resp = f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:bench", Indefinite: true, IdleMinutes: 30, AnnexName: "idle"})
	ad = submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	if args := glideinArgs(t, ad); args["--idle"] != "1800" {
		t.Errorf("glidein args %v", args)
	}
	resp = f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:bench", Hours: 3, AnnexName: "timed"})
	ad = submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	if resp.Indefinite || annexAdNum(ad, "BatchRuntime") != 3*3600 || glideinArgs(t, ad)["--lifetime"] != "10800" {
		t.Errorf("a timed launch: %+v", resp)
	}
	// Its token outlasts it, queue wait and all: not renewed.
	if _, ok := ad.Lookup("remote_SiteCredential"); ok || resp.TokenRenewed {
		t.Errorf("a timed launch's token is renewed")
	}
}

// A Slurm launch whose token cannot cover its queue wait as well as its
// hours is renewed. One on an HTCondor pool, or for an owner whose
// groups the GAHP's request cannot show, is not: it gets one token, as
// before.
func TestAnnexLaunchRenewedWhereItCanBe(t *testing.T) {
	t.Parallel()
	renewed := func(t *testing.T, f *annexFixture, req AnnexLaunchRequest) bool {
		t.Helper()
		resp := f.launch(t, f.session(t, "alice", "users"), req)
		ad := submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
		_, cred := ad.Lookup("remote_SiteCredential")
		_, arg := glideinArgs(t, ad)["--renewed-token"]
		if cred != resp.TokenRenewed || arg != resp.TokenRenewed {
			t.Errorf("renewed %v; credential %v, --renewed-token %v", resp.TokenRenewed, cred, arg)
		}
		return resp.TokenRenewed
	}
	short := newAnnexFixture(t, func(c *Config) { c.JobIDTokenMaxLifetime = 6 * time.Hour })
	short.addCondorCluster(t, "ap2002", ap2002Probe)
	if !renewed(t, short, AnnexLaunchRequest{Cluster: "agent:anvil", Hours: 4}) {
		t.Error("a Slurm launch past the limit with its queue wait is not renewed")
	}
	if renewed(t, short, AnnexLaunchRequest{Cluster: "agent:ap2002", Hours: 4, AnnexName: "pool"}) {
		t.Error("a launch on an HTCondor pool is renewed")
	}
	long := newAnnexFixture(t, nil)
	if renewed(t, long, AnnexLaunchRequest{Cluster: "agent:anvil", Hours: 4}) {
		t.Error("a launch its token covers is renewed")
	}
	grouped := newAnnexFixture(t, func(c *Config) { c.JobIDTokenGroups = "users" })
	grouped.addHostCluster(t, "bench", "bench.example.edu", siteagent.BatchSystemLocal, workstationProbes)
	if renewed(t, grouped, AnnexLaunchRequest{Cluster: "agent:bench", Indefinite: true}) {
		t.Error("renewed for an owner whose groups the GAHP cannot show")
	}
}

func TestAnnexLaunchUntilRemovedRefused(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addHostCluster(t, "bench", "bench.example.edu", siteagent.BatchSystemLocal, workstationProbes)
	f.addCondorCluster(t, "ap2002", ap2002Probe)
	alice := f.session(t, "alice", "users")
	for _, c := range []struct {
		req  AnnexLaunchRequest
		want string
	}{
		{AnnexLaunchRequest{Cluster: "agent:ap2002", Indefinite: true}, "cannot run until removed"},
		{AnnexLaunchRequest{Cluster: "agent:bench", Indefinite: true, Hours: 4}, "takes no hours"},
		{AnnexLaunchRequest{Cluster: "agent:bench", Project: "abc"}, "no allocations"},
		{AnnexLaunchRequest{Cluster: "agent:bench", Nodes: 2}, "from 1 to 1"},
		{AnnexLaunchRequest{Cluster: "agent:bench", Cores: 33}, "from 1 to 32"},
	} {
		if status, raw := f.do(t, alice, http.MethodPost, annexPath, c.req); status != http.StatusBadRequest ||
			!strings.Contains(string(raw), c.want) {
			t.Errorf("%+v: %d %s, want %q", c.req, status, raw, c.want)
		}
	}
}

// Only an agent launch on a local host may be indefinite.
func TestLaunchValidateIndefinite(t *testing.T) {
	t.Parallel()
	l := annex.Launch{Kind: annex.KindAgent, Cluster: "bench", Queue: "local", Nodes: 1, Cores: 1, Indefinite: true,
		AnnexName: "a", RequestID: "annex-1", Schedd: "ap.example.edu", CollectorHost: "cm.example.edu", Owner: "alice",
		BatchSystem: siteagent.BatchSystemLocal}
	if err := l.Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	slurm := l
	slurm.BatchSystem = siteagent.BatchSystemSlurm
	if err := slurm.Validate(); err == nil {
		t.Error("an indefinite Slurm glidein passed")
	}
	timed := l
	timed.Indefinite = false
	if err := timed.Validate(); err == nil {
		t.Error("a glidein with no hours and no idle limit passed")
	}
}

// A local host has no batch system to pass options to.
func TestAnnexCustomizeOnALocalHost(t *testing.T) {
	t.Parallel()
	c := annex.Customization{BatchArgs: "--qos=high"}
	if _, err := c.CheckFor(annex.KindAgent, siteagent.BatchSystemLocal); err == nil ||
		!strings.Contains(err.Error(), "no batch system") {
		t.Fatalf("batch args on a local host: %v", err)
	}
	c = annex.Customization{JobAttributes: map[string]string{"ProjectName": `"x"`}}
	if _, err := c.CheckFor(annex.KindAgent, siteagent.BatchSystemLocal); err != nil {
		t.Fatalf("job attributes on a local host: %v", err)
	}
}
