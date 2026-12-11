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
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// waitFor polls cond until it holds or the test's patience runs out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A real job, through the job manager: submitted, run as a process of
// its own, and reported finished with its exit code once its wrapper
// records it.
func TestLocalRunsARealJob(t *testing.T) {
	s := newJobsServer(t)
	base := t.TempDir()
	m := testManager(s.client(), &scriptRunner{}, base)
	m.local = newLocalHost(t.TempDir(), "localhost", slog.New(slog.NewTextHandler(io.Discard, nil)),
		func() localCapacity { return localCapacity{CPUs: 2, MemoryMB: 1024} })
	m.useBatchSystem(siteagent.BatchSystemLocal)

	wrapper := "#!/bin/sh\necho \"ran in $PWD with [$CUDA_VISIBLE_DEVICES]\" > result\necho 7 > " + siteagent.ExitStatusName + "\n"
	res := m.submit(t.Context(), submitTask(t, "job-key-local", 1, siteagent.JobDescription{
		Wrapper: wrapper,
		Outputs: siteagent.OutputSpec{Files: []string{"result"}},
		Batch:   siteagent.BatchDirectives{CPUsPerNode: 1, WalltimeMinutes: 5},
	}))
	id := batchID(t, res)
	dir := m.dirs.path("job-key-local")
	waitFor(t, "the job's end", func() bool {
		m.cycle(t.Context())
		for _, u := range s.updates() {
			if u.Key == "job-key-local" && u.State == siteagent.BatchFinished {
				return true
			}
		}
		return false
	})
	var fin siteagent.AgentJobUpdate
	for _, u := range s.updates() {
		if u.State == siteagent.BatchFinished {
			fin = u
		}
	}
	if fin.Ad.ExitCode == nil || *fin.Ad.ExitCode != 7 || fin.Ad.BatchJobID != id || fin.Ad.WorkerNode != "localhost" {
		t.Fatalf("finished: %+v", fin.Ad)
	}
	out, err := os.ReadFile(filepath.Join(dir, "result")) //nolint:gosec // the test's own directory
	resolved, _ := filepath.EvalSymlinks(dir)
	if err != nil || !strings.Contains(string(out), "ran in "+resolved+" with []") {
		t.Fatalf("result: %q %v", out, err)
	}
}

// A cancel stops the job's whole process group, children included, and
// the job's processes were never the agent's children.
func TestLocalCancelStopsTheProcessGroup(t *testing.T) {
	dir := t.TempDir()
	// The wrapper starts a child and waits; both must stop.
	script := "#!/bin/sh\nsleep 300 &\necho $! > child\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, siteagent.WrapperName), []byte(script), 0o700); err != nil { //nolint:gosec // the wrapper is run
		t.Fatal(err)
	}
	p := hostProcs{}
	pid, pgid, ticks, err := p.start(dir, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	if pid == pgid {
		t.Fatalf("pid %d is its own group: the shell should lead it", pid)
	}
	var child int
	waitFor(t, "the child's pid", func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "child")) //nolint:gosec // the test's own directory
		child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && child > 0
	})
	childTicks, ok := procStart(child)
	if !ok {
		t.Skip("this host's process start times cannot be read")
	}
	if !p.alive(pid, ticks) || !p.alive(child, childTicks) {
		t.Fatal("not running")
	}
	// A job whose start time was never read is not taken for whatever
	// process has its pid.
	if p.alive(child, 0) {
		t.Error("a process with no start time is alive")
	}
	// Not the agent's child, so no zombie of it ever waits on the agent.
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil); err != syscall.ECHILD {
		t.Fatalf("wait4 on the job: %v, want ECHILD", err)
	}
	if err := p.signal(pgid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the group to stop", func() bool { return !p.alive(pid, ticks) && !p.alive(child, childTicks) })
}
