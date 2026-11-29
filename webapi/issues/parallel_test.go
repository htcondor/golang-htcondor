package issues

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// gatedSource's two reads each wait until the other has started, so a
// Collect that makes them one after the other never finishes.
type gatedSource struct {
	jobsStarted, epochsStarted chan struct{}
	jobErr                     error
	// epochCancelled records that the run-attempt read saw its context
	// end, and epochReturned that it had returned before Collect did.
	epochCancelled, epochReturned atomic.Bool
}

func newGatedSource() *gatedSource {
	return &gatedSource{jobsStarted: make(chan struct{}), epochsStarted: make(chan struct{})}
}

func (g *gatedSource) JobAds(ctx context.Context, _ string, _ []string, _ int) ([]*classad.ClassAd, string, error) {
	close(g.jobsStarted)
	select {
	case <-g.epochsStarted:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	if g.jobErr != nil {
		return nil, "", g.jobErr
	}
	return nil, "q", nil
}

func (g *gatedSource) EpochAds(ctx context.Context, _ string, _ []string, _ int) ([]*classad.ClassAd, string, error) {
	defer g.epochReturned.Store(true)
	close(g.epochsStarted)
	select {
	case <-g.jobsStarted:
	case <-ctx.Done():
		// Collect may cancel this read before it gets here: a failing
		// queue read can return, and Collect cancel, while this goroutine
		// is still starting. When both cases are ready, select picks one
		// at random, so a cancellation seen here is still a cancellation.
		g.epochCancelled.Store(true)
		return nil, "", ctx.Err()
	}
	if g.jobErr != nil {
		// The queue read is failing: stay in flight until Collect gives
		// up on this read, as a slow read of a large table would.
		<-ctx.Done()
		g.epochCancelled.Store(true)
		return nil, "", ctx.Err()
	}
	return nil, "e", nil
}

// The queue read and the run-attempt read are in flight at the same
// time: each waits for the other to start, so reading them in turn would
// hang until the deadline.
func TestCollectReadsBothSourcesAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	set, err := Collect(ctx, newGatedSource(), Options{Window: time.Hour, IncludeEnded: true})
	if err != nil {
		t.Fatalf("Collect: %v (the reads were not concurrent)", err)
	}
	if set.Source != "q + e" || set.Incomplete {
		t.Errorf("source %q incomplete %v, want both reads answered", set.Source, set.Incomplete)
	}
}

// A failed queue read fails the answer, and the run-attempt read it was
// racing is cancelled and has returned by the time Collect does --
// nothing is left reading the source on a request that has already been
// answered.
func TestCollectStopsTheRunAttemptReadWhenTheQueueReadFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	g := newGatedSource()
	g.jobErr = errors.New("schedd unreachable")
	_, err := Collect(ctx, g, Options{Window: time.Hour, IncludeEnded: true})
	if err == nil || !errors.Is(err, g.jobErr) {
		t.Fatalf("Collect: %v, want the queue read's error", err)
	}
	if ctx.Err() != nil {
		t.Fatal("Collect waited for the test's deadline instead of cancelling the run-attempt read")
	}
	if !g.epochCancelled.Load() || !g.epochReturned.Load() {
		t.Errorf("run-attempt read cancelled %v, returned before Collect %v; want both",
			g.epochCancelled.Load(), g.epochReturned.Load())
	}
}
