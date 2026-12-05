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
	"io"
	"strings"
	"testing"
	"time"
)

// Two runners share squeue: the one whose turn it is asks for both
// runners' jobs, and the other takes that answer without asking.
func TestQueueShare(t *testing.T) {
	r := &scriptRunner{answer: func(name string, args []string) (string, string, error) {
		if name != "squeue" {
			return "", "", nil
		}
		var out strings.Builder
		for _, a := range args {
			if ids, ok := strings.CutPrefix(a, "--jobs="); ok {
				for _, id := range strings.Split(ids, ",") {
					out.WriteString(id + "|RUNNING|None|node1\n")
				}
			}
		}
		return out.String(), "", nil
	}}
	lim := noLimits()
	lim.SqueueInterval = time.Hour
	limiter := newLimiter(lim)
	share := newQueueShare()
	a := newJobManager(newTestLogger(io.Discard), nil, "s-a", r, limiter, t.TempDir(), nil)
	b := newJobManager(newTestLogger(io.Discard), nil, "s-b", r, limiter, t.TempDir(), nil)
	a.queue, b.queue = share, share

	if q, ok := a.queueStatus(t.Context(), []string{"101"}); !ok || q["101"].State != "RUNNING" {
		t.Fatalf("a's first: %v %v", q, ok)
	}
	// b's turn has not come, and no answer covers its job yet.
	if _, ok := b.queueStatus(t.Context(), []string{"202"}); ok {
		t.Fatal("b got an answer that does not cover its job")
	}
	// The next turn is a's: it asks for both.
	limiter.mu.Lock()
	limiter.last[OpSqueue] = time.Time{}
	limiter.mu.Unlock()
	if _, ok := a.queueStatus(t.Context(), []string{"101"}); !ok {
		t.Fatal("a's second")
	}
	if q, ok := b.queueStatus(t.Context(), []string{"202"}); !ok || q["202"].State != "RUNNING" {
		t.Fatalf("b took %v %v", q, ok)
	}
	// Taken once: the same answer is not new to b again.
	if _, ok := b.queueStatus(t.Context(), []string{"202"}); ok {
		t.Fatal("b took the same answer twice")
	}
	calls := r.callsOf("squeue")
	if len(calls) != 2 || !strings.Contains(strings.Join(calls[1], " "), "--jobs=101,202") {
		t.Fatalf("squeue calls %v", calls)
	}
	share.forget(b)
	limiter.mu.Lock()
	limiter.last[OpSqueue] = time.Time{}
	limiter.mu.Unlock()
	_, _ = a.queueStatus(t.Context(), []string{"101"})
	if calls := r.callsOf("squeue"); !strings.Contains(strings.Join(calls[2], " "), "--jobs=101 ") {
		t.Fatalf("after b's loop ended: %v", calls[2])
	}
}
