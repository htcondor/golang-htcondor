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
	"context"
	"slices"
	"sync"
)

// queueShare makes one squeue serve the jobs of every runner in the
// process. The limit allows one squeue an interval for the cluster;
// each runner's cycle says which batch jobs it watches, the one whose
// turn it is asks squeue for all of them, and the others take that
// answer in their next cycle. Each server's jobs then hear from squeue
// every interval, however many servers there are.
type queueShare struct {
	mu   sync.Mutex
	want map[*jobManager][]string
	// seq counts the answers; covered are the ids the last one asked
	// for, and answer what squeue said of them.
	seq     int
	covered map[string]bool
	answer  map[string]QueueEntry
}

func newQueueShare() *queueShare { return &queueShare{want: map[*jobManager][]string{}} }

// forget drops a runner's jobs, when its status loop ends.
func (q *queueShare) forget(m *jobManager) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.want, m)
}

// queueStatus returns what squeue says of ids, and false when squeue
// may not run now and no answer newer than the last this runner took
// covers them.
func (m *jobManager) queueStatus(ctx context.Context, ids []string) (map[string]QueueEntry, bool) {
	q := m.queue
	if q == nil {
		if ok, _ := m.limiter.Allow(OpSqueue); !ok {
			return nil, false
		}
		return m.runQueue(ctx, ids)
	}
	q.mu.Lock()
	q.want[m] = ids
	if q.seq > m.queueSeen && !slices.ContainsFunc(ids, func(id string) bool { return !q.covered[id] }) {
		m.queueSeen = q.seq
		answer := q.answer
		q.mu.Unlock()
		return answer, true
	}
	q.mu.Unlock()
	if ok, _ := m.limiter.Allow(OpSqueue); !ok {
		return nil, false
	}
	q.mu.Lock()
	covered := map[string]bool{}
	var all []string
	for _, w := range q.want {
		for _, id := range w {
			if !covered[id] {
				covered[id] = true
				all = append(all, id)
			}
		}
	}
	q.mu.Unlock()
	slices.Sort(all)
	answer, ok := m.runQueue(ctx, all)
	if !ok {
		return nil, false
	}
	q.mu.Lock()
	q.seq++
	q.covered, q.answer = covered, answer
	m.queueSeen = q.seq
	q.mu.Unlock()
	return answer, true
}

func (m *jobManager) runQueue(ctx context.Context, ids []string) (map[string]QueueEntry, bool) {
	answer, err := m.batch.queue(ctx, ids)
	if err != nil {
		m.log.Warn("the queue query failed; the jobs' status waits for the next cycle", "batch_system", m.batch.name(),
			"error", err)
		return nil, false
	}
	return answer, true
}
