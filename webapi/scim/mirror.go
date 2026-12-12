package scim

import (
	"context"
	"errors"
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
// clock. It holds the one thing kept between requests: when the heartbeat's
// current sequence number was first seen.
type freshness struct {
	mu     sync.Mutex
	now    func() time.Time
	seq    int64
	seenAt time.Time
	known  bool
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
	// lag, plus how long this heartbeat has gone unchanged, plus one
	// heartbeat interval.
	age int64
	// lagKnown is false when the row carries no JobQueueLagSeconds; age
	// then leaves the lag out.
	lagKnown bool
	// reason says why the mirror is not fresh.
	reason string
}

// judge reads a syncstatus row. HeartbeatTime is never compared with the
// local clock: the row's own lag and the time this component has watched
// the sequence number stand still are what measure it.
func (f *freshness) judge(row *classad.ClassAd, maxStaleness time.Duration) mirrorState {
	now := f.now()
	seq, ok := row.EvaluateAttrInt("HeartbeatSeq")
	if !ok {
		return mirrorState{reason: "the heartbeat row has no HeartbeatSeq"}
	}
	f.mu.Lock()
	if !f.known || seq != f.seq {
		f.seq, f.seenAt, f.known = seq, now, true
	}
	since := now.Sub(f.seenAt)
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
