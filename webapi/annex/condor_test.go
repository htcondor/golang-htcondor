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

package annex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
	"github.com/htcondor/golang-htcondor/siteagent/gahp"
)

func condorLaunch() Launch {
	l := agentLaunch()
	l.Cluster, l.ClusterID, l.Title, l.AnnexName = "ap2002", ClusterID(KindAgent, "ap2002"), "ap2002", "ap2002-alice"
	l.BatchSystem, l.Queue, l.Project = siteagent.BatchSystemHTCondor, "x86_64", ""
	l.Cores, l.GlideinCPUs, l.MemoryMB, l.GlideinMemoryMB, l.GPUs = 8, 8, 32000, 28800, 1
	return l
}

// The glidein on an HTCondor pool: no allocation, and no Slurm-only
// line; its submit lines go as batch_extra_submit_args with \n between.
func TestCondorGlideinSubmitFile(t *testing.T) {
	l := condorLaunch()
	c, err := (&Customization{BatchArgs: "+ProjectName = \"chtc\"\naccounting_group = group_physics"}).CheckFor(l.Kind, l.BatchSystem)
	if err != nil {
		t.Fatal(err)
	}
	l.Customize = c
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(submit, "\nbatch_extra_submit_args = +ProjectName = \"chtc\"\\naccounting_group = group_physics\n") ||
		strings.Contains(submit, "batch_project") {
		t.Fatalf("submit file:\n%s", submit)
	}
	ad := procAds(t, submit)[0]
	if got := str(t, ad, "BatchExtraSubmitArgs"); got != `+ProjectName = "chtc"\naccounting_group = group_physics` {
		t.Errorf("BatchExtraSubmitArgs = %q", got)
	}

	// Memory unknown: HTCondor's default, not Slurm's 1 MB.
	l.MemoryMB, l.GlideinMemoryMB = 0, 0
	if submit, err := l.SubmitFile(); err != nil || strings.Contains(submit, "remote_RequestMemory") {
		t.Errorf("no memory: %v\n%s", err, submit)
	}
	sl := agentLaunch()
	sl.MemoryMB = 0
	if submit, err := sl.SubmitFile(); err != nil || !strings.Contains(submit, "+remote_RequestMemory = 1\n") {
		t.Errorf("Slurm, no memory: %v\n%s", err, submit)
	}

	// An allocation, or unchecked lines, are refused.
	l = condorLaunch()
	l.Project = "abc123"
	if _, err := l.SubmitFile(); err == nil {
		t.Error("an allocation on an HTCondor pool was written")
	}
	l = condorLaunch()
	l.Customize = Customization{BatchArgs: "--qos=high"}
	if _, err := l.SubmitFile(); err == nil {
		t.Error("sbatch options were written for an HTCondor pool")
	}
}

// From the launch to the job the agent submits to the pool: the site
// GAHP reads the glidein's grid job, and the agent's submit description
// asks for its cores, memory, GPUs, hours and architecture, with the
// user's lines.
func TestCondorGlideinReachesTheAgent(t *testing.T) {
	iwd := t.TempDir()
	for _, f := range []string{ExecutableName, TokenFile} {
		if err := os.WriteFile(filepath.Join(iwd, f), []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := condorLaunch()
	l.Customize = Customization{BatchArgs: "+ProjectName = \"chtc\"\nrequirements = HasSingularity"}
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	spec, err := gahp.Parse(gridmanagerSubmitAd(t, procAds(t, submit)[0], iwd))
	if err != nil {
		t.Fatal(err)
	}
	b := spec.Description.Batch
	if b.Queue != "x86_64" || b.CPUsPerNode != 8 || b.MemoryMB != 32000 || b.GPUs != 1 || b.Project != "" ||
		len(b.ExtraArgs) != 0 || len(b.SubmitLines) != 2 {
		t.Fatalf("batch directives %+v", b)
	}
	if err := b.CheckFor(siteagent.BatchSystemHTCondor); err != nil {
		t.Fatal(err)
	}
	desc, err := agent.CondorSubmitDescription("/home/alice/htcondor-site-agent/key-0001", "key-0001", 1, "tok1", &spec.Description)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nrequest_cpus = 8\n", "\nrequest_memory = 32000\n", "\nrequest_gpus = 1\n",
		"\nallowed_execute_duration = 21600\n", "\nrequirements = (TARGET.Arch == \"x86_64\") && (HasSingularity)\n",
		"\n+ProjectName = \"chtc\"\n", "\ntransfer_input_files = " + ExecutableName} {
		if !strings.Contains(desc, want) {
			t.Errorf("the agent's submit description lacks %q:\n%s", want, desc)
		}
	}
}

func TestCustomizeSubmitLines(t *testing.T) {
	got, err := (&Customization{BatchArgs: "  +ProjectName = \"chtc\"\r\n\n accounting_group = g  \n"}).CheckFor(KindAgent, siteagent.BatchSystemHTCondor)
	if err != nil || got.BatchArgs != "+ProjectName = \"chtc\"\naccounting_group = g" {
		t.Fatalf("%q %v", got.BatchArgs, err)
	}
	check := func(args, want string) {
		t.Helper()
		_, err := (&Customization{BatchArgs: args}).CheckFor(KindAgent, siteagent.BatchSystemHTCondor)
		ce, ok := err.(*CustomizeError) //nolint:errorlint // Check returns the type itself
		if !ok || ce.Field != FieldBatchArgs || !strings.Contains(ce.Msg, want) {
			t.Errorf("%q: %v, want %q", args, err, want)
		}
	}
	check("--qos=high", "not name = value")
	check("request_cpus = 64", "the agent sets it")
	check("should_transfer_files = NO", "files move")
	check("+Foo = $(HOME)", "macro")
	check(`+Foo = "a\b"`, "cannot pass on")
	check("+A = 1\n+a = 2", "twice")
	check("+A = \x01", "control character")
	check("+A = \""+strings.Repeat("x", MaxBatchArgs)+"\"", "at most 1024")
	check("request_disk = 10 parsecs", "Extra submit lines: ")
	// TACC still refuses them; Slurm reads them as sbatch options.
	checkRefused(t, KindTapis, Customization{BatchArgs: "+A = 1"}, FieldBatchArgs, "not supported on TACC's clusters")
	checkRefused(t, KindAgent, Customization{BatchArgs: "+A = 1"}, FieldBatchArgs, "is not an option")
}
