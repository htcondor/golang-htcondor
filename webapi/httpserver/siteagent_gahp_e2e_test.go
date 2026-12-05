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

//go:build unix

package httpserver

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/gahp"
)

// recordedUsage stands in for the schedd the GAHP gives memory use to.
type recordedUsage struct {
	mu   sync.Mutex
	sets []string
}

func (u *recordedUsage) SetUsage(_ context.Context, c, p int, rss, img int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sets = append(u.sets, fmt.Sprintf("%d.%d rss=%d image=%d", c, p, rss, img))
	return nil
}

func (u *recordedUsage) all() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.sets...)
}

// newGAHP is the GAHP backend as siteagent_gahp builds it, with the
// test's credential (alice's session) in place of an IDTOKEN.
func (e *jobsE2E) newGAHP(t *testing.T, stateDir string, usage gahp.UsageSetter) *gahp.Backend {
	t.Helper()
	b, err := gahp.New(gahp.Config{
		Servers: []*siteagent.UserClient{e.gahp}, StateDir: stateDir, Usage: usage,
		WantedWait: 5 * time.Second,
		Logger:     slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

// gridmanagerSubmitAd is the ad INFNBatchJob::buildSubmitAd sends for
// job 42.<proc> of `grid_resource = batch site` (Cmd and Iwd absolute,
// REMOTE_ attributes without their prefix, Queue from batch_queue).
func gridmanagerSubmitAd(t *testing.T, iwd string, proc int, extra string) *classad.ClassAd {
	t.Helper()
	ad, err := classad.Parse(fmt.Sprintf(`[
		Arguments = "'an argument'"; Environment = "GREETING='hello there'";
		Out = "out.txt"; Err = "err.txt"; Iwd = %q; Cmd = %q;
		TransferInput = "data/input.txt";
		GridResource = "batch site"; gridtype = "site";
		RequestMemory = 1000; BatchProject = "abc123"; Queue = "normal";
		JobDirectory = "home_bl_cm.example.org_ap.example.org_42.%d_1764800000";
		SiteCluster = "anvil"; RequestCpus = 1%s
	]`, iwd, filepath.Join(iwd, "analyze.sh"), proc, extra))
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

func writeJobFiles(t *testing.T, iwd, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(iwd, "data"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(iwd, "analyze.sh"), []byte(script), 0o755); err != nil { //nolint:gosec // the job's executable
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(iwd, "data", "input.txt"), []byte("some input\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func adInt(ad *classad.ClassAd, name string) int64 {
	n, _ := ad.EvaluateAttrInt(name)
	return n
}

func adString(ad *classad.ClassAd, name string) string {
	s, _ := ad.EvaluateAttrString(name)
	return s
}

// pollStatus asks for a job's status as the gridmanager does, every
// 200 ms, until cond holds.
func (e *jobsE2E) pollStatus(ctx context.Context, t *testing.T, b *gahp.Backend, id, what string,
	cond func(*classad.ClassAd) bool) *classad.ClassAd {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		ads, err := b.StatusMany(ctx, []string{id})
		if err != nil {
			t.Fatalf("status of %s: %v", id, err)
		}
		if ad := ads[id]; ad != nil && cond(ad) {
			return ad
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not %s after 60s: %v\nlog:\n%s", id, what, ads[id], e.logs.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func hasStatus(st int64) func(*classad.ClassAd) bool {
	return func(ad *classad.ClassAd) bool { return adInt(ad, "JobStatus") == st }
}

// The real GAHP backend, driven as the gridmanager drives it, against
// the real server and the real agent with a fake Slurm that runs each
// job here: a job to completion with its outputs in its Iwd, a job that
// runs out of walltime, a cancel, and a GAHP started again mid-job.
func TestSiteGAHPEndToEnd(t *testing.T) { //nolint:gocyclo // one story, step by step
	e := newJobsE2E(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cfg := e.agentConfig(t, "login03.anvil.rcac.purdue.edu")
	res := e.enroll(ctx, t, cfg)
	e.run(ctx, t, cfg, res.SessionID)
	usage := &recordedUsage{}
	state := t.TempDir()
	b := e.newGAHP(t, state, usage)

	t.Run("a job to completion", func(t *testing.T) {
		iwd := t.TempDir()
		writeJobFiles(t, iwd, "#!/bin/sh\necho \"$GREETING with $1\"\n"+
			"tr a-z A-Z < input.txt > result.txt\necho 'a warning' >&2\nexit 3\n")
		id, err := b.Submit(ctx, gridmanagerSubmitAd(t, iwd, 0, `; TransferOutput = "result.txt"`))
		if err != nil {
			t.Fatalf("submit: %v\nlog:\n%s", err, e.logs.String())
		}
		server, cluster, key, ok := siteagent.ParseGridJobID(id)
		if !ok || server != siteagent.ServerHost(e.gahp.BaseURL) || cluster != "anvil" || strings.ContainsAny(id, " \t") {
			t.Fatalf("job id %q", id)
		}
		// The submit waited for the agent, which took the inputs from
		// the GAHP and submitted the batch job.
		v, err := e.gahp.Job(ctx, cluster, key)
		if err != nil || v.Ad.BatchJobID == "" {
			t.Fatalf("after the submit: %+v %v\nlog:\n%s", v, err, e.logs.String())
		}
		// A repeated submit (the gridmanager lost the reply) is the
		// same job.
		again, err := b.Submit(ctx, gridmanagerSubmitAd(t, iwd, 0, `; TransferOutput = "result.txt"`))
		if err != nil || again != id {
			t.Fatalf("repeated submit: %q %v", again, err)
		}

		ad := e.pollStatus(ctx, t, b, id, "completed", hasStatus(siteagent.StatusCompleted))
		if adInt(ad, "ExitCode") != 3 || adString(ad, "BatchJobId") != v.Ad.BatchJobID ||
			adInt(ad, "ResidentSetSize") != 51200 || adInt(ad, "MemoryProvisioned") != 1000 || adInt(ad, "CpusProvisioned") != 1 {
			t.Fatalf("completed status: %s", ad)
		}
		if b, ok := ad.EvaluateAttrBool("ExitBySignal"); !ok || b {
			t.Fatalf("completed status: %s", ad)
		}
		for name, want := range map[string]string{
			"out.txt":    "hello there with an argument\n",
			"err.txt":    "a warning\n",
			"result.txt": "SOME INPUT\n",
		} {
			got, err := os.ReadFile(filepath.Join(iwd, name)) //nolint:gosec // the test's own directory
			if err != nil || string(got) != want {
				t.Fatalf("%s in the Iwd: %q %v", name, got, err)
			}
		}
		if sets := usage.all(); len(sets) != 1 || sets[0] != "42.0 rss=51200 image=51200" {
			t.Fatalf("memory use given to the schedd: %v", sets)
		}
		// Reporting 4 cleans up the job on the cluster.
		e.waitFor(ctx, t, key, "cleaned", inState(siteagent.JobCleaned))
		if e.jobDirExists(key) {
			t.Fatal("the job's directory is still on the cluster")
		}
		if ad := e.pollStatus(ctx, t, b, id, "still completed", func(*classad.ClassAd) bool { return true }); adInt(ad, "JobStatus") != 4 {
			t.Fatalf("after clean-up: %s", ad)
		}
	})

	t.Run("walltime", func(t *testing.T) {
		iwd := t.TempDir()
		writeJobFiles(t, iwd, "#!/bin/sh\nsleep 30\n")
		id, err := b.Submit(ctx, gridmanagerSubmitAd(t, iwd, 1, `; BatchRuntime = 60`))
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		ad := e.pollStatus(ctx, t, b, id, "held", hasStatus(siteagent.StatusHeld))
		if adInt(ad, "HoldReasonCode") != siteagent.HoldCodeJobExecuteExceeded ||
			!strings.Contains(adString(ad, "HoldReason"), "batch_runtime of 1 minute") ||
			!strings.Contains(adString(ad, "HoldReason"), "TIMEOUT") {
			t.Fatalf("held status: %s", ad)
		}
		if _, ok := ad.Lookup("ExitCode"); ok {
			t.Fatalf("a job Slurm stopped reports an exit code: %s", ad)
		}
		// The gridmanager cancels a job it holds; that cleans it up.
		if err := b.Cancel(ctx, id); err != nil {
			t.Fatalf("cancel after the hold: %v", err)
		}
		_, _, key, _ := siteagent.ParseGridJobID(id)
		e.waitFor(ctx, t, key, "cleaned", inState(siteagent.JobCleaned))
		// Released, the same ad makes a new remote job.
		again, err := b.Submit(ctx, gridmanagerSubmitAd(t, iwd, 1, `; BatchRuntime = 120`))
		if err != nil {
			t.Fatalf("submit after release: %v", err)
		}
		if again == id {
			t.Fatalf("the release adopted the cancelled job %s", id)
		}
		if err := b.Cancel(ctx, again); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		iwd := t.TempDir()
		writeJobFiles(t, iwd, "#!/bin/sh\nsleep 60\n")
		id, err := b.Submit(ctx, gridmanagerSubmitAd(t, iwd, 2, ""))
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		e.pollStatus(ctx, t, b, id, "running", hasStatus(siteagent.StatusRunning))
		_, _, key, _ := siteagent.ParseGridJobID(id)
		v, _ := e.gahp.Job(ctx, "anvil", key)
		if err := b.Cancel(ctx, id); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if st := e.slurm.state(v.Ad.BatchJobID); st != "CANCELLED" {
			t.Fatalf("the batch job is %s after the cancel", st)
		}
		if ad := e.pollStatus(ctx, t, b, id, "removed", hasStatus(siteagent.StatusRemoved)); adString(ad, "HoldReason") != "" {
			t.Fatalf("cancelled status: %s", ad)
		}
	})

	t.Run("the GAHP starts again mid-job", func(t *testing.T) {
		iwd := t.TempDir()
		writeJobFiles(t, iwd, "#!/bin/sh\nsleep 3\ncat input.txt > copied.txt\n")
		id, err := b.Submit(ctx, gridmanagerSubmitAd(t, iwd, 3, ""))
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		b.Close()
		b2 := e.newGAHP(t, state, usage)
		ad := e.pollStatus(ctx, t, b2, id, "completed", hasStatus(siteagent.StatusCompleted))
		if adInt(ad, "ExitCode") != 0 {
			t.Fatalf("completed status: %s", ad)
		}
		// No transfer_output_files: the new top-level files come back.
		got, err := os.ReadFile(filepath.Join(iwd, "copied.txt")) //nolint:gosec // the test's own directory
		if err != nil || string(got) != "some input\n" {
			t.Fatalf("copied.txt: %q %v", got, err)
		}
		// The input, at the top of the job's directory as HTCondor
		// puts it, is not a new file.
		if _, err := os.Stat(filepath.Join(iwd, "input.txt")); err == nil {
			t.Fatal("an input came back as an output")
		}
	})

	if strings.Contains(e.logs.String(), "refused to") {
		t.Errorf("the GAHP refused something of its own jobs:\n%s", e.logs.String())
	}
}
