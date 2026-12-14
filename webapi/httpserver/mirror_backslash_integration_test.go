//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// TestTrailingBackslashThroughScheddSync: a string ending in a backslash,
// submitted with Schedd.Submit, is logged by a real schedd, mirrored by a
// real htcondordb from its job_queue.log, and reads back from the mirror's
// old ClassAd text unchanged.
func TestTrailingBackslashThroughScheddSync(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (forks a real htcondordb)")
	}
	bin := htcondordbBinary(t)
	harness := htcondor.SetupCondorHarness(t)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons: %v", err)
	}
	startScheddSyncMirror(t, harness, bin, t.TempDir())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	location, err := htcondor.NewCollector(harness.GetCollectorAddr()).LocateDaemon(ctx, "Schedd", "")
	if err != nil {
		t.Fatalf("locate schedd: %v", err)
	}
	schedd := htcondor.NewSchedd(location.Name, location.Address)

	var sub strings.Builder
	sub.WriteString("executable = /bin/true\ntransfer_executable = false\nhold = true\n")
	for _, a := range backslashAttrs {
		fmt.Fprintf(&sub, "MY.%s = %s\n", a.attr, a.submit)
	}
	sub.WriteString("queue\n")
	cluster, err := schedd.Submit(ctx, sub.String())
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := strconv.Atoi(cluster); err != nil {
		t.Fatalf("Submit returned cluster %q: %v", cluster, err)
	}

	cfg := config.NewEmpty()
	cfg.Set("SEC_DEFAULT_AUTHENTICATION_METHODS", "FS")
	cfg.Set("SEC_CLIENT_AUTHENTICATION_METHODS", "FS")
	cfg.Set("UID_DOMAIN", harness.GetTrustDomain())
	cfg.Set("TRUST_DOMAIN", harness.GetTrustDomain())
	locator := dbmirror.NewLocator(htcondor.NewCollector(harness.GetCollectorAddr()), cfg)

	projection := []string{"ClusterId"}
	for _, a := range backslashAttrs {
		projection = append(projection, a.attr)
	}
	var row string
	waitFor(t, "the mirror to carry the job", 90*time.Second, func() bool {
		dbc, closer, _, err := locator.Client(ctx)
		if err != nil {
			return false
		}
		defer closer()
		rows, err := dbc.QueryRawProject(ctx, "jobs", "ClusterId == "+cluster, projection, 1)
		if err != nil || len(rows) != 1 {
			return false
		}
		row = rows[0]
		return true
	})
	ad, err := classad.ParseOld(row)
	if err != nil {
		t.Fatalf("ParseOld of the mirror's row %q: %v", row, err)
	}
	for _, a := range backslashAttrs {
		if got, _ := ad.EvaluateAttrString(a.attr); got != a.want {
			t.Errorf("mirror row %s = %q, want %q (row %q)", a.attr, got, a.want, row)
		}
	}
}
