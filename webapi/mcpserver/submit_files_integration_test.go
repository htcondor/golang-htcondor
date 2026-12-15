//go:build integration

package mcpserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// TestSubmitJobNamesItsFiles submits a job whose output, error and log are
// all absolute paths. submit_job has to name the files as get_job_output
// returns them, and the log has to be there rather than at its path.
func TestSubmitJobNamesItsFiles(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("integration test (forks a real HTCondor)")
	}
	if _, err := exec.LookPath("condor_master"); err != nil {
		t.Skip("condor_master not in PATH")
	}

	harness := htcondor.SetupCondorHarness(t)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons failed to start: %v", err)
	}
	if err := harness.WaitForStartd(45 * time.Second); err != nil {
		t.Fatalf("startd never reported in: %v", err)
	}
	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	schedd := locateSchedd(t, harness)
	server, err := NewServer(Config{Schedd: schedd, Logger: logger, Delegated: true})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(server.Close)
	me, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}
	ctx, cancel := context.WithTimeout(
		htcondor.WithAuthenticatedUser(context.Background(), me.Username+"@"+harness.GetTrustDomain()),
		5*time.Minute)
	defer cancel()

	dir := t.TempDir()
	text, meta, isErr := callToolOverMCP(t, server, ctx, "submit_job", map[string]interface{}{
		"submit_file": fmt.Sprintf(`universe = vanilla
executable = /bin/sh
transfer_executable = false
arguments = "-c 'echo to-out; echo to-err >&2'"
output = %[1]s/abs.out
error = %[1]s/abs.err
log = %[1]s/abs.log
request_cpus = 1
request_memory = 64
request_disk = 64
queue
`, dir)})
	if isErr {
		t.Fatalf("submit_job failed: %s", text)
	}
	if !strings.Contains(text, "- log: abs.log") {
		t.Errorf("the answer does not name the log:\n%s", text)
	}
	files, ok := meta["output_files"].(map[string]interface{})
	if !ok {
		t.Fatalf("no output_files in the answer: %v", meta)
	}
	for command, want := range map[string]string{"output": "abs.out", "error": "abs.err", "log": "abs.log"} {
		if files[command] != want {
			t.Errorf("output_files[%q] = %v, want %q", command, files[command], want)
		}
	}
	jobID, _ := files["job_id"].(string)

	deadline := time.Now().Add(4 * time.Minute)
	for {
		ads, err := schedd.Query(ctx, fmt.Sprintf("ClusterId == %v", meta["cluster_id"]), []string{"JobStatus"})
		if err != nil || len(ads) == 0 {
			t.Fatalf("querying job %s: %d ads, %v", jobID, len(ads), err)
		}
		if status, _ := ads[0].EvaluateAttrInt("JobStatus"); status == 4 {
			break
		}
		if time.Now().After(deadline) {
			harness.PrintScheddLog()
			t.Fatalf("job %s never completed", jobID)
		}
		time.Sleep(time.Second)
	}

	listing, _, isErr := callToolOverMCP(t, server, ctx, "get_job_output", map[string]interface{}{"job_id": jobID})
	if isErr {
		t.Fatalf("get_job_output failed: %s", listing)
	}
	for _, name := range []string{"abs.out", "abs.err", "abs.log"} {
		if !strings.Contains(listing, name) {
			t.Errorf("get_job_output did not return %s:\n%s", name, listing)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "abs.log")); !os.IsNotExist(err) {
		t.Errorf("the log is at its absolute path (stat: %v); the guidance says it never is", err)
	}
}
