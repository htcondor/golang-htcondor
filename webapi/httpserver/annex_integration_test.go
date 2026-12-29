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

//go:build integration && unix

package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

// POST /api/v1/annexes on an agent cluster, end to end: the server
// submits the glidein grid job to a real schedd as the user, with the
// glidein and its IDTOKEN spooled; the real gridmanager runs it through
// the built siteagent_gahp; the server queues it for the site agent,
// which runs sbatch in the fake Slurm with the launch's partition, cores,
// memory and walltime. The fake Slurm runs the glidein itself, which
// finds its token and stops at downloading HTCondor (the tarball URL
// is a closed port); the job completes, and GET /api/v1/annexes reports
// the glidein's own error from its stderr.
func TestAnnexUnderTheGridmanager(t *testing.T) { //nolint:gocyclo // one story, step by step
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	for _, tool := range []string{"condor_master", "condor_gridmanager", "bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found in PATH", tool)
		}
	}
	// The glidein caches HTCondor under $SCRATCH; keep it out of $HOME.
	t.Setenv("SCRATCH", t.TempDir())
	bin := buildSiteGAHP(t)
	owner := localOwner(t)

	ts := httptest.NewUnstartedServer(nil)
	serverURL := "http://" + ts.Listener.Addr().String()
	gahpLog := filepath.Join(t.TempDir(), "SiteGahpLog")
	h := htcondor.SetupCondorHarnessWithConfig(t, fmt.Sprintf(`
DAEMON_LIST = MASTER, COLLECTOR, SCHEDD
SITE_GAHP = %s
SITE_GAHP_SERVERS = %s
SITE_GAHP_STATE_DIR = %s
SITE_GAHP_LOG = %s
SITE_GAHP_LOG_LEVEL = debug
SITE_GAHP_STATUS_CACHE_TTL = 1
GRIDMANAGER_JOB_PROBE_INTERVAL = 1
GRIDMANAGER_JOB_PROBE_RATE = 100
GRIDMANAGER_RESOURCE_PROBE_INTERVAL = 5
`, bin, serverURL, t.TempDir(), gahpLog))
	if err := h.WaitForSchedd(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	pool, err := h.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	resolve, _, err := htcondor.LocalDaemonAddress(pool, "SCHEDD")
	if err != nil {
		t.Fatal(err)
	}
	scheddAddr, err := resolve()
	if err != nil {
		t.Fatal(err)
	}
	f := newSiteAgentFixtureWith(t, func(c *SiteAgentConfig) {
		c.ClaimWait = time.Second
		c.Lease = 2 * time.Second
	}, func(c *Config) {
		c.ScheddName = h.GetScheddName()
		c.ScheddAddr = scheddAddr
		c.Collector = htcondor.NewCollector(h.GetCollectorAddr())
		c.SigningKeyPath = h.GetSigningKeyPath()
		c.TrustDomain = h.GetTrustDomain()
		c.UIDDomain = h.GetTrustDomain()
		c.Annex = true
		c.JobIDTokenScopes = []string{"READ", "WRITE", "ADVERTISE_STARTD"}
		c.JobIDTokenGroups = "*"
	}, ts)
	e := newJobsE2EFor(t, owner, f)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg := e.agentConfig(t, "login03.anvil.rcac.purdue.edu")
	res := e.enroll(ctx, t, cfg)
	e.run(ctx, t, cfg, res.SessionID)
	t.Cleanup(func() {
		if t.Failed() {
			for _, p := range append([]string{gahpLog}, globLogs(h.GetLogDir(), "Gridmanager*")...) {
				data, _ := os.ReadFile(p) //nolint:gosec // the test's own logs
				if len(data) > 40000 {
					data = data[len(data)-40000:]
				}
				t.Logf("==== %s ====\n%s", filepath.Base(p), data)
			}
			t.Logf("==== agent and server ====\n%s", e.logs.String())
		}
	})

	// The agent's probe reports the fake Slurm's partition.
	var anvil AnnexCluster
	for deadline := time.Now().Add(time.Minute); ; {
		status, raw := f.asUser(t, owner, http.MethodGet, annexClustersPath, nil)
		var list AnnexClusterList
		_ = json.Unmarshal(raw, &list)
		for _, c := range list.Clusters {
			if c.ID == "agent:anvil" {
				anvil = c
			}
		}
		if status == http.StatusOK && anvil.Ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("anvil is not ready to launch on: %d %s", status, raw)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if anvil.DefaultQueue != "normal" || len(anvil.Queues) != 1 || anvil.Queues[0].Cores != 64 || anvil.Queues[0].MaxHours != 48 {
		t.Fatalf("anvil: %+v", anvil)
	}

	tarball := testnet.HangUpURL(t) + "/condor.tar.gz"
	status, raw := f.asUser(t, owner, http.MethodPost, annexPath, AnnexLaunchRequest{
		Cluster: "agent:anvil", Hours: 2, IdleMinutes: 5, TarballURL: tarball,
	})
	if status != http.StatusCreated {
		t.Fatalf("launch: %d %s", status, raw)
	}
	var launched AnnexLaunchResponse
	if err := json.Unmarshal(raw, &launched); err != nil || len(launched.JobIDs) != 1 {
		t.Fatalf("launch: %s %v", raw, err)
	}
	job := launched.JobIDs[0]

	// The glidein reaches Slurm as the launch asked, through the first
	// server SITE_GAHP_SERVERS lists.
	var sbatch []string
	for deadline := time.Now().Add(2 * time.Minute); len(sbatch) == 0; {
		if all := e.slurm.sbatchArgs(); len(all) > 0 {
			sbatch = all[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no sbatch for the glidein")
		}
		time.Sleep(500 * time.Millisecond)
	}
	for _, want := range []string{"--partition=normal", "--ntasks=1", "--cpus-per-task=64", "--mem=256000", "--time=120"} {
		if !slices.Contains(sbatch, want) {
			t.Errorf("sbatch %v lacks %s", sbatch, want)
		}
	}

	// The glidein ran with its token and stopped at the download; the
	// list says so, from its stderr.
	var glidein AnnexGlidein
	for deadline := time.Now().Add(3 * time.Minute); ; {
		status, raw = f.asUser(t, owner, http.MethodGet, annexPath, nil)
		var list AnnexGlideinList
		_ = json.Unmarshal(raw, &list)
		for _, g := range list.Glideins {
			if g.JobID == job {
				glidein = g
			}
		}
		if glidein.JobStatus == 4 || glidein.JobStatus == 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the glidein did not finish: %d %s", status, raw)
		}
		time.Sleep(time.Second)
	}
	if glidein.JobStatus != 4 || glidein.Error != "could not download "+tarball ||
		!strings.HasPrefix(glidein.Message, "Glidein failed (exit 1): could not download") ||
		glidein.Kind != "agent" || glidein.AnnexName != "anvil-"+owner {
		t.Fatalf("the glidein: %+v", glidein)
	}

	// It is the user's to clear.
	if status, raw := f.asUser(t, owner, http.MethodDelete, annexPath+"/"+job, nil); status != http.StatusNoContent {
		t.Fatalf("clear: %d %s", status, raw)
	}
}
