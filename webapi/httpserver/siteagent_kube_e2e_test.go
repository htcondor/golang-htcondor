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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
	"github.com/htcondor/golang-htcondor/siteagent/kube"
	"github.com/htcondor/golang-htcondor/siteagent/kube/kubetest"
)

// fakeKubelet runs the pods the agent creates in a fake API server, on
// this machine: stage-in and stage-out are the agent's own commands,
// and the job is its wrapper under sh, each in a directory of the
// pod's, with the Secret's keys and the pod's annotations laid out as
// the kubelet lays out their volumes.
type fakeKubelet struct {
	t    *testing.T
	api  *kubetest.Server
	root string
	logs *lockedBuffer

	mu    sync.Mutex
	stops map[string]context.CancelFunc
	wg    sync.WaitGroup
}

func newFakeKubelet(t *testing.T, logs *lockedBuffer) *fakeKubelet {
	k := &fakeKubelet{t: t, api: kubetest.New(t, "jobs", "sa-token"), root: t.TempDir(), logs: logs,
		stops: map[string]context.CancelFunc{}}
	k.api.OnCreate = k.start
	k.api.OnPatch = k.annotate
	k.api.OnDelete = k.stop
	t.Cleanup(func() {
		k.mu.Lock()
		for _, stop := range k.stops {
			stop()
		}
		k.mu.Unlock()
		k.wg.Wait()
	})
	return k
}

func (k *fakeKubelet) dir(name string) string { return filepath.Join(k.root, name) }

// annotate writes a pod's annotations as the Downward API does.
func (k *fakeKubelet) annotate(p kube.Pod) {
	var b strings.Builder
	keys := make([]string, 0, len(p.Metadata.Annotations))
	for key := range p.Metadata.Annotations {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		b.WriteString(key + "=" + strconv.Quote(p.Metadata.Annotations[key]) + "\n")
	}
	path := filepath.Join(k.dir(p.Metadata.Name), "annotations")
	_ = os.WriteFile(path+".tmp", []byte(b.String()), 0o600)
	_ = os.Rename(path+".tmp", path)
}

func (k *fakeKubelet) stop(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if stop := k.stops[name]; stop != nil {
		stop()
	}
}

func (k *fakeKubelet) start(p kube.Pod) {
	ctx, cancel := context.WithCancel(context.Background())
	k.mu.Lock()
	k.stops[p.Metadata.Name] = cancel
	k.mu.Unlock()
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		k.run(ctx, p)
	}()
}

func running() kube.ContainerState {
	now := time.Now()
	return kube.ContainerState{Running: &kube.ContainerStateRunning{StartedAt: &now}}
}

func ended(code int32, msg string) kube.ContainerState {
	now := time.Now()
	return kube.ContainerState{Terminated: &kube.ContainerStateTerminated{ExitCode: code, Message: msg, StartedAt: &now, FinishedAt: &now}}
}

func (k *fakeKubelet) run(ctx context.Context, p kube.Pod) {
	name := p.Metadata.Name
	dir := k.dir(name)
	jobDir, transfer := filepath.Join(dir, "job"), filepath.Join(dir, "transfer")
	for _, d := range []string{jobDir, transfer} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			k.t.Errorf("pod %s: %v", name, err)
			return
		}
	}
	k.annotate(p)
	sec := k.api.Secret(name)
	if sec == nil {
		k.t.Errorf("pod %s has no Secret", name)
		return
	}
	for _, key := range []string{"transfer-token", "manifest.json"} {
		_ = os.WriteFile(filepath.Join(transfer, key), sec.Data[key], 0o600)
	}
	k.api.SetStatus(name, kube.PodStatus{Phase: kube.PodPending,
		InitContainerStatuses: []kube.ContainerStatus{{Name: "stage-in", State: running()}}})
	var out lockedBuffer
	if code := agent.Stage(ctx, "stage-in", []string{"--job-dir", jobDir, "--transfer-dir", transfer}, &out); code != 0 {
		_, _ = k.logs.Write([]byte("stage-in " + name + ": " + out.String()))
		k.api.SetStatus(name, kube.PodStatus{Phase: kube.PodFailed,
			InitContainerStatuses: []kube.ContainerStatus{{Name: "stage-in", State: ended(1, strings.TrimSpace(out.String()))}}})
		return
	}
	k.api.SetStatus(name, kube.PodStatus{Phase: kube.PodRunning, ContainerStatuses: []kube.ContainerStatus{
		{Name: "job", State: running()}, {Name: "stage-out", State: running()}}})
	cmd := exec.CommandContext(ctx, "sh", "./"+siteagent.WrapperName) //nolint:gosec // the job's wrapper, as the pod runs it
	cmd.Dir = jobDir
	err := cmd.Run()
	if ctx.Err() != nil {
		return // deleted
	}
	code := int32(0)
	if err != nil {
		code = 1
	}
	status, _ := os.ReadFile(filepath.Join(jobDir, siteagent.ExitStatusName)) //nolint:gosec // the test's own pod directory
	k.api.SetStatus(name, kube.PodStatus{Phase: kube.PodRunning, ContainerStatuses: []kube.ContainerStatus{
		{Name: "job", State: ended(code, strings.TrimSpace(string(status)))}, {Name: "stage-out", State: running()}}})
	out = lockedBuffer{}
	agent.Stage(ctx, "stage-out", []string{"--job-dir", jobDir, "--transfer-dir", transfer,
		"--pod-info", filepath.Join(dir, "annotations")}, &out)
	_, _ = k.logs.Write([]byte("stage-out " + name + ": " + out.String()))
}

// The real agent, sending jobs to Kubernetes, against the real server:
// each pod (run by a fake kubelet, with the agent's own stage-in and
// stage-out) fetches its inputs from the access point and sends its
// outputs back with its transfer token; the agent moves no files.
func TestSiteAgentKubernetesEndToEnd(t *testing.T) {
	e := newJobsE2E(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	kl := newFakeKubelet(t, e.logs)
	cfg := e.agentConfig(t, "agent-0.jobs.svc")
	cfg.Prober.BatchSystem = siteagent.BatchSystemKubernetes
	cfg.Kube = &agent.KubeConfig{Client: kl.api.Client(), StagerImage: "site-agent:test", DefaultImage: "busybox:test"}
	res := e.enroll(ctx, t, cfg)
	e.run(ctx, t, cfg, res.SessionID)
	gctx, stopGAHP := context.WithCancel(ctx)
	var gahpDone sync.WaitGroup
	gahpDone.Add(1)
	go func() {
		defer gahpDone.Done()
		e.serveInputs(gctx, t)
	}()
	defer gahpDone.Wait()
	defer stopGAHP()

	t.Run("inputs in, outputs out", func(t *testing.T) {
		script := []byte("#!/bin/sh\necho \"hello from a pod with $1\"\ntr a-z A-Z < data/input.txt > output.txt\nexit 3\n")
		input := []byte("some input\n")
		desc := e.describe("pod-job-0001", wrapperFor("./hello.sh 'an argument'"),
			[]siteagent.InputFile{{Name: "hello.sh", Mode: 0o755}, {Name: "data/input.txt"}},
			[][]byte{script, input},
			siteagent.OutputSpec{Stdout: "_condor_stdout", Stderr: "_condor_stderr", Files: []string{"output.txt"}},
			siteagent.BatchDirectives{CPUsPerNode: 1, MemoryMB: 500, WalltimeMinutes: 10})
		v, err := e.gahp.CreateJob(ctx, "anvil", "pod-job-0001", desc, 30*time.Second)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if !strings.HasPrefix(v.Ad.BatchJobID, "htcondor-job-") {
			t.Fatalf("submitted: %+v\nlog:\n%s", v, e.logs.String())
		}
		pod := kl.api.Pod(v.Ad.BatchJobID)
		if pod == nil || pod.Spec.Containers[0].Image != "busybox:test" || pod.Spec.InitContainers[0].Image != "site-agent:test" {
			t.Fatalf("pod %+v", pod)
		}
		v = e.waitFor(ctx, t, "pod-job-0001", "finished", inState(siteagent.JobFinished))
		names := []string{}
		for _, o := range v.Outputs {
			names = append(names, o.Name)
		}
		if !slices.Equal(names, []string{"_condor_stdout", "_condor_stderr", "output.txt"}) {
			t.Fatalf("outputs %v", names)
		}
		got := e.fetchOutputs(ctx, t, v)
		if got["output.txt"] != "SOME INPUT\n" || got["_condor_stdout"] != "hello from a pod with an argument\n" {
			t.Fatalf("outputs %q", got)
		}
		v = e.waitFor(ctx, t, "pod-job-0001", "completed", inState(siteagent.JobCompleted))
		if v.Ad.ExitCode == nil || *v.Ad.ExitCode != 3 || v.Ad.JobStatus != siteagent.StatusCompleted {
			t.Fatalf("completed ad %+v", v.Ad)
		}
		// Nothing went through the agent: it was never asked to send.
		var n int
		_ = e.f.server.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM site_agent_tasks WHERE kind = ?`,
			siteagent.TaskJobSendOutput).Scan(&n)
		if n != 0 {
			t.Fatalf("%d send_output tasks", n)
		}
		if _, err := e.gahp.DeleteJob(ctx, "anvil", "pod-job-0001", 10*time.Second); err != nil {
			t.Fatal(err)
		}
		e.waitFor(ctx, t, "pod-job-0001", "cleaned", inState(siteagent.JobCleaned))
		if p, s := kl.api.Pods(), kl.api.Secrets(); len(p) != 0 || len(s) != 0 {
			t.Fatalf("after clean-up: pods %v secrets %v", p, s)
		}
	})

	t.Run("missing output", func(t *testing.T) {
		desc := e.describe("pod-job-0002", wrapperFor("true"), nil, nil,
			siteagent.OutputSpec{Stdout: "_condor_stdout", Files: []string{"never.txt"}}, siteagent.BatchDirectives{})
		if _, err := e.gahp.CreateJob(ctx, "anvil", "pod-job-0002", desc, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		v := e.waitFor(ctx, t, "pod-job-0002", "held", inState(siteagent.JobHeld))
		if v.Ad.HoldReasonCode != siteagent.HoldCodeTransferOutputError || !strings.Contains(v.Ad.HoldReason, "never.txt") {
			t.Fatalf("held ad %+v", v.Ad)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		desc := e.describe("pod-job-0003", wrapperFor("sleep 600"), nil, nil, siteagent.OutputSpec{}, siteagent.BatchDirectives{})
		v, err := e.gahp.CreateJob(ctx, "anvil", "pod-job-0003", desc, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		e.waitFor(ctx, t, "pod-job-0003", "running", inState(siteagent.JobRunning))
		if _, err := e.gahp.DeleteJob(ctx, "anvil", "pod-job-0003", 10*time.Second); err != nil {
			t.Fatal(err)
		}
		e.waitFor(ctx, t, "pod-job-0003", "cleaned", inState(siteagent.JobCleaned))
		if kl.api.Pod(v.Ad.BatchJobID) != nil || kl.api.Secret(v.Ad.BatchJobID) != nil {
			t.Fatal("the cancelled job's pod or Secret is still there")
		}
	})
}
