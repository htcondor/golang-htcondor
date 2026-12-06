package audit

import (
	"math"
	mrand "math/rand/v2"
	"strconv"
	"testing"
	"time"
)

// Under a writer slower than arrivals, the weights of the low-priority
// events written sum to the number that arrived, whatever their place in a
// burst: the sample can be scaled up without bias.
func TestLowSamplingUnbiasedUnderSlowWriter(t *testing.T) {
	const capacity, batch, period, rounds, warmup = 100, 10, 50, 20000, 100
	rng := mrand.New(mrand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed seed, for a reproducible test
	q := newQueue(capacity)
	offered := make([]float64, period)
	written := make([]float64, period)
	weighted := make([]float64, period)
	for r := 0; r < rounds; r++ {
		for p := 0; p < period; p++ {
			q.offer(item{typ: "authz.allowed", prio: PriorityLow, sessionRef: strconv.Itoa(p)}, rng)
			if r >= warmup {
				offered[p]++
			}
		}
		for _, it := range q.take(batch) {
			p, _ := strconv.Atoi(it.sessionRef)
			if r >= warmup {
				written[p]++
				weighted[p] += float64(it.weight)
			}
		}
	}
	var sumOffered, sumWeighted float64
	for p := 0; p < period; p++ {
		sumOffered += offered[p]
		sumWeighted += weighted[p]
		if est := weighted[p] / offered[p]; math.Abs(est-1) > 0.05 {
			t.Errorf("phase %d: weighted estimate %.3f of the arrivals", p, est)
		}
		// The writer takes 10 of every 50; the chance of being written
		// varies with the sampling rate, but stays near 0.2.
		if rate := written[p] / offered[p]; rate < 0.17 || rate > 0.23 {
			t.Errorf("phase %d: written with chance %.4f", p, rate)
		}
	}
	if est := sumWeighted / sumOffered; math.Abs(est-1) > 0.01 {
		t.Errorf("weighted estimate %.4f of all arrivals", est)
	}
}

// Once the rate limiter is full, a flood from new hosts prunes it at most
// once per refill interval.
func TestLimiterPrunesRarely(t *testing.T) {
	l := newLimiter(1, 10, 8)
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < 1000; i++ {
		l.allow(rlKey{host: "192.0.2." + strconv.Itoa(i), reason: "auth_failed"}, now)
	}
	if l.prunes > 1 {
		t.Errorf("%d prunes for one instant's flood", l.prunes)
	}
	if len(l.buckets) > 9 {
		t.Errorf("%d buckets, want at most the limit and the shared one", len(l.buckets))
	}
	// New hosts share a bucket: 10 more allowed at most.
	allowed := 0
	for i := 0; i < 100; i++ {
		if l.allow(rlKey{host: "198.51.100." + strconv.Itoa(i), reason: "auth_failed"}, now) {
			allowed++
		}
	}
	if allowed != 0 {
		t.Errorf("%d events allowed from new hosts after the shared bucket emptied", allowed)
	}
	// After the refill interval, idle buckets are pruned and new hosts get
	// their own again.
	later := now.Add(time.Minute)
	if !l.allow(rlKey{host: "203.0.113.1", reason: "auth_failed"}, later) {
		t.Error("a new host is refused after the buckets refilled")
	}
	if l.prunes != 2 {
		t.Errorf("%d prunes, want 2", l.prunes)
	}
}
