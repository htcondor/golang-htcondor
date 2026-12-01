package httpserver

import (
	"context"
	"sort"
	"sync"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
)

// Reads by store: how many reads of jobs and history each store answered,
// counted where each store is called rather than inferred from routing.
//
// A mirror read is counted when the gate records it served (see
// mirror_gate.go). A schedd read is counted by a CEDAR command observer
// (tracing.SetCommandObserver), which sees every QUERY_JOB_ADS and
// QUERY_SCHEDD_HISTORY golang-htcondor sends -- including those of paths
// that never consult routing, which is most of what an access point's
// schedd answers. Both are labelled with the request's route template
// and the read's name; a schedd read that followed a mirror decline in
// the same request is named for that read, and one that did not is
// readUnrouted.

const (
	storeMirror = "mirror"
	storeSchedd = "schedd"

	// readUnrouted names a schedd read made without consulting routing.
	readUnrouted = "unrouted"

	// routeBackground is the route of a read made by this server's own
	// background work, under the handler's lifetime context.
	routeBackground = "(background)"
	// routeNone is the route of a read whose context carries no request
	// and no background state.
	routeNone = "(no request)"
)

// readState is what a context carries for counting its reads: the route
// they are made for, and the mirror decline a schedd read that follows
// would be the fallback for.
type readState struct {
	metrics *httpMetrics
	route   string
	// background is set on the handler's lifetime context, whose
	// goroutines are unrelated to each other: a decline in one is not the
	// reason for a schedd read in another, so none is remembered.
	background bool

	mu      sync.Mutex
	pending *pendingDecline
}

// pendingDecline is the last mirror decline in a request whose read
// falls back to the schedd.
type pendingDecline struct {
	read   string
	reason dbmirror.Reason
}

type readStateKey struct{}

// withReadState returns ctx carrying st.
func withReadState(ctx context.Context, st *readState) context.Context {
	return context.WithValue(ctx, readStateKey{}, st)
}

// readStateFrom is the readState ctx carries, or nil.
func readStateFrom(ctx context.Context) *readState {
	st, _ := ctx.Value(readStateKey{}).(*readState)
	return st
}

// routeLabel is the route reads under st are counted for.
func (st *readState) routeLabel() string {
	if st == nil {
		return routeNone
	}
	return st.route
}

// noteDecline remembers that read was declined and is going to the
// schedd.
func (st *readState) noteDecline(read string, reason dbmirror.Reason) {
	if st == nil || st.background {
		return
	}
	st.mu.Lock()
	st.pending = &pendingDecline{read: read, reason: reason}
	st.mu.Unlock()
}

// missReason is the reason recorded on a schedd read that followed a
// mirror read which answered without the record asked for -- a lookup of
// a job submitted since the mirror's last sync. A span value only: the
// mirror served that read, so it is no dbmirror.Reason.
const missReason = "mirror_miss"

// noteMiss remembers that read was answered by the mirror without what
// it looked for, and is going to the schedd.
func (st *readState) noteMiss(read string) { st.noteDecline(read, missReason) }

// takeDecline returns and forgets the remembered decline.
func (st *readState) takeDecline() (pendingDecline, bool) {
	if st == nil {
		return pendingDecline{}, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	p := st.pending
	st.pending = nil
	if p == nil {
		return pendingDecline{}, false
	}
	return *p, true
}

// isScheddRead reports whether a CEDAR command reads a schedd's job queue
// or its history (which also serves epochs and transfers).
func isScheddRead(cmd int) bool {
	switch cmd {
	case commands.QUERY_JOB_ADS, commands.QUERY_JOB_ADS_WITH_AUTH, commands.QUERY_SCHEDD_HISTORY:
		return true
	}
	return false
}

var observeScheddReadsOnce sync.Once

// observeScheddReads installs the observer that counts schedd reads. It
// is process-wide and finds the handler to count for in each command's
// context, so it is installed once however many handlers there are.
func observeScheddReads() {
	observeScheddReadsOnce.Do(func() {
		tracing.SetCommandObserver(observeScheddRead)
	})
}

// observeScheddRead counts one schedd read and records on its span (the
// command's "cedar.command" span, while tracing is on) that the schedd
// answered it, and whether routing was consulted.
func observeScheddRead(ctx context.Context, cmd client.TracedCommand) {
	if !isScheddRead(cmd.Command) {
		return
	}
	st := readStateFrom(ctx)
	read, consulted := readUnrouted, false
	p, ok := st.takeDecline()
	if ok {
		read, consulted = p.read, true
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		attrs := []attribute.KeyValue{
			attribute.String(dbmirror.AttrRouteStore, storeSchedd),
			attribute.Bool(dbmirror.AttrRouteConsulted, consulted),
			attribute.String(dbmirror.AttrRouteRead, read),
		}
		if consulted {
			decision := "declined"
			if p.reason == missReason {
				decision = "served"
			}
			attrs = append(attrs,
				attribute.String(dbmirror.AttrRouteDecision, decision),
				attribute.String(dbmirror.AttrRouteReason, string(p.reason)))
		}
		span.SetAttributes(attrs...)
	}
	if st != nil {
		st.metrics.recordStoreRead(st.route, read, storeSchedd)
	}
}

// newStoreReadsCounter is htcondor_api_reads_total.
func newStoreReadsCounter() *prometheus.CounterVec {
	return prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Name:      "reads_total",
			Help: "Job queue and history reads, by the store that answered (mirror/schedd), " +
				"the route template they were made for, and the read's name (\"unrouted\" for a schedd read " +
				"that did not consult the htcondordb mirror). Counted where each store is called.",
		},
		[]string{"route", "read", "store"},
	)
}

// recordStoreRead counts one read answered by store.
func (m *httpMetrics) recordStoreRead(route, read, store string) {
	if m == nil || m.storeReads == nil {
		return
	}
	m.storeReads.WithLabelValues(route, read, store).Inc()
}

// storeReadCount is one (route, read) row of reads by store.
type storeReadCount struct {
	Route  string `json:"route"`
	Read   string `json:"read"`
	Mirror int64  `json:"mirror"`
	Schedd int64  `json:"schedd"`
}

// storeReadCounts reads htcondor_api_reads_total back, one row per
// (route, read), and the totals by store. It collects the one CounterVec
// directly, for the reason mirrorRoutingCounts does.
func (m *httpMetrics) storeReadCounts() (rows []storeReadCount, mirror, schedd int64) {
	if m == nil || m.storeReads == nil {
		return nil, 0, 0
	}
	ch := make(chan prometheus.Metric, 64)
	go func() {
		defer close(ch)
		m.storeReads.Collect(ch)
	}()
	type key struct{ route, read string }
	byKey := map[key]*storeReadCount{}
	for metric := range ch {
		var pb dto.Metric
		if err := metric.Write(&pb); err != nil {
			continue
		}
		var k key
		var store string
		for _, l := range pb.GetLabel() {
			switch l.GetName() {
			case "route":
				k.route = l.GetValue()
			case "read":
				k.read = l.GetValue()
			case "store":
				store = l.GetValue()
			}
		}
		row := byKey[k]
		if row == nil {
			row = &storeReadCount{Route: k.route, Read: k.read}
			byKey[k] = row
		}
		n := int64(pb.GetCounter().GetValue())
		switch store {
		case storeMirror:
			row.Mirror += n
			mirror += n
		case storeSchedd:
			row.Schedd += n
			schedd += n
		}
	}
	rows = make([]storeReadCount, 0, len(byKey))
	for _, row := range byKey {
		rows = append(rows, *row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Route != rows[j].Route {
			return rows[i].Route < rows[j].Route
		}
		return rows[i].Read < rows[j].Read
	})
	return rows, mirror, schedd
}
