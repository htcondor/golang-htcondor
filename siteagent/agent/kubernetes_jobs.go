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

// The job manager's path for jobs whose pods move their own files: no
// job directory, no inputs fetched, no outputs listed or sent here. The
// submit obtains the job's tokens and makes its Secret and pod; the end
// marks the pod and reports with the outputs left to the pod's list.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

const (
	// podListingWait is how long an end waits for the pod's output list
	// before the job is held for it.
	podListingWait = 15 * time.Minute
	// podCallTimeout bounds one call to the Kubernetes API made outside
	// a task.
	podCallTimeout = time.Minute
)

// pods returns the Kubernetes backend when jobs go to Kubernetes.
func (m *jobManager) pods() *kubeBackend {
	b, _ := m.batch.(*kubeBackend)
	return b
}

// submitPod makes generation p.Generation of the job's Secret and pod.
// A pod already there for it is the job's: the submit was done before.
func (m *jobManager) submitPod(ctx context.Context, p siteagent.JobSubmitTask, pb *kubeBackend) siteagent.TaskResult {
	d := &p.Description
	if err := d.Batch.CheckFor(siteagent.BatchSystemKubernetes); err != nil {
		return failed("%v", err)
	}
	inputs := make([]string, 0, len(d.Inputs))
	for _, in := range d.Inputs {
		inputs = append(inputs, in.Name)
	}
	tr := &tracked{
		key: p.Key, generation: p.Generation, inputs: inputs, outputs: d.Outputs,
		walltime: d.Batch.WalltimeMinutes, memoryMB: d.Batch.MemoryMB,
	}
	if d.Credential != nil {
		tr.credential = d.Credential.Name
	}
	existing, err := pb.existing(ctx, p.Key, p.Generation)
	if err != nil {
		return failed("looking for the job's pod: %v", err)
	}
	if existing != nil {
		tr.batchID = existing.Metadata.Name
		m.track(tr)
		m.log.Info("job already submitted", "job", p.Key, "pod", tr.batchID)
		return okResult(siteagent.JobSubmitResult{BatchJobID: tr.batchID, Generation: p.Generation})
	}
	if err := pb.removeOther(ctx, p.Key, p.Generation); err != nil {
		return failed("removing the pods of the job's earlier submissions: %v", err)
	}
	var transfer, cred *siteagent.JobCredential
	err = m.whileSessionHeld(ctx, func() error {
		var err error
		transfer, err = m.cl.ExchangeTransferToken(ctx, m.sessionID, p.Key, p.Generation)
		return err
	}, "the session lapsed while asking for a transfer token; asking again when the session is back", "job", p.Key)
	if err != nil {
		return failed("obtaining the job's transfer token from the server: %v", err)
	}
	if d.Credential != nil {
		err = m.whileSessionHeld(ctx, func() error {
			var err error
			cred, err = m.cl.ExchangeJobCredential(ctx, m.sessionID, p.Key, p.Generation)
			return err
		}, "the session lapsed while asking for a credential; asking again when the session is back", "job", p.Key)
		if err != nil {
			return failed("obtaining the job's credential from the server: %v", err)
		}
	}
	name, err := pb.create(ctx, p.Key, p.Generation, d, transfer, cred, time.Now())
	if err != nil {
		m.log.Warn("submit failed", "job", p.Key, "error", err)
		return failed("%v", err)
	}
	tr.batchID = name
	m.track(tr)
	m.log.Info("job submitted", "job", p.Key, "pod", name, "generation", p.Generation)
	return okResult(siteagent.JobSubmitResult{BatchJobID: name, Generation: p.Generation})
}

// finishPod works out a pod job's end, marks its pod, and leaves its
// outputs to the pod's own list.
func (m *jobManager) finishPod(t *tracked, f EndFacts, pb *kubeBackend) siteagent.AgentJobUpdate {
	state, ad := pb.classifyEnd(f)
	ad.BatchJobID = t.batchID
	u := siteagent.AgentJobUpdate{Key: t.key, Generation: t.generation, State: state, Ad: ad}
	if state == siteagent.BatchFinished {
		u.OutputsFromPod = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), podCallTimeout)
	defer cancel()
	var err error
	if t.credential != "" {
		// No renewal writes the credential back once the end has taken
		// it out.
		_, unlock := m.lockKey(t.key, false)
		m.mu.Lock()
		t.credentialGone = true
		m.mu.Unlock()
		err = pb.markEnded(ctx, t.batchID, u, true)
		unlock()
	} else {
		err = pb.markEnded(ctx, t.batchID, u, false)
	}
	m.mu.Lock()
	if err == nil {
		t.markedAt = time.Now()
	}
	m.mu.Unlock()
	if err != nil {
		m.log.Warn("could not mark a pod's job ended; trying again next cycle", "job", t.key, "pod", t.batchID, "error", err)
	}
	return u
}

// podMaintenance does each cycle's work on pods of jobs that ended: it
// marks again the ends a failed call left unmarked, and lists the pods,
// unless the cycle has (listed), to find those gone before serving
// their outputs. A finished job whose pod is gone, or whose stage-out
// container stopped, before its outputs were all fetched is held.
func (m *jobManager) podMaintenance(ctx context.Context, pb *kubeBackend, listed bool) {
	type mark struct {
		t          *tracked
		u          siteagent.AgentJobUpdate
		credential bool
	}
	var marks []mark
	watch := false
	m.mu.Lock()
	for _, t := range m.jobs {
		if t.final == nil {
			continue
		}
		if t.markedAt.IsZero() && !t.serving {
			marks = append(marks, mark{t, *t.final, t.credential != ""})
		}
		watch = watch || t.serving || t.final.OutputsFromPod
	}
	m.mu.Unlock()
	for _, mk := range marks {
		cctx, cancel := context.WithTimeout(ctx, podCallTimeout)
		err := pb.markEnded(cctx, mk.t.batchID, mk.u, mk.credential)
		cancel()
		if err != nil {
			m.log.Warn("could not mark a pod's job ended; trying again next cycle", "job", mk.t.key, "error", err)
			continue
		}
		m.mu.Lock()
		mk.t.markedAt = time.Now()
		m.mu.Unlock()
	}
	if watch && !listed {
		if _, err := pb.queue(ctx, nil); err != nil {
			m.log.Info("listing the pods failed", "error", err)
			return
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.jobs {
		if !t.serving {
			continue
		}
		why := pb.podLost(t.batchID)
		if why == "" {
			continue
		}
		u := *t.final
		u.State, u.OutputsFromPod, u.OutputsLost, u.Outputs = siteagent.BatchStopped, false, true, nil
		u.Ad.JobStatus = siteagent.StatusHeld
		u.Ad.HoldReason = "The job finished, but its pod and the outputs in it are gone before they were all fetched (" + why +
			"). Releasing the job submits it again."
		u.Ad.HoldReasonCode = siteagent.HoldCodeTransferOutputError
		t.final, t.serving = &u, false
		m.log.Warn("a finished job's pod is gone before its outputs were fetched", "job", t.key, "pod", t.batchID, "why", why)
	}
}

// resumeServing watches again the pods of finished jobs that still hold
// their outputs, and returns how many it found.
func (m *jobManager) resumeServing(ctx context.Context, pb *kubeBackend) int {
	ends, err := pb.servingPods(ctx)
	if err != nil {
		m.log.Warn("could not list the pods of finished jobs; they are not watched", "error", err)
		return 0
	}
	n := 0
	now := time.Now()
	m.mu.Lock()
	for i := range ends {
		u := ends[i]
		if m.jobs[u.Key] != nil {
			continue
		}
		sent := u
		m.jobs[u.Key] = &tracked{key: u.Key, generation: u.Generation, batchID: u.Ad.BatchJobID, final: &u, sent: &sent,
			serving: true, markedAt: now}
		n++
	}
	m.mu.Unlock()
	if n > 0 {
		m.poke()
	}
	return n
}

// podWaitedOut turns a pod job's end that has waited too long for its
// pod's output list, or whose stage-out container stopped, into a hold.
// m.mu is held.
func (m *jobManager) podWaitedOut(t *tracked, pb *kubeBackend, now time.Time) {
	if t.final == nil || !t.final.OutputsFromPod || t.serving {
		return
	}
	why := ""
	if lost := pb.podLost(t.batchID); lost != "" {
		why = lost
	} else if since := later(t.waitingSince, t.markedAt); !t.waitingSince.IsZero() && !t.markedAt.IsZero() &&
		now.Sub(since) > podListingWait {
		why = fmt.Sprintf("its pod did not list them within %s", podListingWait)
	}
	if why == "" {
		return
	}
	u := *t.final
	u.State, u.OutputsFromPod, u.Outputs = siteagent.BatchStopped, false, nil
	u.Ad.JobStatus = siteagent.StatusHeld
	u.Ad.HoldReason = "The job finished, but its outputs could not be listed: " + strings.TrimSuffix(why, ".") + "."
	u.Ad.HoldReasonCode = siteagent.HoldCodeTransferOutputError
	t.final = &u
	m.log.Warn("holding a finished job whose pod did not list its outputs", "job", t.key, "pod", t.batchID, "why", why)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// renewPodCredential renews a pod job's credential, in its Secret.
func (m *jobManager) renewPodCredential(ctx context.Context, pb *kubeBackend, key string, generation int, now time.Time) error {
	_, unlock := m.lockKey(key, true)
	defer unlock()
	m.mu.Lock()
	t := m.jobs[key]
	ended := t == nil || t.final != nil || t.credentialGone || t.generation != generation
	m.mu.Unlock()
	if ended {
		return nil
	}
	return pb.renewCredential(ctx, key, generation, now, func(ctx context.Context) (*siteagent.JobCredential, error) {
		return m.cl.ExchangeJobCredential(ctx, m.sessionID, key, generation)
	})
}

// renewTransferTokens renews the transfer tokens of every pod of the
// server's jobs.
func (m *jobManager) renewTransferTokens(ctx context.Context, now time.Time) {
	pb := m.pods()
	if pb == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	pb.renewTransferTokens(cctx, now, func(ctx context.Context, key string, gen int) (*siteagent.JobCredential, error) {
		return m.cl.ExchangeTransferToken(ctx, m.sessionID, key, gen)
	})
}
