package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
)

// GET /api/v1/jobs/epochs and /jobs/transfers read the mirror's
// epoch_history when the gate allows, and give the schedd's answer.

// epochRecord is one record of a JOB_EPOCH_HISTORY file.
func epochRecord(t *testing.T, cluster int, owner, kind string, run int, written int64) *classad.ClassAd {
	t.Helper()
	ad, err := classad.ParseOld(fmt.Sprintf(`ClusterId = %d
ProcId = 0
Owner = %q
EpochAdType = %q
RunInstanceID = %d
EpochWriteDate = %d
JobCurrentStartDate = %d
RequestMemory = %d
MemoryUsage = %d
TransferInputSizeMB = %d
Marker = "%s-%d-%s-%d"`, cluster, owner, kind, run, written, written-60, 1024*(run+1), 512*(run+1), run+1,
		owner, cluster, kind, run))
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// epochFixtureStart is when the fixture's first record was written. It
// is fixed for the run so that two fixtures built in one test -- one
// served by the schedd, one by the mirror -- hold the same timestamps
// even when building them crosses a second boundary.
var epochFixtureStart = time.Now().Unix() - 3600

// epochFixtureRecords are alice's and bob's records, in the order the
// schedd wrote them: run attempts, their spawn records, and transfers.
func epochFixtureRecords(t *testing.T) []*classad.ClassAd {
	t.Helper()
	at := epochFixtureStart
	var out []*classad.ClassAd
	add := func(cluster int, owner, kind string, run int) {
		at += 10
		out = append(out, epochRecord(t, cluster, owner, kind, run, at))
	}
	add(100, "alice", "SPAWN", 0)
	add(100, "alice", "INPUT", 0)
	add(200, "bob", "EPOCH", 0)
	add(100, "alice", "EPOCH", 0)
	add(100, "alice", "SPAWN", 1)
	add(200, "bob", "INPUT", 0)
	add(100, "alice", "OUTPUT", 1)
	add(100, "alice", "EPOCH", 1)
	add(101, "alice", "CHECKPOINT", 0)
	add(101, "alice", "EPOCH", 0)
	add(200, "bob", "EPOCH", 1)
	return out
}

// epochFixture is twoOwnerScheddServer whose schedd also holds
// epochFixtureRecords; with mirror set, they are in an htcondordb mirror's
// epoch_history as well, appended in the same order, and reads route to it.
func epochFixture(t *testing.T, mirror bool, opts fakemirror.Options) *twoOwnerFixture {
	t.Helper()
	f := twoOwnerScheddServer(t)
	recs := epochFixtureRecords(t)
	f.schedd.AddEpochs(recs...)
	if !mirror {
		return f
	}
	m := fakemirror.StartWith(t, f.keyFile, "test.domain", opts)
	m.CreateTable(t, "jobs")
	for _, ad := range recs {
		m.Append(t, epochTable, ad.MarshalOld())
	}
	loc := dbmirror.NewLocatorWithOptions(htcondor.NewCollector(testnet.HangUpSinful(t)), config.NewEmpty(), dbmirror.Options{Address: m.Addr()})
	loc.SetTokenSource(f.s.mirrorTokenSource())
	f.s.dbMirror = loc
	warmMirrorPool(t, loc, 1)
	return f
}

// epochAnswer is one GET: its status, its ads, and its source.
type epochAnswer struct {
	code   int
	body   string
	ads    []any
	source string
}

func getEpochs(t *testing.T, f *twoOwnerFixture, path string, auth func(*http.Request)) epochAnswer {
	t.Helper()
	w := getTraced(t, f, path, auth)
	a := epochAnswer{code: w.Code, body: w.Body.String()}
	if w.Code != http.StatusOK {
		return a
	}
	var resp struct {
		Ads    []any  `json:"ads"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("GET %s: decoding %s: %v", path, a.body, err)
	}
	a.ads, a.source = resp.Ads, resp.Source
	return a
}

// markers is the Marker of each ad, in order.
func markers(ads []any) []string {
	out := make([]string, 0, len(ads))
	for _, a := range ads {
		m, _ := a.(map[string]any)
		s, _ := m["Marker"].(string)
		out = append(out, s)
	}
	return out
}

// epochPaths are the reads compared, each confined to the fixture's
// clusters. The projection names Marker, so every answer says which
// records it holds.
var epochPaths = []string{
	"/api/v1/jobs/epochs?constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/epochs?stream_results=false&constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/epochs?projection=*&constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/epochs?stream_results=false&limit=4&projection=ClusterId,ProcId,RunInstanceID,RequestMemory,MemoryUsage,EpochWriteDate,Marker&constraint=" +
		url.QueryEscape("ClusterId == 100 && ProcId == 0"),
	"/api/v1/jobs/epochs?limit=1&projection=Marker,EpochAdType&constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/epochs?before_cluster=101&projection=Marker&constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/transfers?projection=*&constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/transfers?transfer_types=input,checkpoint&projection=Marker,EpochAdType&constraint=" + url.QueryEscape("ClusterId >= 100"),
	"/api/v1/jobs/epochs?owned_by_me=false&projection=Marker&constraint=" + url.QueryEscape("ClusterId >= 100"),
}

// A fresh mirror answers every read, the schedd is not asked, and the
// ads are the schedd's own -- the same records, in the same order, with
// the same attributes -- for an owner and for an administrator.
func TestEpochsFromAFreshMirrorAreTheSchedds(t *testing.T) {
	t.Parallel()
	want := epochFixture(t, false, fakemirror.Options{})
	got := epochFixture(t, true, fakemirror.Options{})
	callers := []struct {
		name      string
		want, got func(*http.Request)
	}{
		{"alice", want.bearer(t, "alice"), got.bearer(t, "alice")},
		{"root", want.session(t, "root", "condor-admins"), got.session(t, "root", "condor-admins")},
	}
	for _, c := range callers {
		for _, path := range epochPaths {
			w := getEpochs(t, want, path, c.want)
			before, _ := got.schedd.HistoryQueries()
			g := getEpochs(t, got, path, c.got)
			after, _ := got.schedd.HistoryQueries()
			if w.code != http.StatusOK || g.code != http.StatusOK {
				t.Fatalf("%s %s: schedd %d %s, mirror %d %s", c.name, path, w.code, w.body, g.code, g.body)
			}
			if g.source != "htcondordb" {
				t.Errorf("%s %s: answered by %q, want the mirror", c.name, path, g.source)
			}
			if before != after {
				t.Errorf("%s %s: the schedd's epoch history was read", c.name, path)
			}
			if len(w.ads) == 0 {
				t.Errorf("%s %s: the schedd answered nothing; the comparison is empty", c.name, path)
			}
			if !reflect.DeepEqual(w.ads, g.ads) {
				t.Errorf("%s %s:\n schedd %v\n mirror %v", c.name, path, markers(w.ads), markers(g.ads))
			}
		}
	}
}

// A caller confined to their own records sees none of anyone else's
// from the mirror, though the mirror holds them, whatever the constraint
// asks for; an administrator sees both owners'.
func TestEpochsFromTheMirrorAreConfined(t *testing.T) {
	t.Parallel()
	f := epochFixture(t, true, fakemirror.Options{})
	for _, c := range []string{"ClusterId >= 100", "Owner == \"bob\"", "true) || (true"} {
		path := "/api/v1/jobs/epochs?owned_by_me=false&projection=Marker,Owner&constraint=" + url.QueryEscape(c)
		a := getEpochs(t, f, path, f.bearer(t, "alice"))
		if a.code != http.StatusOK {
			// A constraint that cannot be confined is refused, never widened.
			if a.code == http.StatusBadRequest {
				continue
			}
			t.Fatalf("%s: %d %s", path, a.code, a.body)
		}
		for _, ad := range a.ads {
			if m, _ := ad.(map[string]any); m["Owner"] != "alice" {
				t.Errorf("%s: alice was answered %v", c, m)
			}
		}
	}
	a := getEpochs(t, f, epochPaths[len(epochPaths)-1], f.session(t, "root", "condor-admins"))
	owners := map[any]bool{}
	for _, m := range markers(a.ads) {
		owners[m[:3]] = true
	}
	if a.source != "htcondordb" || !owners["ali"] || !owners["bob"] {
		t.Errorf("an administrator asking for everyone got %v from %q", markers(a.ads), a.source)
	}
}

// What the mirror cannot answer -- its epoch history is behind, the read
// needs the schedd's scan semantics or more records than the mirror
// returns, or the schedd has not accepted the caller -- is the schedd's.
func TestEpochsFallBackToTheSchedd(t *testing.T) {
	t.Parallel()
	base := "/api/v1/jobs/epochs?projection=Marker&constraint=" + url.QueryEscape("ClusterId >= 100")
	for _, c := range []struct {
		name   string
		opts   fakemirror.Options
		path   string
		reason dbmirror.Reason
	}{
		{"stale", fakemirror.Options{EpochStale: true}, base, dbmirror.ReasonStale},
		{"unlimited", fakemirror.Options{}, base + "&limit=*", dbmirror.ReasonUnsupportedQuery},
		{"since", fakemirror.Options{}, base + "&since=" + url.QueryEscape("ClusterId == 100"), dbmirror.ReasonUnsupportedQuery},
		{"scan_limit", fakemirror.Options{}, base + "&scan_limit=100", dbmirror.ReasonUnsupportedQuery},
		{"forward", fakemirror.Options{}, base + "&backwards=false", dbmirror.ReasonUnsupportedQuery},
	} {
		f := epochFixture(t, true, c.opts)
		before, _ := f.schedd.HistoryQueries()
		a := getEpochs(t, f, c.path, f.bearer(t, "alice"))
		after, _ := f.schedd.HistoryQueries()
		if a.code != http.StatusOK || a.source == "htcondordb" || after == before {
			t.Errorf("%s: %d from %q, schedd reads %d -> %d; want the schedd's answer", c.name, a.code, a.source, before, after)
		}
		if n := readDecisions(f, "jobs.epochs", "declined", c.reason); n != 1 {
			t.Errorf("%s: %d %s declines of jobs.epochs, want 1", c.name, n, c.reason)
		}
	}

	// The schedd refuses this caller at READ: the mirror does not answer
	// for them.
	f := epochFixture(t, true, fakemirror.Options{})
	f.schedd.RefuseRead(true)
	defer f.schedd.RefuseRead(false)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, base, nil)
	withSession(t, f.s, req, "mallory")
	w := httptest.NewRecorder()
	f.s.withTracing(f.s.Handler).ServeHTTP(w, req)
	if w.Code == http.StatusOK {
		var resp struct {
			Source string `json:"source"`
			Ads    []any  `json:"ads"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp.Source == "htcondordb" || len(resp.Ads) > 0 {
			t.Errorf("a caller the schedd refuses at READ was answered %d ads from %q", len(resp.Ads), resp.Source)
		}
	}
	if n := readDecisions(f, "jobs.epochs", "declined", dbmirror.ReasonNoOwnerScope); n != 1 {
		t.Errorf("%d no_owner_scope declines of jobs.epochs, want 1", n)
	}
}
