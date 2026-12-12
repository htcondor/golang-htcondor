package scim

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// Reading the htcondordb mirror of the schedd's records.
//
// Schedd sync keeps owner and project records in the mirror's users table,
// told apart by MyType, and rewrites one heartbeat row in syncstatus every
// few seconds. The mirror is used when that row says it is caught up and
// close enough behind; otherwise the read goes to the schedd.

// Mirror tables read here.
const (
	tableUsers      = "users"
	tableSyncStatus = "syncstatus"
)

// MirrorSession is one read session on the mirror. *dbrpc.Client is one.
type MirrorSession interface {
	QueryTable(ctx context.Context, table, constraint string, limit int) ([]string, error)
}

// Mirror opens read sessions on an htcondordb mirror. release hands the
// session back when the read is done, with its outcome: nil when the mirror
// served it, ErrMirrorStale when its heartbeat was not fresh enough, or the
// error the read failed with.
type Mirror interface {
	Session(ctx context.Context) (session MirrorSession, release func(outcome error), err error)
}

// ErrMirrorStale is the outcome of a session whose heartbeat was not fresh
// enough for a read the schedd could serve.
var ErrMirrorStale = errors.New("the mirror is not fresh enough")

// freshness judges a mirror's syncstatus heartbeat on this component's own
// clock. It holds the one thing kept between requests: what it has seen of
// the heartbeat's sequence number.
//
// A sequence number seen for the first time says nothing about when it was
// written: a mirror whose heartbeat stopped long ago shows the same row
// forever. So the mirror counts as fresh only after this component has seen
// the number ADVANCE, and then the new number was written no earlier than
// the last time the old one was seen. Its age is bounded by that, and grows
// on the local clock until the next advance.
type freshness struct {
	mu  sync.Mutex
	now func() time.Time
	// seq is the last sequence number seen, and lastSeen when it was last
	// seen.
	seq      int64
	lastSeen time.Time
	known    bool
	// advanced is set once seq has been seen to increase, and since is
	// then the earliest time the current seq can have been written: the
	// last sight of the one before it.
	advanced bool
	since    time.Time
}

func newFreshness(now func() time.Time) *freshness {
	if now == nil {
		now = time.Now
	}
	return &freshness{now: now}
}

// mirrorState is a judgement of one heartbeat row.
type mirrorState struct {
	// fresh is whether the mirror may serve a read that could also go to
	// the schedd.
	fresh bool
	// age is the staleness in whole seconds (rounded up): the job queue's
	// lag, plus the time since the current heartbeat can have been
	// written, plus one heartbeat interval. Without an observed advance it
	// is measured from the first sight and is a lower bound only.
	age int64
	// lagKnown is false when the row carries no JobQueueLagSeconds; age
	// then leaves the lag out.
	lagKnown bool
	// reason says why the mirror is not fresh.
	reason string
}

// judge reads a syncstatus row. HeartbeatTime is never compared with the
// local clock: the row's own lag and what this component has seen of the
// sequence number on its own clock are what measure it.
func (f *freshness) judge(row *classad.ClassAd, maxStaleness time.Duration) mirrorState {
	now := f.now()
	seq, ok := row.EvaluateAttrInt("HeartbeatSeq")
	if !ok {
		return mirrorState{reason: "the heartbeat row has no HeartbeatSeq"}
	}
	f.mu.Lock()
	switch {
	case !f.known:
		f.known, f.advanced, f.since = true, false, now
	case seq > f.seq:
		f.advanced, f.since = true, f.lastSeen
	case seq < f.seq:
		// A reset (a restored mirror): start over.
		f.advanced, f.since = false, now
	}
	f.seq, f.lastSeen = seq, now
	advanced, since := f.advanced, now.Sub(f.since)
	f.mu.Unlock()

	interval, ok := row.EvaluateAttrInt("HeartbeatIntervalSeconds")
	if !ok || interval <= 0 {
		interval = 5
	}
	lag, lagKnown := row.EvaluateAttrInt("JobQueueLagSeconds")
	if lag < 0 {
		lag = 0
	}
	stale := time.Duration(lag)*time.Second + since + time.Duration(interval)*time.Second
	st := mirrorState{age: int64((stale + time.Second - 1) / time.Second), lagKnown: lagKnown}

	caught, ok := row.EvaluateAttrBool("JobQueueCaughtUp")
	switch {
	case !advanced:
		st.reason = "the heartbeat has not been seen to advance, so how old it is is unknown"
	case !ok || !caught:
		st.reason = "the mirror has not caught up with the job queue"
	case !lagKnown:
		st.reason = "the mirror does not know how far behind it is"
	case stale > maxStaleness:
		st.reason = "the mirror is further behind than the tolerance"
	default:
		st.fresh = true
	}
	return st
}

// readSyncStatus reads the heartbeat row in session.
func readSyncStatus(ctx context.Context, s MirrorSession) (*classad.ClassAd, error) {
	rows, err := s.QueryTable(ctx, tableSyncStatus, "true", 1)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errNoHeartbeat
	}
	return parseRow(rows[0])
}

// parseRow parses one mirror row. htcondordb returns new-ClassAd text
// ("[a = 1; ...]"); old-ClassAd text (one attribute per line) is accepted
// too.
func parseRow(row string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(row); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(row)
}

var errNoHeartbeat = errorf(503, "", "the mirror has no syncstatus heartbeat")

// parseRows parses the mirror's rows.
func parseRows(rows []string) ([]*classad.ClassAd, error) {
	out := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := parseRow(r)
		if err != nil {
			return nil, err
		}
		out = append(out, ad)
	}
	return out, nil
}

// observeHeartbeat reads the heartbeat row once, so the freshness state
// sees the sequence number advance between requests.
func (b *apBackend) observeHeartbeat(ctx context.Context) {
	if b.mirror == nil {
		return
	}
	sess, release, err := b.mirror.Session(ctx)
	if err != nil {
		return
	}
	row, err := readSyncStatus(ctx, sess)
	if err != nil {
		release(err)
		return
	}
	st := b.fresh.judge(row, b.maxStale)
	if !st.fresh {
		release(fmt.Errorf("%w: %s", ErrMirrorStale, st.reason))
		return
	}
	release(nil)
}

// WatchHeartbeat reads the mirror's heartbeat every interval until ctx ends.
// Without it the mirror is judged only when requests arrive, and a mirror
// whose heartbeat was last seen longer ago than the tolerance is not used
// until a later request sees it advance again.
func (d *APDirectory) WatchHeartbeat(ctx context.Context, every time.Duration) {
	if d.b.mirror == nil || every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		d.b.observeHeartbeat(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
