package httpserver

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/runtimeest"
	"github.com/htcondor/golang-htcondor/webapi/vscode"
)

// The app list and the terminal list read the caller's queue through
// readQueue: from a fresh htcondordb mirror the schedd has accepted the
// caller for, else from the schedd, with the same constraint either way.

// queueListAds are alice's and bob's apps and terminals, besides the plain
// jobs 1.0 (alice) and 2.0 (bob) twoOwnerScheddServer holds.
func queueListAds() []*classad.ClassAd {
	app := func(cluster int, owner, id string, status int) *classad.ClassAd {
		ad := fakeschedd.JobAd(cluster, 0, owner, status)
		ad.InsertAttrString(vscode.AppAttr, vscode.AppAttrValue)
		ad.InsertAttrString("JobBatchName", vscode.BatchName(id))
		ad.InsertAttr("QDate", int64(1700000000+cluster))
		return ad
	}
	term := func(cluster int, owner string, status int) *classad.ClassAd {
		ad := fakeschedd.JobAd(cluster, 0, owner, status)
		ad.InsertAttrString("JobBatchName", interactive.BatchPrefix+owner)
		ad.InsertAttr("QDate", int64(1700000000+cluster))
		if status == 2 {
			ad.InsertAttr("JobCurrentStartExecutingDate", int64(1700000100+cluster))
		}
		return ad
	}
	return []*classad.ClassAd{
		app(300, "alice", "a1", 2), app(301, "alice", "a2", 1), app(302, "bob", "b1", 2),
		term(310, "alice", 2), term(311, "bob", 1),
	}
}

// queueListFixture is twoOwnerScheddServer with queueListAds in its
// schedd, and, when mirror is set, every job the schedd holds in an
// htcondordb mirror as well, the mirror's reads of its tables counted by
// the returned gate.
func queueListFixture(t *testing.T, mirror *batchMirror) (*twoOwnerFixture, *tableGate) {
	t.Helper()
	f := twoOwnerScheddServer(t)
	ads := queueListAds()
	f.schedd.AddJobs(ads...)
	g := newTableGate()
	if mirror != nil {
		opts := *mirror
		if opts.wrap == nil {
			opts.wrap = g.wrap
		}
		all := append([]*classad.ClassAd{fakeschedd.JobAd(1, 0, "alice", 1), fakeschedd.JobAd(2, 0, "bob", 1)}, ads...)
		withBatchMirror(t, f, all, nil, opts)
	}
	return f, g
}

// queueListPaths are the routed list endpoints, with the key their
// answer lists under.
var queueListPaths = []struct{ path, key, scheddSpan string }{
	{"/api/v1/apps", "apps", "schedd.query_apps"},
	{"/api/v1/interactive/terminal", "terminals", "schedd.query_terminals"},
}

// listedIDs is the job ids an answer lists under key, sorted: two stores
// need not return a queue in the same order, and neither listing sorts.
func listedIDs(t *testing.T, a batchAnswer, key string) []string {
	t.Helper()
	m, ok := a.value.(map[string]any)
	if !ok {
		t.Fatalf("answer %d %s is not an object", a.code, a.body)
	}
	list, _ := m[key].([]any)
	ids := make([]string, 0, len(list))
	for _, v := range list {
		item, _ := v.(map[string]any)
		id, _ := item["job_id"].(string)
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// sortedAnswer is a's value with the list under key in job id order.
func sortedAnswer(a batchAnswer, key string) any {
	m, ok := a.value.(map[string]any)
	if !ok {
		return a.value
	}
	list, _ := m[key].([]any)
	list = slices.Clone(list)
	slices.SortFunc(list, func(x, y any) int {
		xi, _ := x.(map[string]any)
		yi, _ := y.(map[string]any)
		xs, _ := xi["job_id"].(string)
		ys, _ := yi["job_id"].(string)
		return cmp.Compare(xs, ys)
	})
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	out[key] = list
	return out
}

// wantListed is what alice and bob each see in the two lists.
var wantListed = map[string]map[string][]string{
	"apps":      {"alice": {"300.0", "301.0"}, "bob": {"302.0"}},
	"terminals": {"alice": {"310.0"}, "bob": {"311.0"}},
}

// A fresh mirror answers both lists, as wire rows, and the schedd's queue
// is not read; the answers are the schedd's own, and each caller sees
// their own jobs only, though the mirror holds everyone's.
func TestQueueListsFromAFreshMirror(t *testing.T) {
	rec := installSpanRecorder(t, true)
	want, _ := queueListFixture(t, nil)
	got, g := queueListFixture(t, &batchMirror{})
	for _, who := range []string{"alice", "bob"} {
		wantAuth, gotAuth := want.bearer(t, who), got.bearer(t, who)
		for _, p := range queueListPaths {
			w := tracedGet(t, want, rec, p.path, wantAuth)
			before, _ := got.schedd.JobQueries()
			reads := g.count("jobs")
			a := tracedGet(t, got, rec, p.path, gotAuth)
			after, _ := got.schedd.JobQueries()
			if a.code != http.StatusOK || w.code != http.StatusOK {
				t.Fatalf("%s GET %s: %d %s (schedd alone: %d %s)", who, p.path, a.code, a.body, w.code, w.body)
			}
			if after != before {
				t.Errorf("%s GET %s: the schedd's queue was read %d times", who, p.path, after-before)
			}
			if n := g.count("jobs") - reads; n != 1 {
				t.Errorf("%s GET %s: %d reads of the mirror's queue, want 1", who, p.path, n)
			}
			if n := a.spans.count("dbrpc.client QueryRawWireRefs", "jobs"); n != 1 {
				t.Errorf("%s GET %s: %d wire reads of the mirror's queue, want 1", who, p.path, n)
			}
			if n := a.spans.count(p.scheddSpan, ""); n != 0 {
				t.Errorf("%s GET %s: %d %s spans", who, p.path, n, p.scheddSpan)
			}
			if ids := listedIDs(t, a, p.key); !slices.Equal(ids, wantListed[p.key][who]) {
				t.Errorf("%s GET %s from the mirror listed %v, want %v", who, p.path, ids, wantListed[p.key][who])
			}
			if !sameAnswer(sortedAnswer(a, p.key), sortedAnswer(w, p.key)) {
				t.Errorf("%s GET %s:\n with the mirror: %s\n schedd alone:    %s", who, p.path, a.body, w.body)
			}
		}
	}
}

// A mirror whose queue may not answer -- stale, failing, or a caller the
// schedd has not accepted for reading -- leaves both lists to the schedd,
// with the same answers as the schedd alone, and no error.
func TestQueueListsFallBackToTheSchedd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mirror  batchMirror
		session bool
		// tried says the mirror's queue is asked, and fails.
		tried bool
	}{
		{name: "stale", mirror: batchMirror{staleQueue: true}},
		{name: "unreadable", mirror: batchMirror{noQueue: true}, tried: true},
		{name: "caller not accepted by the schedd", session: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := installSpanRecorder(t, true)
			want, _ := queueListFixture(t, nil)
			got, g := queueListFixture(t, &tc.mirror)
			if tc.session {
				// As mirrorReadVerified records a caller the schedd refused
				// at READ.
				for _, who := range []string{"alice", "bob"} {
					got.s.mirrorReaders.put(who, "", time.Hour)
				}
			}
			for _, who := range []string{"alice", "bob"} {
				wantAuth, gotAuth := want.bearer(t, who), got.bearer(t, who)
				if tc.session {
					wantAuth, gotAuth = want.session(t, who), got.session(t, who)
				}
				for _, p := range queueListPaths {
					w := tracedGet(t, want, rec, p.path, wantAuth)
					before, _ := got.schedd.JobQueries()
					a := tracedGet(t, got, rec, p.path, gotAuth)
					after, _ := got.schedd.JobQueries()
					if a.code != http.StatusOK {
						t.Fatalf("%s GET %s: %d %s", who, p.path, a.code, a.body)
					}
					if after-before != 1 || a.spans.count(p.scheddSpan, "") != 1 {
						t.Errorf("%s GET %s: %d schedd queue reads, %d %s spans; want 1 of each",
							who, p.path, after-before, a.spans.count(p.scheddSpan, ""), p.scheddSpan)
					}
					if n := a.spans.queueReadsFromMirror(); (n > 0) != tc.tried {
						t.Errorf("%s GET %s: %d reads of the mirror's queue, want them %v", who, p.path, n, tc.tried)
					}
					if ids := listedIDs(t, a, p.key); !slices.Equal(ids, wantListed[p.key][who]) {
						t.Errorf("%s GET %s listed %v, want %v", who, p.path, ids, wantListed[p.key][who])
					}
					if !sameAnswer(sortedAnswer(a, p.key), sortedAnswer(w, p.key)) {
						t.Errorf("%s GET %s:\n with the mirror: %s\n schedd alone:    %s", who, p.path, a.body, w.body)
					}
				}
			}
			if !tc.tried && g.count("jobs") != 0 {
				t.Errorf("the mirror's queue was read %d times", g.count("jobs"))
			}
		})
	}
}

// The mirror's read is confined to the caller by the constraint alone, so
// a job of bob's only the mirror holds -- the schedd has not got it to
// answer for -- still never reaches alice; her own such job does.
func TestQueueListsMirrorNeverWidens(t *testing.T) {
	f, m := mirrorFixture(t, fakemirror.Options{})
	for _, ad := range queueListAds() {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		m.Put(t, "jobs", fmt.Sprintf("%d.0", c), ad.MarshalOld())
	}
	alice := f.bearer(t, "alice")
	rec := installSpanRecorder(t, false)
	for _, p := range queueListPaths {
		before, _ := f.schedd.JobQueries()
		a := tracedGet(t, f, rec, p.path, alice)
		if after, _ := f.schedd.JobQueries(); after != before {
			t.Fatalf("GET %s was answered by the schedd", p.path)
		}
		if ids := listedIDs(t, a, p.key); !slices.Equal(ids, wantListed[p.key]["alice"]) {
			t.Errorf("alice GET %s from the mirror listed %v, want only her own %v", p.path, ids, wantListed[p.key]["alice"])
		}
	}
}

// The runtime estimate reads its job as lookupJob does: a job the fresh
// mirror holds is answered without the schedd's queue, one only the
// schedd holds is still found there, and someone else's is not found in
// either.
func TestRuntimeEstimateReadsTheMirrorFirst(t *testing.T) {
	g := newTableGate()
	f, _ := lookupMirrorFixture(t, g, fakemirror.Options{})
	f.s.runtimeEst = runtimeest.New(runtimeest.Config{})
	alice, bob := f.bearer(t, "alice"), f.bearer(t, "bob")
	for _, c := range []struct {
		path    string
		auth    func(*http.Request)
		code    int
		schedd  bool
		minRead int
	}{
		{"/api/v1/jobs/400.0/runtime-estimate", alice, http.StatusOK, false, 1},
		{"/api/v1/jobs/1.0/runtime-estimate", alice, http.StatusOK, true, 1},
		{"/api/v1/jobs/400.0/runtime-estimate", bob, http.StatusNotFound, true, 1},
	} {
		before, _ := f.schedd.JobQueries()
		reads := g.count("jobs")
		w := f.do(t, http.MethodGet, c.path, "", c.auth)
		after, _ := f.schedd.JobQueries()
		if w.Code != c.code {
			t.Errorf("GET %s: %d %s, want %d", c.path, w.Code, w.Body.String(), c.code)
		}
		if (after > before) != c.schedd {
			t.Errorf("GET %s: %d schedd queue reads, want them %v", c.path, after-before, c.schedd)
		}
		if g.count("jobs")-reads < c.minRead {
			t.Errorf("GET %s: the mirror's queue was not read", c.path)
		}
	}
}
