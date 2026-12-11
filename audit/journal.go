package audit

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mrand "math/rand/v2"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"

	"github.com/htcondor/golang-htcondor/logging"
)

// Defaults for the zero values of Options.
const (
	DefaultBatchSize  = 256
	DefaultQueueSize  = 4096
	DefaultRateLimit  = 1.0 // unauthenticated failures per second, per peer and reason
	DefaultRateBurst  = 10
	defaultMaxBuckets = 4096
	maxDropPeers      = 1024
)

// ErrClosed is returned by a journal that has been closed.
var ErrClosed = errors.New("audit: journal closed")

// DefaultCommandLevels are the authorization levels whose allowed commands
// are recorded when Options.CommandLevels is nil.
var DefaultCommandLevels = []string{"WRITE", "ADMINISTRATOR", "CONFIG"}

// Rand is the source of randomness for overflow decisions. *math/rand/v2.Rand
// satisfies it.
type Rand interface {
	IntN(n int) int
}

// Options configure a Journal.
type Options struct {
	// Path is the active file. Rotated files are Path.<N>, Path.<N>.zst
	// and Path.<N>.gz.
	// Open refuses an empty Path; OptionsFromConfig returns one when the
	// configuration turns the journal off.
	Path string
	// MaxSize is the size in bytes at which the active file rotates.
	// Zero means logging.DefaultMaxLogSize.
	MaxSize int64
	// MaxNum is how many rotated files are kept. Zero means 1.
	MaxNum int
	// Compression is how rotated files are compressed, in the background.
	// The zero value is CompressZstd; CompressNone turns compression off.
	// Files of every form are read, whatever this says.
	Compression Compression

	// FlushInterval is how often queued events are written and synced.
	// Zero writes each event as soon as the writer can take it.
	FlushInterval time.Duration
	// BatchSize is the most events written per sync; a queue that holds
	// this many also wakes the writer before the interval. Zero means
	// DefaultBatchSize.
	BatchSize int
	// QueueSize is how many events wait for the writer before the queue
	// starts dropping by priority. Zero means DefaultQueueSize.
	QueueSize int

	// CommandLevels are the authorization levels whose authz.allowed
	// events are recorded; others are only counted. Nil means
	// DefaultCommandLevels.
	CommandLevels []string

	// RateLimit and RateBurst bound failure events from unauthenticated
	// peers, per (peer host, reason): RateBurst at once, refilled at
	// RateLimit per second. Zero means the default; a negative RateLimit
	// turns limiting off (what AUDIT_RATE_LIMIT = 0 sets).
	RateLimit float64
	RateBurst int

	// SessionKey keys SessionRef. Keep it secret and stable across
	// restarts so references join over time. When empty, Open picks a
	// random key, and references do not join across restarts.
	SessionKey []byte

	// Host, Subsys and DaemonName identify this daemon in every record.
	Host       string
	Subsys     string
	DaemonName string

	// Logger receives the journal's own errors. Nil means slog.Default().
	Logger *slog.Logger
	// Rand drives overflow decisions. Nil means a randomly seeded source.
	Rand Rand
	// Now is the clock. Nil means time.Now.
	Now func() time.Time

	// Test hooks. beforeBatch is called by the writer before each batch;
	// rename and writeFile replace os.Rename and (*os.File).Write.
	beforeBatch func()
	rename      func(oldpath, newpath string) error
	writeFile   func(f *os.File, b []byte) (int, error)
}

// Journal is a durable, rotating, hash-chained audit trail. See the package
// documentation. A nil *Journal records nothing.
type Journal struct {
	opts   Options
	levels map[string]bool

	mu       sync.Mutex
	q        *queue
	lim      *limiter
	pend     pendingDrops
	stats    Stats
	closed   bool
	writeErr error

	w        *writer
	wake     chan struct{}
	flushReq chan chan error
	done     chan struct{}
	exited   chan struct{}
	headCh   chan struct{} // closed and replaced by publishHead
}

// Stats are a journal's counters since Open.
type Stats struct {
	StreamID    string
	Seq         int64 // the last Seq written to the file
	RotationSeq int64
	// OldestSeq is the first Seq of this stream still in the files.
	OldestSeq int64
	Queued    int
	// Dropped counts events the full queue dropped, by "type/priority".
	Dropped map[string]uint64
	// RateLimited counts unauthenticated failures not recorded because of
	// the rate limit.
	RateLimited uint64
	// Unrecorded counts authz.allowed events at levels not in
	// CommandLevels, by their comma-separated levels.
	Unrecorded map[string]uint64
	// Lost counts events a failed write lost, by "type/priority".
	Lost        map[string]uint64
	WriteErrors uint64
}

// Open opens or creates the journal at opts.Path, recovers the stream from
// the files already there, and starts the writer. Close stops it.
func Open(opts Options) (*Journal, error) {
	if opts.Path == "" {
		return nil, errors.New("audit: no journal path")
	}
	if opts.Compression > CompressNone {
		return nil, fmt.Errorf("audit: unknown compression %v", opts.Compression)
	}
	if opts.MaxSize <= 0 {
		opts.MaxSize = logging.DefaultMaxLogSize
	}
	if opts.MaxNum <= 0 {
		opts.MaxNum = 1
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = DefaultQueueSize
	}
	if opts.CommandLevels == nil {
		opts.CommandLevels = DefaultCommandLevels
	}
	if opts.RateLimit == 0 {
		opts.RateLimit = DefaultRateLimit
	}
	if opts.RateBurst <= 0 {
		opts.RateBurst = DefaultRateBurst
	}
	if len(opts.SessionKey) == 0 {
		opts.SessionKey = make([]byte, 32)
		if _, err := rand.Read(opts.SessionKey); err != nil {
			return nil, err
		}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Rand == nil {
		var seed [32]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return nil, err
		}
		// Overflow sampling needs uniformity, not secrecy.
		opts.Rand = mrand.New(mrand.NewChaCha8(seed)) //nolint:gosec // G404: not a security decision
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	j := &Journal{
		opts:     opts,
		levels:   map[string]bool{},
		q:        newQueue(opts.QueueSize),
		wake:     make(chan struct{}, 1),
		flushReq: make(chan chan error),
		done:     make(chan struct{}),
		exited:   make(chan struct{}),
		headCh:   make(chan struct{}),
		stats:    Stats{Dropped: map[string]uint64{}, Unrecorded: map[string]uint64{}, Lost: map[string]uint64{}},
	}
	for _, l := range opts.CommandLevels {
		j.levels[strings.ToUpper(strings.TrimSpace(l))] = true
	}
	if opts.RateLimit > 0 {
		j.lim = newLimiter(opts.RateLimit, opts.RateBurst, defaultMaxBuckets)
	}
	w, err := openWriter(&j.opts)
	if err != nil {
		return nil, err
	}
	j.w = w
	j.publishHead()
	go j.run()
	return j, nil
}

// Record queues a cedar event. It never blocks and its signature is a cedar
// audit.Hook's, so it can be installed as one directly.
func (j *Journal) Record(_ context.Context, e cedaraudit.Event) {
	if j == nil {
		return
	}
	typ := string(e.Type)
	prio := PriorityOf(typ)
	if prio == PriorityReserved {
		// Only the journal writes audit.* records.
		prio = PriorityHigh
	}
	now := j.opts.Now()
	if e.Time.IsZero() {
		e.Time = now
	}
	// The session id is replaced by its reference before it is queued, so
	// it is never held longer than this call.
	ref := cedaraudit.SessionRef(j.opts.SessionKey, e.SessionID)
	e.SessionID = ""
	it := item{typ: typ, prio: prio, cedar: e, sessionRef: ref}

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	if e.Type == cedaraudit.AuthzAllowed && !j.levelRecorded(e.Levels) {
		j.stats.Unrecorded[strings.Join(e.Levels, ",")]++
		return
	}
	if j.lim != nil && !e.Authenticated && (e.Outcome == cedaraudit.Failure || e.Outcome == cedaraudit.Denied) {
		host := peerHost(e.Peer)
		if !j.lim.allow(rlKey{host: host, reason: string(e.Reason)}, now) {
			j.rateDrop(host, typ, string(e.Reason))
			return
		}
	}
	j.enqueueLocked(it, now)
}

// RecordApp queues an application event. It never blocks. Application
// events are high priority and are not rate-limited. A Type that does not
// start with "app." gets that prefix.
func (j *Journal) RecordApp(_ context.Context, e AppEvent) {
	if j == nil {
		return
	}
	e.Type = appType(e.Type)
	if e.Details != nil {
		// The writer reads Details later, on its own goroutine.
		e.Details = sanitizeDetails(e.Details)
	}
	now := j.opts.Now()
	if e.Time.IsZero() {
		e.Time = now
	}
	prio := PriorityOf(e.Type)
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	j.enqueueLocked(item{typ: e.Type, prio: prio, app: &e}, now)
}

func (j *Journal) levelRecorded(levels []string) bool {
	for _, l := range levels {
		if j.levels[strings.ToUpper(l)] {
			return true
		}
	}
	return false
}

func (j *Journal) enqueueLocked(it item, now time.Time) {
	for _, d := range j.q.offer(it, j.opts.Rand) {
		if j.pend.overflow == nil {
			j.pend.overflow = map[dropKey]uint64{}
			j.pend.firstDrop = now
		}
		j.pend.overflow[dropKey{d.typ, d.prio}]++
		j.stats.Dropped[d.typ+"/"+d.prio.String()]++
	}
	if j.opts.FlushInterval <= 0 || j.q.live >= j.opts.BatchSize {
		j.signal()
	}
}

func (j *Journal) rateDrop(host, typ, reason string) {
	j.stats.RateLimited++
	if j.pend.rate == nil {
		j.pend.rate = map[string]map[rateDropKey]uint64{}
	}
	m := j.pend.rate[host]
	if m == nil {
		if len(j.pend.rate) >= maxDropPeers {
			host = otherPeers
			m = j.pend.rate[host]
		}
		if m == nil {
			m = map[rateDropKey]uint64{}
			j.pend.rate[host] = m
		}
	}
	m[rateDropKey{typ: typ, reason: reason}]++
	if j.opts.FlushInterval <= 0 {
		j.signal()
	}
}

func (j *Journal) signal() {
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// Flush writes and syncs everything queued so far, and returns the first
// write error since the previous Flush.
func (j *Journal) Flush(ctx context.Context) error {
	if j == nil {
		return nil
	}
	ch := make(chan error, 1)
	select {
	case j.flushReq <- ch:
	case <-j.exited:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close writes what is queued, waits for background compression, and closes
// the journal. Events recorded after Close are discarded.
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		<-j.exited
		return nil
	}
	j.closed = true
	j.mu.Unlock()
	close(j.done)
	<-j.exited
	err := j.w.close()
	j.mu.Lock()
	defer j.mu.Unlock()
	return errors.Join(j.writeErr, err)
}

// Stats returns a snapshot of the journal's counters.
func (j *Journal) Stats() Stats {
	if j == nil {
		return Stats{}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	s := j.stats
	s.Queued = j.q.live
	s.Dropped = make(map[string]uint64, len(j.stats.Dropped))
	for k, v := range j.stats.Dropped {
		s.Dropped[k] = v
	}
	s.Unrecorded = make(map[string]uint64, len(j.stats.Unrecorded))
	for k, v := range j.stats.Unrecorded {
		s.Unrecorded[k] = v
	}
	s.Lost = make(map[string]uint64, len(j.stats.Lost))
	for k, v := range j.stats.Lost {
		s.Lost[k] = v
	}
	return s
}

// run is the writer goroutine.
func (j *Journal) run() {
	defer close(j.exited)
	var tick <-chan time.Time
	if j.opts.FlushInterval > 0 {
		t := time.NewTicker(j.opts.FlushInterval)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-j.wake:
			j.writeQueued()
		case <-tick:
			j.writeQueued()
		case ch := <-j.flushReq:
			j.writeQueued()
			j.mu.Lock()
			err := j.writeErr
			j.writeErr = nil
			j.mu.Unlock()
			ch <- err
		case <-j.done:
			j.writeQueued()
			return
		}
	}
}

// writeQueued writes batches until the queue and the pending drop counts are
// empty, or until a batch fails; the writer tries again on its next wake.
func (j *Journal) writeQueued() {
	for {
		j.mu.Lock()
		items := j.q.take(j.opts.BatchSize)
		pend := j.pend
		j.pend = pendingDrops{}
		j.mu.Unlock()
		if len(items) == 0 && pend.empty() {
			return
		}
		if j.opts.beforeBatch != nil {
			j.opts.beforeBatch()
		}
		err := j.writeBatch(items, pend)
		j.mu.Lock()
		if err != nil {
			j.stats.WriteErrors++
			if j.writeErr == nil {
				j.writeErr = err
			}
		}
		j.mu.Unlock()
		j.publishHead()
		if err != nil {
			j.opts.Logger.Error("audit journal write failed", "path", j.opts.Path, "error", err)
			return
		}
	}
}

// batchRec is a record appended in a batch: an event, or a drop record and
// the counts it carries.
type batchRec struct {
	seq  int64
	item *item
	part *pendingDrops
}

// writeBatch writes the pending drop records and items. A failed write
// loses the records it did not complete; their drop counts go back to the
// pending slot, and lost events are counted, to be written as an
// audit.dropped record with reason write_error. A failed rotation does not
// stop the batch.
func (j *Journal) writeBatch(items []item, pend pendingDrops) error {
	w := j.w
	var errs error
	ready := func() bool {
		if err := w.checkOutside(); err != nil {
			errs = errors.Join(errs, err)
			return false
		}
		return true
	}
	var recs []batchRec
	appended := 0
	if !ready() {
		j.account(nil, items, &pend, nil)
		return errs
	}
	for _, dr := range dropRecords(pend, j.opts.Now()) {
		w.appendRecord(dr.ad)
		recs = append(recs, batchRec{seq: w.seq, part: dr.part})
	}
	for appended < len(items) {
		if w.writeFailed && !ready() {
			break
		}
		it := &items[appended]
		var ad *classad.ClassAd
		if it.app != nil {
			ad = AppEventAd(*it.app)
		} else {
			ad = eventAd(it.cedar, it.sessionRef)
		}
		if it.weight > 1 {
			ad.InsertAttr(AttrSampleWeight, it.weight)
		}
		w.appendRecord(ad)
		recs = append(recs, batchRec{seq: w.seq, item: it})
		appended++
		if err := w.rotateIfFull(); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	if w.f != nil {
		if err := w.sync(); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	j.account(recs, items[appended:], nil, w.takeLost())
	return errs
}

// account restores the drop counts of lost drop records (and pend, when
// given) to the pending slot, and counts the events lost: those in recs
// whose Seq is in a lost range, and every one in unwritten.
func (j *Journal) account(recs []batchRec, unwritten []item, pend *pendingDrops, lost []seqSpan) {
	isLost := func(seq int64) bool {
		for _, r := range lost {
			if seq >= r.first && seq <= r.last {
				return true
			}
		}
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if pend != nil {
		j.pend.merge(*pend)
	}
	for _, r := range recs {
		if !isLost(r.seq) {
			continue
		}
		if r.part != nil {
			j.pend.merge(*r.part)
		} else {
			j.loseLocked(r.item)
		}
	}
	for i := range unwritten {
		j.loseLocked(&unwritten[i])
	}
}

func (j *Journal) loseLocked(it *item) {
	if j.pend.lost == nil {
		j.pend.lost = map[dropKey]uint64{}
	}
	j.pend.lost[dropKey{it.typ, it.prio}]++
	j.stats.Lost[it.typ+"/"+it.prio.String()]++
}

// publishHead publishes what the writer has made durable, and wakes the
// readers waiting for it (Wait).
func (j *Journal) publishHead() {
	h := j.w.head()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.stats.StreamID, j.stats.Seq, j.stats.RotationSeq, j.stats.OldestSeq = h.streamID, h.seq, h.rotSeq, h.oldest
	close(j.headCh)
	j.headCh = make(chan struct{})
}

// Wait returns once a record after Seq afterSeq is in the journal's files,
// when ctx ends (with its error), or when the journal closes (with
// ErrClosed). It does not poll: the writer wakes it after each batch.
func (j *Journal) Wait(ctx context.Context, afterSeq int64) error {
	if j == nil {
		return ErrClosed
	}
	for {
		j.mu.Lock()
		head, ch := j.stats.Seq, j.headCh
		j.mu.Unlock()
		if head > afterSeq {
			return nil
		}
		select {
		case <-ch:
		case <-j.exited:
			return ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Path returns the journal's active file.
func (j *Journal) Path() string { return j.opts.Path }

// Follow returns a reader that follows the journal from the first record
// with Seq >= fromSeq (see Reader).
func (j *Journal) Follow(fromSeq int64) (*Reader, error) {
	r, err := NewReader(j.opts.Path, fromSeq)
	if err != nil {
		return nil, err
	}
	r.Follow(j.Wait)
	return r, nil
}

// dropRecord is an audit.dropped record and the counts it carries.
type dropRecord struct {
	ad   *classad.ClassAd
	part *pendingDrops
}

// dropRecords builds the audit.dropped records for pend: one for queue
// overflow, one for events lost to write errors, and one per rate-limited
// peer.
func dropRecords(pend pendingDrops, now time.Time) []dropRecord {
	var out []dropRecord
	if len(pend.overflow) > 0 {
		ad := countsAd(now, "queue_full", pend.overflow)
		ad.InsertAttr(AttrFirstDropTime, pend.firstDrop.UnixNano())
		out = append(out, dropRecord{ad, &pendingDrops{overflow: pend.overflow, firstDrop: pend.firstDrop}})
	}
	if len(pend.lost) > 0 {
		out = append(out, dropRecord{countsAd(now, "write_error", pend.lost), &pendingDrops{lost: pend.lost}})
	}
	hosts := make([]string, 0, len(pend.rate))
	for h := range pend.rate {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	for _, h := range hosts {
		m := pend.rate[h]
		keys := make([]rateDropKey, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(a, b int) bool {
			if keys[a].typ != keys[b].typ {
				return keys[a].typ < keys[b].typ
			}
			return keys[a].reason < keys[b].reason
		})
		ad := journalAd(TypeDropped, now)
		ad.InsertAttrString(AttrReason, "rate_limited")
		setString(ad, AttrPeer, h)
		var total uint64
		var list []*classad.ClassAd
		for _, k := range keys {
			n := m[k]
			total += n
			e := classad.New()
			setString(e, AttrType, k.typ)
			setString(e, AttrReason, k.reason)
			e.InsertAttr(AttrCount, clampInt64(n))
			list = append(list, e)
		}
		_ = ad.Set(AttrDropped, list)
		ad.InsertAttr(AttrDroppedTotal, clampInt64(total))
		out = append(out, dropRecord{ad, &pendingDrops{rate: map[string]map[rateDropKey]uint64{h: m}}})
	}
	return out
}

// countsAd is an audit.dropped record listing counts by type and priority.
func countsAd(now time.Time, reason string, counts map[dropKey]uint64) *classad.ClassAd {
	keys := make([]dropKey, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].typ != keys[b].typ {
			return keys[a].typ < keys[b].typ
		}
		return keys[a].prio < keys[b].prio
	})
	ad := journalAd(TypeDropped, now)
	ad.InsertAttrString(AttrReason, reason)
	var total uint64
	var list []*classad.ClassAd
	for _, k := range keys {
		n := counts[k]
		total += n
		e := classad.New()
		setString(e, AttrType, k.typ)
		e.InsertAttrString(AttrPriority, k.prio.String())
		e.InsertAttr(AttrCount, clampInt64(n))
		list = append(list, e)
	}
	_ = ad.Set(AttrDropped, list)
	ad.InsertAttr(AttrDroppedTotal, clampInt64(total))
	return ad
}

func journalAd(typ string, now time.Time) *classad.ClassAd {
	ad := classad.New()
	ad.InsertAttr(AttrTime, now.UnixNano())
	ad.InsertAttrString(AttrType, typ)
	return ad
}

func clampInt64(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}
