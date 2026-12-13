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

package agent

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/kube"
	"github.com/htcondor/golang-htcondor/siteagent/kube/kubetest"
)

const testServer = "https://ap.example.org"

func testKubeBackend(t *testing.T) (*kubeBackend, *kubetest.Server) {
	t.Helper()
	api := kubetest.New(t, "jobs", "sa-token")
	b, err := newKubeBackend(KubeConfig{Client: api.Client(), StagerImage: "agent:1", DefaultImage: "busybox:1"},
		testServer, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return b, api
}

func credentialDesc() *siteagent.JobDescription {
	return &siteagent.JobDescription{
		Wrapper: "#!/bin/sh\n./run.sh\n",
		Inputs: []siteagent.InputFile{{Name: "run.sh", Size: 3, SHA256: strings.Repeat("a", 64), Mode: 0o755},
			{Name: "idtoken", Size: 1, SHA256: strings.Repeat("b", 64)}},
		Outputs:    siteagent.OutputSpec{Stdout: "out", Files: []string{"result.txt"}},
		Credential: &siteagent.CredentialRequest{Name: "idtoken", Levels: []string{"READ"}},
		Batch: siteagent.BatchDirectives{CPUsPerNode: 2, MemoryMB: 3000, GPUs: 1, DiskMB: 5000, WalltimeMinutes: 90,
			Image: "python:3.13"},
	}
}

func mountsOf(c kube.Container) map[string]string {
	out := map[string]string{}
	for _, m := range c.VolumeMounts {
		out[m.Name] = m.MountPath
	}
	return out
}

func volume(p *kube.Pod, name string) *kube.Volume {
	for i := range p.Spec.Volumes {
		if p.Spec.Volumes[i].Name == name {
			return &p.Spec.Volumes[i]
		}
	}
	return nil
}

// The pod: the job container sees the job's directory and its
// credential and nothing of the transfer token; the stagers see the
// token and manifest and not the credential; resources come from the
// job; nothing mounts the ServiceAccount.
func TestKubePodSpec(t *testing.T) { //nolint:gocyclo // one pod, field by field
	b, _ := testKubeBackend(t)
	pod, err := b.podSpec("job-key-001", 2, credentialDesc())
	if err != nil {
		t.Fatal(err)
	}
	name := b.podName("job-key-001", 2)
	if pod.Metadata.Name != name || !b.validID(name) || b.validID("htcondor-job-x-1") {
		t.Fatalf("name %q", pod.Metadata.Name)
	}
	if l := pod.Metadata.Labels; l[kubeLabelManagedBy] != kubeManagedBy || l[kubeLabelServer] != b.serverTag ||
		l[kubeLabelJob] != b.jobTag("job-key-001") || l[kubeLabelGeneration] != "2" {
		t.Fatalf("labels %v", l)
	}
	if a := pod.Metadata.Annotations; a[kubeAnnotKey] != "job-key-001" || a[kubeAnnotWalltime] != "90" {
		t.Fatalf("annotations %v", a)
	}
	if s := pod.Spec; s.RestartPolicy != "Never" || s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken ||
		s.EnableServiceLinks == nil || *s.EnableServiceLinks || s.ActiveDeadlineSeconds != nil {
		t.Fatalf("spec %+v", s)
	}
	if len(pod.Spec.InitContainers) != 1 || len(pod.Spec.Containers) != 2 {
		t.Fatalf("containers %+v", pod.Spec)
	}
	in, job, out := pod.Spec.InitContainers[0], pod.Spec.Containers[0], pod.Spec.Containers[1]
	if in.Name != containerStageIn || job.Name != containerJob || out.Name != containerStageOut {
		t.Fatalf("container names %s %s %s", in.Name, job.Name, out.Name)
	}
	if in.Image != "agent:1" || out.Image != "agent:1" || job.Image != "python:3.13" ||
		!slices.Equal(in.Command, []string{DefaultStagerCommand, "stage-in"}) ||
		!slices.Equal(out.Command, []string{DefaultStagerCommand, "stage-out"}) {
		t.Fatalf("images or commands: %+v %+v %+v", in, job, out)
	}
	if m := mountsOf(job); len(m) != 2 || m["job"] != podJobDir || m["credential"] != podCredentialDir {
		t.Fatalf("job container mounts %v", m)
	}
	if m := mountsOf(in); len(m) != 2 || m["transfer"] != podTransferDir || m["job"] != podJobDir {
		t.Fatalf("stage-in mounts %v", m)
	}
	if m := mountsOf(out); len(m) != 3 || m["transfer"] != podTransferDir || m["podinfo"] != podInfoDir {
		t.Fatalf("stage-out mounts %v", m)
	}
	for _, mt := range out.VolumeMounts {
		if !mt.ReadOnly {
			t.Fatalf("stage-out mounts %s writable", mt.Name)
		}
	}
	tv, cv := volume(pod, "transfer"), volume(pod, "credential")
	if tv == nil || tv.Secret == nil || tv.Secret.SecretName != name || len(tv.Secret.Items) != 2 {
		t.Fatalf("transfer volume %+v", tv)
	}
	for _, it := range tv.Secret.Items {
		if it.Key == secretCredential {
			t.Fatal("the stagers' volume holds the credential")
		}
	}
	if cv == nil || cv.Secret == nil || len(cv.Secret.Items) != 1 || cv.Secret.Items[0].Key != secretCredential ||
		cv.Secret.Optional == nil || !*cv.Secret.Optional {
		t.Fatalf("credential volume %+v", cv)
	}
	if jd := volume(pod, "job"); jd == nil || jd.EmptyDir == nil || jd.EmptyDir.SizeLimit != "5000Mi" {
		t.Fatalf("job directory %+v", jd)
	}
	r := job.Resources
	if r.Requests["cpu"] != "2" || r.Requests["memory"] != "3000Mi" || r.Limits["memory"] != "3000Mi" ||
		r.Requests["nvidia.com/gpu"] != "1" || r.Limits["nvidia.com/gpu"] != "1" || r.Requests["ephemeral-storage"] != "5000Mi" {
		t.Fatalf("resources %+v", r)
	}
	if in.SecurityContext == nil || *in.SecurityContext.AllowPrivilegeEscalation || !*in.SecurityContext.RunAsNonRoot {
		t.Fatalf("stager security %+v", in.SecurityContext)
	}

	// No credential: no credential volume; no image: the default; none
	// at all: refused.
	d := credentialDesc()
	d.Credential, d.Batch.Image = nil, ""
	pod, err = b.podSpec("job-key-002", 1, d)
	if err != nil || volume(pod, "credential") != nil || pod.Spec.Containers[0].Image != "busybox:1" ||
		len(mountsOf(pod.Spec.Containers[0])) != 1 {
		t.Fatalf("without a credential or image: %+v %v", pod, err)
	}
	b.cfg.DefaultImage = ""
	if _, err := b.podSpec("job-key-002", 1, d); err == nil || !strings.Contains(err.Error(), "no container image") {
		t.Fatalf("no image at all: %v", err)
	}
}

// create writes the Secret (the token, the manifest, the credential)
// and the pod; done again, it brings the Secret up to date and keeps
// the pod.
func TestKubeCreate(t *testing.T) {
	b, api := testKubeBackend(t)
	ctx := t.Context()
	now := time.Now()
	tr := &siteagent.JobCredential{Token: siteagent.TransferTokenPrefix + "first", Expiry: now.Add(time.Hour)}
	cred := &siteagent.JobCredential{Token: "a.b.c"}
	name, err := b.create(ctx, "job-key-001", 1, credentialDesc(), tr, cred, now)
	if err != nil {
		t.Fatal(err)
	}
	sec := api.Secret(name)
	if sec == nil || string(sec.Data[secretTransferToken]) != "htsjt_first" || string(sec.Data[secretCredential]) != "a.b.c\n" {
		t.Fatalf("secret %+v", sec)
	}
	var man podManifest
	if err := json.Unmarshal(sec.Data[secretManifest], &man); err != nil || man.Server != testServer || man.Key != "job-key-001" ||
		man.Generation != 1 || man.Credential != "idtoken" || len(man.Inputs) != 2 || man.Outputs.Stdout != "out" {
		t.Fatalf("manifest %+v %v", man, err)
	}
	if sec.Metadata.Annotations[kubeAnnotTransferExpires] != tr.Expiry.UTC().Format(time.RFC3339) ||
		sec.Metadata.Labels[kubeLabelJob] != b.jobTag("job-key-001") {
		t.Fatalf("secret metadata %+v", sec.Metadata)
	}
	if api.Pod(name) == nil {
		t.Fatal("no pod")
	}
	tr2 := &siteagent.JobCredential{Token: siteagent.TransferTokenPrefix + "second", Expiry: now.Add(time.Hour)}
	if _, err := b.create(ctx, "job-key-001", 1, credentialDesc(), tr2, cred, now); err != nil {
		t.Fatalf("again: %v", err)
	}
	if string(api.Secret(name).Data[secretTransferToken]) != "htsjt_second" {
		t.Fatal("the Secret was not brought up to date")
	}
	// Another generation's pods and Secrets go; this one's stay.
	if _, err := b.create(ctx, "job-key-001", 2, credentialDesc(), tr2, cred, now); err != nil {
		t.Fatal(err)
	}
	if err := b.removeOther(ctx, "job-key-001", 2); err != nil {
		t.Fatal(err)
	}
	two := b.podName("job-key-001", 2)
	if !slices.Equal(api.Pods(), []string{two}) || !slices.Equal(api.Secrets(), []string{two}) {
		t.Fatalf("after removing others: %v %v", api.Pods(), api.Secrets())
	}
	if err := b.removeOther(ctx, "job-key-001", 0); err != nil || len(api.Pods()) != 0 || len(api.Secrets()) != 0 {
		t.Fatalf("after removing all: %v %v %v", api.Pods(), api.Secrets(), err)
	}
}

func at(minute int) *time.Time {
	t := time.Date(2026, 12, 1, 10, minute, 0, 0, time.UTC)
	return &t
}

func terminated(code int32, reason, msg string) kube.ContainerState {
	return kube.ContainerState{Terminated: &kube.ContainerStateTerminated{ExitCode: code, Reason: reason, Message: msg,
		StartedAt: at(0), FinishedAt: at(5)}}
}

// A pod's state, and the end the backend makes of it.
func TestKubeEnds(t *testing.T) {
	b, _ := testKubeBackend(t)
	running := kube.ContainerState{Running: &kube.ContainerStateRunning{StartedAt: at(0)}}
	for _, c := range []struct {
		name      string
		status    kube.PodStatus
		deleted   bool
		gone      bool
		cancel    bool
		queue     string // the state queueState gives; "" for ended
		end       string
		code, sub int
		exit      *int
		reason    string
	}{
		{name: "pending", status: kube.PodStatus{Phase: kube.PodPending}, queue: siteagent.BatchQueued},
		{name: "staging in", status: kube.PodStatus{Phase: kube.PodPending,
			InitContainerStatuses: []kube.ContainerStatus{{Name: containerStageIn, State: running}}}, queue: siteagent.BatchQueued},
		{name: "running", status: kube.PodStatus{Phase: kube.PodRunning,
			ContainerStatuses: []kube.ContainerStatus{{Name: containerJob, State: running}}}, queue: siteagent.BatchRunning},
		{name: "finished", status: kube.PodStatus{Phase: kube.PodRunning,
			ContainerStatuses: []kube.ContainerStatus{{Name: containerJob, State: terminated(0, "Completed", "3")},
				{Name: containerStageOut, State: running}}}, end: siteagent.BatchFinished, exit: ptr(3)},
		{name: "no exit status", status: kube.PodStatus{Phase: kube.PodRunning,
			ContainerStatuses: []kube.ContainerStatus{{Name: containerJob, State: terminated(127, "Error", "")}}},
			end: siteagent.BatchStopped, reason: "without the job wrapper recording an exit status"},
		{name: "OOM", status: kube.PodStatus{Phase: kube.PodRunning,
			ContainerStatuses: []kube.ContainerStatus{{Name: containerJob, State: terminated(137, "OOMKilled", "")}}},
			end: siteagent.BatchStopped, code: siteagent.HoldCodeJobOutOfResources, sub: siteagent.HoldSubCodeMemory,
			reason: "Kubernetes ended it (OUT_OF_MEMORY)"},
		{name: "walltime", status: kube.PodStatus{Phase: kube.PodFailed, Reason: "DeadlineExceeded"},
			end: siteagent.BatchStopped, code: siteagent.HoldCodeJobExecuteExceeded, reason: "batch_runtime of 90 minutes"},
		{name: "evicted", status: kube.PodStatus{Phase: kube.PodFailed, Reason: "Evicted", Message: "low on disk"},
			end: siteagent.BatchStopped, reason: "Evicted low on disk"},
		{name: "stage-in failed", status: kube.PodStatus{Phase: kube.PodFailed,
			InitContainerStatuses: []kube.ContainerStatus{{Name: containerStageIn, State: terminated(1, "Error", "input \"x\": 404")}}},
			end: siteagent.BatchStopped, code: siteagent.HoldCodeTransferInputError, reason: `input "x": 404`},
		{name: "bad image", status: kube.PodStatus{Phase: kube.PodPending, ContainerStatuses: []kube.ContainerStatus{{Name: containerJob,
			State: kube.ContainerState{Waiting: &kube.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "no such image"}}}}},
			end: siteagent.BatchStopped, reason: "ImagePullBackOff: no such image"},
		{name: "gone", gone: true, end: siteagent.BatchStopped, reason: "deleted before the job finished"},
		{name: "gone, cancelled", gone: true, cancel: true, end: siteagent.BatchCancelled},
		{name: "deleted at the site", deleted: true, status: kube.PodStatus{Phase: kube.PodRunning}, end: siteagent.BatchRemoved},
		{name: "deleted, cancelled", deleted: true, cancel: true, status: kube.PodStatus{Phase: kube.PodRunning}, end: siteagent.BatchCancelled},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := b.podName("job-key-001", 1)
			var q map[string]QueueEntry
			if c.gone {
				var err error
				if q, err = b.queue(t.Context(), []string{id}); err != nil {
					t.Fatal(err)
				}
			} else {
				p := &kube.Pod{Metadata: kube.ObjectMeta{Name: id}, Status: c.status}
				if c.deleted {
					p.Metadata.DeletionTimestamp = at(9)
				}
				e, acct := podState(p)
				b.mu.Lock()
				if acct != nil {
					b.ended[id] = *acct
				}
				b.mu.Unlock()
				q = map[string]QueueEntry{id: e}
			}
			st, _ := b.queueState(q[id])
			if st != c.queue {
				t.Fatalf("queue state %q, want %q", st, c.queue)
			}
			if c.queue != "" {
				return
			}
			acct, ok := b.takeEnded(id)
			if !ok {
				t.Fatal("no record of the end")
			}
			state, ad := b.classifyEnd(EndFacts{Acct: &acct, CancelRequested: c.cancel, WalltimeMinutes: 90, MemoryMB: 3000})
			if state != c.end || ad.HoldReasonCode != c.code || ad.HoldReasonSubCode != c.sub ||
				!strings.Contains(ad.HoldReason+ad.ExitReason, c.reason) {
				t.Fatalf("end %q %+v, want %q code %d.%d %q", state, ad, c.end, c.code, c.sub, c.reason)
			}
			if c.exit != nil && (ad.ExitCode == nil || *ad.ExitCode != *c.exit || ad.JobStatus != siteagent.StatusCompleted) {
				t.Fatalf("exit %+v", ad)
			}
		})
	}
}

// A job that runs past its walltime has its pod given a deadline that
// has passed, once.
func TestKubeWalltime(t *testing.T) {
	b, api := testKubeBackend(t)
	ctx := t.Context()
	d := credentialDesc()
	d.Credential = nil
	pod, err := b.podSpec("job-key-001", 1, d)
	if err != nil {
		t.Fatal(err)
	}
	api.PutPod(*pod)
	start := time.Now().Add(-100 * time.Minute)
	api.SetStatus(pod.Metadata.Name, kube.PodStatus{Phase: kube.PodRunning, StartTime: &start,
		ContainerStatuses: []kube.ContainerStatus{{Name: containerJob, State: kube.ContainerState{Running: &kube.ContainerStateRunning{StartedAt: &start}}}}})
	b.now = func() time.Time { return start.Add(80 * time.Minute) }
	if _, err := b.queue(ctx, []string{pod.Metadata.Name}); err != nil {
		t.Fatal(err)
	}
	if p := api.Pod(pod.Metadata.Name); p.Spec.ActiveDeadlineSeconds != nil {
		t.Fatalf("a deadline before the walltime: %d", *p.Spec.ActiveDeadlineSeconds)
	}
	b.now = func() time.Time { return start.Add(91 * time.Minute) }
	if _, err := b.queue(ctx, []string{pod.Metadata.Name}); err != nil {
		t.Fatal(err)
	}
	p := api.Pod(pod.Metadata.Name)
	if p.Spec.ActiveDeadlineSeconds == nil || *p.Spec.ActiveDeadlineSeconds != 91*60 {
		t.Fatalf("deadline %v", p.Spec.ActiveDeadlineSeconds)
	}
}

// tokenServer answers token exchanges, for the credential and the
// transfer token, and the agent's status reports, holding back the ends
// it is told to.
type tokenServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	refuse   bool
	n        int
	got      []url.Values
	waiting  map[string]bool
	reports  []siteagent.AgentJobUpdate
	accepted []siteagent.AgentJobUpdate
}

func newTokenServer(t *testing.T) *tokenServer {
	s := &tokenServer{waiting: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, siteagent.Metadata{Issuer: s.srv.URL, TokenEndpoint: s.srv.URL + "/oauth2/token",
			DeviceAuthorizationEndpoint: s.srv.URL + "/oauth2/device"})
	})
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, r.PostForm)
		if s.refuse {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "the job is done"})
			return
		}
		s.n++
		now := time.Now()
		tok := fakeJWT(now, now.Add(4*time.Hour))
		if r.PostForm.Get("requested_token_type") == siteagent.SiteJobTransferTokenType {
			tok = siteagent.TransferTokenPrefix + "t" + strconv.Itoa(s.n)
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST "+siteagent.PathAgentJobsStatus, func(w http.ResponseWriter, r *http.Request) {
		var rep siteagent.JobStatusReport
		_ = json.NewDecoder(r.Body).Decode(&rep)
		s.mu.Lock()
		defer s.mu.Unlock()
		resp := siteagent.JobStatusReportResponse{}
		for _, u := range rep.Jobs {
			s.reports = append(s.reports, u)
			if u.OutputsFromPod && s.waiting[u.Key] {
				resp.Waiting = append(resp.Waiting, u.Key)
				continue
			}
			s.accepted = append(s.accepted, u)
			resp.Accepted++
		}
		writeJSON(w, http.StatusOK, resp)
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *tokenServer) client() *siteagent.Client {
	cl := siteagent.NewClient(s.srv.URL, s.srv.Client())
	cl.Tokens = siteagent.NewTokenSource(cl, nil, siteagent.Token{AccessToken: "access", Expiry: time.Now().Add(time.Hour)}, nil)
	return cl
}

func (s *tokenServer) requested() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, v := range s.got {
		out = append(out, v.Get("requested_token_type"))
	}
	return out
}

// kubeManager is a job manager sending jobs to the fake API.
func kubeManager(t *testing.T, ts *tokenServer) (*jobManager, *kubeBackend, *kubetest.Server) {
	t.Helper()
	b, api := testKubeBackend(t)
	m := testManager(ts.client(), &scriptRunner{}, t.TempDir())
	m.kube = b
	m.useBatchSystem(siteagent.BatchSystemKubernetes)
	return m, b, api
}

// The job manager's pod path: a submit obtains both tokens and makes
// the Secret and pod, once; the pod's state is reported; its end marks
// the pod and takes the credential out, and the report waits for the
// pod's output list before the job is let go; cleanup removes all.
func TestKubeJobManager(t *testing.T) { //nolint:gocyclo // one job's life
	ts := newTokenServer(t)
	m, b, api := kubeManager(t, ts)
	ctx := t.Context()
	d := *credentialDesc()
	res := m.handle(ctx, submitTask(t, "job-key-001", 1, d))
	id := batchID(t, res)
	if id != b.podName("job-key-001", 1) || api.Pod(id) == nil || api.Secret(id) == nil {
		t.Fatalf("submitted %q; pods %v secrets %v", id, api.Pods(), api.Secrets())
	}
	if got := ts.requested(); !slices.Equal(got, []string{siteagent.SiteJobTransferTokenType, siteagent.TokenTypeJWT}) {
		t.Fatalf("exchanges %v", got)
	}
	// Again: the pod is there; nothing more is asked.
	if again := batchID(t, m.handle(ctx, submitTask(t, "job-key-001", 1, d))); again != id || len(ts.requested()) != 2 {
		t.Fatalf("submit again: %q, %d exchanges", again, len(ts.requested()))
	}

	start := time.Now()
	api.SetStatus(id, kube.PodStatus{Phase: kube.PodRunning, StartTime: &start, ContainerStatuses: []kube.ContainerStatus{
		{Name: containerJob, State: kube.ContainerState{Running: &kube.ContainerStateRunning{StartedAt: &start}}}}})
	m.cycle(ctx)
	if u := ts.accepted[len(ts.accepted)-1]; u.State != siteagent.BatchRunning || u.Ad.BatchJobID != id {
		t.Fatalf("running report %+v", u)
	}

	ts.mu.Lock()
	ts.waiting["job-key-001"] = true
	ts.mu.Unlock()
	api.SetStatus(id, kube.PodStatus{Phase: kube.PodRunning, ContainerStatuses: []kube.ContainerStatus{
		{Name: containerJob, State: terminated(0, "Completed", "7")}, {Name: containerStageOut, State: kube.ContainerState{
			Running: &kube.ContainerStateRunning{}}}}})
	m.cycle(ctx)
	p := api.Pod(id)
	var end podEndedMark
	if err := json.Unmarshal([]byte(p.Metadata.Annotations[kubeAnnotEnded]), &end); err != nil || end.State != siteagent.BatchFinished ||
		end.Generation != 1 || end.ExitCode == nil || *end.ExitCode != 7 {
		t.Fatalf("ended mark %q %v", p.Metadata.Annotations[kubeAnnotEnded], err)
	}
	if _, ok := api.Secret(id).Data[secretCredential]; ok {
		t.Fatal("the credential is still in the Secret after the job's end")
	}
	last := ts.reports[len(ts.reports)-1]
	if last.State != siteagent.BatchFinished || !last.OutputsFromPod || len(last.Outputs) != 0 || *last.Ad.ExitCode != 7 {
		t.Fatalf("end report %+v", last)
	}
	if !slices.Equal(m.trackedKeys(), []string{"job-key-001"}) {
		t.Fatal("a held-back end was let go")
	}
	// Sent again until the server takes it.
	n := len(ts.reports)
	m.cycle(ctx)
	if len(ts.reports) != n+1 {
		t.Fatalf("the held-back end was not sent again: %d reports", len(ts.reports))
	}
	ts.mu.Lock()
	ts.waiting["job-key-001"] = false
	ts.mu.Unlock()
	m.cycle(ctx)
	m.mu.Lock()
	serving := m.jobs["job-key-001"] != nil && m.jobs["job-key-001"].serving
	m.mu.Unlock()
	if !serving {
		t.Fatalf("not watched while its pod serves the outputs: %v", m.trackedKeys())
	}
	// Watched, and nothing more is reported while the pod is there.
	n = len(ts.reports)
	m.cycle(ctx)
	if len(ts.reports) != n {
		t.Fatalf("reported %+v while the pod serves", ts.reports[n:])
	}

	// Cleanup removes the pod and Secret, and stops the watch.
	if res := m.handle(ctx, jobTask(siteagent.TaskJobCleanup, "job-key-001")); !res.OK || len(api.Pods()) != 0 || len(api.Secrets()) != 0 ||
		len(m.trackedKeys()) != 0 {
		t.Fatalf("cleanup: %+v; pods %v secrets %v tracked %v", res, api.Pods(), api.Secrets(), m.trackedKeys())
	}
}

// An end held back for the pod's list becomes a hold when the pod's
// stage-out container stops, or the list is long in coming.
func TestKubeListingWaitedOut(t *testing.T) {
	for _, c := range []struct {
		name     string
		stageOut kube.ContainerState
		since    time.Duration
		reason   string
	}{
		{"stage-out stopped", terminated(1, "Error", "listing the outputs: 403"), 0, "could not be listed: its stage-out container stopped: listing the outputs: 403"},
		{"too long", kube.ContainerState{Running: &kube.ContainerStateRunning{}}, podListingWait + time.Minute, "did not list them within"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts := newTokenServer(t)
			ts.waiting["job-key-001"] = true
			m, _, api := kubeManager(t, ts)
			d := *credentialDesc()
			d.Credential = nil
			id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-001", 1, d)))
			api.SetStatus(id, kube.PodStatus{Phase: kube.PodRunning, ContainerStatuses: []kube.ContainerStatus{
				{Name: containerJob, State: terminated(0, "Completed", "0")}, {Name: containerStageOut, State: c.stageOut}}})
			m.cycle(t.Context())
			m.mu.Lock()
			if tr := m.jobs["job-key-001"]; tr != nil {
				tr.waitingSince = time.Now().Add(-c.since)
				tr.markedAt = time.Now().Add(-c.since)
			}
			m.mu.Unlock()
			m.cycle(t.Context())
			last := ts.reports[len(ts.reports)-1]
			if last.State != siteagent.BatchStopped || last.OutputsFromPod || last.Ad.HoldReasonCode != siteagent.HoldCodeTransferOutputError ||
				!strings.Contains(last.Ad.HoldReason, c.reason) {
				t.Fatalf("report %+v", last)
			}
		})
	}
}

// The credential in a pod's Secret is renewed when due, and the
// transfer token at half its life, for as long as the Secret is there;
// a refused transfer token is not asked for again for a while.
func TestKubeRenewals(t *testing.T) {
	ts := newTokenServer(t)
	m, b, api := kubeManager(t, ts)
	ctx := t.Context()
	d := *credentialDesc()
	id := batchID(t, m.handle(ctx, submitTask(t, "job-key-001", 1, d)))
	exchanges := len(ts.requested())

	// Fresh: nothing asked.
	now := time.Now()
	m.renewCredentials(ctx, now)
	m.renewTransferTokens(ctx, now)
	if len(ts.requested()) != exchanges {
		t.Fatalf("fresh tokens were renewed: %v", ts.requested())
	}
	// The credential near its end: renewed into the Secret.
	old := fakeJWT(now.Add(-4*time.Hour), now.Add(5*time.Minute))
	sec := api.Secret(id)
	sec.Data[secretCredential] = []byte(old + "\n")
	if _, err := b.cl.UpdateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	m.renewCredentials(ctx, now)
	if got := string(api.Secret(id).Data[secretCredential]); got == old+"\n" || !strings.HasSuffix(got, "\n") {
		t.Fatalf("credential not renewed: %q", got)
	}
	// The transfer token at half its life: renewed, the times moved.
	later := now.Add(31 * time.Minute)
	m.renewTransferTokens(ctx, later)
	sec = api.Secret(id)
	if string(sec.Data[secretTransferToken]) == "htsjt_t1" || sec.Metadata.Annotations[kubeAnnotTransferIssued] != later.UTC().Format(time.RFC3339) {
		t.Fatalf("transfer token not renewed: %q %v", sec.Data[secretTransferToken], sec.Metadata.Annotations)
	}
	// Refused: left, and not asked again within credentialRetry.
	ts.mu.Lock()
	ts.refuse = true
	ts.mu.Unlock()
	n := len(ts.requested())
	m.renewTransferTokens(ctx, later.Add(31*time.Minute))
	m.renewTransferTokens(ctx, later.Add(32*time.Minute))
	if len(ts.requested()) != n+1 {
		t.Fatalf("a refused transfer token was asked again at once: %d", len(ts.requested())-n)
	}
	// The job's end takes the credential; no renewal puts it back.
	m.mu.Lock()
	tr := m.jobs["job-key-001"]
	m.mu.Unlock()
	m.finish(tr, EndFacts{Acct: &Accounting{State: "COMPLETED", ExitStatus: ptr(0)}})
	ts.mu.Lock()
	ts.refuse = false
	ts.mu.Unlock()
	m.renewCredentials(ctx, now.Add(5*time.Hour))
	if _, ok := api.Secret(id).Data[secretCredential]; ok {
		t.Fatal("a renewal wrote an ended job's credential back")
	}
}

// kubernetes manifest prints the ServiceAccount, its Role (pods and
// Secrets, nothing else), the state claim and the Deployment, with the
// image in both places it runs, and refuses values that are not names.
func TestKubernetesManifest(t *testing.T) {
	var out, errb strings.Builder
	code := kubernetesCommand([]string{"manifest", "--server", "https://ap.example.org", "--namespace", "team-a",
		"--image", "registry.example.org/agent:v1", "--default-image", "python:3.13"}, &out, &errb)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	m := out.String()
	for _, want := range []string{
		"kind: ServiceAccount", "kind: Role\n", "kind: RoleBinding", "kind: PersistentVolumeClaim", "kind: Deployment",
		"namespace: team-a", `resources: ["pods"]`, `verbs: ["create", "get", "list", "patch", "delete"]`,
		`resources: ["secrets"]`, `verbs: ["create", "get", "list", "update", "delete"]`,
		"type: Recreate", "replicas: 1", "image: registry.example.org/agent:v1", "- --stager-image\n            - registry.example.org/agent:v1",
		"- --default-image\n            - python:3.13", "- kubernetes", "enroll --server https://ap.example.org",
		"accessModes: [\"ReadWriteOnce\"]",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("the manifest lacks %q", want)
		}
	}
	if strings.Count(m, "\n---\n") != 4 || strings.Contains(m, "clusterrole") || strings.Contains(m, "ClusterRole") {
		t.Errorf("manifest documents:\n%s", m)
	}
	for _, bad := range [][]string{
		{"manifest"},
		{"manifest", "--server", "https://ap.example.org", "--namespace", "Not_A_Name"},
		{"manifest", "--server", "https://ap.example.org", "--image", "a b"},
		{"manifest", "--server", "https://ap.example.org", "--storage-size", "lots"},
		{"other"},
	} {
		if code := kubernetesCommand(bad, &out, &errb); code != exitUsage {
			t.Errorf("%v: exit %d", bad, code)
		}
	}
}

// finishedAndServing runs a job to its end, accepted by the server, so
// its pod serves the outputs.
func finishedAndServing(t *testing.T, m *jobManager, api *kubetest.Server) string {
	t.Helper()
	d := *credentialDesc()
	d.Credential = nil
	id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-001", 1, d)))
	api.SetStatus(id, kube.PodStatus{Phase: kube.PodRunning, ContainerStatuses: []kube.ContainerStatus{
		{Name: containerJob, State: terminated(0, "Completed", "0")},
		{Name: containerStageOut, State: kube.ContainerState{Running: &kube.ContainerStateRunning{}}}}})
	m.cycle(t.Context())
	m.mu.Lock()
	defer m.mu.Unlock()
	if tr := m.jobs["job-key-001"]; tr == nil || !tr.serving {
		t.Fatalf("not serving: %+v", tr)
	}
	return id
}

// A finished job whose pod goes, or whose stage-out container stops,
// before its outputs are fetched is reported as such, so the server
// holds it rather than waiting on a pod that is not there.
func TestKubeServingPodLost(t *testing.T) {
	for _, c := range []struct {
		name  string
		lose  func(api *kubetest.Server, id string)
		cause string
	}{
		{"deleted", func(api *kubetest.Server, id string) { api.DeletePod(id) }, "the pod is gone"},
		{"stage-out stopped", func(api *kubetest.Server, id string) {
			api.SetStatus(id, kube.PodStatus{Phase: kube.PodFailed, ContainerStatuses: []kube.ContainerStatus{
				{Name: containerJob, State: terminated(0, "Completed", "0")},
				{Name: containerStageOut, State: terminated(2, "Error", "out of disk")}}})
		}, "stage-out container stopped: out of disk"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts := newTokenServer(t)
			m, _, api := kubeManager(t, ts)
			id := finishedAndServing(t, m, api)
			c.lose(api, id)
			m.cycle(t.Context())
			last := ts.reports[len(ts.reports)-1]
			if last.State != siteagent.BatchStopped || !last.OutputsLost || last.OutputsFromPod ||
				last.Ad.HoldReasonCode != siteagent.HoldCodeTransferOutputError ||
				!strings.Contains(last.Ad.HoldReason, "its pod and the outputs in it are gone") ||
				!strings.Contains(last.Ad.HoldReason, c.cause) {
				t.Fatalf("report %+v", last)
			}
			if len(m.trackedKeys()) != 0 {
				t.Fatalf("still tracked after the loss was taken: %v", m.trackedKeys())
			}
		})
	}
}

// An agent that starts again watches the pods of finished jobs that
// still serve their outputs.
func TestKubeResumesServingPods(t *testing.T) {
	ts := newTokenServer(t)
	m, b, api := kubeManager(t, ts)
	id := finishedAndServing(t, m, api)
	m2 := testManager(ts.client(), &scriptRunner{}, t.TempDir())
	m2.kube = b
	m2.useBatchSystem(siteagent.BatchSystemKubernetes)
	if n := m2.resumeServing(t.Context(), b); n != 1 {
		t.Fatalf("resumed %d", n)
	}
	api.DeletePod(id)
	m2.cycle(t.Context())
	if last := ts.reports[len(ts.reports)-1]; !last.OutputsLost || last.Key != "job-key-001" {
		t.Fatalf("report %+v", last)
	}
}

// A failed mark of the job's end is made again at the next cycle, and
// the wait for the pod's list counts from the mark.
func TestKubeMarkRetried(t *testing.T) {
	ts := newTokenServer(t)
	ts.waiting["job-key-001"] = true
	m, _, api := kubeManager(t, ts)
	d := *credentialDesc()
	d.Credential = nil
	id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-001", 1, d)))
	api.SetStatus(id, kube.PodStatus{Phase: kube.PodRunning, ContainerStatuses: []kube.ContainerStatus{
		{Name: containerJob, State: terminated(0, "Completed", "0")},
		{Name: containerStageOut, State: kube.ContainerState{Running: &kube.ContainerStateRunning{}}}}})
	api.FailNextPatches(2)
	m.cycle(t.Context()) // the end's mark, and the cycle's retry, both fail
	if _, ok := api.Pod(id).Metadata.Annotations[kubeAnnotEnded]; ok {
		t.Fatal("marked despite the failures")
	}
	m.mu.Lock()
	tr := m.jobs["job-key-001"]
	tr.waitingSince = time.Now().Add(-2 * podListingWait)
	m.mu.Unlock()
	m.cycle(t.Context())
	if _, ok := api.Pod(id).Metadata.Annotations[kubeAnnotEnded]; !ok {
		t.Fatal("the end was not marked on a later cycle")
	}
	if last := ts.reports[len(ts.reports)-1]; last.State != siteagent.BatchFinished || !last.OutputsFromPod {
		t.Fatalf("held before the pod could list: %+v", last)
	}
}

// Objects in the namespace by a job's names that are not this agent's
// are neither adopted nor written.
func TestKubeRefusesObjectsNotItsOwn(t *testing.T) {
	ts := newTokenServer(t)
	m, b, api := kubeManager(t, ts)
	name := b.podName("job-key-001", 1)
	api.PutPod(kube.Pod{Metadata: kube.ObjectMeta{Name: name, Labels: map[string]string{"app": "other"}},
		Spec: kube.PodSpec{Containers: []kube.Container{{Name: "x", Image: "x"}}}})
	d := *credentialDesc()
	res := m.handle(t.Context(), submitTask(t, "job-key-001", 1, d))
	if res.OK || !strings.Contains(res.Error, "not this agent's") {
		t.Fatalf("a foreign pod was adopted: %+v", res)
	}
	// A foreign Secret by the name is not written over.
	api.DeletePod(name)
	if _, err := b.cl.CreateSecret(t.Context(), &kube.Secret{Metadata: kube.ObjectMeta{Name: name},
		Data: map[string][]byte{"k": []byte("theirs")}}); err != nil {
		t.Fatal(err)
	}
	res = m.handle(t.Context(), submitTask(t, "job-key-001", 1, d))
	if res.OK || !strings.Contains(res.Error, "not this agent's") || string(api.Secret(name).Data["k"]) != "theirs" ||
		api.Pod(name) != nil {
		t.Fatalf("a foreign Secret was used: %+v", res)
	}
	// One of another server's, or another generation's, labels is
	// refused too.
	other := kube.ObjectMeta{Name: name, Labels: b.labels("job-key-001", 2), Annotations: map[string]string{kubeAnnotKey: "job-key-001"}}
	if err := b.ours("pod", other, "job-key-001", 1); err == nil {
		t.Fatal("another generation's labels were taken")
	}
	other.Labels = b.labels("job-key-001", 1)
	other.Labels[kubeLabelServer] = "elsewhere"
	if err := b.ours("pod", other, "job-key-001", 1); err == nil {
		t.Fatal("another server's labels were taken")
	}
}

// --job-user runs the job and its stagers as one user, with the pod's
// fsGroup, so stage-out reads whatever the job writes.
func TestKubeJobUser(t *testing.T) {
	for _, c := range []struct {
		in       string
		uid, gid int64
		bad      bool
	}{{"stager", 65532, 65532, false}, {"1000", 1000, 1000, false}, {"1000:2000", 1000, 2000, false},
		{"0", 0, 0, true}, {"root", 0, 0, true}, {"1000:x", 0, 0, true}, {"-5", 0, 0, true}, {"1000:0", 0, 0, true}} {
		uid, gid, err := ParseJobUser(c.in)
		if (err != nil) != c.bad || uid != c.uid || gid != c.gid {
			t.Errorf("ParseJobUser(%q) = %d %d %v", c.in, uid, gid, err)
		}
	}
	b, _ := testKubeBackend(t)
	pod, err := b.podSpec("job-key-001", 1, credentialDesc())
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.SecurityContext != nil || pod.Spec.Containers[0].SecurityContext != nil {
		t.Fatal("a user was set without --job-user")
	}
	b.cfg.JobUID, b.cfg.JobGID = 1000, 2000
	if pod, err = b.podSpec("job-key-001", 1, credentialDesc()); err != nil {
		t.Fatal(err)
	}
	if sc := pod.Spec.SecurityContext; sc == nil || *sc.FSGroup != 2000 {
		t.Fatalf("pod security %+v", sc)
	}
	for _, c := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
		if sc := c.SecurityContext; sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != 1000 || *sc.RunAsGroup != 2000 {
			t.Fatalf("container %s security %+v", c.Name, sc)
		}
	}
	var out, errb strings.Builder
	if code := kubernetesCommand([]string{"manifest", "--server", "https://ap.example.org", "--job-user", "stager"}, &out, &errb); code != exitOK ||
		!strings.Contains(out.String(), "- --job-user\n            - \"stager\"") {
		t.Fatalf("manifest %d: %s%s", code, out.String(), errb.String())
	}
	if code := kubernetesCommand([]string{"manifest", "--server", "https://ap.example.org", "--job-user", "0"}, &out, &errb); code != exitUsage {
		t.Fatalf("--job-user 0: %d", code)
	}
}

// Only a Secret whose name is its own job's and generation's has its
// transfer token renewed: one labelled for another is left alone.
func TestKubeRenewsOnlyMatchingSecrets(t *testing.T) {
	ts := newTokenServer(t)
	m, b, _ := kubeManager(t, ts)
	now := time.Now()
	stale := map[string]string{kubeAnnotKey: "job-key-001",
		kubeAnnotTransferIssued: now.Add(-2 * time.Hour).UTC().Format(time.RFC3339), kubeAnnotTransferExpires: now.Add(-time.Hour).UTC().Format(time.RFC3339)}
	for _, sec := range []kube.Secret{
		// Labelled generation 2, named for generation 1.
		{Metadata: kube.ObjectMeta{Name: b.podName("job-key-001", 1), Labels: b.labels("job-key-001", 2), Annotations: stale}},
		// Named for another job.
		{Metadata: kube.ObjectMeta{Name: b.podName("job-key-002", 1), Labels: b.labels("job-key-001", 1), Annotations: stale}},
	} {
		if _, err := b.cl.CreateSecret(t.Context(), &sec); err != nil {
			t.Fatal(err)
		}
	}
	m.renewTransferTokens(t.Context(), now)
	if got := ts.requested(); len(got) != 0 {
		t.Fatalf("renewed a Secret not its job's: %v", got)
	}
}

// Two servers' runners in one agent share the process's queue share
// and limiter, as Serve gives them, and one namespace. Each lists only
// its own server's pods, so neither may take the other's listing: both
// jobs stay running, and neither pod is marked ended.
func TestKubeRunnersDoNotShareListings(t *testing.T) {
	api := kubetest.New(t, "jobs", "sa-token")
	share := newQueueShare()
	limiter := newLimiter(noLimits())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var managers []*jobManager
	var servers []*tokenServer
	var pods []string
	for _, srv := range []string{"https://ap1.example.org", "https://ap2.example.org"} {
		ts := newTokenServer(t)
		b, err := newKubeBackend(KubeConfig{Client: api.Client(), StagerImage: "agent:1", DefaultImage: "busybox:1"}, srv, log)
		if err != nil {
			t.Fatal(err)
		}
		m := newJobManager(log, ts.client(), "session-1", &scriptRunner{}, limiter, t.TempDir(), nil)
		// As Run wires a runner: the shared queue, then the backend.
		m.queue = share
		m.kube = b
		m.useBatchSystem(siteagent.BatchSystemKubernetes)
		d := *credentialDesc()
		d.Credential = nil
		id := batchID(t, m.handle(t.Context(), submitTask(t, "job-key-001", 1, d)))
		start := time.Now()
		api.SetStatus(id, kube.PodStatus{Phase: kube.PodRunning, StartTime: &start, ContainerStatuses: []kube.ContainerStatus{
			{Name: containerJob, State: kube.ContainerState{Running: &kube.ContainerStateRunning{StartedAt: &start}}},
			{Name: containerStageOut, State: kube.ContainerState{Running: &kube.ContainerStateRunning{StartedAt: &start}}}}})
		managers, servers, pods = append(managers, m), append(servers, ts), append(pods, id)
	}
	if pods[0] == pods[1] {
		t.Fatal("two servers' jobs share a pod name")
	}
	for range 4 {
		for _, m := range managers {
			m.cycle(t.Context())
		}
	}
	for i, ts := range servers {
		ts.mu.Lock()
		for _, u := range ts.reports {
			if u.State != siteagent.BatchRunning {
				t.Errorf("server %d was told %+v", i, u)
			}
		}
		ts.mu.Unlock()
		if _, ok := api.Pod(pods[i]).Metadata.Annotations[kubeAnnotEnded]; ok {
			t.Errorf("server %d's running pod was marked ended", i)
		}
	}
}
