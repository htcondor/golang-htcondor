package httpserver

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/dbrpc"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/runtimeest"
)

// A job's pages find the job in the mirror -- its queue, then its history
// -- and read the job's group from its history, all as wire rows with the
// projection's closure, falling back to the text projection on a mirror
// that has none. These tests hold the wire reads to what the text reads
// answered, and the lookup to the cascade it has always made.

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

// tableGate counts the requests the mirror reads of its jobs and history
// tables.
type tableGate struct {
	// before, when set, is called with each such request's table and row
	// limit before the mirror reads it, and may hold it back.
	before func(table string, limit int32)

	mu    sync.Mutex
	reads map[string]int
}

var gatedTables = []string{"jobs", "history"}

func newTableGate() *tableGate { return &tableGate{reads: map[string]int{}} }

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
		// A query names its table as a dbrpc string -- a little-endian
		// length and the bytes -- and follows it with its row limit.
		name := binary.LittleEndian.AppendUint32(nil, uint32(len(table))) //nolint:gosec // a table name is a short constant
		name = append(name, table...)
		i := bytes.Index(b, name)
		if i < 0 {
			continue
		}
		c.g.mu.Lock()
		c.g.reads[table]++
		c.g.mu.Unlock()
		if c.g.before != nil {
			var limit int32
			if rest := b[i+len(name):]; len(rest) >= 4 {
				limit = int32(binary.LittleEndian.Uint32(rest)) //nolint:gosec // the wire field is an int32 written as its bits
			}
			c.g.before(table, limit)
		}
		break
	}
	return b, nil
}

// lookupMirrorFixture is a mirror, its reads counted by g, holding alice's queued
// job 400 in its queue, her finished job 303 in its history, and job 450
// in both -- as it is for a moment while a job leaves the queue -- with a
// different Cmd in each, so an answer says which table it came from.
func lookupMirrorFixture(t *testing.T, g *tableGate, opts fakemirror.Options) (*twoOwnerFixture, *fakemirror.Mirror) {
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

// lookupAs is lookupJob of cluster.0 for the caller auth presents, with ctx
// live until the test ends.
func lookupAs(t *testing.T, f *twoOwnerFixture, auth func(*http.Request), cluster int) (*classad.ClassAd, bool) {
	t.Helper()
	const proc = 0
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d.%d/similar", cluster, proc), nil)
	auth(req)
	ctx, _, err := f.s.requireAuthentication(req)
	if err != nil {
		t.Fatalf("authenticating: %v", err)
	}
	ad, found, err := f.s.lookupJob(dbmirror.WithFallbackScope(ctx), req, cluster, proc, jobLookupAttrs)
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

// TestLookupJobMirrorQueueThenHistory: the mirror's queue answers for a
// job it holds -- one also in history is the queue's -- and history is
// asked only when the queue misses.
func TestLookupJobMirrorQueueThenHistory(t *testing.T) {
	g := newTableGate()
	f, _ := lookupMirrorFixture(t, g, fakemirror.Options{})
	alice := f.bearer(t, "alice")
	for c, want := range map[int]string{400: "/queue/400", 450: "/queue/450"} {
		if ad, found := lookupAs(t, f, alice, c); !found || cmdOf(ad) != want {
			t.Errorf("job %d.0: found %v, Cmd %q; want %q", c, found, cmdOf(ad), want)
		}
	}
	if j, h := g.count("jobs"), g.count("history"); j != 2 || h != 0 {
		t.Errorf("%d queue and %d history reads for jobs the queue holds, want 2 and 0", j, h)
	}
	if ad, found := lookupAs(t, f, alice, 303); !found || cmdOf(ad) != "/history/303" {
		t.Errorf("finished job: found %v, Cmd %q; want history's", found, cmdOf(ad))
	}
	if j, h := g.count("jobs"), g.count("history"); j != 3 || h != 1 {
		t.Errorf("%d queue and %d history reads in all, want 3 and 1", j, h)
	}
}

// TestLookupJobStaleQueueReadsHistoryOnly: while the mirror's queue may
// not answer, it is not read at all -- a job it holds is the schedd's to
// answer -- and history still is.
func TestLookupJobStaleQueueReadsHistoryOnly(t *testing.T) {
	g := newTableGate()
	f, m := lookupMirrorFixture(t, g, fakemirror.Options{QueueStale: true})
	// The schedd's job 1.0, with a Cmd the schedd's copy does not have.
	m.Put(t, "jobs", "1.0", "ClusterId = 1\nProcId = 0\nOwner = \"alice\"\nCmd = \"/queue/1\"\nJobStatus = 1")
	alice := f.bearer(t, "alice")
	if ad, found := lookupAs(t, f, alice, 1); !found || cmdOf(ad) != "" {
		t.Errorf("job 1.0: found %v, Cmd %q; want the schedd's copy, which has none", found, cmdOf(ad))
	}
	if ad, found := lookupAs(t, f, alice, 303); !found || cmdOf(ad) != "/history/303" {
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
	f, m := lookupMirrorFixture(t, g, fakemirror.Options{})
	m.Put(t, "jobs", "1.0", "ClusterId = 1\nProcId = 0\nOwner = \"alice\"\nCmd = \"/queue/1\"\nJobStatus = 1")
	f.s.mirrorReaders.put("alice", "", time.Hour)
	alice := f.session(t, "alice")
	if ad, found := lookupAs(t, f, alice, 1); !found || cmdOf(ad) != "" {
		t.Errorf("job 1.0: found %v, Cmd %q; want the schedd's copy", found, cmdOf(ad))
	}
	if _, found := lookupAs(t, f, alice, 303); found {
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
	f, _ := lookupMirrorFixture(t, g, fakemirror.Options{})
	bob := f.bearer(t, "bob")
	for _, c := range []int{400, 303, 450} {
		if ad, found := lookupAs(t, f, bob, c); found {
			t.Errorf("bob found alice's job %d.0 (Cmd %q)", c, cmdOf(ad))
		}
	}
	if j, h := g.count("jobs"), g.count("history"); j != 3 || h != 3 {
		t.Errorf("%d queue and %d history reads, want 3 of each: the mirror was asked, and refused", j, h)
	}
	for c, want := range map[int]string{500: "/queue/500", 503: "/history/503"} {
		if ad, found := lookupAs(t, f, bob, c); !found || cmdOf(ad) != want {
			t.Errorf("bob's job %d.0: found %v, Cmd %q; want %q", c, found, cmdOf(ad), want)
		}
	}
}
