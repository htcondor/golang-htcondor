package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

// The DAG page's node reads, the archived match analysis and the chat's
// archive tool read the htcondordb mirror first (readQueue, readHistory,
// mirrorJob) and the schedd when the mirror may not answer, with the same
// constraint either way. The fake schedd applies no owner filter, so
// whatever either store returns is what the constraint admits.

// dagNodeAd is one of DAG dag's node jobs.
func dagNodeAd(cluster int, owner string, dag int, node string, status int, entered int64) *classad.ClassAd {
	ad := fakeschedd.JobAd(cluster, 0, owner, status)
	ad.InsertAttr("DAGManJobId", int64(dag))
	ad.InsertAttrString("DAGNodeName", node)
	if status == 4 {
		ad.InsertAttr("ExitCode", int64(0))
		ad.InsertAttrBool("ExitBySignal", false)
		ad.InsertAttr("EnteredHistoryTime", entered)
		ad.InsertAttr("CompletionDate", entered)
	}
	return ad
}

// dagHistoryAds and dagQueueAds are alice's DAG 700: nodes A and B
// finished, C running; and bob's jobs naming the same DAG id, which
// alice must never see, besides his own DAG 800.
func dagHistoryAds(now int64) []*classad.ClassAd {
	return []*classad.ClassAd{
		dagNodeAd(701, "alice", 700, "A", 4, now-300),
		dagNodeAd(702, "alice", 700, "B", 4, now-200),
		dagNodeAd(703, "bob", 700, "X", 4, now-100),
		dagNodeAd(801, "bob", 800, "A", 4, now-100),
	}
}

func dagQueueAds() []*classad.ClassAd {
	return []*classad.ClassAd{
		dagNodeAd(704, "alice", 700, "C", 2, 0),
		dagNodeAd(705, "bob", 700, "Y", 2, 0),
	}
}

// historyFixture is twoOwnerScheddServer with the DAG jobs in its
// schedd, and, when mirror is set, the same jobs and every history
// record the schedd holds in an htcondordb mirror as well, the mirror's
// reads of its tables counted by the returned gate.
func historyFixture(t *testing.T, mirror *fakemirror.Options) (*twoOwnerFixture, *tableGate) {
	t.Helper()
	now := time.Now().Unix()
	g := newTableGate()
	var f *twoOwnerFixture
	var m *fakemirror.Mirror
	if mirror != nil {
		opts := *mirror
		opts.WrapConn = g.wrap
		f, m = mirrorFixture(t, opts)
	} else {
		f = twoOwnerScheddServer(t)
	}
	hist := append(dagHistoryAds(now), fakeschedd.JobAd(11, 0, "alice", 4), fakeschedd.JobAd(12, 0, "bob", 4))
	for _, ad := range hist[len(hist)-2:] {
		ad.InsertAttr("EnteredHistoryTime", now-1000)
		ad.InsertAttrBool("Requirements", true)
	}
	f.schedd.AddHistory(hist[:len(hist)-2]...)
	f.schedd.AddJobs(dagQueueAds()...)
	if m != nil {
		for _, ad := range dagQueueAds() {
			c, _ := ad.EvaluateAttrInt("ClusterId")
			m.Put(t, "jobs", fmt.Sprintf("%d.0", c), ad.MarshalOld())
		}
		for _, ad := range hist {
			m.Append(t, "history", ad.MarshalOld())
		}
	}
	return f, g
}

// authed is the authenticated context and request a handler would have
// for the caller auth adds.
func authed(t *testing.T, f *twoOwnerFixture, auth func(*http.Request)) (context.Context, *http.Request) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/jobs/700.0/dag", nil)
	auth(req)
	actx, _, err := f.s.requireAuthentication(req)
	if err != nil {
		t.Fatalf("authenticating: %v", err)
	}
	return actx, req
}

// dagStates runs both DAG node reads for DAG 700 and returns the states
// they found, by node, and how many schedd queue and history reads they
// made.
func dagStates(t *testing.T, f *twoOwnerFixture, auth func(*http.Request)) (map[string]dagNodeState, int, int) {
	t.Helper()
	ctx, req := authed(t, f, auth)
	q0, _ := f.schedd.JobQueries()
	h0, _ := f.schedd.HistoryQueries()
	out := map[string]dagNodeState{}
	if _, err := f.s.dagQueueStates(ctx, req, 700, out); err != nil {
		t.Fatalf("dagQueueStates: %v", err)
	}
	if _, _, err := f.s.dagArchiveStates(ctx, req, 700, 3, out); err != nil {
		t.Fatalf("dagArchiveStates: %v", err)
	}
	q1, _ := f.schedd.JobQueries()
	h1, _ := f.schedd.HistoryQueries()
	return out, q1 - q0, h1 - h0
}

// nodeStates is the comparable part of a dagStates answer.
func nodeStates(m map[string]dagNodeState) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		code := ""
		if v.exitCode != nil {
			code = strconv.Itoa(*v.exitCode)
		}
		out[k] = v.state + "|" + v.jobID + "|" + v.source + "|" + code
	}
	return out
}

var wantDagNodes = []string{"a", "b", "c"}

func TestDagNodeStatesReadAFreshMirror(t *testing.T) {
	t.Parallel()
	want, _ := historyFixture(t, nil)
	got, g := historyFixture(t, &fakemirror.Options{})

	w, _, _ := dagStates(t, want, want.bearer(t, "alice"))
	jobs, hist := g.count("jobs"), g.count("history")
	a, queueReads, historyReads := dagStates(t, got, got.bearer(t, "alice"))
	if queueReads != 0 || historyReads != 0 {
		t.Errorf("the schedd was asked %d queue and %d history reads; want none", queueReads, historyReads)
	}
	if g.count("jobs") == jobs || g.count("history") == hist {
		t.Errorf("mirror reads: jobs %d, history %d; want both tables read", g.count("jobs")-jobs, g.count("history")-hist)
	}
	if keys := slices.Sorted(maps.Keys(a)); !slices.Equal(keys, wantDagNodes) {
		t.Errorf("alice's DAG nodes from the mirror: %v, want %v (bob's jobs naming her DAG id must not appear)", keys, wantDagNodes)
	}
	if !maps.Equal(nodeStates(a), nodeStates(w)) {
		t.Errorf("node states differ:\n with the mirror: %v\n schedd alone:    %v", nodeStates(a), nodeStates(w))
	}
}

func TestDagNodeStatesFallBackToTheSchedd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		mirror  fakemirror.Options
		session bool
		// queue and history are the schedd reads expected.
		queue, history int
	}{
		{name: "stale queue", mirror: fakemirror.Options{QueueStale: true}, queue: 1},
		{name: "stale history", mirror: fakemirror.Options{HistoryStale: true}, history: 1},
		{name: "caller not accepted by the schedd", session: true, queue: 1, history: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, _ := historyFixture(t, nil)
			got, _ := historyFixture(t, &tc.mirror)
			wantAuth, gotAuth := want.bearer(t, "alice"), got.bearer(t, "alice")
			if tc.session {
				got.s.mirrorReaders.put("alice", "", time.Hour)
				wantAuth, gotAuth = want.session(t, "alice"), got.session(t, "alice")
			}
			w, _, _ := dagStates(t, want, wantAuth)
			a, queueReads, historyReads := dagStates(t, got, gotAuth)
			if queueReads != tc.queue || historyReads != tc.history {
				t.Errorf("schedd reads: %d queue, %d history; want %d, %d", queueReads, historyReads, tc.queue, tc.history)
			}
			if tc.queue > 0 {
				if _, c := got.schedd.JobQueries(); !strings.Contains(c, `Owner == "alice"`) {
					t.Errorf("the schedd's queue read sent %q, want it confined to alice", c)
				}
			}
			if tc.history > 0 {
				if _, c := got.schedd.HistoryQueries(); !strings.Contains(c, `Owner == "alice"`) {
					t.Errorf("the schedd's history read sent %q, want it confined to alice", c)
				}
			}
			if keys := slices.Sorted(maps.Keys(a)); !slices.Equal(keys, wantDagNodes) {
				t.Errorf("alice's DAG nodes: %v, want %v", keys, wantDagNodes)
			}
			if !maps.Equal(nodeStates(a), nodeStates(w)) {
				t.Errorf("node states differ:\n with the mirror: %v\n schedd alone:    %v", nodeStates(a), nodeStates(w))
			}
		})
	}
}

// chatArchive runs query_jobs_archive on the archive page and returns the owners it listed,
// sorted, and how many schedd history reads it made.
func chatArchive(t *testing.T, f *twoOwnerFixture, auth func(*http.Request), scope, args string) ([]string, int) {
	t.Helper()
	h0, _ := f.schedd.HistoryQueries()
	out, err := runChatTool(t, f, auth, "archive", scope, "query_jobs_archive", args)
	if err != nil {
		t.Fatalf("query_jobs_archive: %v", err)
	}
	h1, _ := f.schedd.HistoryQueries()
	var resp struct {
		Jobs   []map[string]any `json:"jobs"`
		Source string           `json:"source"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("query_jobs_archive returned %s: %v", out, err)
	}
	if want := map[bool]string{true: fromSchedd, false: fromMirror}[h1 > h0]; resp.Source != want {
		t.Errorf("query_jobs_archive says it was answered by %q; the schedd was read: %v", resp.Source, h1 > h0)
	}
	var owners []string
	for _, j := range resp.Jobs {
		owner, _ := j["owner"].(string)
		owners = append(owners, owner)
	}
	slices.Sort(owners)
	return owners, h1 - h0
}

func TestChatArchiveToolReadsTheMirrorFirst(t *testing.T) {
	t.Parallel()
	f, g := historyFixture(t, &fakemirror.Options{})
	alice := f.session(t, "alice")

	before := g.count("history")
	owners, scheddReads := chatArchive(t, f, alice, "", `{}`)
	if scheddReads != 0 {
		t.Errorf("alice's archive query: %d schedd history reads, want none", scheddReads)
	}
	if g.count("history") == before {
		t.Error("alice's archive query did not read the mirror's history")
	}
	if want := []string{"alice", "alice", "alice"}; !slices.Equal(owners, want) {
		t.Errorf("alice's archive query listed owners %v, want only her own %v", owners, want)
	}

	// An administrator's everyone view is every user's, from the mirror too.
	owners, scheddReads = chatArchive(t, f, f.session(t, "root", "condor-admins"), "everyone", `{}`)
	if scheddReads != 0 || len(owners) != 6 {
		t.Errorf("admin everyone: owners %v with %d schedd reads; want all 6 from the mirror", owners, scheddReads)
	}

	// A scan_limit asks about the schedd's walk, so it goes there.
	owners, scheddReads = chatArchive(t, f, alice, "", `{"scan_limit": 50}`)
	if scheddReads != 1 {
		t.Errorf("alice's archive query with a scan_limit: %d schedd history reads, want 1", scheddReads)
	}
	if _, c := f.schedd.HistoryQueries(); !strings.Contains(c, `Owner == "alice"`) {
		t.Errorf("the schedd's history read sent %q, want it confined to alice", c)
	}
	for _, o := range owners {
		if o != "alice" {
			t.Errorf("alice's archive query from the schedd listed %q's record", o)
		}
	}
}

func TestChatArchiveToolFallsBackToTheSchedd(t *testing.T) {
	t.Parallel()
	f, _ := historyFixture(t, &fakemirror.Options{HistoryStale: true})
	owners, scheddReads := chatArchive(t, f, f.session(t, "alice"), "", `{}`)
	if scheddReads != 1 {
		t.Errorf("stale history: %d schedd history reads, want 1", scheddReads)
	}
	for _, o := range owners {
		if o != "alice" {
			t.Errorf("alice's archive query listed %q's record", o)
		}
	}
}

// matchAnalysisFixture is historyFixture with a collector, so the
// match-analysis endpoint has slots to analyze against.
func matchAnalysisFixture(t *testing.T, mirror *fakemirror.Options) *twoOwnerFixture {
	t.Helper()
	f, _ := historyFixture(t, mirror)
	slot := classad.New()
	slot.InsertAttrString("MyType", "Machine")
	slot.InsertAttrString("Name", "slot1@ep")
	slot.InsertAttrBool("Requirements", true)
	f.schedd.AddStartds(slot)
	f.s.collector = htcondor.NewCollector(f.schedd.Addr())
	return f
}

func TestArchivedMatchAnalysisReadsTheMirrorFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mirror *fakemirror.Options
		// schedd is whether the schedd's history is read.
		schedd bool
	}{
		{name: "fresh mirror", mirror: &fakemirror.Options{}},
		{name: "no mirror", schedd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := matchAnalysisFixture(t, tc.mirror)
			alice, bob := f.bearer(t, "alice"), f.bearer(t, "bob")

			h0, _ := f.schedd.HistoryQueries()
			w := f.do(t, http.MethodGet, "/api/v1/jobs/11.0/match-analysis?source=archive", "", alice)
			h1, _ := f.schedd.HistoryQueries()
			if w.Code != http.StatusOK {
				t.Fatalf("alice's archived job: status %d: %s", w.Code, w.Body.String())
			}
			if read := h1 > h0; read != tc.schedd {
				t.Errorf("schedd history read: %v, want %v", read, tc.schedd)
			}

			if w := f.do(t, http.MethodGet, "/api/v1/jobs/11.0/match-analysis?source=archive", "", bob); w.Code != http.StatusNotFound {
				t.Errorf("bob analyzing alice's archived job: status %d, want 404: %s", w.Code, w.Body.String())
			}
			if _, c := f.schedd.HistoryQueries(); !strings.Contains(c, `Owner == "bob"`) {
				t.Errorf("bob's miss went to the schedd with %q, want it confined to bob", c)
			}
		})
	}
}
