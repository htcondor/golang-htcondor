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

// The batch system the job manager submits to and follows: Slurm, or
// an HTCondor pool. Each one maps its queue and its records onto the
// same QueueEntry and Accounting, so the status cycle is one for both.

import (
	"context"
	"errors"
	"os"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// batchBackend is one batch system, as the job manager uses it.
type batchBackend interface {
	// name is the batch system's name for messages ("Slurm").
	name() string
	// validID reports whether id can be one of its job ids.
	validID(id string) bool
	// prepare checks the job's description and makes its submission,
	// for generation gen of the job key in dir, whose directory root is
	// open and holds the job's inputs and wrapper. It may write the files
	// the submission needs there.
	prepare(ctx context.Context, root *os.Root, dir, key string, gen int, d *siteagent.JobDescription) (*submission, error)
	// submit submits it and returns the job's id.
	submit(ctx context.Context, s *submission) (string, error)
	// control does op (ctlCancel, ctlHold, ctlRelease) to job id. A
	// cancel of a job already gone succeeds.
	control(ctx context.Context, op, id string) error
	// queue returns the jobs of ids still in the queue.
	queue(ctx context.Context, ids []string) (map[string]QueueEntry, error)
	// accounting returns what is recorded of the jobs of ids that left
	// the queue; errNoAccounting when nothing ever will be.
	accounting(ctx context.Context, ids []string) (map[string]Accounting, error)
	// usage returns running jobs' peak memory in bytes, where queue
	// does not give it.
	usage(ctx context.Context, ids []string) (map[string]int64, error)
	// queueState is what a job in the queue is, for HTCondor: "" when
	// it has ended.
	queueState(e QueueEntry) (state, holdReason string)
	// endedState reports whether an accounting record's state is an
	// end.
	endedState(s string) bool
	// classifyEnd is the end of a job that left the queue.
	classifyEnd(f EndFacts) (string, siteagent.StatusAd)
	// takeEnded returns, and forgets, what the queue showed of job id's
	// end, where the batch system keeps ended jobs there a while.
	takeEnded(id string) (Accounting, bool)
}

// submission is one job's submit, as prepare makes it.
type submission struct {
	// command is the submit command, for the job's record.
	command []string
	// stale are the files of an earlier submission, removed first.
	stale []string
	// args are the submit command's arguments (Slurm).
	args []string
	// description is the submit description (HTCondor).
	description string
	// key, generation and token find the job in the queue after a
	// submit that may or may not have gone through (HTCondor).
	key, token string
	generation int
	// local is the job, for the local batch system.
	local *localJob
}

// slurmBackend is Slurm.
type slurmBackend struct {
	s *Slurm
	// memoryUnrecorded reports whether the probe found the queue's
	// nodes recorded with 1 MB of memory.
	memoryUnrecorded func(queue string) bool
}

func (b slurmBackend) name() string           { return "Slurm" }
func (b slurmBackend) validID(id string) bool { return batchIDPattern.MatchString(id) }

func (b slurmBackend) prepare(ctx context.Context, _ *os.Root, dir, key string, _ int, desc *siteagent.JobDescription) (*submission, error) {
	d := desc.Batch
	if len(d.SubmitLines) > 0 {
		return nil, errors.New("this cluster runs Slurm: batch_extra_submit_args takes sbatch options " +
			"(starting with -), not HTCondor submit lines")
	}
	opts := submitOptions{memoryUnrecorded: b.memoryUnrecorded != nil && b.memoryUnrecorded(d.Queue)}
	if d.GPUs > 0 {
		opts.gresGPUs = b.s.gresGPUs(ctx)
	}
	args := submitArgs(dir, key, d, opts)
	return &submission{command: append([]string{"sbatch"}, args...), args: args,
		stale: []string{siteagent.ExitStatusName, slurmOutName, slurmErrName}}, nil
}

func (b slurmBackend) submit(ctx context.Context, s *submission) (string, error) {
	return b.s.Submit(ctx, s.args)
}

func (b slurmBackend) control(ctx context.Context, op, id string) error {
	return b.s.Control(ctx, op, id)
}

func (b slurmBackend) queue(ctx context.Context, ids []string) (map[string]QueueEntry, error) {
	return b.s.Queue(ctx, ids)
}

func (b slurmBackend) accounting(ctx context.Context, ids []string) (map[string]Accounting, error) {
	return b.s.Accounting(ctx, ids)
}

func (b slurmBackend) usage(ctx context.Context, ids []string) (map[string]int64, error) {
	return b.s.Usage(ctx, ids)
}

func (b slurmBackend) queueState(e QueueEntry) (string, string) { return queueState(e) }
func (b slurmBackend) endedState(s string) bool                 { return endedState(s) }
func (b slurmBackend) classifyEnd(f EndFacts) (string, siteagent.StatusAd) {
	return classifyEnd(f)
}
func (b slurmBackend) takeEnded(string) (Accounting, bool) { return Accounting{}, false }

// useBatchSystem makes the job manager submit to the batch system the
// agent found (Platform.BatchSystem): HTCondor, the agent itself on a
// host with none (local), or Slurm for any other.
func (m *jobManager) useBatchSystem(name string) {
	switch {
	case name == siteagent.BatchSystemHTCondor:
		m.batch = &HTCondor{Limiter: m.limiter, log: m.log}
		return
	case name == siteagent.BatchSystemLocal && m.local != nil:
		m.local.run()
		m.batch = localBackend{h: m.local}
		return
	case name == siteagent.BatchSystemKubernetes && m.kube != nil:
		// A pod's end is read from the pod; there is no accounting to
		// ask after it.
		m.noAccounting.Store(true)
		m.batch = m.kube
		// Each server's backend lists only that server's pods, so its
		// listing serves no other runner, and the runners share no
		// squeue: each paces its own listing, and pauses of Slurm do
		// not touch it.
		m.queue = nil
		m.limiter = newLimiter(m.limiter.Limits())
		return
	}
	m.batch = slurmBackend{s: m.slurm, memoryUnrecorded: m.memoryUnrecorded}
}
