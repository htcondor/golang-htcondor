package httpserver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/drainest"
)

// The pool drain answer is refreshed ahead of need: past poolDrainSoftAge
// a request is served the last answer at once and starts one background
// refresh; past poolDrainMaxAge it waits for a computation.

// heldDrainSlots is the collector, holding each read after the first until
// release is closed, or until the read's context ends.
type heldDrainSlots struct {
	*fakeDrainSlots
	release chan struct{}
	reads   atomic.Int64
	// ended is the error of a read whose context ended while it was held.
	mu    sync.Mutex
	ended error
}

func newHeldDrainSlots() *heldDrainSlots {
	return &heldDrainSlots{fakeDrainSlots: mixedSlots(), release: make(chan struct{})}
}

func (s *heldDrainSlots) Slots(ctx context.Context, yield func(*classad.ClassAd)) error {
	if s.reads.Add(1) > 1 {
		select {
		case <-s.release:
		case <-ctx.Done():
			s.mu.Lock()
			s.ended = ctx.Err()
			s.mu.Unlock()
			return ctx.Err()
		}
	}
	return s.fakeDrainSlots.Slots(ctx, yield)
}

// drainGet is p.get as a request, failing the test on an error.
func drainGet(t *testing.T, p *poolDrain) *drainest.Response {
	t.Helper()
	resp, err := p.get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// Past the soft age a request is served the last answer without waiting,
// and exactly one refresh runs however many requests arrive while it
// does; the requests after it are served the new answer.
func TestPoolDrainRefreshesAheadPastTheSoftAge(t *testing.T) {
	slots := newHeldDrainSlots()
	p, advance := testPoolDrain(t, slots.fakeDrainSlots, nil, nil, "ap")
	p.slots = slots
	first := drainGet(t, p)

	advance(poolDrainSoftAge + time.Second)
	served := make(chan *drainest.Response, 1)
	go func() { served <- drainGet(t, p) }()
	select {
	case got := <-served:
		if got != first {
			t.Error("the request starting the refresh was not served the last answer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request past the soft age waited for the refresh")
	}

	// The refresh is under way -- held at the collector -- before the
	// requests below arrive.
	pollUntil(t, func() bool { return slots.reads.Load() == 2 })

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := drainGet(t, p); got != first {
				t.Error("a request during the refresh was not served the last answer")
			}
		}()
	}
	wg.Wait()
	if n := slots.reads.Load(); n != 2 {
		t.Errorf("%d collector reads, want the first and one refresh", n)
	}
	close(slots.release)
	waitDrainIdle(t, p)
	if got := drainGet(t, p); got == first {
		t.Error("after the refresh, the old answer is still served")
	}
	if n := slots.reads.Load(); n != 2 {
		t.Errorf("%d collector reads, want 2", n)
	}
}

// Nothing is refreshed while nobody asks.
func TestPoolDrainDoesNotRefreshUnasked(t *testing.T) {
	slots := mixedSlots()
	p, advance := testPoolDrain(t, slots, nil, nil, "ap")
	drainGet(t, p)
	advance(poolDrainMaxAge * 2)
	time.Sleep(100 * time.Millisecond)
	if n := slots.calls.Load(); n != 1 {
		t.Errorf("%d computations with no request after the first", n)
	}
}

// A refresh that fails leaves the last answer served, and the failure
// recorded, so the endpoint marks the answer stale.
func TestPoolDrainFailedRefreshKeepsTheLastAnswer(t *testing.T) {
	slots := mixedSlots()
	p, advance := testPoolDrain(t, slots, nil, nil, "ap")
	first := drainGet(t, p)
	advance(poolDrainSoftAge + time.Second)
	slots.setErr(errors.New("collector unreachable"))
	drainGet(t, p)
	waitDrainIdle(t, p)
	if got := drainGet(t, p); got != first {
		t.Error("a failed refresh replaced the last answer")
	}
	at, err := p.lastFailure()
	if err == nil || !at.After(first.GeneratedAt) {
		t.Errorf("the failure was not recorded: %v at %v", err, at)
	}
}

// Past the maximum age a request waits for a computation rather than
// being served the old answer as current: the new answer when it
// succeeds, the old one -- with the failure recorded -- when it does not.
func TestPoolDrainPastTheMaxAgeWaits(t *testing.T) {
	slots := newHeldDrainSlots()
	p, advance := testPoolDrain(t, slots.fakeDrainSlots, nil, nil, "ap")
	p.slots = slots
	first := drainGet(t, p)

	advance(poolDrainMaxAge + time.Second)
	served := make(chan *drainest.Response, 1)
	go func() { served <- drainGet(t, p) }()
	select {
	case <-served:
		t.Fatal("a request past the maximum age was served without waiting")
	case <-time.After(100 * time.Millisecond):
	}
	close(slots.release)
	if got := <-served; got == first {
		t.Error("the request that waited was served the old answer")
	}

	advance(poolDrainMaxAge + time.Second)
	slots.setErr(errors.New("collector unreachable"))
	again := drainGet(t, p)
	at, err := p.lastFailure()
	if err == nil || !at.After(again.GeneratedAt) {
		t.Errorf("a failed computation past the maximum age is not recorded against the answer served: %v", err)
	}
}

// Shutdown ends a refresh in flight, and starts no more.
func TestPoolDrainShutdownStopsTheRefresh(t *testing.T) {
	slots := newHeldDrainSlots()
	p, advance := testPoolDrain(t, slots.fakeDrainSlots, nil, nil, "ap")
	p.slots = slots
	base, stop := context.WithCancel(context.Background())
	p.base = func() context.Context { return base }
	drainGet(t, p)
	advance(poolDrainSoftAge + time.Second)
	drainGet(t, p)
	stop()
	waitDrainIdle(t, p)
	slots.mu.Lock()
	ended := slots.ended
	slots.mu.Unlock()
	if !errors.Is(ended, context.Canceled) {
		t.Errorf("the refresh's read ended with %v, want the handler's cancellation", ended)
	}
	drainGet(t, p)
	time.Sleep(50 * time.Millisecond)
	if n := slots.reads.Load(); n != 2 {
		t.Errorf("%d collector reads; a refresh started after shutdown", n)
	}
}

// A background refresh reads as this daemon, with none of the triggering
// request's values, in a trace of its own linked both ways with the
// request that started it.
func TestPoolDrainBackgroundRefreshIsolationAndTrace(t *testing.T) {
	rec := installSpanRecorder(t, true)
	slots := &tracedDrainSlots{fakeDrainSlots: mixedSlots()}
	p, advance := testPoolDrain(t, slots.fakeDrainSlots, nil, nil, "ap")
	p.slots = slots
	drainGet(t, p)
	advance(poolDrainSoftAge + time.Second)

	ctx := htcondor.WithAuthenticatedUser(context.Background(), "alice")
	ctx = context.WithValue(ctx, requestValueKey{}, "the request's")
	ctx, reqSpan := otel.GetTracerProvider().Tracer("test").Start(ctx, "GET /api/v1/pool/drain-estimates")
	if _, err := p.get(ctx); err != nil {
		t.Fatal(err)
	}
	reqSpan.End()
	waitDrainIdle(t, p)

	slots.mu.Lock()
	for i, u := range slots.users {
		if u != "" || slots.vals[i] != nil {
			t.Errorf("a computation saw the request's credential %q and value %v", u, slots.vals[i])
		}
	}
	slots.mu.Unlock()
	if len(slots.origins) != 2 || slots.origins[1] != htcondor.OriginDaemon {
		t.Errorf("the refresh read as %v, want the daemon", slots.origins)
	}

	st := spanTree{spans: rec.Ended()}
	req := reqSpan.(sdktrace.ReadOnlySpan)
	get := st.one(t, req, "pool_drain.get")
	if got := attrOf(get, "pool_drain.cache").AsString(); got != drainRefreshing {
		t.Errorf("pool_drain.cache = %q, want %q", got, drainRefreshing)
	}
	var refresh sdktrace.ReadOnlySpan
	for _, s := range st.spans {
		if s.Name() == "pool_drain.compute" && s.SpanContext().TraceID() != req.SpanContext().TraceID() {
			refresh = s
		}
	}
	if refresh == nil {
		t.Fatal("no pool_drain.compute in a trace of its own")
	}
	if refresh.Parent().IsValid() {
		t.Error("the background refresh is not the root of its trace")
	}
	if len(st.descendants(refresh, "test.collector")) != 1 {
		t.Error("the refresh's collector read is not under it")
	}
	links := refresh.Links()
	if len(links) != 1 || links[0].SpanContext.SpanID() != get.SpanContext().SpanID() {
		t.Errorf("the refresh links to %v, want the request that started it", links)
	}
	if l := get.Links(); len(l) != 1 || l[0].SpanContext.SpanID() != refresh.SpanContext().SpanID() {
		t.Errorf("the request links to %v, want the refresh it started", l)
	}
}
