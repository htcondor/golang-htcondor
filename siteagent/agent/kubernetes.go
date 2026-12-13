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

// Kubernetes as a batch system: each job is a pod in the namespace the
// agent runs in, and the agent never holds the job's files. For each
// job it creates a Secret, holding the job's transfer token, its file
// manifest and its credential, and a pod:
//
//   - stage-in (init container, the agent's image) fetches the inputs
//     from the access point and lays out the job's directory;
//   - job (the job's image) runs the job's wrapper there;
//   - stage-out (the agent's image) waits for the agent to mark the job
//     ended, lists its outputs to the server, and sends each one the
//     access point asks for, until the agent deletes the pod.
//
// The agent follows the pods by listing them with its labels, reads a
// job's end from its job container's state, marks the pod ended, and
// keeps the Secret's tokens current.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/kube"
)

// Labels and annotations on the agent's pods and Secrets.
const (
	kubeLabelManagedBy = "app.kubernetes.io/managed-by"
	kubeManagedBy      = "htcondor-site-agent"
	kubePrefix         = "htcondor.org/"
	// kubeLabelServer tells apart the jobs of each server the agent
	// serves; kubeLabelJob a job's pods and Secrets, all generations.
	kubeLabelServer     = kubePrefix + "server"
	kubeLabelJob        = kubePrefix + "job"
	kubeLabelGeneration = kubePrefix + "generation"
	kubeAnnotKey        = kubePrefix + "job-key"
	kubeAnnotWalltime   = kubePrefix + "walltime-minutes"
	// kubeAnnotEnded marks a pod whose job ended (podEndedMark, as JSON):
	// its stage-out container reads it through the Downward API.
	kubeAnnotEnded = kubePrefix + "job-ended"
	// kubeAnnotTransferExpires is when the Secret's transfer token
	// expires, and kubeAnnotTransferIssued when it was issued.
	kubeAnnotTransferExpires = kubePrefix + "transfer-token-expires"
	kubeAnnotTransferIssued  = kubePrefix + "transfer-token-issued"
)

// Secret keys.
const (
	secretTransferToken = "transfer-token"
	secretManifest      = "manifest.json"
	secretCredential    = "credential"
)

// Paths inside a job's pod.
const (
	podJobDir         = "/htcondor/job"
	podTransferDir    = "/htcondor/transfer"
	podCredentialDir  = "/htcondor/credential" //nolint:gosec // G101: a mount path, not a credential
	podInfoDir        = "/htcondor/podinfo"
	podInfoFile       = "annotations"
	podTerminationLog = "/dev/termination-log"
)

// Container names.
const (
	containerStageIn  = "stage-in"
	containerJob      = "job"
	containerStageOut = "stage-out"
)

// Pod states the backend reports in QueueEntry and Accounting.
const (
	podPending = "PENDING"
	podRunning = "RUNNING"
	podEnded   = "ENDED"
	// Ends of a pod that are Kubernetes' own.
	podStageInFailed = "STAGE_IN_FAILED"
	podCannotStart   = "CANNOT_START"
	podGone          = "POD_GONE"
)

// kubeEndedBy names Kubernetes in messages.
const kubeEndedBy = "Kubernetes"

// DefaultStagerCommand is the agent's program in its image.
const DefaultStagerCommand = "/htcondor-site-agent"

// KubeConfig configures the kubernetes batch system.
type KubeConfig struct {
	// API says how to reach the API server; the pod's ServiceAccount
	// when empty.
	API kube.Config
	// Client, when set, is used instead of one made from API (tests).
	Client *kube.Client
	// StagerImage runs stage-in and stage-out: the agent's own image.
	// StagerCommand is the agent's program in it.
	StagerImage   string
	StagerCommand string
	// DefaultImage runs jobs that name no image (k8s_image).
	DefaultImage string
	// GPUResource is the resource a GPU request asks for
	// (nvidia.com/gpu when empty).
	GPUResource string
	// PodServer is the server's URL as the job pods reach it; the
	// agent's own when empty.
	PodServer string
	// JobUID and JobGID, when JobUID is set, are the user and group the
	// job and stager containers run as, and the pod's fsGroup, so the
	// stagers can read whatever the job writes.
	JobUID, JobGID int64
}

// stagerUID is the agent image's own user, which runs the stagers
// unless KubeConfig.JobUID says otherwise.
const stagerUID = 65532

// ParseJobUser reads --job-user: "stager" (the stagers' own user,
// 65532), UID, or UID:GID; GID is UID when not given. Root, as user or
// group, is refused.
func ParseJobUser(s string) (uid, gid int64, err error) {
	if s == "stager" {
		return stagerUID, stagerUID, nil
	}
	u, g, both := strings.Cut(s, ":")
	if uid, err = strconv.ParseInt(u, 10, 64); err != nil || uid <= 0 || uid > 1<<31-1 {
		return 0, 0, fmt.Errorf("--job-user %q: stager, UID or UID:GID, with UID a positive number", s)
	}
	gid = uid
	if both {
		if gid, err = strconv.ParseInt(g, 10, 64); err != nil || gid <= 0 || gid > 1<<31-1 {
			return 0, 0, fmt.Errorf("--job-user %q: GID must be a positive number", s)
		}
	}
	return uid, gid, nil
}

// fatalWaiting are container waiting reasons that will not fix
// themselves.
var fatalWaiting = map[string]bool{
	"ImagePullBackOff":           true,
	"InvalidImageName":           true,
	"ErrImageNeverPull":          true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
}

var kubePodName = regexp.MustCompile(`^htcondor-job-[0-9a-f]{20}-[1-9][0-9]{0,9}$`)

// kubeBackend is Kubernetes, as the job manager uses it.
type kubeBackend struct {
	cl  *kube.Client
	cfg KubeConfig
	// server is the API server's URL; podServer the one written in each
	// manifest for the pod to call. serverTag labels this server's jobs.
	server, podServer, serverTag string
	log                          *slog.Logger
	now                          func() time.Time

	mu sync.Mutex
	// ended holds what the last listing showed of ended pods, by name,
	// until the job manager takes it.
	ended map[string]Accounting
	// stageOutDown holds why a pod's stage-out container ended, by name,
	// and present the pods the last listing found, gone or ending
	// ones left out, once a listing has been made (listed).
	stageOutDown map[string]string
	present      map[string]bool
	listed       bool
	// transferAfter is when a refused transfer token is asked for again,
	// by Secret name.
	transferAfter map[string]time.Time
}

func newKubeBackend(cfg KubeConfig, server string, log *slog.Logger) (*kubeBackend, error) {
	cl := cfg.Client
	if cl == nil {
		var err error
		if cl, err = kube.New(cfg.API); err != nil {
			return nil, err
		}
		cl.UserAgent = "htcondor-site-agent/" + ReportedVersion()
	}
	if cfg.StagerImage == "" {
		return nil, errors.New("no image for the stage-in and stage-out containers (--stager-image)")
	}
	if cfg.StagerCommand == "" {
		cfg.StagerCommand = DefaultStagerCommand
	}
	if cfg.GPUResource == "" {
		cfg.GPUResource = "nvidia.com/gpu"
	}
	sum := sha256.Sum256([]byte(server))
	podServer := cfg.PodServer
	if podServer == "" {
		podServer = server
	}
	return &kubeBackend{cl: cl, cfg: cfg, server: server, podServer: podServer, serverTag: hex.EncodeToString(sum[:])[:16], log: log,
		now: time.Now, ended: map[string]Accounting{}, stageOutDown: map[string]string{}, transferAfter: map[string]time.Time{}}, nil
}

// kubeBackend is the Kubernetes batch system for an agent that runs
// jobs as pods; nil for any other.
func (c *Config) kubeBackend(p siteagent.Platform, log *slog.Logger) (*kubeBackend, error) {
	if c.Kube == nil || p.BatchSystem != siteagent.BatchSystemKubernetes {
		return nil, nil
	}
	b, err := newKubeBackend(*c.Kube, c.Server, log)
	if err != nil {
		return nil, fmt.Errorf("running jobs as Kubernetes pods: %w", err)
	}
	return b, nil
}

// jobTag is the label value of job key's pods and Secrets.
func (b *kubeBackend) jobTag(key string) string {
	sum := sha256.Sum256([]byte(b.server + " " + key))
	return hex.EncodeToString(sum[:])[:20]
}

// podName is the name of generation gen of job key's pod, and of its
// Secret. A job key is no DNS name, so its hash stands in.
func (b *kubeBackend) podName(key string, gen int) string {
	return "htcondor-job-" + b.jobTag(key) + "-" + strconv.Itoa(gen)
}

func (b *kubeBackend) selector() string {
	return kubeLabelManagedBy + "=" + kubeManagedBy + "," + kubeLabelServer + "=" + b.serverTag
}

func (b *kubeBackend) jobSelector(key string) string {
	return b.selector() + "," + kubeLabelJob + "=" + b.jobTag(key)
}

func (b *kubeBackend) labels(key string, gen int) map[string]string {
	return map[string]string{kubeLabelManagedBy: kubeManagedBy, kubeLabelServer: b.serverTag,
		kubeLabelJob: b.jobTag(key), kubeLabelGeneration: strconv.Itoa(gen)}
}

func (b *kubeBackend) name() string           { return kubeEndedBy }
func (b *kubeBackend) validID(id string) bool { return kubePodName.MatchString(id) }

func (b *kubeBackend) prepare(context.Context, *os.Root, string, string, int, *siteagent.JobDescription) (*submission, error) {
	return nil, errors.New("a Kubernetes job's pod is made by the job manager's pod path")
}

func (b *kubeBackend) submit(context.Context, *submission) (string, error) {
	return "", errors.New("a Kubernetes job's pod is made by the job manager's pod path")
}

// control cancels a job by deleting its pod. A pod cannot be held.
func (b *kubeBackend) control(ctx context.Context, op, id string) error {
	if op != ctlCancel {
		return fmt.Errorf("a job that runs as a Kubernetes pod cannot be %s", heldWord(op))
	}
	return b.cl.DeletePod(ctx, id, 30)
}

// queue lists the agent's pods and returns what each of ids is: queued,
// running, or ended (whose end takeEnded then gives). A pod that is not
// there ended too: it was deleted. A job running past its walltime has
// its pod given a deadline, which ends it.
func (b *kubeBackend) queue(ctx context.Context, ids []string) (map[string]QueueEntry, error) {
	pods, err := b.cl.ListPods(ctx, b.selector())
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*kube.Pod, len(pods))
	for i := range pods {
		byName[pods[i].Metadata.Name] = &pods[i]
	}
	now := b.now()
	out := make(map[string]QueueEntry, len(ids))
	var overdue []*kube.Pod
	defer func() {
		// The patches are made without the lock, which cleanup and the
		// renewals wait on.
		for _, p := range overdue {
			b.enforceWalltime(ctx, p, now)
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.present, b.listed = map[string]bool{}, true
	for name, p := range byName {
		if why := stageOutDown(p); why != "" {
			b.stageOutDown[name] = why
		}
		if p.Metadata.DeletionTimestamp == nil {
			b.present[name] = true
		}
	}
	for _, id := range ids {
		p := byName[id]
		if p == nil {
			b.ended[id] = Accounting{ID: id, State: podGone}
			out[id] = QueueEntry{ID: id, State: podEnded}
			continue
		}
		e, acct := podState(p)
		if acct != nil {
			acct.ID = id
			b.ended[id] = *acct
		}
		if e.State == podRunning {
			overdue = append(overdue, p)
		}
		e.ID = id
		out[id] = e
	}
	return out, nil
}

// enforceWalltime gives a pod whose job runs past its walltime a
// deadline already passed, so the kubelet ends it (DeadlineExceeded).
// The deadline is the pod's, not the job container's: it is set only
// once the job has run its time, so stage-in's time does not count.
func (b *kubeBackend) enforceWalltime(ctx context.Context, p *kube.Pod, now time.Time) {
	minutes, err := strconv.Atoi(p.Metadata.Annotations[kubeAnnotWalltime])
	cs := p.ContainerStatus(containerJob)
	if err != nil || minutes <= 0 || cs == nil || cs.State.Running == nil || cs.State.Running.StartedAt == nil ||
		p.Spec.ActiveDeadlineSeconds != nil || p.Status.StartTime == nil {
		return
	}
	if now.Sub(*cs.State.Running.StartedAt) < time.Duration(minutes)*time.Minute {
		return
	}
	deadline := max(int64(now.Sub(*p.Status.StartTime)/time.Second), 1)
	if err := b.cl.PatchPod(ctx, p.Metadata.Name, map[string]any{"spec": map[string]any{"activeDeadlineSeconds": deadline}}); err != nil {
		b.log.Warn("could not end a pod past its walltime", "pod", p.Metadata.Name, "error", err)
		return
	}
	b.log.Info("ending a pod past its walltime", "pod", p.Metadata.Name, "walltime_minutes", minutes)
}

// podState is what pod p is: queued, running, or ended with the record
// of its end.
func podState(p *kube.Pod) (QueueEntry, *Accounting) {
	e := QueueEntry{Nodes: p.Spec.NodeName}
	ended := func(a Accounting) (QueueEntry, *Accounting) {
		e.State = podEnded
		a.NodeList = p.Spec.NodeName
		return e, &a
	}
	job := p.ContainerStatus(containerJob)
	switch {
	case job != nil && job.State.Terminated != nil:
		return ended(jobEnd(p, job.State.Terminated))
	case p.Status.Reason == "DeadlineExceeded":
		return ended(Accounting{State: "TIMEOUT"})
	case p.Metadata.DeletionTimestamp != nil:
		return ended(Accounting{State: "CANCELLED", Reason: "the pod was deleted"})
	}
	if in := p.ContainerStatus(containerStageIn); in != nil && in.State.Terminated != nil && in.State.Terminated.ExitCode != 0 {
		t := in.State.Terminated
		why := strings.TrimSpace(t.Message)
		if why == "" {
			why = fmt.Sprintf("it exited with status %d (%s)", t.ExitCode, t.Reason)
		}
		return ended(Accounting{State: podStageInFailed, Reason: why})
	}
	for _, cs := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
		if w := cs.State.Waiting; w != nil && fatalWaiting[w.Reason] {
			return ended(Accounting{State: podCannotStart, Reason: fmt.Sprintf("container %s: %s: %s", cs.Name, w.Reason, w.Message)})
		}
	}
	if p.Status.Phase == kube.PodFailed || p.Status.Phase == kube.PodSucceeded {
		state := "NODE_FAIL"
		if p.Status.Reason == "Evicted" || p.Status.Reason == "Preempting" {
			state = "PREEMPTED"
		}
		return ended(Accounting{State: state, Reason: strings.TrimSpace(p.Status.Reason + " " + p.Status.Message)})
	}
	if job != nil && job.State.Running != nil {
		e.State = podRunning
		return e, nil
	}
	e.State = podPending
	return e, nil
}

// jobEnd is the end of a job whose job container terminated: its exit
// status is the termination message the container's command writes
// from the wrapper's record.
func jobEnd(p *kube.Pod, t *kube.ContainerStateTerminated) Accounting {
	a := Accounting{State: "COMPLETED", ExitCode: int(t.ExitCode), Signal: int(t.Signal)}
	if t.StartedAt != nil && t.FinishedAt != nil {
		a.Elapsed = t.FinishedAt.Sub(*t.StartedAt).Seconds()
	}
	switch {
	case t.Reason == "OOMKilled":
		a.State = "OUT_OF_MEMORY"
	case p.Status.Reason == "DeadlineExceeded":
		a.State = "TIMEOUT"
	default:
		if n, err := strconv.Atoi(strings.TrimSpace(t.Message)); err == nil {
			a.ExitStatus = &n
		}
	}
	return a
}

// stageOutDown says why pod p's stage-out container stopped, or "" while
// it runs or has not started.
func stageOutDown(p *kube.Pod) string {
	cs := p.ContainerStatus(containerStageOut)
	if cs == nil || cs.State.Terminated == nil {
		return ""
	}
	t := cs.State.Terminated
	why := strings.TrimSpace(t.Message)
	if why == "" {
		why = fmt.Sprintf("it exited with status %d (%s)", t.ExitCode, t.Reason)
	}
	return why
}

func (b *kubeBackend) accounting(context.Context, []string) (map[string]Accounting, error) {
	return nil, errNoAccounting
}

func (b *kubeBackend) usage(context.Context, []string) (map[string]int64, error) {
	return map[string]int64{}, nil
}

func (b *kubeBackend) queueState(e QueueEntry) (string, string) {
	switch e.State {
	case podRunning:
		return siteagent.BatchRunning, ""
	case podPending:
		return siteagent.BatchQueued, ""
	}
	return "", ""
}

func (b *kubeBackend) endedState(string) bool { return true }

func (b *kubeBackend) classifyEnd(f EndFacts) (string, siteagent.StatusAd) {
	f.EndedBy = kubeEndedBy
	if f.Acct != nil && f.Acct.ExitStatus != nil && f.ExitStatus == nil {
		f.ExitStatus = f.Acct.ExitStatus
	}
	hold := func(reason string, code int) (string, siteagent.StatusAd) {
		ad := siteagent.StatusAd{JobStatus: siteagent.StatusHeld, HoldReason: reason, HoldReasonCode: code}
		return siteagent.BatchStopped, ad
	}
	state, why := "", ""
	if f.Acct != nil {
		state, why = f.Acct.State, f.Acct.Reason
	}
	switch {
	case f.CancelRequested && (state == podGone || state == "CANCELLED"):
		return siteagent.BatchCancelled, siteagent.StatusAd{JobStatus: siteagent.StatusRemoved}
	case state == podGone:
		return hold("The job's pod was deleted before the job finished. Releasing the job submits it again.", 0)
	case state == podStageInFailed:
		return hold("The job's inputs could not be brought into its pod: "+why+". Releasing the job submits it again.",
			siteagent.HoldCodeTransferInputError)
	case state == podCannotStart:
		return hold("The job's pod could not start ("+why+"). Releasing the job submits it again.", 0)
	case state == "CANCELLED" && why != "" && !f.CancelRequested:
		ad := siteagent.StatusAd{JobStatus: siteagent.StatusRemoved,
			ExitReason: "Removed at the site, not through HTCondor (" + why + ")."}
		return siteagent.BatchRemoved, ad
	case (state == "PREEMPTED" || state == "NODE_FAIL") && why != "":
		return hold(fmt.Sprintf("Kubernetes ended the job before it finished (%s). Releasing the job submits it again.", why), 0)
	}
	return classifyEnd(f)
}

// takeEnded returns, and forgets, the last listing's record of pod
// id's end.
func (b *kubeBackend) takeEnded(id string) (Accounting, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.ended[id]
	delete(b.ended, id)
	return a, ok
}

// podLost says why pod id can no longer serve its job's outputs, as the
// last listing showed: it is gone or being deleted, or its stage-out
// container stopped; "" when it can, or no listing was made.
func (b *kubeBackend) podLost(id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case !b.listed:
		return ""
	case !b.present[id]:
		return "the pod is gone"
	case b.stageOutDown[id] != "":
		return "its stage-out container stopped: " + b.stageOutDown[id]
	}
	return ""
}

// servingPods lists the pods of this server's jobs that finished and
// still hold their outputs, by the ended mark on each: an agent that
// starts watches them again.
func (b *kubeBackend) servingPods(ctx context.Context) ([]siteagent.AgentJobUpdate, error) {
	pods, err := b.cl.ListPods(ctx, b.selector())
	if err != nil {
		return nil, err
	}
	var out []siteagent.AgentJobUpdate
	for _, p := range pods {
		var end podEndedMark
		key := p.Metadata.Annotations[kubeAnnotKey]
		gen, gerr := strconv.Atoi(p.Metadata.Labels[kubeLabelGeneration])
		if p.Metadata.DeletionTimestamp != nil || gerr != nil || !siteagent.ValidJobKey(key) ||
			p.Metadata.Name != b.podName(key, gen) ||
			json.Unmarshal([]byte(p.Metadata.Annotations[kubeAnnotEnded]), &end) != nil ||
			end.State != siteagent.BatchFinished || end.Generation != gen {
			continue
		}
		u := siteagent.AgentJobUpdate{Key: key, Generation: gen, State: siteagent.BatchFinished, OutputsFromPod: true}
		u.Ad.BatchJobID = p.Metadata.Name
		out = append(out, u)
	}
	return out, nil
}

// ours checks that an object found by name is this agent's, for
// generation gen of job key: its labels and job annotation are the ones
// the agent writes. Anything else in the namespace is left alone.
func (b *kubeBackend) ours(kind string, m kube.ObjectMeta, key string, gen int) error {
	want := b.labels(key, gen)
	for k, v := range want {
		if m.Labels[k] != v {
			return fmt.Errorf("%s %s is in the namespace, and is not this agent's for job %s: "+
				"its labels differ (%s); remove it, or run the agent in another namespace", kind, m.Name, key, k)
		}
	}
	if m.Annotations[kubeAnnotKey] != key {
		return fmt.Errorf("%s %s is in the namespace, and is not this agent's for job %s; "+
			"remove it, or run the agent in another namespace", kind, m.Name, key)
	}
	return nil
}

// podManifest is what a job's stagers know of it, in its Secret.
type podManifest struct {
	// Server is the API server's URL; Key and Generation name the job.
	Server     string                `json:"server"`
	Key        string                `json:"key"`
	Generation int                   `json:"generation"`
	Wrapper    string                `json:"wrapper"`
	Inputs     []siteagent.InputFile `json:"inputs,omitempty"`
	Outputs    siteagent.OutputSpec  `json:"outputs"`
	// Credential is the file the job's credential appears as, in the
	// job's directory; empty when it has none.
	Credential string `json:"credential,omitempty"`
}

// podEnded is the ended annotation's value.
type podEndedMark struct {
	Generation int    `json:"generation"`
	State      string `json:"state"`
	ExitCode   *int   `json:"exit_code,omitempty"`
}

// existing returns generation gen of job key's pod, or nil when there is
// none.
func (b *kubeBackend) existing(ctx context.Context, key string, gen int) (*kube.Pod, error) {
	p, err := b.cl.GetPod(ctx, b.podName(key, gen))
	if kube.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return p, b.ours("pod", p.Metadata, key, gen)
}

// removeOther deletes job key's pods and Secrets of every generation
// but keep (none when keep is 0).
func (b *kubeBackend) removeOther(ctx context.Context, key string, keep int) error {
	name := ""
	if keep > 0 {
		name = b.podName(key, keep)
	}
	pods, err := b.cl.ListPods(ctx, b.jobSelector(key))
	if err != nil {
		return err
	}
	for _, p := range pods {
		if p.Metadata.Name != name {
			if err := b.cl.DeletePod(ctx, p.Metadata.Name, 0); err != nil {
				return err
			}
		}
	}
	secrets, err := b.cl.ListSecrets(ctx, b.jobSelector(key))
	if err != nil {
		return err
	}
	for _, s := range secrets {
		if s.Metadata.Name != name {
			if err := b.cl.DeleteSecret(ctx, s.Metadata.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// create makes generation gen of job key's Secret and pod. Either may
// exist already, from a submit that stopped part way: the Secret is
// brought up to date, and the pod kept.
func (b *kubeBackend) create(ctx context.Context, key string, gen int, d *siteagent.JobDescription,
	transfer, credential *siteagent.JobCredential, now time.Time) (string, error) {
	name := b.podName(key, gen)
	man := podManifest{Server: b.podServer, Key: key, Generation: gen, Wrapper: d.Wrapper, Inputs: d.Inputs, Outputs: d.Outputs}
	if d.Credential != nil {
		man.Credential = d.Credential.Name
	}
	raw, err := json.Marshal(man)
	if err != nil {
		return "", err
	}
	sec := &kube.Secret{
		Metadata: kube.ObjectMeta{Name: name, Labels: b.labels(key, gen), Annotations: map[string]string{kubeAnnotKey: key}},
		Type:     "Opaque",
		Data:     map[string][]byte{secretTransferToken: []byte(transfer.Token), secretManifest: raw},
	}
	setTransferTimes(sec, transfer, now)
	if credential != nil {
		sec.Data[secretCredential] = []byte(credential.Token + "\n")
	}
	if _, err := b.cl.CreateSecret(ctx, sec); kube.IsAlreadyExists(err) {
		err = b.updateSecret(ctx, name, key, gen, func(s *kube.Secret) bool {
			maps.Copy(s.Data, sec.Data)
			setTransferTimes(s, transfer, now)
			return true
		})
		if err != nil {
			return "", fmt.Errorf("updating the job's Secret: %w", err)
		}
	} else if err != nil {
		return "", fmt.Errorf("creating the job's Secret: %w", err)
	}
	pod, err := b.podSpec(key, gen, d)
	if err != nil {
		return "", err
	}
	if _, err := b.cl.CreatePod(ctx, pod); kube.IsAlreadyExists(err) {
		p, err := b.cl.GetPod(ctx, name)
		if err != nil {
			return "", fmt.Errorf("reading the job's pod: %w", err)
		}
		if err := b.ours("pod", p.Metadata, key, gen); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", fmt.Errorf("creating the job's pod: %w", err)
	}
	return name, nil
}

func setTransferTimes(s *kube.Secret, t *siteagent.JobCredential, now time.Time) {
	if s.Metadata.Annotations == nil {
		s.Metadata.Annotations = map[string]string{}
	}
	expires := t.Expiry
	if expires.IsZero() {
		expires = now.Add(siteagent.TransferTokenLifetime)
	}
	s.Metadata.Annotations[kubeAnnotTransferIssued] = now.UTC().Format(time.RFC3339)
	s.Metadata.Annotations[kubeAnnotTransferExpires] = expires.UTC().Format(time.RFC3339)
}

// updateSecret reads Secret name, generation gen of job key's, lets
// change change it, and writes it back, again on a conflict. change
// returns false to write nothing. A Secret that is not this agent's is
// refused.
func (b *kubeBackend) updateSecret(ctx context.Context, name, key string, gen int, change func(*kube.Secret) bool) error {
	for attempt := 0; ; attempt++ {
		s, err := b.cl.GetSecret(ctx, name)
		if err != nil {
			return err
		}
		if err := b.ours("Secret", s.Metadata, key, gen); err != nil {
			return err
		}
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		if !change(s) {
			return nil
		}
		_, err = b.cl.UpdateSecret(ctx, s)
		if !kube.IsConflict(err) || attempt >= 4 {
			return err
		}
	}
}

func quantityMi(mb int64) string { return strconv.FormatInt(mb, 10) + "Mi" }

// stagerEnv passes the agent's proxy settings to the stagers, which
// reach the access point as the agent does.
func stagerEnv() []kube.EnvVar {
	var env []kube.EnvVar
	for _, n := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"} {
		if v, ok := os.LookupEnv(n); ok {
			env = append(env, kube.EnvVar{Name: n, Value: strings.ReplaceAll(v, "$", "$$")})
		}
	}
	return env
}

// jobCommand runs the wrapper in the job's directory and leaves the
// exit status it records as the container's termination message, the
// one place the agent can read it from. It exits with the wrapper's
// own status.
const jobCommand = `sh ./` + siteagent.WrapperName + `; s=$?; ` +
	`if read -r x < ` + siteagent.ExitStatusName + `; then printf '%s' "$x" > ` + podTerminationLog + `; fi; exit $s`

// podSpec is generation gen of job key's pod.
func (b *kubeBackend) podSpec(key string, gen int, d *siteagent.JobDescription) (*kube.Pod, error) {
	image := d.Batch.Image
	if image == "" {
		image = b.cfg.DefaultImage
	}
	if image == "" {
		return nil, errors.New("the job names no container image (+remote_k8s_image), and the agent has no default (--default-image)")
	}
	name := b.podName(key, gen)
	readable := int32(0o444)
	no, yes := false, true
	ann := map[string]string{kubeAnnotKey: key}
	if d.Batch.WalltimeMinutes > 0 {
		ann[kubeAnnotWalltime] = strconv.Itoa(d.Batch.WalltimeMinutes)
	}
	jobDir := kube.EmptyDirVolumeSource{}
	if d.Batch.DiskMB > 0 {
		jobDir.SizeLimit = quantityMi(d.Batch.DiskMB)
	}
	volumes := []kube.Volume{
		{Name: "job", EmptyDir: &jobDir},
		{Name: "transfer", Secret: &kube.SecretVolumeSource{SecretName: name, DefaultMode: &readable,
			Items: []kube.KeyToPath{{Key: secretTransferToken, Path: secretTransferToken}, {Key: secretManifest, Path: secretManifest}}}},
		{Name: "podinfo", DownwardAPI: &kube.DownwardAPIVolumeSource{DefaultMode: &readable,
			Items: []kube.DownwardAPIVolumeFile{{Path: podInfoFile, FieldRef: &kube.ObjectFieldSelector{FieldPath: "metadata.annotations"}}}}},
	}
	jobMounts := []kube.VolumeMount{{Name: "job", MountPath: podJobDir}}
	if d.Credential != nil {
		// Optional: the key goes when the job ends, while the pod still
		// serves its outputs.
		volumes = append(volumes, kube.Volume{Name: "credential", Secret: &kube.SecretVolumeSource{SecretName: name,
			DefaultMode: &readable, Optional: &yes, Items: []kube.KeyToPath{{Key: secretCredential, Path: secretCredential}}}})
		jobMounts = append(jobMounts, kube.VolumeMount{Name: "credential", MountPath: podCredentialDir, ReadOnly: true})
	}
	stagerSecurity := &kube.SecurityContext{RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
		Capabilities: &kube.Capabilities{Drop: []string{"ALL"}}, Seccomp: &kube.SeccompProfile{Type: "RuntimeDefault"}}
	stagerResources := kube.ResourceRequirements{
		Requests: map[string]string{"cpu": "50m", "memory": "64Mi"},
		Limits:   map[string]string{"memory": "256Mi"},
	}
	res := kube.ResourceRequirements{Requests: map[string]string{}, Limits: map[string]string{}}
	cpus := d.Batch.CPUsPerNode
	if cpus == 0 {
		cpus = d.Batch.NTasks
	}
	if cpus > 0 {
		res.Requests["cpu"] = strconv.Itoa(cpus)
	}
	if d.Batch.MemoryMB > 0 {
		res.Requests["memory"] = quantityMi(d.Batch.MemoryMB)
		res.Limits["memory"] = quantityMi(d.Batch.MemoryMB)
	}
	if d.Batch.DiskMB > 0 {
		res.Requests["ephemeral-storage"] = quantityMi(d.Batch.DiskMB)
	}
	if d.Batch.GPUs > 0 {
		res.Requests[b.cfg.GPUResource] = strconv.Itoa(d.Batch.GPUs)
		res.Limits[b.cfg.GPUResource] = strconv.Itoa(d.Batch.GPUs)
	}
	var podSecurity *kube.PodSecurityContext
	var jobSecurity *kube.SecurityContext
	if b.cfg.JobUID > 0 {
		// The job and the stagers as one user, so stage-out reads what
		// the job writes, whatever its permissions.
		uid, gid := b.cfg.JobUID, b.cfg.JobGID
		stagerSecurity.RunAsUser, stagerSecurity.RunAsGroup = &uid, &gid
		jobSecurity = &kube.SecurityContext{RunAsUser: &uid, RunAsGroup: &gid}
		podSecurity = &kube.PodSecurityContext{FSGroup: &gid}
	}
	grace := int64(30)
	pod := &kube.Pod{
		Metadata: kube.ObjectMeta{Name: name, Labels: b.labels(key, gen), Annotations: ann},
		Spec: kube.PodSpec{
			RestartPolicy:                 "Never",
			AutomountServiceAccountToken:  &no,
			EnableServiceLinks:            &no,
			TerminationGracePeriodSeconds: &grace,
			SecurityContext:               podSecurity,
			Volumes:                       volumes,
			InitContainers: []kube.Container{{
				Name: containerStageIn, Image: b.cfg.StagerImage, Command: []string{b.cfg.StagerCommand, "stage-in"},
				Env: stagerEnv(), WorkingDir: podJobDir, Resources: stagerResources, SecurityContext: stagerSecurity,
				VolumeMounts: []kube.VolumeMount{{Name: "job", MountPath: podJobDir},
					{Name: "transfer", MountPath: podTransferDir, ReadOnly: true}},
			}},
			Containers: []kube.Container{
				{
					Name: containerJob, Image: image, Command: []string{"/bin/sh", "-c", jobCommand},
					WorkingDir: podJobDir, VolumeMounts: jobMounts, Resources: res, SecurityContext: jobSecurity,
				},
				{
					Name: containerStageOut, Image: b.cfg.StagerImage, Command: []string{b.cfg.StagerCommand, "stage-out"},
					Env: stagerEnv(), WorkingDir: podJobDir, Resources: stagerResources, SecurityContext: stagerSecurity,
					TerminationMessagePolicy: "FallbackToLogsOnError",
					VolumeMounts: []kube.VolumeMount{{Name: "job", MountPath: podJobDir, ReadOnly: true},
						{Name: "transfer", MountPath: podTransferDir, ReadOnly: true},
						{Name: "podinfo", MountPath: podInfoDir, ReadOnly: true}},
				},
			},
		},
	}
	return pod, nil
}

// markEnded records a job's end on its pod, for its stage-out
// container, and takes the job's credential out of its Secret: the job
// container is gone, and the credential is not an output. It fails
// when the mark was not made; a pod that is gone needs none.
func (b *kubeBackend) markEnded(ctx context.Context, id string, u siteagent.AgentJobUpdate, credential bool) error {
	raw, _ := json.Marshal(podEndedMark{Generation: u.Generation, State: u.State, ExitCode: u.Ad.ExitCode})
	err := b.cl.PatchPod(ctx, id, map[string]any{"metadata": map[string]any{"annotations": map[string]string{kubeAnnotEnded: string(raw)}}})
	if err != nil && !kube.IsNotFound(err) {
		return fmt.Errorf("marking the job ended on its pod: %w", err)
	}
	if !credential {
		return nil
	}
	err = b.updateSecret(ctx, id, u.Key, u.Generation, func(s *kube.Secret) bool {
		if _, ok := s.Data[secretCredential]; !ok {
			return false
		}
		delete(s.Data, secretCredential)
		return true
	})
	if err != nil && !kube.IsNotFound(err) {
		b.log.Warn("could not take an ended job's credential out of its Secret", "secret", id, "error", err)
	}
	return nil
}

// renewCredential replaces the credential in job key's Secret when it
// is due, with one exchange gives.
func (b *kubeBackend) renewCredential(ctx context.Context, key string, gen int, now time.Time,
	exchange func(context.Context) (*siteagent.JobCredential, error)) error {
	name := b.podName(key, gen)
	s, err := b.cl.GetSecret(ctx, name)
	if kube.IsNotFound(err) {
		return nil // not created yet, or cleaned up
	}
	if err != nil {
		return err
	}
	if err := b.ours("Secret", s.Metadata, key, gen); err != nil {
		return err
	}
	if issued, expires, ok := tokenTimes(s.Data[secretCredential]); ok && !credentialDue(issued, expires, now) {
		return nil
	}
	ectx, cancel := context.WithTimeout(ctx, credentialExchangeTimeout)
	defer cancel()
	cred, err := exchange(ectx)
	if err != nil {
		return err
	}
	err = b.updateSecret(ctx, name, key, gen, func(s *kube.Secret) bool {
		s.Data[secretCredential] = []byte(cred.Token + "\n")
		return true
	})
	if err == nil {
		b.log.Info("renewed a job's credential in its Secret", "job", key, "secret", name,
			"expires", cred.Expiry.UTC().Format(time.RFC3339))
	}
	return err
}

// renewTransferTokens replaces each of this server's Secrets' transfer
// token once half its life is gone, for as long as the pod is there:
// the pod sends outputs after the job manager has let the job go. A
// refusal (the job is done) is not asked again for credentialRetry.
func (b *kubeBackend) renewTransferTokens(ctx context.Context, now time.Time,
	exchange func(ctx context.Context, key string, gen int) (*siteagent.JobCredential, error)) {
	secrets, err := b.cl.ListSecrets(ctx, b.selector())
	if err != nil {
		b.log.Warn("could not list the jobs' Secrets to renew their transfer tokens", "error", err)
		return
	}
	for _, s := range secrets {
		if ctx.Err() != nil {
			return
		}
		name := s.Metadata.Name
		key := s.Metadata.Annotations[kubeAnnotKey]
		gen, gerr := strconv.Atoi(s.Metadata.Labels[kubeLabelGeneration])
		issued, ierr := time.Parse(time.RFC3339, s.Metadata.Annotations[kubeAnnotTransferIssued])
		expires, eerr := time.Parse(time.RFC3339, s.Metadata.Annotations[kubeAnnotTransferExpires])
		b.mu.Lock()
		after := b.transferAfter[name]
		b.mu.Unlock()
		if !siteagent.ValidJobKey(key) || gerr != nil || name != b.podName(key, gen) || now.Before(after) {
			continue
		}
		if ierr == nil && eerr == nil && !credentialDue(issued, expires, now) {
			continue
		}
		ectx, cancel := context.WithTimeout(ctx, credentialExchangeTimeout)
		tok, err := exchange(ectx, key, gen)
		cancel()
		if err != nil {
			if credentialRefused(err) {
				b.mu.Lock()
				b.transferAfter[name] = now.Add(credentialRetry)
				b.mu.Unlock()
			}
			b.log.Info("could not renew a job's transfer token; its pod keeps the one it has", "job", key,
				"secret", name, "error", err)
			continue
		}
		err = b.updateSecret(ctx, name, key, gen, func(s *kube.Secret) bool {
			s.Data[secretTransferToken] = []byte(tok.Token)
			setTransferTimes(s, tok, now)
			return true
		})
		if err != nil && !kube.IsNotFound(err) {
			b.log.Warn("could not write a renewed transfer token", "secret", name, "error", err)
		}
	}
	b.mu.Lock()
	for name, t := range b.transferAfter {
		if now.After(t) {
			delete(b.transferAfter, name)
		}
	}
	b.mu.Unlock()
}
