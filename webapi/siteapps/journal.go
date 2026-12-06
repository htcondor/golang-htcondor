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

package siteapps

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// IncarnationJournal is a Recorder that tells the daemon's audit journal
// when an incarnation opens or closes, then hands each observation to
// the Recorder it wraps (the incarnation table, which stays the record of
// them).
//
// An incarnation opens when an app is first served, or served from a
// different artifact or under a different policy; the one it replaces
// closes. It closes, too, when its app stops being served. Each is one
// app.siteapp.incarnation event with Details.Action "opened" or
// "closed".
//
// The comparison is with the previous observation in this process. The
// first observation, and the moment a recorder is installed, open every
// incarnation then served, with Reason "serving".
type IncarnationJournal struct {
	next Recorder

	mu       sync.Mutex
	rec      audit.AppRecorder
	served   map[string]Incarnation
	observed bool
}

// NewIncarnationJournal wraps next, which may be nil.
func NewIncarnationJournal(next Recorder) *IncarnationJournal {
	return &IncarnationJournal{next: next}
}

// Reasons on an app.siteapp.incarnation event.
const (
	IncarnationServing   = "serving"   // served when recording began
	IncarnationNew       = "new"       // an app not served before
	IncarnationChanged   = "changed"   // a different artifact or policy
	IncarnationWithdrawn = "withdrawn" // no longer served
)

// SetRecorder installs the audit recorder; nil records nothing. When one
// is installed after apps were observed, each incarnation then served is
// recorded as opened.
func (j *IncarnationJournal) SetRecorder(r audit.AppRecorder) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	had := j.rec != nil
	j.rec = r
	if r == nil || had || !j.observed {
		return
	}
	now := time.Now()
	for _, inc := range sortedIncarnations(j.served) {
		r.RecordApp(context.Background(), incarnationEvent(inc, "opened", IncarnationServing, now))
	}
}

// Observe implements Recorder.
func (j *IncarnationJournal) Observe(ctx context.Context, at time.Time, apps []Incarnation) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	next := make(map[string]Incarnation, len(apps))
	for _, a := range apps {
		next[a.AppID] = a
	}
	if r := j.rec; r != nil {
		openReason := IncarnationNew
		if !j.observed {
			openReason = IncarnationServing
		}
		for _, a := range apps {
			prev, had := j.served[a.AppID]
			switch {
			case !had:
				r.RecordApp(ctx, incarnationEvent(a, "opened", openReason, at))
			case !prev.sameAs(a):
				r.RecordApp(ctx, incarnationEvent(prev, "closed", IncarnationChanged, at))
				r.RecordApp(ctx, incarnationEvent(a, "opened", IncarnationChanged, at))
			}
		}
		for _, prev := range sortedIncarnations(j.served) {
			if _, still := next[prev.AppID]; !still {
				r.RecordApp(ctx, incarnationEvent(prev, "closed", IncarnationWithdrawn, at))
			}
		}
	}
	j.served, j.observed = next, true
	j.mu.Unlock()

	if j.next == nil {
		return nil
	}
	return j.next.Observe(ctx, at, apps)
}

func sortedIncarnations(m map[string]Incarnation) []Incarnation {
	out := make([]Incarnation, 0, len(m))
	for _, inc := range m {
		out = append(out, inc)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].AppID < out[b].AppID })
	return out
}

func incarnationEvent(inc Incarnation, action, reason string, at time.Time) audit.AppEvent {
	e := audit.NewAppEvent(audit.AppSiteAppIncarnation, "")
	e.Time = at
	e.Outcome = audit.OutcomeSuccess
	e.Reason = reason
	e.Subject = inc.AppID
	e.Details = map[string]any{
		"Action":      action,
		"Digest":      inc.Digest,
		"BundleKind":  inc.BundleKind,
		"SizeBytes":   inc.SizeBytes,
		"DigestKnown": inc.DigestKnown,
		"Version":     inc.Version,
		"Revision":    inc.Revision,
		"Groups":      append([]string(nil), inc.Groups...),
		"Home":        inc.Home,
		"Origin":      inc.Origin,
	}
	return e
}
