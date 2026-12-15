package htcondor

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/htcondor/cedar/security"
)

// What a real schedd does with an owner record's OsUser and Enabled, which
// htcondor-api's admin account editing depends on:
//
//   - a disabled user's submit is refused (NewCluster checks the record);
//   - EDIT_USERREC stores a new OsUser on an existing record, and the
//     record reads back with it, but jobs submitted afterwards still carry
//     the OsUser the schedd read when it loaded the record. The schedd
//     reads OsUser from the record only while its cached one is empty
//     (JobQueueUserRec::PopulateFromAd), so the edit applies only once the
//     schedd restarts. This is why the admin account editor does not
//     change the Unix account; when this test starts failing on its last
//     check, that can be revisited.
func TestOwnerRecordOsUserEditAndDisableRealSchedd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Parallel()
	admin := "condor@" + HarnessTrustDomain
	alice := "alice@" + HarnessTrustDomain
	h := SetupCondorHarnessWithConfig(t, "ALLOW_ADMINISTRATOR = "+admin+"\n"+
		"SCHEDD.ALLOW_ADMINISTRATOR = "+admin+"\n")
	if err := h.WaitForDaemons(); err != nil {
		t.Fatalf("daemons failed to start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	loc, err := NewCollector(h.GetCollectorAddr()).LocateDaemon(ctx, DaemonSchedd, "")
	if err != nil {
		t.Fatalf("locating the schedd: %v", err)
	}
	s := NewSchedd(loc.Name, loc.Address)
	as := func(t *testing.T, identity string, authz ...string) context.Context {
		t.Helper()
		now := time.Now().Unix()
		tok, err := security.GenerateJWT(h.GetPasswordDir(), "POOL", identity, HarnessTrustDomain, now-60, now+600, authz)
		if err != nil {
			t.Fatalf("GenerateJWT(%s): %v", identity, err)
		}
		sec, err := NewClientSecurityConfig(ctx, tok, "", 0, "CLIENT", nil)
		if err != nil {
			t.Fatalf("NewClientSecurityConfig(%s): %v", identity, err)
		}
		return WithSecurityConfig(WithUserRequest(ctx, "test"), sec)
	}
	adminCtx := as(t, admin, "READ", "ADMINISTRATOR")
	aliceCtx := as(t, alice)

	if _, err := s.CreateUserRecord(adminCtx, alice, true, UserRecordAttrs{"OsUser": "osfirst"}); err != nil {
		t.Fatalf("CreateUserRecord: %v", err)
	}

	submit := func(t *testing.T) (int, error) {
		t.Helper()
		cluster, procAds, err := s.SubmitRemote(aliceCtx, `
universe = vanilla
executable = /bin/sh
arguments = show.sh
transfer_executable = false
transfer_input_files = show.sh
should_transfer_files = YES
when_to_transfer_output = ON_EXIT
request_cpus = 1
request_memory = 64
request_disk = 1024
output = job.out
error = job.err
queue
`)
		if err != nil {
			return 0, err
		}
		fs := fstest.MapFS{"show.sh": &fstest.MapFile{
			Data: []byte("#!/bin/sh\ngrep -i '^OsUser' \"$_CONDOR_JOB_AD\" || echo 'OsUser absent'\n"), Mode: 0o755,
		}}
		if err := s.SpoolJobFilesFromFS(aliceCtx, procAds, fs); err != nil {
			return 0, fmt.Errorf("spooling: %w", err)
		}
		return cluster, nil
	}
	osUserOfJob := func(t *testing.T, cluster int) string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for {
			ads, err := s.Query(adminCtx, fmt.Sprintf("ClusterId == %d", cluster), []string{"JobStatus"})
			if err == nil && len(ads) == 1 {
				if st, _ := ads[0].EvaluateAttrInt("JobStatus"); st == 4 {
					break
				}
			}
			if time.Now().After(deadline) {
				h.PrintScheddLog()
				t.Fatalf("job %d did not complete", cluster)
			}
			time.Sleep(time.Second)
		}
		var buf bytes.Buffer
		if err := <-s.ReceiveJobSandbox(adminCtx, fmt.Sprintf("ClusterId == %d", cluster), &buf); err != nil {
			t.Fatalf("receiving the sandbox: %v", err)
		}
		tr := tar.NewReader(&buf)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(tr)
			if filepath.Base(hdr.Name) == "job.out" {
				return strings.TrimSpace(string(b))
			}
		}
		t.Fatal("no job.out in the sandbox")
		return ""
	}

	first, err := submit(t)
	if err != nil {
		h.PrintScheddLog()
		t.Fatalf("submit as alice: %v", err)
	}
	if got := osUserOfJob(t, first); got != `OsUser = "osfirst"` {
		t.Fatalf("the job before the edit shows %q, want OsUser = \"osfirst\"", got)
	}

	if _, err := s.EditUserRecord(adminCtx, UserRecordOwner, alice, UserRecordAttrs{"OsUser": "ossecond"}); err != nil {
		t.Fatalf("EditUserRecord OsUser: %v", err)
	}
	recs, err := s.QueryUserRecords(adminCtx, &UserRecordQueryOptions{Constraint: `User == "` + alice + `"`})
	if err != nil || len(recs) != 1 {
		t.Fatalf("QueryUserRecords: %v (%d records)", err, len(recs))
	}
	if got, _ := recs[0].Ad.EvaluateAttrString("OsUser"); got != "ossecond" {
		t.Errorf("the record reads back OsUser %q after the edit, want ossecond", got)
	}

	if _, err := s.DisableUserRecord(adminCtx, UserRecordOwner, alice, "test"); err != nil {
		t.Fatalf("DisableUserRecord: %v", err)
	}
	if _, err := submit(t); err == nil {
		t.Error("a disabled user's submit was accepted")
	}
	if _, err := s.EnableUserRecord(adminCtx, UserRecordOwner, alice); err != nil {
		t.Fatalf("EnableUserRecord: %v", err)
	}

	second, err := submit(t)
	if err != nil {
		h.PrintScheddLog()
		t.Fatalf("submit as alice after the edit: %v", err)
	}
	if got := osUserOfJob(t, second); got != `OsUser = "osfirst"` {
		t.Errorf("a job submitted after the edit shows %q, want the OsUser the schedd loaded (osfirst): "+
			"the schedd now applies an edited OsUser to new jobs", got)
	}
}
