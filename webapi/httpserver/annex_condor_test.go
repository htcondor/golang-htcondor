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
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

// ap2002Probe is the agent's batch.htcondor report of a pool with
// x86_64 slots, some with GPUs, and a few aarch64 ones.
const ap2002Probe = `{"present":true,"version":"$CondorVersion: 25.0.1 $","slots":215,"slot_shapes":[
 {"arch":"X86_64","opsys":"LINUX","cpus":64,"memory_mb":257000,"disk_kb":400000000,"count":150},
 {"arch":"X86_64","opsys":"LINUX","cpus":128,"memory_mb":1031000,"disk_kb":800000000,"gpus":4,"gpu_type":"NVIDIA A100-SXM4-80GB","count":40},
 {"arch":"aarch64","opsys":"LINUX","cpus":72,"memory_mb":480000,"count":20},
 {"arch":"X86_64","opsys":"WINDOWS","cpus":8,"memory_mb":16000,"count":5}]}`

// addCondorCluster gives owner an agent cluster whose login node is an
// HTCondor access point.
func (f *annexFixture) addCondorCluster(t *testing.T, name, probe string) {
	t.Helper()
	f.addCondorClusterProbes(t, name, probe, nil)
}

// addCondorClusterProbes is addCondorCluster with more probe results.
func (f *annexFixture) addCondorClusterProbes(t *testing.T, name, probe string, more map[string]siteagent.ProbeResult) {
	owner := "alice"
	t.Helper()
	store := f.s.siteAgents()
	enroll, _ := json.Marshal(testReport("login1."+name+".example.edu", name))
	if _, err := store.bindGrant(t.Context(), owner, name, "grant-"+owner+"-"+name, string(enroll), time.Now()); err != nil {
		t.Fatal(err)
	}
	row, err := store.get(t.Context(), owner, name)
	if err != nil || row == nil {
		t.Fatalf("the cluster: %v %v", row, err)
	}
	report := siteagent.ProbeReport{
		GeneratedAt: time.Now(),
		Platform: siteagent.Platform{Host: "login1", User: owner, OS: "linux", Arch: "amd64",
			BatchSystem: siteagent.BatchSystemHTCondor, AgentVersion: "1.0.0"},
		Probes: map[string]siteagent.ProbeResult{"batch.htcondor": {OK: true, Data: json.RawMessage(probe)}},
	}
	maps.Copy(report.Probes, more)
	raw, _ := json.Marshal(report)
	if err := store.saveProbe(t.Context(), row.ID, raw, siteagent.BatchSystemHTCondor, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func condorClusterOf(t *testing.T, f *annexFixture, id string) AnnexCluster {
	t.Helper()
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	for _, c := range decodeAs[AnnexClusterList](t, raw).Clusters {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no %s in %s", id, raw)
	return AnnexCluster{}
}

// An agent cluster on an HTCondor access point is offered with a queue
// per architecture of its pool's Linux slots.
func TestAnnexClusterOnAnHTCondorPool(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addCondorCluster(t, "ap2002", ap2002Probe)
	c := condorClusterOf(t, f, "agent:ap2002")
	if !c.Ready || c.NotReady != "" || c.DefaultQueue != "x86_64" || c.Arch != "" || len(c.Accounts) != 0 ||
		c.Agent == nil || c.Agent.BatchSystem != "htcondor" || len(c.Queues) != 2 {
		t.Fatalf("cluster %+v", c)
	}
	x86, arm := c.Queues[0], c.Queues[1]
	if x86.Name != "x86_64" || x86.Arch != "X86_64" || !x86.Default || x86.Cores != 8 || x86.MaxCores != 128 ||
		x86.MaxGPUs != 4 || x86.MemoryMB != 257000*8/64 || x86.MaxHours != f.s.annexMaxHours() || x86.MaxNodes != annex.MaxNodes ||
		x86.GPUType != "NVIDIA A100-SXM4-80GB" || len(x86.Nodes) != 2 || x86.Available != "" || x86.MemoryUnrecorded {
		t.Errorf("x86_64 queue %+v", x86)
	}
	if !strings.HasPrefix(x86.Label, "x86_64: 190 slots, up to 128 cores and 1006 GB, up to 4 GPUs") {
		t.Errorf("x86_64 label %q", x86.Label)
	}
	if arm.Name != "aarch64" || arm.Arch != "aarch64" || arm.Default || arm.MaxNodes != 20 || arm.MaxGPUs != 0 {
		t.Errorf("aarch64 queue %+v", arm)
	}
}

// A pool whose slots are not reported yet is not ready, and says so;
// another batch system still has no annexes.
func TestAnnexClusterOnAnHTCondorPoolNotReady(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addCondorCluster(t, "empty", `{"present":true,"slots":0,"slot_shapes":[]}`)
	if c := condorClusterOf(t, f, "agent:empty"); c.Ready || !strings.Contains(c.NotReady, "slots of cluster empty's HTCondor pool") {
		t.Errorf("no slots: %+v", c)
	}
	if _, err := f.s.db.ExecContext(t.Context(), `UPDATE site_clusters SET batch_system = 'pbs' WHERE name = 'empty'`); err != nil {
		t.Fatal(err)
	}
	if c := condorClusterOf(t, f, "agent:empty"); c.Ready || c.NotReady != "Annexes need Slurm or HTCondor, or a host that runs jobs directly, and cluster empty runs pbs." {
		t.Errorf("pbs: %+v", c)
	}
}

// A launch on an HTCondor pool asks for cores, memory and GPUs of the
// slot, no allocation, and passes the extra submit lines on with \n
// between them.
func TestAnnexLaunchOnAnHTCondorPool(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addCondorCluster(t, "ap2002", ap2002Probe)
	alice := f.session(t, "alice", "users")
	resp := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:ap2002", GPUs: 1,
		Customize: &annex.Customization{BatchArgs: "+ProjectName = \"chtc\"\r\n\naccounting_group = group_physics\n"}})
	if resp.Customize == nil || resp.Customize.BatchArgs != "+ProjectName = \"chtc\"\naccounting_group = group_physics" {
		t.Fatalf("response %+v", resp)
	}
	ads := submittedAds(t, f.schedd.SubmittedJobs())
	ad := ads[resp.JobIDs[0]]
	if ad == nil {
		t.Fatalf("no job %s", resp.JobIDs[0])
	}
	for name, want := range map[string]string{
		"GridResource": "batch site", "remote_SiteCluster": "ap2002", "BatchQueue": "x86_64",
		"BatchExtraSubmitArgs": `+ProjectName = "chtc"\naccounting_group = group_physics`,
	} {
		if got := annexAdStr(ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, ok := ad.Lookup("BatchProject"); ok {
		t.Error("an HTCondor glidein names an allocation")
	}
	// Eight cores of the smallest slot with a GPU: 1031000 MB * 8/128.
	for name, want := range map[string]int64{"remote_RequestCpus": 8, "remote_RequestMemory": 64437, "remote_RequestGPUs": 1,
		"BatchRuntime": annex.DefaultHours * 3600} {
		if got := annexAdNum(ad, name); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if args := glideinArgs(t, ad); args["--cpus"] != "8" || args["--gpus"] != "1" {
		t.Errorf("glidein args %v", args)
	}

	for _, c := range []struct {
		req  AnnexLaunchRequest
		want string
	}{
		{AnnexLaunchRequest{Cluster: "agent:ap2002", Project: "abc123"}, "no allocations"},
		{AnnexLaunchRequest{Cluster: "agent:ap2002", Customize: &annex.Customization{BatchArgs: "--qos=high"}}, "not name = value"},
		{AnnexLaunchRequest{Cluster: "agent:ap2002", Customize: &annex.Customization{BatchArgs: "request_cpus = 64"}}, "the agent sets it"},
		{AnnexLaunchRequest{Cluster: "agent:ap2002", Queue: "aarch64", GPUs: 1}, "have no GPUs"},
	} {
		if status, raw := f.do(t, alice, http.MethodPost, annexPath, c.req); status != http.StatusBadRequest ||
			!strings.Contains(string(raw), c.want) {
			t.Errorf("%+v: %d %s, want %q", c.req, status, raw, c.want)
		}
	}
}

// Saving a customization holds batch_args to the cluster's batch
// system: submit lines on HTCondor, sbatch options on Slurm.
func TestAnnexCustomizeBatchArgsByBatchSystem(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addCondorCluster(t, "ap2002", ap2002Probe)
	alice := f.session(t, "alice", "users")
	for _, c := range []struct {
		cluster, args string
		want          int
		says          string
	}{
		{"agent:ap2002", "+ProjectName = \"chtc\"", http.StatusOK, `"batch_args":"+ProjectName = \"chtc\""`},
		{"agent:ap2002", "--qos=high", http.StatusBadRequest, "not name = value"},
		{"agent:ap2002", "+Foo = \"a\\b\"", http.StatusBadRequest, "cannot pass on"},
		{"agent:anvil", "+ProjectName = chtc", http.StatusBadRequest, "is not an option"},
		{"agent:anvil", "--qos=high", http.StatusOK, `"batch_args":"--qos=high"`},
	} {
		status, raw := f.do(t, alice, http.MethodPut, customizePath(c.cluster, ""), annex.Customization{BatchArgs: c.args})
		if status != c.want || !strings.Contains(string(raw), c.says) {
			t.Errorf("%s %q: %d %s, want %d %q", c.cluster, c.args, status, raw, c.want, c.says)
		}
	}
}

// A login node with Slurm as well, whose agent sends jobs to HTCondor
// (--batch-system htcondor), offers the pool's queues alone: not the
// partitions, their architectures or the Slurm accounts, and a launch
// names no allocation.
func TestAnnexHTCondorPoolOnALoginNodeWithSlurm(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addCondorClusterProbes(t, "mixed", ap2002Probe, map[string]siteagent.ProbeResult{
		"batch.slurm": {OK: true, Data: json.RawMessage(anvilProbe)},
		"batch.slurm.accounts": {OK: true,
			Data: json.RawMessage(`{"present":true,"default_account":"abc123","accounts":["abc123"]}`)},
		"batch.slurm.arch": {OK: true, Data: json.RawMessage(`{"partitions":[{"name":"shared","archs":["aarch64"]}]}`)},
	})
	c := condorClusterOf(t, f, "agent:mixed")
	names := make([]string, 0, len(c.Queues))
	for _, q := range c.Queues {
		names = append(names, q.Name)
	}
	if !c.Ready || strings.Join(names, ",") != "x86_64,aarch64" || c.DefaultQueue != "x86_64" ||
		c.DefaultAccount != "" || len(c.Accounts) != 0 || c.Arch != "" {
		t.Fatalf("cluster %+v (queues %v)", c, names)
	}
	resp := f.launch(t, f.session(t, "alice", "users"), AnnexLaunchRequest{Cluster: "agent:mixed"})
	ad := submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	if ad == nil || annexAdStr(ad, "BatchQueue") != "x86_64" {
		t.Fatalf("glidein %v", ad)
	}
	if _, ok := ad.Lookup("BatchProject"); ok {
		t.Error("the glidein names a Slurm allocation")
	}
}

// A probe that found the agent cannot use the schedd makes the cluster
// not ready, in the probe's words, slots or not.
func TestAnnexHTCondorPoolTheAgentCannotUse(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addCondorCluster(t, "noauth", `{"present":true,"not_ready":"cannot authenticate to the schedd at <127.0.0.1:9618>: FS failed",`+
		`"slots":1,"slot_shapes":[{"arch":"X86_64","opsys":"LINUX","cpus":8,"memory_mb":16000,"count":1}]}`)
	c := condorClusterOf(t, f, "agent:noauth")
	if c.Ready || c.NotReady != "The agent on cluster noauth cannot use its HTCondor: cannot authenticate to the schedd at <127.0.0.1:9618>: FS failed" {
		t.Fatalf("cluster %+v", c)
	}
}
