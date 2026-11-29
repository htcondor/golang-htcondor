package httpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/dbrpc"

	"github.com/htcondor/golang-htcondor/webapi/batches"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/runtimeest"
	"github.com/htcondor/golang-htcondor/webapi/utilization"
)

// The wire-row read replaces the text projection for the history reads that
// evaluate what they get. These tests hold the two to the same answer on one
// archive: the same rows in the same order, the same attributes with the
// same expressions, and the same estimates and utilization figures computed
// from them.
//
// The corpus is built to make the two disagree if they can. Requests and
// usage are expressions over sibling attributes, one of them outside both
// projections (so the closure matters),
// strings carry quotes, backslashes and non-ASCII, there are reals,
// undefined and error literals, a nested ad and removed jobs.

const wireDiffBase = 1700000000

func wireDiffRecord(i int) string {
	status := 4
	if i%7 == 3 {
		status = 3
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("ClusterId = %d", 1000+i)
	w("ProcId = %d", i%2)
	w("Owner = %q", fmt.Sprintf("u%d", i%3))
	w("GlobalJobId = \"ap#%d.%d#%d\"", 1000+i, i%2, wireDiffBase)
	w("Cmd = \"/home/u%d/bin/sim%d\"", i%3, i%4)
	w("Iwd = \"/home/u%d/run %d\"", i%3, i%5)
	if i%2 == 0 {
		// An expression over an attribute neither read projects: only the
		// closure brings BatchTag along.
		w("BatchTag = \"t%d\"", i%4)
		w("JobBatchName = strcat(\"batch-\", BatchTag)")
	} else {
		w("JobBatchName = \"batch-%d\"", i%4)
	}
	w("JobUniverse = 5")
	w("JobStatus = %d", status)
	w("ExitCode = %d", i%9/8)
	w("ExitBySignal = false")
	w("QDate = %d", wireDiffBase+i-500)
	w("JobStartDate = %d", wireDiffBase+i-400)
	w("JobCurrentStartDate = %d", wireDiffBase+i-300)
	w("CompletionDate = %d", wireDiffBase+i)
	w("EnteredHistoryTime = %d", wireDiffBase+i)
	w("EnteredCurrentStatus = %d", wireDiffBase+i)
	w("RemoteWallClockTime = %d.0", 300+37*i)
	w("CommittedTime = %d", 290+37*i)
	w("RemoteUserCpu = %d.25", 200+i)
	w("RemoteSysCpu = 1.5")
	w("NumJobStarts = %d", 1+i%3)
	w("ResidentSetSize = %d", 100000+7919*i)
	w("MemoryUsage = ((ResidentSetSize + 1023) / 1024)")
	w("DiskUsage = %d", 5000+i)
	w("RequestCpus = 1")
	w("GPUsAverageUsage = %g", 0.1+float64(i)/3)
	switch i % 4 {
	case 0:
		// CHTC's retry idiom: a request written over the job's own usage.
		w("RequestMemory = ifthenelse(MemoryUsage isnt undefined, max({ 2048, (3 * MemoryUsage) / 2 }), 2048)")
	case 1:
		w("RequestMemory = %d", 1024*(1+i%5))
	case 2:
		w("RequestMemory = undefined")
		w("RequestGPUs = error")
	default:
		w("RequestMemory = MemoryUsage * 2")
		w("NumHoldsByReason = [ JobOutOfResources = %d ]", 1+i%2)
		w("HoldReasonCode = 34")
		w("HoldReasonSubCode = 102")
	}
	w("RequestDisk = DiskUsage * 2")
	if i%3 == 0 {
		w("Args = \"-n %d --label 'x y'\"", i)
	} else {
		w("Arguments = \"'a b' \\\"q\\\" c\\\\d é%d\"", i)
	}
	if i%5 == 0 {
		w("WantContainer = true")
		w("ContainerImage = \"docker://repo/image:%d\"", i)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

const wireDiffRecords = 40

// wireDiffMirror serves a history archive holding the corpus, and dials
// clients that either may use the wire rows or are told the mirror has none.
func wireDiffMirror(t *testing.T) (wire, text func() *dbrpc.Client) {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	if _, err := cat.CreateArchiveTable("history", db.ArchiveConfig{
		ZoneAttrs: []string{"CompletionDate", "EnteredHistoryTime"},
	}); err != nil {
		t.Fatalf("create history: %v", err)
	}
	srv := dbrpc.NewServerCatalog(cat)
	t.Cleanup(func() { srv.Close(); _ = cat.Close() })
	dial := func(attrs map[string]string) *dbrpc.Client {
		c, s := net.Pipe()
		go func() { _ = srv.ServeConn(dbrpc.NewStreamConn(s)) }()
		cl := dbrpc.NewClient(dbrpc.NewStreamConn(c), dbrpc.WithPeerSessionAttrs(attrs))
		t.Cleanup(func() { _ = cl.Close() })
		return cl
	}
	all := dbrpc.ServerSessionAttrs()
	var feats []string
	for _, f := range strings.Split(all[dbrpc.SessionAttrFeatures], ",") {
		if f != string(dbrpc.FeatRawWireRefs) {
			feats = append(feats, f)
		}
	}
	noWire := map[string]string{
		dbrpc.SessionAttrProtocol: all[dbrpc.SessionAttrProtocol],
		dbrpc.SessionAttrFeatures: strings.Join(feats, ","),
	}

	seed := dial(nil)
	for i := range wireDiffRecords {
		if err := seed.ArchiveAppend(context.Background(), "history", wireDiffRecord(i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	return func() *dbrpc.Client { return dial(all) }, func() *dbrpc.Client { return dial(noWire) }
}

// readAds reads attrs through the runtime history read's two paths.
func readAds(t *testing.T, dbc *dbrpc.Client, since int64, limit int) []*classad.ClassAd {
	t.Helper()
	var ads []*classad.ClassAd
	err := readRuntimeHistory(context.Background(), dbc, since, limit, func() { ads = nil }, func(ad *classad.ClassAd) {
		ads = append(ads, ad)
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return ads
}

// sameAds fails unless the two reads returned the same records in the same
// order, each with the same attributes holding the same expressions.
func sameAds(t *testing.T, got, want []*classad.ClassAd) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("wire read returned %d records, text read %d", len(got), len(want))
	}
	for i := range want {
		gn, wn := lowerSorted(got[i].GetAttributes()), lowerSorted(want[i].GetAttributes())
		if !slices.Equal(gn, wn) {
			t.Errorf("record %d: wire attributes %v, text attributes %v", i, gn, wn)
			continue
		}
		for _, name := range want[i].GetAttributes() {
			we, _ := want[i].Lookup(name)
			ge, ok := got[i].Lookup(name)
			if !ok || ge.String() != we.String() {
				t.Errorf("record %d %s: wire %v, text %v", i, name, ge, we)
			}
		}
	}
}

func lowerSorted(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.ToLower(n)
	}
	slices.Sort(out)
	return out
}

// TestWireRuntimeHistoryMatchesText: the refresher's read returns the same
// records over wire rows as over text, and an estimator trained on each
// answers the same.
func TestWireRuntimeHistoryMatchesText(t *testing.T) {
	wireClient, textClient := wireDiffMirror(t)

	// The wire client must really take the wire path, or this compares the
	// text read with itself.
	served := 0
	if err := dbmirror.StreamEvaluatedWire(context.Background(), wireClient(), "history", "true",
		runtimeest.HistoryAttrs, 0, func([]byte) bool { served++; return true }); err != nil || served != wireDiffRecords {
		t.Fatalf("wire rows: %d served, err %v; want all %d", served, err, wireDiffRecords)
	}
	if err := dbmirror.StreamEvaluatedWire(context.Background(), textClient(), "history", "true",
		runtimeest.HistoryAttrs, 0, func([]byte) bool { t.Error("a mirror without the opcode was asked"); return false }); !errors.Is(err, dbrpc.ErrRawWireUnsupported) {
		t.Fatalf("mirror without wire rows: err %v, want ErrRawWireUnsupported", err)
	}

	for _, tc := range []struct {
		name  string
		since int64
		limit int
	}{
		{"whole window", 0, 500001},
		{"partial window", wireDiffBase + 10, 500001},
		// The cap keeps the newest records; both reads must keep the same ones.
		{"truncated", 0, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wa, ta := readAds(t, wireClient(), tc.since, tc.limit), readAds(t, textClient(), tc.since, tc.limit)
			if len(ta) == 0 {
				t.Fatal("the text read returned nothing; the comparison proves nothing")
			}
			sameAds(t, wa, ta)
		})
	}

	// What the estimator makes of them.
	train := func(dbc *dbrpc.Client) *runtimeest.Estimator {
		est := runtimeest.New(runtimeest.Config{})
		batch := runtimeest.NewBatch()
		for _, ad := range readAds(t, dbc, 0, 500001) {
			batch.AddAd(ad)
		}
		est.Ingest(batch)
		return est
	}
	we, te := train(wireClient()), train(textClient())
	if te.Stats().JobsIngested == 0 {
		t.Fatal("nothing was ingested; the comparison proves nothing")
	}
	if ws, ts := wireDiffJSON(t, we.Stats()), wireDiffJSON(t, te.Stats()); ws != ts {
		t.Errorf("estimator stats differ:\nwire %s\ntext %s", ws, ts)
	}
	q := runtimeest.Query{Features: runtimeest.Features{Owner: "u1", Cmd: "/home/u1/bin/sim1"}}
	if w, x := wireDiffJSON(t, we.Estimate(q)), wireDiffJSON(t, te.Estimate(q)); w != x {
		t.Errorf("estimates differ:\nwire %s\ntext %s", w, x)
	}
}

// TestWireUtilizationMatchesText: the Utilization page's decoder makes the
// same Jobs, and the same analysis, from wire rows as from text.
func TestWireUtilizationMatchesText(t *testing.T) {
	wireClient, textClient := wireDiffMirror(t)
	ctx := context.Background()
	constraint := fmt.Sprintf("(true) && EnteredHistoryTime >= %d", wireDiffBase)
	proj := utilization.Projection()

	wdec := utilization.NewDecoder(2)
	if err := dbmirror.StreamEvaluatedWire(ctx, wireClient(), "history", constraint, proj, 0, func(row []byte) bool {
		wdec.Wire(row)
		return true
	}); err != nil {
		t.Fatalf("wire read: %v", err)
	}
	tdec := utilization.NewDecoder(2)
	if err := textClient().QueryRawProjectRefsStream(ctx, "history", constraint, proj, 0, func(row string) bool {
		tdec.Row(row)
		return true
	}); err != nil {
		t.Fatalf("text read: %v", err)
	}
	wgrouped, _ := wdec.FinishGrouped()
	tgrouped, _ := tdec.FinishGrouped()
	wchunks, tchunks := wgrouped.Chunks(), tgrouped.Chunks()
	wjobs, tjobs := sortedJobs(wchunks), sortedJobs(tchunks)
	if len(tjobs) != wireDiffRecords {
		t.Fatalf("text read decoded %d jobs, want %d", len(tjobs), wireDiffRecords)
	}
	if w, x := wireDiffJSON(t, wjobs), wireDiffJSON(t, tjobs); w != x {
		t.Errorf("jobs differ:\nwire %s\ntext %s", w, x)
	}
	opts := utilization.Options{Since: wireDiffBase, Until: wireDiffBase + 1000, Days: 1, ShowOwner: true, Limit: 100}
	w, x := wireDiffJSON(t, utilization.AnalyzeChunks(wchunks, opts)), wireDiffJSON(t, utilization.AnalyzeChunks(tchunks, opts))
	if w != x {
		t.Errorf("analyses differ:\nwire %s\ntext %s", w, x)
	}
	// The workflows the decoder grouped the rows into while reading give
	// the same analysis as grouping them afterwards.
	if g := wireDiffJSON(t, wgrouped.Analyze(opts)); g != w {
		t.Errorf("grouped wire analysis differs:\ngrouped %s\nafter %s", g, w)
	}
	if g := wireDiffJSON(t, tgrouped.Analyze(opts)); g != x {
		t.Errorf("grouped text analysis differs:\ngrouped %s\nafter %s", g, x)
	}
}

func sortedJobs(chunks [][]utilization.Job) []utilization.Job {
	jobs := slices.Concat(chunks...)
	slices.SortFunc(jobs, func(a, b utilization.Job) int {
		return cmp.Or(cmp.Compare(a.Cluster, b.Cluster), cmp.Compare(a.Proc, b.Proc))
	})
	return jobs
}

func wireDiffJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// TestWireBatchMatchesText: the batch page's decoder makes the same
// records, rows and summary from wire rows as from text.
func TestWireBatchMatchesText(t *testing.T) {
	wireClient, textClient := wireDiffMirror(t)
	ctx := context.Background()
	constraint := fmt.Sprintf("(true) && EnteredHistoryTime >= %d", wireDiffBase)

	wdec := newBatchDecoder()
	if err := dbmirror.StreamEvaluatedWire(ctx, wireClient(), "history", constraint, batchProjection, 0, func(row []byte) bool {
		wdec.wire(row)
		return true
	}); err != nil {
		t.Fatalf("wire read: %v", err)
	}
	tdec := newBatchDecoder()
	if err := textClient().QueryRawProjectRefsStream(ctx, "history", constraint, batchProjection, 0, func(row string) bool {
		tdec.row(row)
		return true
	}); err != nil {
		t.Fatalf("text read: %v", err)
	}
	sorted := func(recs []batchRecord) []batchRecord {
		slices.SortFunc(recs, func(a, b batchRecord) int {
			ra, rb := a.row(), b.row()
			return cmp.Or(cmp.Compare(ra.Cluster, rb.Cluster), cmp.Compare(ra.Proc, rb.Proc))
		})
		return recs
	}
	wrecs, trecs := sorted(wdec.finish()), sorted(tdec.finish())
	if len(trecs) != wireDiffRecords {
		t.Fatalf("text read decoded %d records, want %d", len(trecs), wireDiffRecords)
	}
	ident := batches.Identity{Kind: batches.KindCluster, ID: 1, Owner: "alice"}
	w, x := summarizeBatch(ident, wrecs, nil), summarizeBatch(ident, trecs, nil)
	if a, b := wireDiffJSON(t, w.rows), wireDiffJSON(t, x.rows); a != b {
		t.Errorf("rows differ:\nwire %s\ntext %s", a, b)
	}
	if a, b := wireDiffJSON(t, w.summary), wireDiffJSON(t, x.summary); a != b {
		t.Errorf("summaries differ:\nwire %s\ntext %s", a, b)
	}
}
