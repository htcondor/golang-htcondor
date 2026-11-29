package httpserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/dbrpc"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/runtimeest"
)

// A job's pages find the job in the mirror -- its queue and its history,
// asked at once -- and read the job's group from the mirror's history as
// wire rows, falling back to the text projection on a mirror that has
// none. These tests hold both reads to what the text reads answered, and
// the overlapped lookup to what the sequential one did.

// similarMirrorCorpus is groupsFixture's history, written for the mirror's
// archive against base: alice's five "sim --seed N" runs of a sweep, five
// of bob's with the same command line, and alice's one run of another
// program. Two values reach the page only through the projection's
// closure: JobBatchName is strcat over BatchTag, and MemoryUsage is
// computed from PeakKiB, neither of which anything projects.
func similarMirrorCorpus(base int64) []string {
	rec := func(cluster int, owner, cmd, args, batch, tag string, runtime int, ago time.Duration) string {
		done := base - int64(ago/time.Second)
		return fmt.Sprintf(`ClusterId = %d
ProcId = 0
Owner = %q
Cmd = %q
Arguments = %q
JobUniverse = 5
JobStatus = 4
QDate = %d
BatchTag = %q
JobBatchName = strcat(%q, BatchTag)
PeakKiB = %d
MemoryUsage = (PeakKiB + 1023) / 1024
ExitCode = 0
CommittedTime = %d
RemoteWallClockTime = %d.0
CompletionDate = %d
EnteredHistoryTime = %d
GlobalJobId = "ap#%d.0#%d"`, cluster, owner, cmd, args, base-86400, tag, batch+"+", 1024*(100+cluster), runtime, runtime, done, done, cluster, base)
	}
	var out []string
	for i := 1; i <= 5; i++ {
		out = append(out,
			rec(300+i, "alice", "/home/alice/sim", fmt.Sprintf("--seed %d", i), "sweep", "300", 100*i, time.Duration(i)*time.Hour),
			rec(600+i, "bob", "/home/alice/sim", fmt.Sprintf("--seed %d", i), "sweep", "600", 50*i, time.Duration(i)*time.Hour))
	}
	return append(out, rec(310, "alice", "/home/alice/other", "", "other", "310", 999, time.Hour))
}

// similarMirrorFixture is a server whose mirror holds the corpus as its
// history and alice's queued job 400 -- a new run of the sweep -- in its
// queue. The schedd holds neither, so every answer is the mirror's. The
// estimator has read the corpus, as groupsFixture's has.
func similarMirrorFixture(t *testing.T, opts fakemirror.Options, base int64) *twoOwnerFixture {
	t.Helper()
	f, m := mirrorFixture(t, opts)
	corpus := similarMirrorCorpus(base)
	b := runtimeest.NewBatch()
	for _, text := range corpus {
		m.Append(t, "history", text)
		ad, err := classad.ParseOld(text)
		if err != nil {
			t.Fatal(err)
		}
		b.AddAd(ad)
	}
	m.Put(t, "jobs", "400.0", fmt.Sprintf(`ClusterId = 400
ProcId = 0
Owner = "alice"
Cmd = "/home/alice/sim"
Arguments = "--seed 99"
JobUniverse = 5
JobStatus = 1
QDate = %d
BatchTag = "400"
JobBatchName = strcat("sweep+", BatchTag)`, base-3600))
	f.s.runtimeEst = runtimeest.New(runtimeest.Config{})
	f.s.runtimeEst.Ingest(b)
	return f
}

// TestJobSimilarWireMatchesText: a job's similar-jobs and Utilization
// pages answer the same over the mirror's wire rows as over its text
// projection -- for a queued job and a finished one -- and each mirror is
// read the way it can be: wire rows where it serves them, the text
// projection with the closure where it does not.
func TestJobSimilarWireMatchesText(t *testing.T) {
	base := time.Now().Unix()
	rec := installSpanRecorder(t, true)
	paths := []string{
		"/api/v1/jobs/400.0/similar",
		"/api/v1/jobs/400.0/similar?level=batch",
		"/api/v1/jobs/400.0/similar?level=owner",
		"/api/v1/jobs/303.0/similar",
		"/api/v1/utilization/for-job/400.0",
		"/api/v1/utilization/for-job/303.0",
	}
	arms := []struct {
		name     string
		opts     fakemirror.Options
		read     string // the read every mirror read must be
		bodies   []string
		readsMap map[string]int
	}{
		{name: "wire", read: "dbrpc.client QueryRawWireRefs"},
		{name: "text", read: "dbrpc.client QueryRawProjectRefs",
			opts: fakemirror.Options{HideFeatures: []dbrpc.Feature{dbrpc.FeatRawWireRefs}}},
	}
	for i := range arms {
		a := &arms[i]
		f := similarMirrorFixture(t, a.opts, base)
		alice := f.bearer(t, "alice")
		before := len(rec.Ended())
		for _, p := range paths {
			w := f.do(t, http.MethodGet, p, "", alice)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: GET %s: %d %s", a.name, p, w.Code, w.Body.String())
			}
			a.bodies = append(a.bodies, w.Body.String())
		}
		a.readsMap = dbrpcReads(rec.Ended()[before:])
		for read, n := range a.readsMap {
			if !strings.HasPrefix(read, a.read+" ") {
				t.Errorf("%s mirror: %d %s, want only %s", a.name, n, read, a.read)
			}
		}
		for _, table := range []string{"jobs", "history"} {
			if a.readsMap[a.read+" "+table] == 0 {
				t.Errorf("%s mirror: no %s of %s (reads %v)", a.name, a.read, table, a.readsMap)
			}
		}
	}
	for i, p := range paths {
		if arms[0].bodies[i] != arms[1].bodies[i] {
			t.Errorf("GET %s differs:\nwire %s\ntext %s", p, arms[0].bodies[i], arms[1].bodies[i])
		}
	}

	// And the shared answer is the right one: the closure came with both.
	var tmpl, batch SimilarJobsResponse
	decodeJSON(t, arms[0].bodies[0], &tmpl)
	decodeJSON(t, arms[0].bodies[1], &batch)
	if want := []string{"301.0", "302.0", "303.0", "304.0", "305.0"}; !slices.Equal(similarIDs(tmpl), want) {
		t.Errorf("template level = %v, want %v", similarIDs(tmpl), want)
	}
	// sweep+300 and sweep+400 are one batch only if JobBatchName evaluated,
	// on the queued job and on every record.
	if !slices.Equal(similarIDs(batch), similarIDs(tmpl)) {
		t.Errorf("batch level = %v, want alice's five sweep runs", similarIDs(batch))
	}
	for _, j := range tmpl.Jobs {
		if want := float64(100 + j.Cluster); j.PeakMemoryMiB == nil || *j.PeakMemoryMiB != want {
			t.Errorf("%s: peak memory %v, want %v from MemoryUsage over PeakKiB", j.ID, j.PeakMemoryMiB, want)
		}
	}
	var live UtilizationForJob
	decodeJSON(t, arms[0].bodies[4], &live)
	if live.Name != "sweep" || live.Executable != "sim" || live.HasHistory == nil || !*live.HasHistory {
		t.Errorf("for-job 400 = %+v, want the sweep workflow, with history", live)
	}
}

// dbrpcReads counts the dbrpc client spans among spans, by name and table.
func dbrpcReads(spans []sdktrace.ReadOnlySpan) map[string]int {
	out := map[string]int{}
	for _, s := range spans {
		if strings.HasPrefix(s.Name(), "dbrpc.client ") {
			out[s.Name()+" "+attrOf(s, "db.collection.name").AsString()]++
		}
	}
	return out
}

func decodeJSON(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
}

// latch is a channel closed once.
type latch struct {
	once sync.Once
	ch   chan struct{}
}

func newLatch() *latch { return &latch{ch: make(chan struct{})} }

func (l *latch) fire() { l.once.Do(func() { close(l.ch) }) }

// wait reports whether the latch fired within d.
func (l *latch) wait(d time.Duration) bool {
	select {
	case <-l.ch:
		return true
	case <-time.After(d):
		return false
	}
}

// tableGate sees every request the mirror reads of its jobs and history
// tables, before the mirror does, and may hold it there.
type tableGate struct {
	arrived map[string]*latch // a read of the table has reached the mirror
	// before, when set, runs as a read arrives, before the mirror sees it.
	before func(table string)

	mu    sync.Mutex
	reads map[string]int
}

var gatedTables = []string{"jobs", "history"}

func newTableGate() *tableGate {
	g := &tableGate{arrived: map[string]*latch{}, reads: map[string]int{}}
	for _, table := range gatedTables {
		g.arrived[table] = newLatch()
	}
	return g
}

func (g *tableGate) wrap(c dbrpc.MsgConn) dbrpc.MsgConn { return gatedConn{MsgConn: c, g: g} }

func (g *tableGate) count(table string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads[table]
}

type gatedConn struct {
	dbrpc.MsgConn
	g *tableGate
}

func (c gatedConn) ReadMsg() ([]byte, error) {
	b, err := c.MsgConn.ReadMsg()
	if err != nil {
		return b, err
	}
	for _, table := range gatedTables {
		// A request names its table as a dbrpc string: a little-endian
		// length and the bytes.
		name := binary.LittleEndian.AppendUint32(nil, uint32(len(table)))
		if !bytes.Contains(b, append(name, table...)) {
			continue
		}
		c.g.mu.Lock()
		c.g.reads[table]++
		c.g.mu.Unlock()
		c.g.arrived[table].fire()
		if c.g.before != nil {
			c.g.before(table)
		}
		break
	}
	return b, nil
}

// overlapFixture is a mirror, its reads gated by g, holding alice's queued
// job 400 in its queue, her finished job 303 in its history, and job 450
// in both -- as it is for a moment while a job leaves the queue -- with a
// different Cmd in each, so an answer says which table it came from.
func overlapFixture(t *testing.T, g *tableGate, opts fakemirror.Options) (*twoOwnerFixture, *fakemirror.Mirror) {
	t.Helper()
	opts.WrapConn = g.wrap
	f, m := mirrorFixture(t, opts)
	job := func(cluster int, owner, cmd string, status int) string {
		return fmt.Sprintf("ClusterId = %d\nProcId = 0\nOwner = %q\nCmd = %q\nJobUniverse = 5\nJobStatus = %d\nEnteredHistoryTime = %d",
			cluster, owner, cmd, status, time.Now().Unix()-60)
	}
	m.Put(t, "jobs", "400.0", job(400, "alice", "/queue/400", 2))
	m.Put(t, "jobs", "450.0", job(450, "alice", "/queue/450", 2))
	m.Put(t, "jobs", "500.0", job(500, "bob", "/queue/500", 2))
	m.Append(t, "history", job(303, "alice", "/history/303", 4))
	m.Append(t, "history", job(450, "alice", "/history/450", 4))
	m.Append(t, "history", job(503, "bob", "/history/503", 4))
	return f, m
}

// lookupAs is lookupJob for the caller auth presents, with ctx live until
// the test ends.
func lookupAs(t *testing.T, f *twoOwnerFixture, auth func(*http.Request), cluster, proc int) (*classad.ClassAd, bool) {
	t.Helper()
	return lookupAsCtx(t, t.Context(), f, auth, cluster, proc)
}

// lookupAsCtx is lookupAs for a request whose context is ctx.
func lookupAsCtx(t *testing.T, ctx context.Context, f *twoOwnerFixture, auth func(*http.Request), cluster, proc int) (*classad.ClassAd, bool) {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d.%d/similar", cluster, proc), nil)
	auth(req)
	ctx, _, err := f.s.requireAuthentication(req)
	if err != nil {
		t.Fatalf("authenticating: %v", err)
	}
	ad, found, err := f.s.lookupJob(ctx, req, cluster, proc, jobLookupAttrs)
	if err != nil {
		t.Fatalf("lookupJob(%d.%d): %v", cluster, proc, err)
	}
	return ad, found
}

func cmdOf(ad *classad.ClassAd) string {
	if ad == nil {
		return "<none>"
	}
	cmd, _ := ad.EvaluateAttrString("Cmd")
	return cmd
}

// TestLookupJobAsksQueueAndHistoryAtOnce: each read is held at the mirror
// until the other has arrived, so a lookup that asked them in turn would
// wait out the timeout. A job the queue does not hold is answered from
// history.
func TestLookupJobAsksQueueAndHistoryAtOnce(t *testing.T) {
	g := newTableGate()
	var timedOut atomic.Bool
	g.before = func(table string) {
		other := "jobs"
		if table == "jobs" {
			other = "history"
		}
		if !g.arrived[other].wait(5 * time.Second) {
			timedOut.Store(true)
		}
	}
	f, _ := overlapFixture(t, g, fakemirror.Options{})
	ad, found := lookupAs(t, f, f.bearer(t, "alice"), 303, 0)
	if timedOut.Load() {
		t.Error("one read waited for the other: the queue and history were asked in turn")
	}
	if !found || cmdOf(ad) != "/history/303" {
		t.Errorf("finished job: found %v, Cmd %q; want history's", found, cmdOf(ad))
	}
	if j, h := g.count("jobs"), g.count("history"); j != 1 || h != 1 {
		t.Errorf("%d queue and %d history reads, want one of each", j, h)
	}
}

// TestLookupJobQueueHitCancelsHistory: a job the queue holds is answered
// at once, without waiting for the history read, which is cancelled -- at
// the mirror, where it is still held -- and whose connection goes back to
// the pool rather than being closed.
func TestLookupJobQueueHitCancelsHistory(t *testing.T) {
	rec := installSpanRecorder(t, true)
	g := newTableGate()
	release := newLatch()
	t.Cleanup(release.fire)
	g.before = func(table string) {
		switch table {
		case "jobs":
			// Answer the queue only once the history read is in flight.
			g.arrived["history"].wait(5 * time.Second)
		case "history":
			release.wait(30 * time.Second)
		}
	}
	f, _ := overlapFixture(t, g, fakemirror.Options{})
	ad, found := lookupAs(t, f, f.bearer(t, "alice"), 400, 0)
	if !found || cmdOf(ad) != "/queue/400" {
		t.Fatalf("queued job: found %v, Cmd %q; want the queue's", found, cmdOf(ad))
	}
	historyRead := waitForSpan(t, rec, func(s sdktrace.ReadOnlySpan) bool {
		return s.Name() == "dbrpc.client QueryRawWireRefs" && attrOf(s, "db.collection.name").AsString() == "history"
	})
	if historyRead == nil {
		t.Fatal("the history read never ended: it was not cancelled")
	}
	if got := attrOf(historyRead, "error.type").AsString(); got != "canceled" {
		t.Errorf("history read ended with error.type %q, want canceled", got)
	}
	// Both connections are handed back, and neither is closed for having
	// been abandoned.
	pool := f.s.dbMirror
	deadline := time.Now().Add(5 * time.Second)
	for pool.ConnStats().Idle < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if st := pool.ConnStats(); st.Idle != 2 || st.Discarded[dbmirror.DiscardAbandoned] != 0 {
		t.Errorf("pool after the lookup: %d idle, discarded %v; want both connections kept", st.Idle, st.Discarded)
	}
}

// TestLookupJobOutlivesItsRequestCleanly: a history read still finding its
// connection when the lookup has its answer, and the request has ended, is
// never sent -- but the connection it was dialing is finished and kept,
// rather than cut off and recorded as the mirror refusing connections.
func TestLookupJobOutlivesItsRequestCleanly(t *testing.T) {
	g := newTableGate()
	f, _ := overlapFixture(t, g, fakemirror.Options{})
	alice := f.bearer(t, "alice")
	// Hold the history read's checkout -- the only one made under a
	// deadline of its own -- at its token, before it dials.
	mint := f.s.mirrorTokenSource()
	held, release := newLatch(), newLatch()
	t.Cleanup(release.fire)
	f.s.dbMirror.SetTokenSource(func(ctx context.Context) (string, error) {
		if _, ok := ctx.Deadline(); ok {
			held.fire()
			release.wait(10 * time.Second)
		}
		return mint(ctx)
	})
	ctx, cancel := context.WithCancel(t.Context())
	ad, found := lookupAsCtx(t, ctx, f, alice, 400, 0)
	if !found || cmdOf(ad) != "/queue/400" {
		t.Fatalf("queued job: found %v, Cmd %q; want the queue's", found, cmdOf(ad))
	}
	if !held.wait(5 * time.Second) {
		t.Fatal("the history read never looked for a connection")
	}
	// Take the connection the queue's read handed back, so the history
	// read has to dial one of its own.
	pool := f.s.dbMirror
	_, closer, _, err := pool.Client(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cancel() // the request is over
	release.fire()
	deadline := time.Now().Add(5 * time.Second)
	for pool.ConnStats().Idle < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	closer()

	if st := pool.ConnStats(); st.Idle != 2 || st.Dialed != 2 || len(st.Discarded) != 0 {
		t.Errorf("pool: %d idle, %d dialed, discarded %v; want both dialed connections kept", st.Idle, st.Dialed, st.Discarded)
	}
	// The mirror reads each connection's requests in order, so once it has
	// answered one more request on each, it has read anything sent before.
	var clients []*dbrpc.Client
	var closers []func()
	for range 2 {
		c, cl, _, err := pool.Client(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		clients, closers = append(clients, c), append(closers, cl)
	}
	for i, c := range clients {
		if _, err := c.QueryRawProject(t.Context(), "jobs", "false", []string{"ClusterId"}, 1); err != nil {
			t.Fatalf("sync read: %v", err)
		}
		closers[i]()
	}
	if e := pool.Health().LastDialError; e != "" {
		t.Errorf("a dial failure was recorded: %s", e)
	}
	if n := g.count("history"); n != 0 {
		t.Errorf("%d history reads reached the mirror after the lookup had its answer, want 0", n)
	}
}

// waitForSpan waits up to 5s for an ended span match accepts.
func waitForSpan(t *testing.T, rec *tracetest.SpanRecorder, match func(sdktrace.ReadOnlySpan) bool) sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, s := range rec.Ended() {
			if match(s) {
				return s
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
}

// TestLookupJobPrefersTheQueue: a job in both tables is the queue's, even
// when history has answered first.
func TestLookupJobPrefersTheQueue(t *testing.T) {
	rec := installSpanRecorder(t, true)
	g := newTableGate()
	g.before = func(table string) {
		if table == "jobs" {
			waitForSpan(t, rec, func(s sdktrace.ReadOnlySpan) bool {
				return strings.HasPrefix(s.Name(), "dbrpc.client ") && attrOf(s, "db.collection.name").AsString() == "history"
			})
		}
	}
	f, _ := overlapFixture(t, g, fakemirror.Options{})
	if ad, found := lookupAs(t, f, f.bearer(t, "alice"), 450, 0); !found || cmdOf(ad) != "/queue/450" {
		t.Errorf("job in both: found %v, Cmd %q; want the queue's", found, cmdOf(ad))
	}
}

// TestLookupJobStaleQueueReadsHistoryOnly: while the mirror's queue may
// not answer, it is not read at all -- a job it holds is the schedd's to
// answer -- and history still is.
func TestLookupJobStaleQueueReadsHistoryOnly(t *testing.T) {
	g := newTableGate()
	f, m := overlapFixture(t, g, fakemirror.Options{QueueStale: true})
	// The schedd's job 1.0, with a Cmd the schedd's copy does not have.
	m.Put(t, "jobs", "1.0", "ClusterId = 1\nProcId = 0\nOwner = \"alice\"\nCmd = \"/queue/1\"\nJobStatus = 1")
	alice := f.bearer(t, "alice")
	if ad, found := lookupAs(t, f, alice, 1, 0); !found || cmdOf(ad) != "" {
		t.Errorf("job 1.0: found %v, Cmd %q; want the schedd's copy, which has none", found, cmdOf(ad))
	}
	if ad, found := lookupAs(t, f, alice, 303, 0); !found || cmdOf(ad) != "/history/303" {
		t.Errorf("finished job: found %v, Cmd %q; want history's", found, cmdOf(ad))
	}
	if j, h := g.count("jobs"), g.count("history"); j != 0 || h != 2 {
		t.Errorf("%d queue and %d history reads, want 0 and 2", j, h)
	}
}

// TestLookupJobMirrorNotAllowedReadsNothing: a caller the schedd has not
// accepted for reading is answered by the schedd alone.
func TestLookupJobMirrorNotAllowedReadsNothing(t *testing.T) {
	g := newTableGate()
	f, m := overlapFixture(t, g, fakemirror.Options{})
	m.Put(t, "jobs", "1.0", "ClusterId = 1\nProcId = 0\nOwner = \"alice\"\nCmd = \"/queue/1\"\nJobStatus = 1")
	f.s.mirrorReaders.put("alice", "", time.Hour)
	alice := f.session(t, "alice")
	if ad, found := lookupAs(t, f, alice, 1, 0); !found || cmdOf(ad) != "" {
		t.Errorf("job 1.0: found %v, Cmd %q; want the schedd's copy", found, cmdOf(ad))
	}
	if _, found := lookupAs(t, f, alice, 303, 0); found {
		t.Error("a job only the mirror holds was found for a caller the mirror may not answer")
	}
	if j, h := g.count("jobs"), g.count("history"); j != 0 || h != 0 {
		t.Errorf("%d queue and %d history reads, want none", j, h)
	}
}

// TestLookupJobMirrorScope: each read is confined to what the caller may
// read. Someone else's job is not found, in the queue or in history, and
// the caller's own are.
func TestLookupJobMirrorScope(t *testing.T) {
	g := newTableGate()
	f, _ := overlapFixture(t, g, fakemirror.Options{})
	bob := f.bearer(t, "bob")
	for _, c := range []int{400, 303, 450} {
		if ad, found := lookupAs(t, f, bob, c, 0); found {
			t.Errorf("bob found alice's job %d.0 (Cmd %q)", c, cmdOf(ad))
		}
	}
	if j, h := g.count("jobs"), g.count("history"); j != 3 || h != 3 {
		t.Errorf("%d queue and %d history reads, want 3 of each: the mirror was asked, and refused", j, h)
	}
	for c, want := range map[int]string{500: "/queue/500", 503: "/history/503"} {
		if ad, found := lookupAs(t, f, bob, c, 0); !found || cmdOf(ad) != want {
			t.Errorf("bob's job %d.0: found %v, Cmd %q; want %q", c, found, cmdOf(ad), want)
		}
	}
}
