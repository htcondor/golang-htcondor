package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/prometheus/client_golang/prometheus/testutil"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

// A batch read runs its live read and its job lookup at once (readBoth).
// With the mirror's queue stale both decline to the schedd, and each
// schedd read is attributed to its own read: they do not share one slot
// for "the last decline in this request".
func TestConcurrentFallbacksAreAttributedToTheirOwnRead(t *testing.T) {
	rec := installSpanRecorder(t, true)
	jobs, history := batchFixtureAds(t)
	f := batchFixtureFrom(t, jobs, history)
	withBatchMirror(t, f, jobs, history, batchMirror{staleQueue: true})
	auth := bearerFor(t, f, "alice")

	want := map[string]string{
		"schedd.query_live": "query_live",
		"schedd.find_job":   "batch.find_job",
	}
	checked, bad := 0, 0
	for i := 0; i < 50; i++ {
		f.s.batchCacheVal = newSharedCache[*batchSnapshot](batchRefresh, batchComputeTimeout)
		a := tracedGet(t, f, rec, "/api/v1/batches/500", auth)
		if a.code != http.StatusOK {
			t.Fatalf("GET: %d %s", a.code, a.body)
		}
		byID := map[string]sdktrace.ReadOnlySpan{}
		for _, s := range a.spans.spans {
			byID[s.SpanContext().SpanID().String()] = s
		}
		for _, s := range a.spans.spans {
			if !strings.HasPrefix(s.Name(), "cedar.command QUERY") {
				continue
			}
			p := byID[s.Parent().SpanID().String()]
			if p == nil {
				continue
			}
			w, ok := want[p.Name()]
			if !ok {
				continue
			}
			checked++
			if got := attrOf(s, dbmirror.AttrRouteRead).AsString(); got != w || !attrOf(s, dbmirror.AttrRouteConsulted).AsBool() {
				bad++
				if bad <= 3 {
					t.Errorf("a schedd read under %s is attributed to %q (consulted %v), want %q",
						p.Name(), got, attrOf(s, dbmirror.AttrRouteConsulted).AsBool(), w)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no schedd reads under the batch's fallbacks; the stale queue did not decline")
	}
	if bad > 0 {
		t.Errorf("%d of %d schedd reads attributed to the wrong read", bad, checked)
	}
}

// A lookup the mirror's queue missed and its history answered leaves no
// attribution behind: a later schedd read in the same request, which is
// no fallback, is not counted as one.
func TestAnsweredLookupLeavesNoAttribution(t *testing.T) {
	rec := installSpanRecorder(t, true)
	f := twoOwnerScheddServer(t)
	finished := fakeschedd.JobAd(700, 0, "alice", 4)
	withBatchMirror(t, f, nil, []*classad.ClassAd{finished}, batchMirror{})

	st := &readState{metrics: f.s.httpMetricsState, route: "/test"}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/test", nil)
	f.bearer(t, "alice")(req)
	ctx, _, err := f.s.requireAuthentication(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx = withReadState(ctx, st)
	ad, found, err := f.s.lookupScopedJob(dbmirror.WithFallbackScope(ctx), req, "ClusterId == 700 && ProcId == 0", []string{"ClusterId"})
	if err != nil || !found || ad == nil {
		t.Fatalf("lookup: found %v err %v", found, err)
	}
	before := len(rec.Ended())
	if _, _, err := f.s.getSchedd().QueryWithOptions(ctx, "ClusterId == 1", &htcondor.QueryOptions{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	for _, s := range rec.Ended()[before:] {
		if strings.HasPrefix(s.Name(), "cedar.command QUERY") &&
			(attrOf(s, dbmirror.AttrRouteConsulted).AsBool() || attrOf(s, dbmirror.AttrRouteRead).AsString() != readUnrouted) {
			t.Errorf("an unrelated schedd read is attributed to %q", attrOf(s, dbmirror.AttrRouteRead).AsString())
		}
	}
	if n := int(testutil.ToFloat64(f.s.httpMetricsState.storeReads.WithLabelValues("/test", "job.lookup", storeSchedd))); n != 0 {
		t.Errorf("%d schedd reads counted for job.lookup, which the mirror answered", n)
	}
}

// A read declined before the gate records its decision on a routing span
// of its own, never on its caller's.
func TestSkipMirrorRecordsOnItsOwnSpan(t *testing.T) {
	rec := installSpanRecorder(t, true)
	h := &Handler{dbMirror: dbmirror.NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), config.NewEmpty(), dbmirror.Options{})}
	if !h.dbMirror.Enabled() {
		t.Fatal("the locator must be enabled for a skip to be recorded")
	}
	ctx, parent := startSpan(context.Background(), "http.request")
	h.skipMirror(ctx, mirrorRead{Name: "query_dag_history", Table: "history"}, "x")
	h.skipMirror(ctx, mirrorRead{Name: "query_apps", Table: "jobs"}, "y")
	parent.End()
	routes := map[string]bool{}
	for _, s := range rec.Ended() {
		read := attrOf(s, dbmirror.AttrRouteRead).AsString()
		switch s.Name() {
		case "http.request":
			if read != "" {
				t.Errorf("the caller's span carries the decision for %q", read)
			}
		case "htcondordb.route":
			routes[read] = true
		}
	}
	if !routes["query_dag_history"] || !routes["query_apps"] {
		t.Errorf("routing spans for %v, want both skips", routes)
	}
}

// With no mirror configured, every read counts as not_configured -- even
// one whose shape the mirror could not have served: the shape was never
// asked about.
func TestNoMirrorCountsOnlyNotConfigured(t *testing.T) {
	h := &Handler{httpMetricsState: newHTTPMetrics()}
	if h.dbMirror.Enabled() {
		t.Fatal("expected no mirror")
	}
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/x", nil)
	ctx := dbmirror.WithFallbackScope(context.Background())
	_, _ = h.mirrorQueue(dbmirror.WithFallbackScope(ctx), requestCaller(r), "true", nil, 0, "schedd.query_apps")
	_, _ = h.mirrorHistory(dbmirror.WithFallbackScope(ctx), requestCaller(r), "true", htcondor.HistoryQueryOptions{Source: htcondor.HistorySourceJobHistory, Limit: 100000}, "schedd.query_dag_history")
	_, _ = h.mirrorHistory(dbmirror.WithFallbackScope(ctx), requestCaller(r), "true", htcondor.HistoryQueryOptions{Source: htcondor.HistorySourceJobEpoch, Limit: 10}, "schedd.query_dag_history")
	_, _ = h.mirrorQueue(dbmirror.WithFallbackScope(ctx), requestCaller(r), "true", nil, 50, "schedd.query_apps")
	m := h.httpMetricsState.mirror.decisions
	if n := testutil.CollectAndCount(m); n != 2 {
		t.Errorf("a server with no mirror recorded %d decision series, want not_configured for jobs and history", n)
	}
	for _, table := range []string{"jobs", "history"} {
		if n := testutil.ToFloat64(m.WithLabelValues(table, "declined", string(dbmirror.ReasonNotConfigured))); n != 2 {
			t.Errorf("%s: %v not_configured, want 2", table, n)
		}
	}
}

// The pool drain's running-jobs read: limit+1 detects truncation on both
// the wire-row read and the text read a mirror without it gets.
func TestPoolDrainRunningJobsDetectsTruncation(t *testing.T) {
	ctx := htcondor.WithDaemonCredential(context.Background(), "test")
	for _, tc := range []struct {
		name      string
		opts      fakemirror.Options
		limit     int
		wantTrunc bool
		wantSeen  int
	}{
		{name: "wire truncated", limit: 4, wantTrunc: true, wantSeen: 4},
		{name: "wire exact", limit: 5, wantSeen: 5},
		{name: "text truncated", opts: fakemirror.Options{HideFeatures: []dbrpc.Feature{dbrpc.FeatRawWireRefs}}, limit: 4, wantTrunc: true, wantSeen: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := twoOwnerScheddServer(t)
			m := fakemirror.StartWith(t, f.keyFile, "test.domain", tc.opts)
			m.CreateTable(t, "jobs")
			for i := 0; i < 5; i++ {
				ad := fakeschedd.JobAd(100+i, 0, "alice", 2)
				ad.InsertAttrString("GlobalJobId", fmt.Sprintf("ap.test#%d.0#1", 100+i))
				m.Put(t, "jobs", fmt.Sprintf("%d.0", 100+i), ad.MarshalOld())
			}
			loc := dbmirror.NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), config.NewEmpty(), dbmirror.Options{Address: m.Addr()})
			loc.SetTokenSource(f.s.mirrorTokenSource())
			f.s.dbMirror = loc
			seen := map[string]bool{}
			trunc, err := handlerDrainJobs{h: f.s.Handler}.RunningJobs(ctx, []string{"GlobalJobId", "JobStatus"}, tc.limit, func(ad *classad.ClassAd) {
				g, _ := ad.EvaluateAttrString("GlobalJobId")
				seen[g] = true
			})
			if err != nil {
				t.Fatal(err)
			}
			if trunc != tc.wantTrunc || len(seen) != tc.wantSeen {
				t.Errorf("truncated=%v seen=%d, want %v/%d", trunc, len(seen), tc.wantTrunc, tc.wantSeen)
			}
		})
	}
}

// A fallback is noted only for a read that falls back, a served read
// clears it, and a scope is required where the test binary asks.
func TestFallbackScopes(t *testing.T) {
	ctx := dbmirror.WithFallbackScope(context.Background())
	dbmirror.NoteOutcome(ctx, "tool", dbmirror.Decision{Reason: dbmirror.ReasonQueryFailed}, false)
	if _, ok := dbmirror.FallbackFrom(ctx); ok {
		t.Error("a read with no schedd fallback was noted as one")
	}
	dbmirror.NoteOutcome(ctx, "a", dbmirror.Decision{Reason: dbmirror.ReasonStale}, true)
	if fb, ok := dbmirror.FallbackFrom(ctx); !ok || fb.Read != "a" || fb.Reason != string(dbmirror.ReasonStale) {
		t.Errorf("decline noted as %+v %v", fb, ok)
	}
	dbmirror.NoteOutcome(ctx, "a", dbmirror.Decision{Use: true, Reason: dbmirror.ReasonServed}, true)
	if _, ok := dbmirror.FallbackFrom(ctx); ok {
		t.Error("a served read left its earlier decline in place")
	}
	other := dbmirror.WithFallbackScope(ctx)
	dbmirror.NoteFallback(other, "b", "stale")
	if _, ok := dbmirror.FallbackFrom(ctx); ok {
		t.Error("an inner scope's fallback leaked to the outer one")
	}
	defer func() {
		if recover() == nil {
			t.Error("a fallback outside any scope did not panic under RequireFallbackScopes")
		}
	}()
	dbmirror.NoteFallback(context.Background(), "c", "stale")
}

// The issues page's held jobs come from a fresh mirror confined to the
// caller: alice asking for everyone sees her holds only, though the
// mirror holds bob's too; an administrator sees both.
func TestIssuesFromTheMirrorAreConfined(t *testing.T) {
	f := twoOwnerScheddServer(t)
	now := time.Now().Unix()
	held := func(cluster int, owner string) *classad.ClassAd {
		ad := fakeschedd.JobAd(cluster, 0, owner, 5)
		ad.InsertAttr("HoldReasonCode", int64(13))
		ad.InsertAttrString("HoldReason", "transfer output failed")
		ad.InsertAttr("EnteredCurrentStatus", now-30)
		ad.InsertAttr("QDate", now-600)
		return ad
	}
	withBatchMirror(t, f, []*classad.ClassAd{held(31, "alice"), held(32, "alice"), held(33, "bob")}, nil, batchMirror{})
	holds := func(auth func(*http.Request)) (int, string) {
		t.Helper()
		w := getTraced(t, f, "/api/v1/issues?include_ended=false&owned_by_me=false", auth)
		if w.Code != http.StatusOK {
			t.Fatalf("GET issues: %d %s", w.Code, w.Body.String())
		}
		var resp IssuesResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Timings == nil {
			t.Fatal("no timings")
		}
		return resp.Timings.Holds, resp.Source
	}
	if n, src := holds(f.bearer(t, "alice")); n != 2 || !strings.Contains(src, "mirror") {
		t.Errorf("alice: %d holds from %q, want her 2 from the mirror", n, src)
	}
	if n, src := holds(f.session(t, "root", "condor-admins")); n != 3 || !strings.Contains(src, "mirror") {
		t.Errorf("admin: %d holds from %q, want 3 from the mirror", n, src)
	}
}
