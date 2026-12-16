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

// TestSubmitJobSaysWhatItIsWaitingFor submits jobs whose input is named in
// the ways that used to be misjudged, and checks the structured answer
// against the job the schedd has.
func TestSubmitJobSaysWhatItIsWaitingFor(t *testing.T) {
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

	// The file is readable by the schedd, which is the point: naming it
	// by its path still does not get it to the job.
	shared := filepath.Join(t.TempDir(), "shared.dat")
	if err := os.WriteFile(shared, []byte("from the shared path"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, input, queue string
		expected           []interface{}
	}{
		{"absolute path", "transfer_input_files = " + shared, "queue", []interface{}{"shared.dat"}},
		{"named by a queue variable", "transfer_input_files = $(f)", "queue f from (\na.dat\nb.dat\n)", []interface{}{"a.dat"}},
		{"in a directory", "transfer_input_files = sub/c.dat", "queue", nil},
		{"stdin", "input = in.txt", "queue", []interface{}{"in.txt"}},
		{"only a URL", "transfer_input_files = https://example.org/a.dat", "queue", []interface{}{}},
		{"nothing", "", "queue", []interface{}{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// requirements keeps a released job from starting.
			text, meta, isErr := callToolOverMCP(t, server, ctx, "submit_job", map[string]interface{}{
				"submit_file": "executable = /bin/cat\ntransfer_executable = false\nrequirements = false\n" +
					"output = o.$(ProcId)\nerror = e.$(ProcId)\nlog = job.log\n" + tc.input + "\n" + tc.queue + "\n"})
			if isErr {
				t.Fatalf("submit_job failed: %s", text)
			}
			t.Logf("structured answer: %v", meta)
			waiting := tc.expected == nil || len(tc.expected) > 0
			if meta["needs_upload"] != waiting || meta["held"] != waiting {
				t.Errorf("needs_upload = %v and held = %v, want both %v", meta["needs_upload"], meta["held"], waiting)
			}
			// waitIdle waits for proc's input hold to end, which the schedd
			// does in its own time, and returns the job's directory.
			waitIdle := func(proc int) string {
				t.Helper()
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
					ads, err := schedd.Query(ctx, fmt.Sprintf("ClusterId == %v && ProcId == %d", meta["cluster_id"], proc), []string{"JobStatus", "Iwd"})
					if err != nil || len(ads) != 1 {
						t.Fatalf("querying proc %d: %d ads, %v", proc, len(ads), err)
					}
					if status, _ := ads[0].EvaluateAttrInt("JobStatus"); status == 1 {
						iwd, _ := ads[0].EvaluateAttrString("Iwd")
						return iwd
					} else if time.Now().After(deadline) {
						t.Fatalf("proc %d has JobStatus %d, want 1 (idle)", proc, status)
					}
				}
			}
			input, _ := meta["expected_input"].(map[string]interface{})
			if tc.expected != nil && fmt.Sprint(input["files"]) != fmt.Sprint(tc.expected) && (waiting || input != nil) {
				t.Errorf("expected_input = %v, want files %v", input, tc.expected)
			}
			next, _ := meta["next_step"].(string)
			if strings.Contains(next, "upload_job_input") != waiting {
				t.Errorf("next_step does not match needs_upload = %v: %q", waiting, next)
			}
			if named := strings.Contains(next, shared); named != strings.Contains(tc.input, shared) {
				t.Errorf("next_step names the absolute path: %v: %q", named, next)
			}
			if perJob := strings.Contains(next, "each job_id separately"); perJob != strings.Contains(tc.input, "$(f)") {
				t.Errorf("next_step says the jobs' files differ: %v: %q", perJob, next)
			}
			if !waiting {
				waitIdle(0)
				return
			}

			// Uploading under the names given has to release the job.
			var files []map[string]interface{}
			names, _ := input["files"].([]interface{})
			for _, n := range names {
				files = append(files, map[string]interface{}{"filename": n, "data": "x"})
			}
			if answer, _, isErr := callToolOverMCP(t, server, ctx, "upload_job_input", map[string]interface{}{
				"job_id": input["job_id"], "files": files}); isErr {
				t.Fatalf("uploading %v: %s", names, answer)
			}
			iwd := waitIdle(0)
			for _, n := range names {
				if _, err := os.Stat(filepath.Join(iwd, filepath.Base(fmt.Sprint(n)))); err != nil {
					t.Errorf("%v is not in the spool after the upload: %v", n, err)
				}
			}
		})
	}
}
