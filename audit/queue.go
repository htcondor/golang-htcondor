package audit

import (
	"net"
	"time"

	cedaraudit "github.com/htcondor/cedar/audit"
)

// item is one queued event, converted to a record by the writer.
type item struct {
	typ        string
	prio       Priority
	cedar      cedaraudit.Event // SessionID cleared
	sessionRef string
	app        *AppEvent
	dead       bool // evicted; skipped when taken
}

// queue holds events between Record and the writer. It never grows past cap
// live items: when full, offer evicts or drops by priority (see offer).
type queue struct {
	cap   int
	items []item
	live  int
	low   []int // indices into items of live low-priority items
	// lowArrivals counts low-priority events offered since the queue was
	// last drained, so a low-priority event that arrives when the queue is
	// full can be kept with the probability that leaves the queued
	// low-priority events a uniform sample of all those that arrived.
	lowArrivals int
}

func newQueue(capacity int) *queue {
	return &queue{cap: capacity}
}

// offer adds it to the queue. When the queue is full:
//
//   - a high-priority event evicts a uniformly random queued low-priority
//     event;
//   - a low-priority event replaces a uniformly random queued low-priority
//     event with probability L/n, where L is how many low-priority events
//     are queued and n how many have arrived since the queue was drained,
//     and is dropped otherwise (reservoir sampling, so the survivors are an
//     unbiased sample of the arrivals);
//   - with no low-priority event queued, the incoming event is dropped.
//
// It returns the event that was dropped, if any: either the evicted one or
// it itself.
func (q *queue) offer(it item, rng Rand) (dropped *item) {
	if it.prio == PriorityLow {
		q.lowArrivals++
	}
	if q.live >= q.cap {
		if len(q.low) == 0 {
			return &it
		}
		if it.prio == PriorityLow && rng.IntN(q.lowArrivals) >= len(q.low) {
			return &it
		}
		j := rng.IntN(len(q.low))
		idx := q.low[j]
		q.low[j] = q.low[len(q.low)-1]
		q.low = q.low[:len(q.low)-1]
		ev := q.items[idx]
		q.items[idx] = item{dead: true}
		q.live--
		dropped = &ev
	}
	q.items = append(q.items, it)
	q.live++
	if it.prio == PriorityLow {
		q.low = append(q.low, len(q.items)-1)
	}
	if len(q.items) >= 2*q.cap+16 {
		q.compact(nil)
	}
	return dropped
}

// take removes and returns up to n live items, oldest first.
func (q *queue) take(n int) []item {
	var out []item
	q.compact(func(it item) bool {
		if len(out) < n {
			out = append(out, it)
			return false
		}
		return true
	})
	q.lowArrivals = len(q.low)
	return out
}

// compact drops evicted slots and, when keep is set, the items it rejects,
// and rebuilds the low-priority index.
func (q *queue) compact(keep func(item) bool) {
	kept := q.items[:0]
	q.low = q.low[:0]
	for _, it := range q.items {
		if it.dead || (keep != nil && !keep(it)) {
			continue
		}
		if it.prio == PriorityLow {
			q.low = append(q.low, len(kept))
		}
		kept = append(kept, it)
	}
	clear(q.items[len(kept):])
	q.items = kept
	q.live = len(kept)
}

// rlKey is what unauthenticated failures are rate-limited by.
type rlKey struct {
	host   string
	reason string
}

type bucket struct {
	tokens float64
	last   time.Time
}

// limiter is a token bucket per key. Buckets that have refilled are pruned
// when the map reaches maxBuckets; keys beyond that share one bucket per
// reason, so a flood from many addresses is still limited.
type limiter struct {
	rate       float64 // tokens per second
	burst      float64
	maxBuckets int
	buckets    map[rlKey]*bucket
}

func newLimiter(rate float64, burst, maxBuckets int) *limiter {
	return &limiter{rate: rate, burst: float64(burst), maxBuckets: maxBuckets, buckets: map[rlKey]*bucket{}}
}

func (l *limiter) allow(k rlKey, now time.Time) bool {
	b, ok := l.buckets[k]
	if !ok {
		if len(l.buckets) >= l.maxBuckets {
			l.prune(now)
		}
		if len(l.buckets) >= l.maxBuckets {
			k = rlKey{host: "", reason: k.reason}
			b = l.buckets[k]
		}
		if b == nil {
			b = &bucket{tokens: l.burst, last: now}
			l.buckets[k] = b
		}
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = min(l.burst, b.tokens+el*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

func (l *limiter) prune(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// peerHost returns the host part of a "host:port" peer address.
func peerHost(peer string) string {
	if h, _, err := net.SplitHostPort(peer); err == nil {
		return h
	}
	return peer
}

// dropKey counts queue drops.
type dropKey struct {
	typ  string
	prio Priority
}

// rateDropKey counts rate-limited events for one peer.
type rateDropKey struct {
	typ    string
	reason string
}

// otherPeers collects rate-limited counts once maxDropPeers peers are
// pending.
const otherPeers = "*"

// pendingDrops is the reserved slot: the counts the next audit.dropped
// records carry. It lives outside the queue's capacity, so it is never
// itself dropped.
type pendingDrops struct {
	overflow  map[dropKey]uint64
	firstDrop time.Time
	lost      map[dropKey]uint64                // events a failed write lost
	rate      map[string]map[rateDropKey]uint64 // peer host -> counts
}

func (p *pendingDrops) empty() bool {
	return len(p.overflow) == 0 && len(p.lost) == 0 && len(p.rate) == 0
}

// merge adds q's counts to p.
func (p *pendingDrops) merge(q pendingDrops) {
	if len(q.overflow) > 0 {
		if p.overflow == nil {
			p.overflow = map[dropKey]uint64{}
			p.firstDrop = q.firstDrop
		} else if q.firstDrop.Before(p.firstDrop) {
			p.firstDrop = q.firstDrop
		}
		for k, v := range q.overflow {
			p.overflow[k] += v
		}
	}
	for k, v := range q.lost {
		if p.lost == nil {
			p.lost = map[dropKey]uint64{}
		}
		p.lost[k] += v
	}
	for h, m := range q.rate {
		if p.rate == nil {
			p.rate = map[string]map[rateDropKey]uint64{}
		}
		pm := p.rate[h]
		if pm == nil {
			pm = map[rateDropKey]uint64{}
			p.rate[h] = pm
		}
		for k, v := range m {
			pm[k] += v
		}
	}
}
