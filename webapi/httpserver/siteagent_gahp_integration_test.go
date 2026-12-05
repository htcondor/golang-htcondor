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
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// buildSiteGAHP builds siteagent_gahp from this checkout.
func buildSiteGAHP(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	module := filepath.Join(filepath.Dir(file), "..", "..", "siteagent")
	bin := filepath.Join(t.TempDir(), "siteagent_gahp")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", bin, "./cmd/siteagent_gahp") //nolint:gosec // the test builds its own binary
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build siteagent_gahp: %v\n%s", err, out)
	}
	return bin
}

// The real gridmanager runs `grid_resource = batch site` jobs through
// the built siteagent_gahp, which fetches an IDTOKEN from the schedd
// for the job owner and presents it to the API server; the server and
// a site agent with the fake Slurm run in this process. One job runs to
// completion with its outputs in the submit directory; one runs out of
// walltime and is held with the agent's reason and code.
func TestSiteGAHPUnderTheGridmanager(t *testing.T) { //nolint:gocyclo // one story, step by step
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	for _, tool := range []string{"condor_master", "condor_gridmanager", "condor_submit"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found in PATH", tool)
		}
	}
	bin := buildSiteGAHP(t)
	owner := localOwner(t)

	// The server's address goes into the pool's configuration, and the
	// pool's schedd into the server's: listen first, serve later.
	ts := httptest.NewUnstartedServer(nil)
	serverURL := "http://" + ts.Listener.Addr().String()
	gahpState := t.TempDir()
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
GRIDMANAGER_DEBUG = D_FULLDEBUG
`, bin, serverURL, gahpState, gahpLog))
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
		// Bearer IDTOKENs are the pool's: its trust domain, its key,
		// checked against its schedd.
		c.ScheddName = h.GetScheddName()
		c.ScheddAddr = scheddAddr
		c.SigningKeyPath = h.GetSigningKeyPath()
		c.TrustDomain = h.GetTrustDomain()
	}, ts)
	e := newJobsE2EFor(t, owner, f)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg := e.agentConfig(t, "login03.anvil.rcac.purdue.edu")
	res := e.enroll(ctx, t, cfg)
	e.run(ctx, t, cfg, res.SessionID)

	dir := t.TempDir()
	condor := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // HTCondor tools the test names
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CONDOR_CONFIG="+h.GetConfigFile())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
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
			if data, err := os.ReadFile(filepath.Join(h.GetLogDir(), "ScheddLog")); err == nil {
				for _, line := range strings.Split(string(data), "\n") {
					if strings.Contains(line, "ResidentSetSize") || strings.Contains(line, "ImageSize") {
						t.Logf("ScheddLog: %s", line)
					}
				}
			}
		}
	})

	writeFile := func(name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), mode); err != nil { //nolint:gosec // the test's own files
			t.Fatal(err)
		}
	}
	writeFile("analyze.sh", "#!/bin/sh\necho \"hello with $1\"\ntr a-z A-Z < input.txt > result.txt\necho warned >&2\nexit 3\n", 0o755)
	writeFile("slow.sh", "#!/bin/sh\nsleep 60\n", 0o755)
	writeFile("input.txt", "some input\n", 0o644)
	// One job names the server; the other gets the first listed.
	writeFile("job.sub", `
universe              = grid
grid_resource         = batch site
+remote_SiteServer    = "`+serverURL+`"
+remote_SiteCluster   = "anvil"
+remote_RequestCpus   = 1
executable            = analyze.sh
arguments             = "'an argument'"
transfer_input_files  = input.txt
transfer_output_files = result.txt
output                = out.txt
error                 = err.txt
log                   = job.log
batch_queue           = normal
batch_project         = abc123
request_memory        = 1000
queue
`, 0o644)
	writeFile("slow.sub", `
universe              = grid
grid_resource         = batch site
+remote_SiteCluster   = "anvil"
executable            = slow.sh
log                   = slow.log
batch_runtime         = 60
queue
`, 0o644)

	submit := func(file string) string {
		t.Helper()
		out := condor("condor_submit", file)
		m := regexp.MustCompile(`submitted to cluster ([0-9]+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("condor_submit %s: %s", file, out)
		}
		return m[1] + ".0"
	}
	job := submit("job.sub")
	slow := submit("slow.sub")

	// The job ends: its user log says how, and its outputs are in
	// the submit directory.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		log, _ := os.ReadFile(filepath.Join(dir, "job.log")) //nolint:gosec // the test's own files
		if strings.Contains(string(log), "Job terminated") {
			if !strings.Contains(string(log), "Normal termination (return value 3)") {
				t.Fatalf("user log:\n%s", log)
			}
			break
		}
		if strings.Contains(string(log), "Job was held") || time.Now().After(deadline) {
			t.Fatalf("the job did not complete:\n%s\n%s", log, condor("condor_q", job, "-af", "JobStatus", "HoldReason", "GridJobId"))
		}
		time.Sleep(time.Second)
	}
	for name, want := range map[string]string{"out.txt": "hello with an argument\n", "err.txt": "warned\n", "result.txt": "SOME INPUT\n"} {
		got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the test's own files
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	// The exit code came through the gridmanager, and the GAHP gave
	// the schedd the job's memory use (KiB), which the gridmanager does
	// not copy. The schedd keeps it in <attr>_RAW and rounds the
	// attribute itself (SCHEDD_ROUND_ATTR_<attr>).
	var hist string
	for range 60 {
		// In the queue until the schedd moves it to the history.
		hist = strings.TrimSpace(condor("condor_q", job, "-af", "ExitCode", "ResidentSetSize_RAW", "ImageSize_RAW", "GridJobId"))
		if hist == "" {
			hist = strings.TrimSpace(condor("condor_history", job, "-af", "ExitCode", "ResidentSetSize_RAW", "ImageSize_RAW", "GridJobId"))
		}
		if hist != "" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !strings.HasPrefix(hist, "3 51200 51200 batch site ") || !strings.Contains(hist, " site/"+strings.TrimPrefix(serverURL, "http://")+"/anvil/") {
		t.Fatalf("history of %s: %q", job, hist)
	}

	// The walltime job is held with the agent's reason and code.
	deadline = time.Now().Add(2 * time.Minute)
	for {
		got := strings.TrimSpace(condor("condor_q", slow, "-af", "JobStatus", "HoldReasonCode"))
		if strings.HasPrefix(got, "5 ") {
			if got != "5 47" {
				t.Fatalf("held as %q", got)
			}
			reason := condor("condor_q", slow, "-af", "HoldReason")
			if !strings.Contains(reason, "batch_runtime of 1 minute") {
				t.Fatalf("hold reason %q", reason)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the walltime job is %q", got)
		}
		time.Sleep(time.Second)
	}
	gl, _ := os.ReadFile(gahpLog) //nolint:gosec // the test's own log
	if strings.Contains(string(gl), "refused to") || strings.Contains(string(gl), "panicked") {
		t.Fatalf("the GAHP log has refusals or panics:\n%s", gl)
	}
	if !strings.Contains(string(gl), "siteagent_gahp starting") {
		t.Fatalf("the GAHP did not log its start:\n%s", gl)
	}
}

func globLogs(dir, pattern string) []string {
	out, _ := filepath.Glob(filepath.Join(dir, pattern))
	return out
}
