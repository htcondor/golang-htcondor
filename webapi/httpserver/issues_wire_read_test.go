package httpserver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/issues"
)

// The issues page reads run attempts and held jobs from the mirror as
// records it evaluates. It takes them over the wire-row read, with the
// projection's closure, and builds the same records from them that the
// page has always shown.
func TestIssueSourceReadsMirrorAsEvaluatedRows(t *testing.T) {
	f, m := mirrorBatchFixture(t)
	now := time.Now().Unix()
	const attempts = 30
	for i := range attempts {
		m.Put(t, "epoch_history", fmt.Sprintf("900.%d.1", i), fmt.Sprintf(
			"ClusterId = 900\nProcId = %d\nOwner = \"alice\"\nBatchTag = \"t%d\"\n"+
				"JobBatchName = strcat(\"batch-\", BatchTag)\nVacateReasonCode = 1007\n"+
				"VacateReason = \"Transfer input files failure at execution point slot1@ep%d: file %d not found\"\n"+
				"VacateReasonSubCode = 2\nEpochWriteDate = %d\nEpochAdType = \"EPOCH\"",
			i, i%3, i, i, now-int64(60*i)))
	}
	// A record the constraint leaves out: written before the window.
	m.Put(t, "epoch_history", "901.0.1",
		"ClusterId = 901\nProcId = 0\nOwner = \"alice\"\nVacateReasonCode = 1007\nVacateReason = \"old\"\n"+
			fmt.Sprintf("EpochWriteDate = %d\nEpochAdType = \"EPOCH\"", now-7*86400))
	m.Put(t, "jobs", "902.0", fmt.Sprintf(
		"ClusterId = 902\nProcId = 0\nOwner = \"alice\"\nJobStatus = 5\nHoldReasonCode = 13\n"+
			"HoldReason = \"Error from slot1@ep: failed to transfer\"\nEnteredCurrentStatus = %d", now-30))

	rec := installSpanRecorder(t, true)
	set, err := issues.Collect(context.Background(), handlerIssueSource{s: f.s.Handler, mirror: true}, issues.Options{
		Scope: "true", Window: 24 * time.Hour, IncludeEnded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if set.Source != "htcondordb mirror" || set.Incomplete {
		t.Fatalf("source %q incomplete %v notes %v: want both halves from the mirror", set.Source, set.Incomplete, set.Notes)
	}
	if set.HoldCount != 1 || set.EpochCount != attempts {
		t.Fatalf("read %d held jobs and %d attempts, want 1 and %d", set.HoldCount, set.EpochCount, attempts)
	}
	var runFailures int
	for _, r := range set.Records {
		if r.Cluster != 900 {
			continue
		}
		runFailures++
		// JobBatchName is an expression over BatchTag, which nothing
		// projects: only the closure makes it evaluate.
		if want := fmt.Sprintf("batch-t%d", r.Proc%3); r.Batch != want {
			t.Errorf("900.%d: batch %q, want %q", r.Proc, r.Batch, want)
		}
		if r.Code != 1007 || r.SubCode != 2 || r.Owner != "alice" || r.At <= 0 {
			t.Errorf("900.%d: record %+v", r.Proc, r)
		}
	}
	if runFailures != attempts {
		t.Errorf("%d records for cluster 900, want %d", runFailures, attempts)
	}

	// Both reads took the wire path.
	wire := 0
	for _, s := range rec.Ended() {
		switch s.Name() {
		case "dbrpc.client QueryRawWireRefs":
			wire++
		case "dbrpc.client QueryRawProject", "dbrpc.client QueryRawProjectRefs":
			t.Errorf("a text read was made (%s) from a mirror that serves wire rows", s.Name())
		}
	}
	if wire != 2 {
		t.Errorf("%d wire reads, want 2 (held jobs and run attempts)", wire)
	}
}
