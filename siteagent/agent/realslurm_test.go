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

package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// realWrapper is a job wrapper as the GAHP writes it. It runs in the
// job's directory because the agent submits with --chdir there; it
// cannot find it from $0, which under Slurm is a copy of the script in
// slurmd's spool directory.
func realWrapper(command string) string {
	return "#!/bin/sh\nrm -f .htcondor_exit_status\n" +
		command + " </dev/null >_condor_stdout 2>_condor_stderr\n" +
		"rc=$?\necho \"$rc\" > .htcondor_exit_status\nexit 0\n"
}

// cycleUntil runs status cycles until the manager's latest report for
// key is one done accepts.
func cycleUntil(ctx context.Context, t *testing.T, m *jobManager, s *jobsServer, ms *miniSlurm, key, what string,
	done func(siteagent.AgentJobUpdate) bool) siteagent.AgentJobUpdate {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		m.cycle(ctx)
		ups := s.updates()
		for i := len(ups) - 1; i >= 0; i-- {
			if ups[i].Key == key {
				if done(ups[i]) {
					return ups[i]
				}
				break // only the latest counts
			}
		}
		if time.Now().After(deadline) {
			out, _ := exec.Command("squeue", "-a", "-o", "%i %T %r %N").CombinedOutput() //nolint:noctx // a diagnostic
			t.Fatalf("job %s is not %s after 90s; reports %+v\nsqueue:\n%s\n%s", key, what, ups, out, ms.Output())
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func stateIs(states ...string) func(siteagent.AgentJobUpdate) bool {
	return func(u siteagent.AgentJobUpdate) bool { return slices.Contains(states, u.State) }
}

// The agent's Slurm code against a real slurmctld and slurmd: a job is
// submitted, seen running through squeue, and its end judged with no
// accounting (sacct says it keeps none) from squeue and the wrapper's
// exit status; a pending job is held and released; one is cancelled
// through HTCondor and one at the site.
func TestRealSlurm(t *testing.T) { //nolint:gocyclo // one cluster's story, step by step
	ms := startMiniSlurm(t, "agent", 2, 1000)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	s := newJobsServer(t)
	base := t.TempDir()
	m := testManager(s.client(), ExecRunner{MaxOutput: maxSlurmOutput}, base)

	submit := func(key string, d siteagent.JobDescription) string {
		t.Helper()
		res := m.handle(ctx, submitTask(t, key, 1, d))
		if !res.OK {
			t.Fatalf("submit %s: %s\n%s", key, res.Error, ms.Output())
		}
		return batchID(t, res)
	}

	// A job that runs, writes an output, and exits 7.
	id := submit("real-job-01", siteagent.JobDescription{
		Wrapper: realWrapper("sh -c 'sleep 3; echo hello > out.txt; echo to stdout; exit 7'"),
		Outputs: siteagent.OutputSpec{Stdout: "_condor_stdout", Files: []string{"out.txt"}},
		Batch:   siteagent.BatchDirectives{Queue: "debug", CPUsPerNode: 1, MemoryMB: 100, WalltimeMinutes: 5},
	})
	if id == "" {
		t.Fatal("no batch id")
	}
	running := cycleUntil(ctx, t, m, s, ms, "real-job-01", "running", stateIs(siteagent.BatchRunning, siteagent.BatchFinished))
	if running.State == siteagent.BatchRunning && running.Ad.WorkerNode != ms.NodeName {
		t.Fatalf("running on %q, want %s", running.Ad.WorkerNode, ms.NodeName)
	}
	end := cycleUntil(ctx, t, m, s, ms, "real-job-01", "finished", stateIs(siteagent.BatchFinished, siteagent.BatchStopped))
	if end.State != siteagent.BatchFinished || end.Ad.JobStatus != siteagent.StatusCompleted ||
		end.Ad.ExitCode == nil || *end.Ad.ExitCode != 7 {
		slurmErr, _ := os.ReadFile(filepath.Join(base, "real-job-01", slurmErrName)) //nolint:gosec // the test's own file
		t.Fatalf("end without accounting: %+v (ad %+v)\nthe job's Slurm stderr: %s\n%s", end, end.Ad, slurmErr, ms.Output())
	}
	var names []string
	for _, o := range end.Outputs {
		names = append(names, o.Name)
	}
	if !slices.Equal(names, []string{"_condor_stdout", "out.txt"}) {
		t.Fatalf("outputs %v", names)
	}
	if !m.noAccounting.Load() {
		t.Fatal("the agent did not learn that sacct keeps no accounting here")
	}

	// A job that cannot start for ten minutes: held, released, then
	// cancelled through HTCondor.
	pending := siteagent.JobDescription{
		Wrapper: realWrapper("true"),
		Batch:   siteagent.BatchDirectives{Queue: "debug", ExtraArgs: []string{"--begin=now+600"}},
	}
	id2 := submit("real-job-02", pending)
	cycleUntil(ctx, t, m, s, ms, "real-job-02", "queued", stateIs(siteagent.BatchQueued))
	if res := m.handle(ctx, jobTask(siteagent.TaskJobHold, "real-job-02")); !res.OK {
		t.Fatalf("hold: %s", res.Error)
	}
	held := cycleUntil(ctx, t, m, s, ms, "real-job-02", "held", stateIs(siteagent.BatchHeld))
	if held.Ad.JobStatus != siteagent.StatusHeld || !strings.Contains(held.Ad.HoldReason, "JobHeld") {
		t.Fatalf("held: %+v", held.Ad)
	}
	if res := m.handle(ctx, jobTask(siteagent.TaskJobRelease, "real-job-02")); !res.OK {
		t.Fatalf("release: %s", res.Error)
	}
	cycleUntil(ctx, t, m, s, ms, "real-job-02", "queued again", func(u siteagent.AgentJobUpdate) bool {
		return u.State == siteagent.BatchQueued && u.Ad.HoldReason == ""
	})
	if res := m.handle(ctx, jobTask(siteagent.TaskJobCancel, "real-job-02")); !res.OK {
		t.Fatalf("cancel: %s", res.Error)
	}
	out, _ := exec.Command("squeue", "-h", "-j", id2, "-o", "%T").CombinedOutput() //nolint:gosec,noctx // a test's own id
	if st := strings.TrimSpace(string(out)); st != "CANCELLED" && st != "" {
		t.Fatalf("after the cancel squeue says %q", st)
	}
	if slices.Contains(m.trackedKeys(), "real-job-02") {
		t.Fatal("a cancelled job is still tracked")
	}

	// One cancelled at the site, by hand: removed, not cancelled.
	id3 := submit("real-job-03", pending)
	cycleUntil(ctx, t, m, s, ms, "real-job-03", "queued", stateIs(siteagent.BatchQueued))
	if out, err := exec.Command("scancel", id3).CombinedOutput(); err != nil { //nolint:gosec,noctx // a test's own id
		t.Fatalf("scancel: %v %s", err, out)
	}
	removed := cycleUntil(ctx, t, m, s, ms, "real-job-03", "removed", stateIs(siteagent.BatchRemoved, siteagent.BatchCancelled))
	if removed.State != siteagent.BatchRemoved || removed.Ad.JobStatus != siteagent.StatusRemoved ||
		!strings.Contains(removed.Ad.ExitReason, "Cancelled at the site") {
		t.Fatalf("cancelled at the site: %+v", removed)
	}
}
