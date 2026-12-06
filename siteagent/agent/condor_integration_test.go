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

//go:build integration

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/siteagent"
)

// A job through the HTCondor backend into a real schedd: the readiness
// check authenticates, the probe reads the pool's slots, and the job is
// submitted with the library, runs in its directory on the same
// filesystem, and comes back finished with its exit status and outputs.
// Skips where HTCondor's daemons are not installed.
func TestCondorBackendAgainstARealSchedd(t *testing.T) {
	h := htcondor.SetupCondorHarness(t)
	if err := h.WaitForDaemons(); err != nil {
		t.Fatalf("daemons: %v", err)
	}
	cfg, err := h.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	// The harness's collector picks its port at start; its configuration
	// says port 0.
	cfg.Set("COLLECTOR_HOST", h.GetCollectorAddr())
	client := newLibCondor(cfg)

	check, err := client.ping(t.Context())
	if err != nil || check.User == "" || check.Address == "" {
		t.Fatalf("readiness: %+v %v", check, err)
	}
	if err := h.WaitForStartd(2 * time.Minute); err != nil {
		t.Fatalf("startd: %v", err)
	}
	var g slotGroups
	if err := client.slots(t.Context(), condorSlotConstraint, condorSlotAttrs, g.add); err != nil {
		t.Fatalf("slots: %v", err)
	}
	if shapes, n := g.shapes(); n == 0 || len(shapes) == 0 || shapes[0].CPUs <= 0 {
		t.Fatalf("slot shapes %+v (%d slots)", shapes, n)
	}

	s := newJobsServer(t)
	base := t.TempDir()
	m := testManager(s.client(), &scriptRunner{}, base)
	m.useBatchSystem(siteagent.BatchSystemHTCondor)
	m.batch.(*HTCondor).Client = client
	desc := siteagent.JobDescription{
		Wrapper: "#!/bin/sh\necho hello > out.txt\necho 3 > " + siteagent.ExitStatusName + "\nexit 0\n",
		Outputs: siteagent.OutputSpec{Files: []string{"out.txt"}},
		Batch:   siteagent.BatchDirectives{CPUsPerNode: 1, MemoryMB: 64, WalltimeMinutes: 10},
	}
	id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-integ1", 1, desc)))
	if !condorIDPattern.MatchString(id) {
		t.Fatalf("batch id %q", id)
	}

	// Follow the job until its end is reported. A ceiling only a failure
	// pays; the cycle itself asks the schedd.
	deadline := time.Now().Add(3 * time.Minute)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var last siteagent.AgentJobUpdate
	for len(m.trackedKeys()) > 0 {
		if time.Now().After(deadline) {
			h.PrintScheddLog()
			h.PrintShadowLog()
			t.Fatalf("the job never ended; last update %+v", last)
		}
		select {
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		case <-tick.C:
		}
		m.cycle(t.Context())
		if ups := s.updates(); len(ups) > 0 {
			last = ups[len(ups)-1]
		}
	}
	if last.State != siteagent.BatchFinished || last.Ad.ExitCode == nil || *last.Ad.ExitCode != 3 ||
		len(last.Outputs) != 1 || last.Outputs[0].Name != "out.txt" || last.Ad.BatchJobID != id {
		t.Fatalf("end %+v", last)
	}
	got, err := os.ReadFile(filepath.Join(base, "job-key-integ1", "out.txt")) //nolint:gosec // the test's own directory
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("out.txt %q %v", got, err)
	}
}
