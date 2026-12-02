package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/prometheus/client_golang/prometheus/testutil"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

// storeReads is htcondor_api_reads_total for one route, read and store.
func storeReads(f *twoOwnerFixture, route, read, store string) int {
	return int(testutil.ToFloat64(f.s.httpMetricsState.storeReads.WithLabelValues(route, read, store)))
}

// readDecisions is htcondor_api_dbmirror_read_decisions_total for one
// read, decision and reason.
func readDecisions(f *twoOwnerFixture, read, decision string, reason dbmirror.Reason) int {
	return int(testutil.ToFloat64(f.s.httpMetricsState.mirror.readDecisions.WithLabelValues(read, decision, string(reason))))
}

// dashboardMirrorFixture is twoOwnerScheddServer with its jobs in a mirror
// whose queue is fresh, or an hour behind when stale is set.
func dashboardMirrorFixture(t *testing.T, stale bool) *twoOwnerFixture {
	t.Helper()
	f := twoOwnerScheddServer(t)
	jobs := []*classad.ClassAd{fakeschedd.JobAd(1, 0, "alice", 1), fakeschedd.JobAd(2, 0, "bob", 1)}
	withBatchMirror(t, f, jobs, nil, batchMirror{staleQueue: stale})
	return f
}

// The dashboard's tiles are a read of the live queue, and take its
// freshness rule: a mirror whose queue is behind the schedd is declined,
// and the tiles come from the schedd's queue walk instead. Before the
// gate they were read from any configured mirror, however far behind.
func TestDashboardCountsDeclineAStaleQueue(t *testing.T) {
	for _, stale := range []bool{false, true} {
		f := dashboardMirrorFixture(t, stale)
		before, _ := f.schedd.JobQueries()
		w := getTraced(t, f, "/api/v1/dashboard", f.bearer(t, "alice"))
		after, _ := f.schedd.JobQueries()
		if w.Code != http.StatusOK {
			t.Fatalf("stale=%v: GET /api/v1/dashboard: %d %s", stale, w.Code, w.Body.String())
		}
		var resp DashboardResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.JobsTotal != 1 {
			t.Errorf("stale=%v: %d jobs, want alice's one", stale, resp.JobsTotal)
		}
		walked := after > before
		if walked != stale {
			t.Errorf("stale=%v: the schedd's queue was walked: %v", stale, walked)
		}
		if stale {
			if n := readDecisions(f, "dashboard.counts", "declined", dbmirror.ReasonStale); n != 1 {
				t.Errorf("stale: %d stale declines of dashboard.counts, want 1", n)
			}
			// The walk is the fallback for the declined read, and is
			// counted as a schedd read made for it.
			if n := storeReads(f, "/api/v1/dashboard", "dashboard.counts", storeSchedd); n != 1 {
				t.Errorf("stale: %d schedd reads for dashboard.counts, want 1", n)
			}
			continue
		}
		if n := readDecisions(f, "dashboard.counts", "served", dbmirror.ReasonServed); n != 1 {
			t.Errorf("fresh: %d served dashboard.counts, want 1", n)
		}
		if n := storeReads(f, "/api/v1/dashboard", "dashboard.counts", storeMirror); n != 1 {
			t.Errorf("fresh: %d mirror reads for dashboard.counts, want 1", n)
		}
	}
}

// A schedd read is counted where the schedd is called, by route, whether
// or not the path consults the mirror -- with tracing off as well as on.
// GET /api/v1/jobs/{id} reads the schedd's queue without asking the
// mirror; before, nothing counted that read at all.
func TestScheddReadsAreCountedWhereTheyAreMade(t *testing.T) {
	for _, traced := range []bool{false, true} {
		installSpanRecorder(t, traced)
		f := twoOwnerScheddServer(t)
		w := getTraced(t, f, "/api/v1/jobs/1.0", f.bearer(t, "alice"))
		if w.Code != http.StatusOK {
			t.Fatalf("traced=%v: GET /api/v1/jobs/1.0: %d %s", traced, w.Code, w.Body.String())
		}
		queries, _ := f.schedd.JobQueries()
		if queries == 0 {
			t.Fatalf("traced=%v: the schedd was not asked", traced)
		}
		if n := storeReads(f, "/api/v1/jobs/{id}", readUnrouted, storeSchedd); n != queries {
			t.Errorf("traced=%v: %d unrouted schedd reads counted for /api/v1/jobs/{id}, the schedd answered %d",
				traced, n, queries)
		}
	}
}

// commandSpans is the "cedar.command <name>" spans rec holds.
func commandSpans(spans []sdktrace.ReadOnlySpan, name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.Name() == "cedar.command "+name {
			out = append(out, s)
		}
	}
	return out
}

// A trace says why a read went where it did. A path that never routes
// leaves a schedd read that says the mirror was not consulted; a decline
// leaves the routing span with its reason, and the schedd read that
// followed it names the read and the reason.
func TestRoutingDecisionsAreOnTheTrace(t *testing.T) {
	rec := installSpanRecorder(t, true)

	f := twoOwnerScheddServer(t)
	a := tracedGet(t, f, rec, "/api/v1/jobs/1.0", f.bearer(t, "alice"))
	if a.code != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs/1.0: %d %s", a.code, a.body)
	}
	cmds := commandSpans(a.spans.spans, "QUERY_JOB_ADS_WITH_AUTH")
	cmds = append(cmds, commandSpans(a.spans.spans, "QUERY_JOB_ADS")...)
	if len(cmds) == 0 {
		t.Fatal("no schedd query span")
	}
	for _, c := range cmds {
		if got := attrOf(c, dbmirror.AttrRouteStore).AsString(); got != storeSchedd {
			t.Errorf("%s: store %q, want schedd", c.Name(), got)
		}
		if attrOf(c, dbmirror.AttrRouteConsulted).AsBool() {
			t.Errorf("%s: says routing was consulted, for a path that does not route", c.Name())
		}
		if got := attrOf(c, dbmirror.AttrRouteRead).AsString(); got != readUnrouted {
			t.Errorf("%s: read %q, want %q", c.Name(), got, readUnrouted)
		}
	}

	f = dashboardMirrorFixture(t, true)
	a = tracedGet(t, f, rec, "/api/v1/dashboard", f.bearer(t, "alice"))
	if a.code != http.StatusOK {
		t.Fatalf("GET /api/v1/dashboard: %d %s", a.code, a.body)
	}
	var route sdktrace.ReadOnlySpan
	for _, s := range a.spans.spans {
		if s.Name() == "htcondordb.route" && attrOf(s, dbmirror.AttrRouteRead).AsString() == "dashboard.counts" {
			route = s
		}
	}
	if route == nil {
		t.Fatal("no htcondordb.route span for dashboard.counts")
	}
	for key, want := range map[string]string{
		dbmirror.AttrRouteTable:    "jobs",
		dbmirror.AttrRouteDecision: "declined",
		dbmirror.AttrRouteReason:   string(dbmirror.ReasonStale),
	} {
		if got := attrOf(route, key).AsString(); got != want {
			t.Errorf("routing span %s = %q, want %q", key, got, want)
		}
	}
	walk := commandSpans(a.spans.spans, "QUERY_JOB_ADS")
	walk = append(walk, commandSpans(a.spans.spans, "QUERY_JOB_ADS_WITH_AUTH")...)
	if len(walk) != 1 {
		t.Fatalf("%d schedd queries, want the one walk", len(walk))
	}
	if !attrOf(walk[0], dbmirror.AttrRouteConsulted).AsBool() ||
		attrOf(walk[0], dbmirror.AttrRouteRead).AsString() != "dashboard.counts" ||
		attrOf(walk[0], dbmirror.AttrRouteReason).AsString() != string(dbmirror.ReasonStale) {
		t.Errorf("the walk's span does not name the decline it followed: %v", walk[0].Attributes())
	}
}

// The admin status page reports reads by store, measured, beside the
// routing decisions it already had.
func TestDBMirrorStatusReportsReadsByStore(t *testing.T) {
	f := dashboardMirrorFixture(t, true)
	if w := getTraced(t, f, "/api/v1/dashboard", f.bearer(t, "alice")); w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/dashboard: %d", w.Code)
	}
	if w := getTraced(t, f, "/api/v1/jobs/1.0", f.bearer(t, "alice")); w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs/1.0: %d", w.Code)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/dbmirror/status", nil)
	f.session(t, "root", "condor-admins")(req)
	f.s.handleDBMirrorStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	var resp dbMirrorStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	rows := map[string]storeReadCount{}
	for _, row := range resp.Reads {
		rows[row.Route+" "+row.Read] = row
	}
	if row := rows["/api/v1/dashboard dashboard.counts"]; row.Schedd != 1 || row.Mirror != 0 {
		t.Errorf("dashboard.counts row = %+v, want one schedd read", row)
	}
	if row := rows["/api/v1/jobs/{id} unrouted"]; row.Schedd < 1 {
		t.Errorf("unrouted job read row = %+v, want a schedd read", row)
	}
	if resp.ScheddReadsTotal < 2 || resp.DeclinedTotal < 1 {
		t.Errorf("schedd_reads_total %d declined_total %d", resp.ScheddReadsTotal, resp.DeclinedTotal)
	}
}
