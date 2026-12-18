//go:build integration

package mcpserver

import (
	"context"
	"fmt"
	"os/exec"
	"os/user"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// TestOutputToolsExplainJobsTheyCannotRead covers the jobs the output
// tools cannot read: one submitted from a shell that has left the
// queue, a spooled job that is running and then removed, and a job id
// that never existed. Each has to say why, and what to do instead.
func TestOutputToolsExplainJobsTheyCannotRead(t *testing.T) {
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

	// expect calls tool on job and checks the answer has every phrase.
	expect := func(t *testing.T, tool, job string, wantErr bool, phrases ...string) {
		t.Helper()
		text, _, isErr := callToolOverMCP(t, server, ctx, tool, map[string]interface{}{"job_id": job})
		if isErr != wantErr {
			t.Errorf("%s on %s: isError = %v, want %v:\n%s", tool, job, isErr, wantErr, text)
		}
		for _, p := range phrases {
			if !strings.Contains(text, p) {
				t.Errorf("%s on %s does not say %q:\n%s", tool, job, p, text)
			}
		}
	}
	// waitForHistory waits until the job is in the history file, which
	// is where the tools look once it has left the queue.
	waitForHistory := func(t *testing.T, cluster string) {
		t.Helper()
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			ads, err := schedd.QueryHistory(ctx, "ClusterId == "+cluster, []string{"JobStatus"})
			if err == nil && len(ads) > 0 {
				return
			}
		}
		t.Fatalf("job %s.0 never reached the history file", cluster)
	}

	t.Run("submitted from a shell", func(t *testing.T) {
		// Schedd.Submit does what condor_submit on the access point does:
		// no spool, so the job leaves the queue as soon as it finishes.
		dir := t.TempDir()
		cluster, err := schedd.Submit(ctx, fmt.Sprintf("executable = /bin/echo\narguments = hello\n"+
			"transfer_executable = false\ninitialdir = %s\noutput = out.txt\nerror = err.txt\nlog = job.log\nqueue\n", dir))
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		waitForHistory(t, cluster)
		job := cluster + ".0"
		for _, tool := range []string{"get_job_stdout", "get_job_output"} {
			expect(t, tool, job, true, "finished and left the queue", "not spooled", dir+" on the access point")
		}
	})

	t.Run("spooled", func(t *testing.T) {
		text, meta, isErr := callToolOverMCP(t, server, ctx, "submit_job", map[string]interface{}{
			"submit_file": "executable = /bin/sleep\narguments = 600\ntransfer_executable = false\n" +
				"output = out.txt\nerror = err.txt\nlog = job.log\nqueue\n"})
		if isErr {
			t.Fatalf("submit_job: %s", text)
		}
		cluster := fmt.Sprint(meta["cluster_id"])
		job := cluster + ".0"
		running := false
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline) && !running; time.Sleep(500 * time.Millisecond) {
			ads, err := schedd.Query(ctx, "ClusterId == "+cluster, []string{"JobStatus"})
			if err == nil && len(ads) > 0 {
				status, _ := ads[0].EvaluateAttrInt("JobStatus")
				running = status == 2
			}
		}
		if !running {
			t.Fatalf("job %s never started running", job)
		}
		expect(t, "get_job_stdout", job, true, "still running", "tail_job_output")
		expect(t, "get_job_output", job, false, "still running", "tail_job_output")

		if text, _, isErr := callToolOverMCP(t, server, ctx, "remove_job", map[string]interface{}{"job_id": job}); isErr {
			t.Fatalf("remove_job: %s", text)
		}
		waitForHistory(t, cluster)
		expect(t, "get_job_stdout", job, true, "was removed and has left the queue", "It was spooled")
	})

	t.Run("never existed", func(t *testing.T) {
		expect(t, "get_job_stdout", "99999.0", true, "is not in the queue", "query_job_archive")
		expect(t, "get_job_output", "99999.0", true, "is not in the queue")
	})
}
