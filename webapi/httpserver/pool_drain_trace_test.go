package httpserver

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

// requestValueKey is a value only the triggering request's context
// carries, to show it does not reach the shared computation.
type requestValueKey struct{}

// tracedDrainSlots is the collector, as a span under the context it is
// read with, recording what that context carries.
type tracedDrainSlots struct {
	*fakeDrainSlots
	mu    sync.Mutex
	users []string
	vals  []any
}

func (s *tracedDrainSlots) Slots(ctx context.Context, yield func(*classad.ClassAd)) error {
	ctx, span := startSpan(ctx, "test.collector")
	defer span.End()
	s.mu.Lock()
	s.users = append(s.users, htcondor.GetAuthenticatedUserFromContext(ctx))
	s.vals = append(s.vals, ctx.Value(requestValueKey{}))
	s.mu.Unlock()
	return s.fakeDrainSlots.Slots(ctx, yield)
}

// pollUntil polls cond until it holds, for up to ten seconds.
func pollUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

// drainRequest is one request's call to get, under a server span of its
// own that carries the request's credential and a value of its own.
func drainRequest(t *testing.T, p *poolDrain) sdktrace.ReadOnlySpan {
	t.Helper()
	ctx := htcondor.WithAuthenticatedUser(context.Background(), "alice")
	ctx = context.WithValue(ctx, requestValueKey{}, "the request's")
	ctx, span := otel.GetTracerProvider().Tracer("test").Start(ctx, "GET /api/v1/pool/drain-estimates",
		trace.WithSpanKind(trace.SpanKindServer))
	if _, err := p.get(ctx); err != nil {
		t.Errorf("get: %v", err)
	}
	span.End()
	ro, ok := span.(sdktrace.ReadOnlySpan)
	if !ok {
		t.Fatal("not an SDK span")
	}
	return ro
}

// The shared computation is traced under the request that started it --
// the collector's read and the mirror's under it -- while none of that
// request's values reach it. A request served from the cache, or by a
// computation another started, says which, and links to it.
func TestPoolDrainComputationIsTraced(t *testing.T) {
	rec := installSpanRecorder(t, true)
	f := twoOwnerScheddServer(t)
	running := fakeschedd.JobAd(7, 0, "alice", 2)
	running.InsertAttrString("GlobalJobId", "ap.test#7.0#1")
	withBatchMirror(t, f, []*classad.ClassAd{running}, nil, batchMirror{})

	gate := make(chan struct{})
	slots := &tracedDrainSlots{fakeDrainSlots: mixedSlots()}
	slots.gate = gate
	p := newPoolDrain(slots, handlerDrainJobs{h: f.s.Handler}, drainEstimator(t), "", testLogger(t))

	// The first request computes, held at the collector until a second
	// is waiting on it.
	firstDone := make(chan sdktrace.ReadOnlySpan)
	go func() { firstDone <- drainRequest(t, p) }()
	pollUntil(t, func() bool { return slots.calls.Load() > 0 })
	secondDone := make(chan sdktrace.ReadOnlySpan)
	go func() { secondDone <- drainRequest(t, p) }()
	// The second has looked for a cached answer once its span has
	// started; it looks first thing, so a moment later it is waiting.
	pollUntil(t, func() bool {
		n := 0
		for _, s := range rec.Started() {
			if s.Name() == "pool_drain.get" {
				n++
			}
		}
		return n == 2
	})
	time.Sleep(20 * time.Millisecond)
	close(gate)
	first, second := <-firstDone, <-secondDone
	third := drainRequest(t, p)

	st := spanTree{spans: rec.Ended()}
	get := func(req sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan { return st.one(t, req, "pool_drain.get") }

	compute := st.one(t, get(first), "pool_drain.compute")
	if n := len(st.descendants(compute, "test.collector")); n != 1 {
		t.Errorf("%d collector reads under pool_drain.compute, want 1", n)
	}
	reads := st.descendants(compute, "dbrpc.client QueryRawWireRefs")
	if len(reads) != 1 || attrOf(reads[0], "db.collection.name").AsString() != "jobs" {
		t.Errorf("mirror reads under pool_drain.compute: %d, want the jobs table's one", len(reads))
	}
	if n := len(st.descendants(compute, "htcondordb.route")); n != 1 {
		t.Errorf("%d routing decisions under pool_drain.compute, want 1", n)
	}

	for _, c := range []struct {
		req  sdktrace.ReadOnlySpan
		want string
	}{{first, "computed"}, {second, "waited"}, {third, "hit"}} {
		g := get(c.req)
		if got := attrOf(g, "pool_drain.cache").AsString(); got != c.want {
			t.Errorf("pool_drain.cache = %q, want %q", got, c.want)
		}
		if c.want == "computed" {
			continue
		}
		if len(st.children(g)["pool_drain.compute"]) != 0 {
			t.Errorf("a %s request has a computation of its own", c.want)
		}
		links := g.Links()
		if len(links) != 1 || links[0].SpanContext.SpanID() != compute.SpanContext().SpanID() {
			t.Errorf("a %s request links to %v, want the computation", c.want, links)
		}
	}

	slots.mu.Lock()
	defer slots.mu.Unlock()
	for i, u := range slots.users {
		if u != "" || slots.vals[i] != nil {
			t.Errorf("the computation saw the request's credential %q and value %v", u, slots.vals[i])
		}
	}
	if len(slots.origins) != 1 || slots.origins[0] != htcondor.OriginDaemon {
		t.Errorf("the collector was read as %v, want the daemon", slots.origins)
	}
}
