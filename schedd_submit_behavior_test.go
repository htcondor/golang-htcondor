package htcondor

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestSubmitBuildsTheAdForTheSchedd submits to a real schedd and reads back
// what was stored. The ad must follow submitBehaviorForSchedd for the
// version that schedd reported, checked with one change the ceiling allows
// (the vanilla disk clause, HTCONDOR-3932) and one it may not
// (ExitStatus, HTCONDOR-4020).
func TestSubmitBuildsTheAdForTheSchedd(t *testing.T) {
	if _, err := exec.LookPath("condor_master"); err != nil {
		t.Skip("condor_master not found in PATH - skipping integration test")
	}
	harness := SetupCondorHarness(t)
	if err := harness.WaitForSchedd(60 * time.Second); err != nil {
		t.Fatalf("schedd failed to start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	location, err := NewCollector(harness.GetCollectorAddr()).LocateDaemon(ctx, "Schedd", "")
	if err != nil {
		t.Fatalf("failed to locate schedd: %v", err)
	}
	schedd := NewSchedd(location.Name, location.Address)

	q, err := newQmgmtConnection(ctx, nil, location.Address)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	scheddVersion := q.scheddVersion
	_ = q.Close()
	if scheddVersion == "" {
		t.Fatal("the schedd reported no version in the handshake")
	}
	want := submitBehaviorForSchedd(scheddVersion)
	if want == (SubmitBehavior{}) {
		t.Skipf("schedd %q gets the oldest behavior; nothing to tell apart", scheddVersion)
	}

	clusterIDStr, err := schedd.Submit(ctx, "executable = /bin/sleep\narguments = 1\nrequest_disk = 1024\nhold = true\nqueue\n")
	if err != nil {
		harness.PrintScheddLog()
		t.Fatalf("submit: %v", err)
	}
	cluster, err := strconv.Atoi(clusterIDStr)
	if err != nil {
		t.Fatalf("cluster id %q: %v", clusterIDStr, err)
	}

	stored := make(map[string]string)
	for key, attrs := range setAttrsByKey(t, harness.GetSpoolDir()) {
		if c, _, ok := jobQueueKey(key); ok && c == cluster {
			for k, v := range attrs {
				stored[strings.ToLower(k)] = v
			}
		}
	}
	req, ok := stored["requirements"]
	if !ok {
		t.Fatalf("no Requirements stored for cluster %d", cluster)
	}
	if hasDisk := strings.Contains(req, "TARGET.Disk >= RequestDisk"); hasDisk == want.OmitVanillaDiskClause {
		t.Errorf("schedd %s: Requirements %q; OmitVanillaDiskClause = %v", scheddVersion, req, want.OmitVanillaDiskClause)
	}
	if _, hasExit := stored["exitstatus"]; hasExit == want.OmitExitStatus {
		t.Errorf("schedd %s: ExitStatus stored = %v; OmitExitStatus = %v", scheddVersion, hasExit, want.OmitExitStatus)
	}
}
