package siteapps

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

type fakeAppRecorder struct {
	mu     sync.Mutex
	events []audit.AppEvent
}

func (f *fakeAppRecorder) RecordApp(_ context.Context, e audit.AppEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *fakeAppRecorder) take() []audit.AppEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.events
	f.events = nil
	return out
}

type countingRecorder struct{ calls int }

func (c *countingRecorder) Observe(context.Context, time.Time, []Incarnation) error {
	c.calls++
	return nil
}

type incEvent struct{ app, action, reason string }

func summarize(events []audit.AppEvent) []incEvent {
	out := make([]incEvent, 0, len(events))
	for _, e := range events {
		action, _ := e.Details["Action"].(string)
		out = append(out, incEvent{e.Subject, action, e.Reason})
	}
	return out
}

func sameEvents(t *testing.T, got []audit.AppEvent, want ...incEvent) {
	t.Helper()
	s := summarize(got)
	if len(s) != len(want) {
		t.Fatalf("events = %+v, want %+v", s, want)
	}
	for i := range want {
		if s[i] != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, s[i], want[i])
		}
	}
	for _, e := range got {
		if e.Type != audit.AppSiteAppIncarnation || e.Outcome != audit.OutcomeSuccess {
			t.Errorf("event = %+v", e)
		}
	}
}

func TestIncarnationJournal(t *testing.T) {
	table := &countingRecorder{}
	j := NewIncarnationJournal(table)
	ctx := context.Background()
	a1 := Incarnation{AppID: "a", Digest: "d1"}
	b := Incarnation{AppID: "b", Digest: "x"}

	// Observed before any recorder: nothing recorded, but remembered.
	if err := j.Observe(ctx, time.Now(), []Incarnation{a1, b}); err != nil {
		t.Fatal(err)
	}
	rec := &fakeAppRecorder{}
	j.SetRecorder(rec)
	sameEvents(t, rec.take(),
		incEvent{"a", "opened", IncarnationServing},
		incEvent{"b", "opened", IncarnationServing})

	// Unchanged: nothing.
	_ = j.Observe(ctx, time.Now(), []Incarnation{a1, b})
	sameEvents(t, rec.take())

	// a changes, b goes, c arrives.
	a2 := Incarnation{AppID: "a", Digest: "d2"}
	c := Incarnation{AppID: "c", Digest: "y"}
	_ = j.Observe(ctx, time.Now(), []Incarnation{a2, c})
	sameEvents(t, rec.take(),
		incEvent{"a", "closed", IncarnationChanged},
		incEvent{"a", "opened", IncarnationChanged},
		incEvent{"c", "opened", IncarnationNew},
		incEvent{"b", "closed", IncarnationWithdrawn})

	if table.calls != 3 {
		t.Errorf("the table saw %d observations, want 3", table.calls)
	}
}

func TestIncarnationJournalNil(t *testing.T) {
	var j *IncarnationJournal
	if err := j.Observe(context.Background(), time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	j.SetRecorder(nil)
	j = NewIncarnationJournal(nil)
	if err := j.Observe(context.Background(), time.Now(), []Incarnation{{AppID: "a"}}); err != nil {
		t.Fatal(err)
	}
}
