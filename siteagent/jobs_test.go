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

package siteagent

import (
	"encoding/json"
	"strings"
	"testing"
)

func validJob() JobDescription {
	return JobDescription{
		Wrapper: "#!/bin/sh\n./run.sh\n",
		Inputs: []InputFile{
			{Name: "run.sh", Size: 10, SHA256: strings.Repeat("a", 64), Mode: 0o755},
			{Name: "data/ref.fa", URL: "https://example.org/ref.fa"},
		},
		Outputs: OutputSpec{Stdout: "_condor_stdout", Files: []string{"out/result.txt"}},
		Batch: BatchDirectives{Queue: "shared", Project: "abc123", Nodes: 1, CPUsPerNode: 4, MemoryMB: 8000,
			WalltimeMinutes: 60, ExtraArgs: []string{"--constraint=a100"}, JobName: "my-job"},
	}
}

func TestJobDescriptionValidate(t *testing.T) {
	if err := func() error { d := validJob(); return d.Validate() }(); err != nil {
		t.Fatalf("a valid job: %v", err)
	}
	gpu := validJob()
	gpu.Batch.GPUs, gpu.Batch.GPUType, gpu.Batch.WholeNode = 2, "nvidia_a100-sxm4-80gb", true
	if err := gpu.Validate(); err != nil {
		t.Fatalf("a GPU job: %v", err)
	}
	cases := map[string]func(*JobDescription){
		"no wrapper":         func(d *JobDescription) { d.Wrapper = " \n" },
		"absolute input":     func(d *JobDescription) { d.Inputs[0].Name = "/etc/passwd" },
		"input up and out":   func(d *JobDescription) { d.Inputs[0].Name = "a/../../b" },
		"reserved name":      func(d *JobDescription) { d.Inputs[0].Name = ".htcondor_job.sh" },
		"duplicate input":    func(d *JobDescription) { d.Inputs[1] = d.Inputs[0] },
		"bad digest":         func(d *JobDescription) { d.Inputs[0].SHA256 = "ABC" },
		"setuid mode":        func(d *JobDescription) { d.Inputs[0].Mode = 0o4755 },
		"file URL":           func(d *JobDescription) { d.Inputs[1].URL = "file:///etc/passwd" },
		"output out":         func(d *JobDescription) { d.Outputs.Files = []string{"../x"} },
		"stderr absolute":    func(d *JobDescription) { d.Outputs.Stderr = "/tmp/err" },
		"queue with space":   func(d *JobDescription) { d.Batch.Queue = "a b" },
		"both cpu forms":     func(d *JobDescription) { d.Batch.NTasks = 8 },
		"negative memory":    func(d *JobDescription) { d.Batch.MemoryMB = -1 },
		"extra not option":   func(d *JobDescription) { d.Batch.ExtraArgs = []string{"rm"} },
		"extra with newline": func(d *JobDescription) { d.Batch.ExtraArgs = []string{"--x\n--y"} },
		"extra bare dash":    func(d *JobDescription) { d.Batch.ExtraArgs = []string{"-"} },
		"extra bare dashes":  func(d *JobDescription) { d.Batch.ExtraArgs = []string{"--"} },
		"empty output name":  func(d *JobDescription) { d.Outputs.Files = []string{""} },
		"gpu type colon":     func(d *JobDescription) { d.Batch.GPUs, d.Batch.GPUType = 1, "a100:2" },
		"gpu type comma":     func(d *JobDescription) { d.Batch.GPUs, d.Batch.GPUType = 1, "a100,mic" },
		"gpu type no gpus":   func(d *JobDescription) { d.Batch.GPUType = "a100" },
	}
	for name, mutate := range cases {
		d := validJob()
		mutate(&d)
		if err := d.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Options that would lose the batch job, or set what the agent sets,
// are refused in every spelling sbatch's getopt reads; others pass.
func TestRefusedExtraArg(t *testing.T) {
	for _, a := range []string{
		"--clusters=other", "--clusters", "--cluster=other", "--clust=x", "-M", "-Mother", "-M=other", "-vMother", "-HM",
		"--array=1-10", "-a1-10", "--wait", "-W", "-vW", "--chdir=/tmp", "-D/tmp", "--workdir=/tmp",
		"--output=/tmp/o", "--out=/tmp/o", "-o/tmp/o", "--error=/tmp/e", "-e/tmp/e", "--wrap=hostname",
		"--test-only", "--test", "--job-name=x", "-Jx", "--help", "-h", "--usage", "--version", "-V",
		"-Q", "--quiet", "-vQ",
	} {
		if err := RefusedExtraArg(a); err == nil {
			t.Errorf("%q was not refused", a)
		}
		d := validJob()
		d.Batch.ExtraArgs = []string{"--qos=debug", a}
		if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "is not allowed") {
			t.Errorf("Validate with %q: %v", a, err)
		}
	}
	for _, a := range []string{
		"--qos=debug", "--constraint=a100", "-Ca100", "--exclusive", "--cluster-constraint=x", "--wait-all-nodes=1",
		"--mail-type=END", "-Aabc", "-pMyPartition", "-q-M", "-t60", "--open-mode=append", "--hint=nomultithread",
		"--use-min-nodes", "--verbose", "-v", "-H", "--hold", "--export=NONE",
	} {
		if err := RefusedExtraArg(a); err != nil {
			t.Errorf("%q was refused: %v", a, err)
		}
	}
	if err := RefusedExtraArg("-M"); !strings.Contains(err.Error(), "-M/--clusters") {
		t.Errorf("the refusal does not name the option: %v", err)
	}
}

func TestParseJobDescription(t *testing.T) {
	d := validJob()
	raw, _ := json.Marshal(d)
	got, err := ParseJobDescription(raw)
	if err != nil || got.Digest() != d.Digest() {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := ParseJobDescription([]byte(`{"wrapper":"x","outputs":{},"batch":{},"extra":1}`)); err == nil {
		t.Fatal("an unknown field was accepted")
	}
	big := `{"wrapper":"` + strings.Repeat("x", MaxJobDescriptionBytes) + `"}`
	if _, err := ParseJobDescription([]byte(big)); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("an oversize description: %v", err)
	}
	other := validJob()
	other.Batch.WalltimeMinutes++
	if other.Digest() == d.Digest() {
		t.Fatal("different descriptions share a digest")
	}
}

func TestJobIDs(t *testing.T) {
	if id := JobID("anvil", "abcdefgh-123"); id != "site/anvil/abcdefgh-123" {
		t.Fatalf("JobID = %s", id)
	}
	if c, k, ok := ParseJobID("site/anvil/abcdefgh-123"); !ok || c != "anvil" || k != "abcdefgh-123" {
		t.Fatalf("ParseJobID: %s %s %v", c, k, ok)
	}
	for _, bad := range []string{"anvil/abcdefgh", "site/Anvil/abcdefgh", "site/anvil/short", "site/anvil/abc/defghijk",
		"batch/anvil/abcdefgh", "site/anvil/abcdefgh;rm"} {
		if _, _, ok := ParseJobID(bad); ok {
			t.Errorf("ParseJobID(%q) accepted", bad)
		}
	}
	if id := GridJobID("ap.example.org:8443", "anvil", "abcdefgh-123"); id != "site/ap.example.org:8443/anvil/abcdefgh-123" {
		t.Fatalf("GridJobID = %s", id)
	}
	for id, want := range map[string][3]string{
		"site/ap.example.org:8443/anvil/abcdefgh-123": {"ap.example.org:8443", "anvil", "abcdefgh-123"},
		"site/[::1]:8080/anvil/abcdefgh-123":          {"[::1]:8080", "anvil", "abcdefgh-123"},
		// Submitted before ids named the server.
		"site/anvil/abcdefgh-123": {"", "anvil", "abcdefgh-123"},
	} {
		s, c, k, ok := ParseGridJobID(id)
		if !ok || [3]string{s, c, k} != want {
			t.Errorf("ParseGridJobID(%q) = %q %q %q %v", id, s, c, k, ok)
		}
	}
	for _, bad := range []string{"site/AP.example.org/anvil/abcdefgh", "site//anvil/abcdefgh", "site/ap/anvil/short",
		"site/ap/x/anvil/abcdefgh", "batch/ap/anvil/abcdefgh", "site/a p/anvil/abcdefgh", "site/ap/anvil/abcdefgh/",
		"site/../anvil/abcdefgh", "site/./anvil/abcdefgh", "site/:::/anvil/abcdefgh", "site/..:8080/anvil/abcdefgh"} {
		if _, _, _, ok := ParseGridJobID(bad); ok {
			t.Errorf("ParseGridJobID(%q) accepted", bad)
		}
	}
	if JobPath("anvil", "abcdefgh") != "/api/v1/clusters/anvil/jobs/abcdefgh" {
		t.Fatalf("JobPath = %s", JobPath("anvil", "abcdefgh"))
	}
}
