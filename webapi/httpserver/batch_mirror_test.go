package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/dbrpc"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
)

// batchMirror is how withBatchMirror sets the mirror up.
type batchMirror struct {
	// noQueue leaves out the mirror's jobs table: it advertises a fresh
	// queue it cannot be read for, as a mirror whose read fails does.
	noQueue bool
	// staleQueue has it advertise a queue last synced an hour ago.
	staleQueue bool
	// wrap, when set, wraps the mirror's side of each dbrpc session.
	wrap func(dbrpc.MsgConn) dbrpc.MsgConn
}

// withBatchMirror puts jobs and history -- the ads f's schedd holds -- in
// an htcondordb mirror as well, and routes f's reads to it.
func withBatchMirror(t *testing.T, f *twoOwnerFixture, jobs, history []*classad.ClassAd, opts batchMirror) {
	t.Helper()
	m := fakemirror.StartWith(t, f.keyFile, "test.domain", fakemirror.Options{QueueStale: opts.staleQueue, WrapConn: opts.wrap})
	key := func(ad *classad.ClassAd) string {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		return fmt.Sprintf("%d.%d", c, p)
	}
	if !opts.noQueue {
		m.CreateTable(t, "jobs")
		for _, ad := range jobs {
			m.Put(t, "jobs", key(ad), ad.MarshalOld())
		}
	}
	for _, ad := range history {
		m.Put(t, "history", key(ad), ad.MarshalOld())
	}
	loc := dbmirror.NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), config.NewEmpty(), dbmirror.Options{Address: m.Addr()})
	loc.SetTokenSource(f.s.mirrorTokenSource())
	f.s.dbMirror = loc
	warmMirrorPool(t, loc, 2)
}

// warmMirrorPool opens n connections to the mirror at once and hands
// them back to the pool, so n reads can run at once without dialing, and
// a traced request finds every connection it takes already open.
//
// A batch read makes two mirror reads at once, and the second needs a
// second connection. The second dial resumes the first one's session,
// which the fake mirror accepts because it authenticates at OPTIONAL on
// its side (see fakemirror.StartWith).
func warmMirrorPool(t *testing.T, loc *dbmirror.Locator, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var closers []func()
	for range n {
		dbc, closer, _, err := loc.Client(ctx)
		if err != nil {
			t.Fatalf("warming the mirror pool: %v", err)
		}
		if _, err := dbc.Tables(ctx); err != nil {
			t.Fatalf("warming the mirror pool: %v", err)
		}
		closers = append(closers, closer)
	}
	for _, closer := range closers {
		closer()
	}
}

// batchAnswer is one traced GET: its status, its body, decoded without
// the time it was fetched, and the spans it recorded.
type batchAnswer struct {
	code  int
	body  string
	value any
	spans spanTree
}

// tracedGet runs GET path with tracing on, recording into rec.
func tracedGet(t *testing.T, f *twoOwnerFixture, rec *tracetest.SpanRecorder, path string, auth func(*http.Request)) batchAnswer {
	t.Helper()
	before := len(rec.Ended())
	w := getTraced(t, f, path, auth)
	a := batchAnswer{code: w.Code, body: w.Body.String(), spans: spanTree{spans: rec.Ended()[before:]}}
	if w.Code == http.StatusOK {
		var m map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatalf("GET %s: decoding %s: %v", path, w.Body.String(), err)
		}
		delete(m, "fetched_at")
		a.value = m
	}
	return a
}

// sameAnswer says two decoded answers are the same, numbers within a
// rounding error: a sum over records depends on the order they were
// read in, and two stores need not keep the same order.
func sameAnswer(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if w, ok := y[k]; !ok || !sameAnswer(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameAnswer(x[i], y[i]) {
				return false
			}
		}
		return true
	case float64:
		y, ok := b.(float64)
		return ok && math.Abs(x-y) <= 1e-9*math.Max(1, math.Abs(x))
	}
	return a == b
}

// count is how many spans named name the request recorded; for a dbrpc
// span, only those reading table.
func (st spanTree) count(name, table string) int {
	n := 0
	for _, s := range st.spans {
		if s.Name() == name && (table == "" || attrOf(s, "db.collection.name").AsString() == table) {
			n++
		}
	}
	return n
}

// queueReadsFromMirror is how many reads of the mirror's queue the
// request made: the job lookups and the live read.
func (st spanTree) queueReadsFromMirror() int {
	return st.count("dbrpc.client QueryRawProject", "jobs") + st.count("dbrpc.client QueryRawWireRefs", "jobs") +
		st.count("dbrpc.client QueryRawProjectRefs", "jobs")
}

// batchCase is one request of the batch page, and whether answering it
// takes the schedd's queue at all once the mirror is fresh: a lookup the
// mirror cannot answer -- bob reading the root of alice's DAG, a batch
// that is not there -- falls through to it.
type batchCase struct {
	who, path    string
	scheddLookup bool
}

var batchCases = []batchCase{
	{"alice", "/api/v1/batches/500", false}, // a DAG, by its root
	{"alice", "/api/v1/batches/504", false}, // the same DAG, by a node
	{"alice", "/api/v1/batches/501", false}, // the same DAG, by a finished node
	{"alice", "/api/v1/batches/601", false}, // a named batch across clusters
	{"alice", "/api/v1/batches/700", false}, // finished entirely
	{"alice", "/api/v1/batches/600/jobs?sort=id", false},
	{"alice", "/api/v1/batches/500/jobs?status=live", false},
	{"bob", "/api/v1/batches/800", false},
	{"root", "/api/v1/batches/600", false},
	{"root", "/api/v1/batches/900", false},
	// bob's node of alice's DAG: bob may see it, not the DAG's root.
	{"bob", "/api/v1/batches/900", true},
	// Not bob's, and not there.
	{"bob", "/api/v1/batches/500", true},
	{"bob", "/api/v1/batches/700", true},
	{"alice", "/api/v1/batches/999", true},
}

// compareBatches asks want (the schedd alone) and got (with a mirror) the
// same requests, and checks each answer is the same. check is given each
// mirror answer. rec must have been installed before the mirror was
// dialed: a connection carries trace context only if tracing was on when
// it was opened.
func compareBatches(t *testing.T, rec *tracetest.SpanRecorder, want, got *twoOwnerFixture, auth batchAuth,
	check func(t *testing.T, c batchCase, a batchAnswer)) {
	t.Helper()
	// One credential per caller, as a client keeps its token: every new
	// bearer is resolved with the schedd, and a burst of them is
	// throttled -- which keeps the caller off the mirror.
	creds := map[string]func(*http.Request){}
	cred := func(f *twoOwnerFixture, side, who string) func(*http.Request) {
		if creds[side+who] == nil {
			creds[side+who] = auth(t, f, who)
		}
		return creds[side+who]
	}
	for _, c := range batchCases {
		w := tracedGet(t, want, rec, c.path, cred(want, "want", c.who))
		g := tracedGet(t, got, rec, c.path, cred(got, "got", c.who))
		if g.code != w.code || !sameAnswer(g.value, w.value) {
			t.Errorf("%s GET %s:\n with the mirror: %d %s\n schedd alone:    %d %s", c.who, c.path, g.code, g.body, w.code, w.body)
		}
		check(t, c, g)
	}
}

// batchAuth is how a request authenticates as who.
type batchAuth func(t *testing.T, f *twoOwnerFixture, who string) func(*http.Request)

func bearerFor(t *testing.T, f *twoOwnerFixture, who string) func(*http.Request) {
	return f.bearer(t, who)
}

func sessionFor(t *testing.T, f *twoOwnerFixture, who string) func(*http.Request) {
	if who == "root" {
		return f.session(t, who, "condor-admins")
	}
	return f.session(t, who)
}

// A mirror whose queue is caught up and fresh answers the batch page's
// queue reads -- finding the job, the DAG's root, the batch's live jobs
// -- and the schedd is not asked for them; the answers are the schedd's
// own. What the caller may see is the same on both: bob gets his node of
// alice's DAG and nothing else of it, and none of alice's batches.
func TestBatchQueueFromAFreshMirror(t *testing.T) {
	// A bearer, and a browser session: the session is also what the
	// fallback test refuses the mirror to, so this is its control.
	for name, auth := range map[string]batchAuth{"bearer": bearerFor, "session": sessionFor} {
		t.Run(name, func(t *testing.T) {
			rec := installSpanRecorder(t, true)
			jobs, history := batchFixtureAds(t)
			want := batchFixtureFrom(t, jobs, history)
			got := batchFixtureFrom(t, jobs, history)
			withBatchMirror(t, got, jobs, history, batchMirror{})

			compareBatches(t, rec, want, got, auth, func(t *testing.T, c batchCase, a batchAnswer) {
				t.Helper()
				// The live read, whenever the batch was read, came from the
				// mirror.
				if n := a.spans.count("schedd.query_live", ""); n != 0 {
					t.Errorf("%s GET %s: the schedd's queue was read for the live jobs (%d)", c.who, c.path, n)
				}
				if n := a.spans.count("schedd.find_job", ""); (n > 0) != c.scheddLookup {
					t.Errorf("%s GET %s: %d schedd lookups, want them only for a job the mirror does not hold", c.who, c.path, n)
				}
				if a.spans.queueReadsFromMirror() == 0 {
					t.Errorf("%s GET %s: the mirror's queue was not read", c.who, c.path)
				}
			})
		})
	}
}

// A lookup the fresh mirror cannot answer asks its history once, then the
// schedd's queue and history: never a wrong "not found", and no read
// twice.
func TestBatchMirrorMissFallsThroughOnce(t *testing.T) {
	rec := installSpanRecorder(t, true)
	jobs, history := batchFixtureAds(t)
	f := batchFixtureFrom(t, jobs, history)
	withBatchMirror(t, f, jobs, history, batchMirror{})
	a := tracedGet(t, f, rec, "/api/v1/batches/999", f.bearer(t, "alice"))
	if a.code != http.StatusNotFound {
		t.Fatalf("GET /batches/999: %d %s", a.code, a.body)
	}
	for _, c := range []struct {
		name, table string
		want        int
	}{
		{"dbrpc.client QueryRawWireRefs", "jobs", 1},
		{"dbrpc.client QueryRawWireRefs", "history", 1},
		{"schedd.find_job", "", 1},
		{"schedd.find_history", "", 1},
	} {
		if n := a.spans.count(c.name, c.table); n != c.want {
			t.Errorf("%s %s: %d reads, want %d", c.name, c.table, n, c.want)
		}
	}
}

// A mirror whose queue may not answer -- stale, failing, or a caller the
// schedd has not accepted for reading -- leaves the queue reads to the
// schedd, with the same answers as the schedd alone.
func TestBatchQueueFallsBackToTheSchedd(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mirror batchMirror
		auth   batchAuth
		// prepare runs on the mirrored server before the requests.
		prepare func(f *twoOwnerFixture)
		// tried says the mirror's queue is asked, and fails.
		tried bool
	}{
		{name: "stale", mirror: batchMirror{staleQueue: true}, auth: bearerFor},
		{name: "unreadable", mirror: batchMirror{noQueue: true}, auth: bearerFor, tried: true},
		{name: "caller not accepted by the schedd", auth: sessionFor, prepare: func(f *twoOwnerFixture) {
			// As mirrorReadVerified records a caller the schedd refused
			// at READ.
			for _, who := range []string{"alice", "bob", "root"} {
				f.s.mirrorReaders.put(who, "", time.Hour)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := installSpanRecorder(t, true)
			jobs, history := batchFixtureAds(t)
			want := batchFixtureFrom(t, jobs, history)
			got := batchFixtureFrom(t, jobs, history)
			withBatchMirror(t, got, jobs, history, tc.mirror)
			if tc.prepare != nil {
				tc.prepare(got)
			}
			compareBatches(t, rec, want, got, tc.auth, func(t *testing.T, c batchCase, a batchAnswer) {
				t.Helper()
				if a.code != http.StatusOK {
					return
				}
				// A mirror that is never asked leaves every lookup to the
				// schedd's queue. One that is asked and fails may still find
				// a finished job in its history.
				if !tc.tried && a.spans.count("schedd.find_job", "") == 0 {
					t.Errorf("%s GET %s: the schedd's queue was not asked for the job", c.who, c.path)
				}
				if computed := len(a.spans.children(rootSpan(t, a.spans))["batch.compute"]) > 0; computed &&
					a.spans.count("schedd.query_live", "") != 1 {
					t.Errorf("%s GET %s: the batch was read without the schedd's queue", c.who, c.path)
				}
				if n := a.spans.queueReadsFromMirror(); (n > 0) != tc.tried {
					t.Errorf("%s GET %s: %d reads of the mirror's queue, want them %v", c.who, c.path, n, tc.tried)
				}
			})
		})
	}
}

// rootSpan is the request's HTTP server span.
func rootSpan(t *testing.T, st spanTree) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, s := range st.spans {
		if s.Parent().SpanID().IsValid() {
			continue
		}
		return s
	}
	t.Fatal("no root span")
	return nil
}

// The batch's queue read and its history read are in flight at once: the
// mirror holds each until the other has arrived, so reading them in turn
// would leave the first waiting for a read that is never made. For a DAG
// the history read waits for the root to be found, and that lookup runs
// beside the queue read too.
func TestBatchReadsOverlap(t *testing.T) {
	for _, path := range []string{"/api/v1/batches/700", "/api/v1/batches/500"} {
		t.Run(strings.TrimPrefix(path, "/api/v1/batches/"), func(t *testing.T) {
			rec := installSpanRecorder(t, true)
			jobs, history := batchFixtureAds(t)
			f := batchFixtureFrom(t, jobs, history)

			// The batch's two reads are the only reads of the queue and
			// history that are not one-row job lookups.
			var arrived atomic.Int32
			var alone atomic.Bool
			both := make(chan struct{})
			hold := func(_ string, limit int32) {
				if limit == 1 {
					return
				}
				if arrived.Add(1) == 2 {
					close(both)
					return
				}
				select {
				case <-both:
				case <-time.After(5 * time.Second):
					alone.Store(true)
				}
			}
			withBatchMirror(t, f, jobs, history, batchMirror{wrap: func(c dbrpc.MsgConn) dbrpc.MsgConn {
				return gatedConn{MsgConn: c, g: &tableGate{reads: map[string]int{}, before: hold}}
			}})
			a := tracedGet(t, f, rec, path, f.bearer(t, "alice"))
			if a.code != http.StatusOK {
				t.Fatalf("GET %s: %d %s", path, a.code, a.body)
			}
			if alone.Load() || arrived.Load() != 2 {
				t.Errorf("GET %s: %d wire reads, the first alone %v; want the queue and history reads in flight together",
					path, arrived.Load(), alone.Load())
			}
		})
	}
}

// gatedReads are two reads that each wait until the other has started,
// so readBoth making them one after the other never finishes.
type gatedReads struct {
	aStarted, bStarted chan struct{}
	aErr, bErr         error
	// cancelled and returned record, for the read that did not fail, that
	// it saw its context end, and that it had returned before readBoth
	// did.
	cancelled, returned atomic.Bool
}

func newGatedReads() *gatedReads {
	return &gatedReads{aStarted: make(chan struct{}), bStarted: make(chan struct{})}
}

// read is one side: it starts, waits for the other, and then fails with
// fail, or -- the other side failing -- stays in flight until cancelled,
// as a slow read of a large table would.
func (g *gatedReads) read(ctx context.Context, started, other chan struct{}, fail, otherFail error, v string) (string, error) {
	close(started)
	select {
	case <-other:
	case <-ctx.Done():
		// The other side may have started, failed and cancelled ctx
		// before this select ran; then both cases are ready and either
		// may be chosen.
		select {
		case <-other:
		default:
			return "", ctx.Err()
		}
	}
	if fail != nil {
		return "", fail
	}
	if otherFail != nil {
		defer g.returned.Store(true)
		<-ctx.Done()
		g.cancelled.Store(true)
		return "", ctx.Err()
	}
	return v, nil
}

func (g *gatedReads) run(ctx context.Context) (string, string, error) {
	return readBoth(ctx,
		func(ctx context.Context) (string, error) {
			return g.read(ctx, g.aStarted, g.bStarted, g.aErr, g.bErr, "a")
		},
		func(ctx context.Context) (string, error) {
			return g.read(ctx, g.bStarted, g.aStarted, g.bErr, g.aErr, "b")
		})
}

// Both reads are in flight at once, and both answers come back.
func TestReadBothRunsTheReadsAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, b, err := newGatedReads().run(ctx)
	if err != nil || a != "a" || b != "b" {
		t.Fatalf("readBoth = %q, %q, %v; want both answers (were the reads concurrent?)", a, b, err)
	}
}

// Either read failing fails the whole, with its own error rather than
// the cancellation it caused, and the other read is cancelled and has
// returned by the time readBoth does: nothing is left reading for a
// request that has been answered.
func TestReadBothStopsTheOtherReadOnFailure(t *testing.T) {
	for _, side := range []string{"a", "b"} {
		t.Run(side+" fails", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			g := newGatedReads()
			failure := errors.New("schedd unreachable")
			if side == "a" {
				g.aErr = failure
			} else {
				g.bErr = failure
			}
			_, _, err := g.run(ctx)
			if !errors.Is(err, failure) {
				t.Fatalf("readBoth: %v, want %v", err, failure)
			}
			if ctx.Err() != nil {
				t.Fatal("readBoth waited for the test's deadline instead of cancelling the other read")
			}
			if !g.cancelled.Load() || !g.returned.Load() {
				t.Errorf("the other read: cancelled %v, returned before readBoth %v; want both", g.cancelled.Load(), g.returned.Load())
			}
		})
	}
}
