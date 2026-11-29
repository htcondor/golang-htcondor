package mcpserver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/db"
	"github.com/htcondor/golang-htcondor/webapi/issues"
)

// analyze_issues reads run attempts from the mirror as records it
// evaluates, with the projection's closure: a JobBatchName stored as an
// expression over an attribute nothing projects still evaluates. The plain
// text projection this replaced returned JobBatchName alone, and the
// issue's batch came out empty.
func TestIssueSourceReadsEpochsWithTheirClosure(t *testing.T) {
	m := newHistoryMirror(t)
	if _, err := m.cat.CreateArchiveTable("epoch_history", db.ArchiveConfig{
		ZoneAttrs: []string{issues.EpochTimeAttr, "EnteredHistoryTime"},
	}); err != nil {
		t.Fatalf("create epoch_history archive: %v", err)
	}
	cl, closer, _, _ := m.dial(context.Background())
	defer closer()
	now := time.Now().Unix()
	const attempts = 12
	for i := range attempts {
		ad := fmt.Sprintf("ClusterId = 800\nProcId = %d\nOwner = \"alice\"\nBatchTag = \"t%d\"\n"+
			"JobBatchName = strcat(\"batch-\", BatchTag)\nVacateReasonCode = 1007\nVacateReasonSubCode = 2\n"+
			"VacateReason = \"Transfer input files failure at execution point slot1@ep%d\"\n"+
			"EpochWriteDate = %d\nEpochAdType = \"EPOCH\"", i, i%3, i, now-int64(60*i))
		if err := cl.ArchiveAppend(context.Background(), "epoch_history", ad); err != nil {
			t.Fatalf("archive append: %v", err)
		}
	}

	set, err := issues.Collect(context.Background(), mcpIssueSource{s: historyServer(m)}, issues.Options{
		Scope: "true", Window: 24 * time.Hour, IncludeEnded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if set.EpochCount != attempts || set.Incomplete {
		t.Fatalf("%d attempts read (incomplete %v, notes %v), want %d", set.EpochCount, set.Incomplete, set.Notes, attempts)
	}
	for _, r := range set.Records {
		if want := fmt.Sprintf("batch-t%d", r.Proc%3); r.Batch != want {
			t.Errorf("800.%d: batch %q, want %q", r.Proc, r.Batch, want)
		}
	}
}
