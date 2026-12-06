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
	// weight is how many arrivals a low-priority event stands for: the
	// inverse of the probability it was kept with. Set when taken.
	weight int64
}

// maxShift bounds the sampling exponent so 1<<shift fits an int64.
const maxShift = 62

// queue holds events between Record and the writer. It never grows past cap
// live items: when full, offer evicts or drops by priority (see offer).
type queue struct {
	cap   int
	items []item
	live  int
	low   []int // indices into items of live low-priority items
	// Every low-priority event queued, and every one arriving, is kept with
	// probability 2^-shift. shift returns to 0 only when no low-priority
	// event is queued, so every low-priority event taken has the same
	// probability of having been kept as every other arriving since.
	shift int
}

func newQueue(capacity int) *queue {
	return &queue{cap: capacity}
}

// coin reports true with probability 2^-k.
func coin(rng Rand, k int) bool {
	for k > 0 {
		s := min(k, 30)
		if rng.IntN(1<<s) != 0 {
			return false
		}
		k -= s
	}
	return true
}

// offer adds it to the queue, and returns the events dropped: it itself, or
// evicted low-priority events.
//
// A low-priority event is first kept with probability 2^-shift. When the
// queue is full and holds low-priority events, shift goes up by one and
// each queued low-priority event is kept with probability 1/2, as is an
// incoming low-priority one, until there is room. So every low-priority
// event taken was kept with probability 2^-shift, and is written with that
// weight; the low-priority events written are an unbiased sample, and
// their weights sum to an unbiased count. When the queue is full and holds
// no low-priority event, the incoming event is dropped.
func (q *queue) offer(it item, rng Rand) (dropped []item) {
	if it.prio == PriorityLow && !coin(rng, q.shift) {
		return []item{it}
	}
	for q.live >= q.cap && len(q.low) > 0 && q.shift < maxShift {
		q.shift++
		dropped = q.thin(rng, dropped)
		if it.prio == PriorityLow && !coin(rng, 1) {
			return append(dropped, it)
		}
	}
	if q.live >= q.cap {
		return append(dropped, it)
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

// thin keeps each queued low-priority event with probability 1/2, and
// appends those it evicts to dropped.
func (q *queue) thin(rng Rand, dropped []item) []item {
	kept := q.low[:0]
	for _, idx := range q.low {
		if coin(rng, 1) {
			kept = append(kept, idx)
			continue
		}
		dropped = append(dropped, q.items[idx])
		q.items[idx] = item{dead: true}
		q.live--
	}
	q.low = kept
	return dropped
}

// take removes and returns up to n live items, oldest first. Low-priority
// items carry their weight.
func (q *queue) take(n int) []item {
	var out []item
	weight := int64(1) << q.shift
	q.compact(func(it item) bool {
		if len(out) < n {
			if it.prio == PriorityLow {
				it.weight = weight
			}
			out = append(out, it)
			return false
		}
		return true
	})
	if len(q.low) == 0 {
		q.shift = 0
	}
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

// limiter is a token bucket per key. When the map reaches maxBuckets,
// buckets that have refilled are pruned, at most once per refill interval so
// a flood from new addresses costs O(1) per event; keys that find no room
// share one bucket per reason, so the flood is still limited.
type limiter struct {
	rate       float64 // tokens per second
	burst      float64
	maxBuckets int
	buckets    map[rlKey]*bucket
	pruneEvery time.Duration // the time an empty bucket takes to refill
	lastPrune  time.Time
	prunes     int
}

func newLimiter(rate float64, burst, maxBuckets int) *limiter {
	every := max(time.Second, time.Duration(float64(burst)/rate*float64(time.Second)))
	return &limiter{rate: rate, burst: float64(burst), maxBuckets: maxBuckets, buckets: map[rlKey]*bucket{}, pruneEvery: every}
}

func (l *limiter) allow(k rlKey, now time.Time) bool {
	b, ok := l.buckets[k]
	if !ok {
		if len(l.buckets) >= l.maxBuckets && (l.prunes == 0 || now.Sub(l.lastPrune) >= l.pruneEvery) {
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
	l.prunes++
	l.lastPrune = now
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
