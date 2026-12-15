package htcondor

import (
	"context"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
)

// A real schedd refuses a submit from a user whose owner record is
// disabled, which the admin Users page's Suspend relies on, and accepts it
// again once the record is enabled.
func TestOwnerRecordDisableRefusesSubmitRealSchedd(t *testing.T) {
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

	if _, err := s.CreateUserRecord(adminCtx, alice, true, nil); err != nil {
		t.Fatalf("CreateUserRecord: %v", err)
	}
	submit := func() error {
		_, _, err := s.SubmitRemote(aliceCtx, `
universe = vanilla
executable = /bin/true
transfer_executable = false
request_cpus = 1
request_memory = 64
request_disk = 1024
queue
`)
		return err
	}

	if err := submit(); err != nil {
		h.PrintScheddLog()
		t.Fatalf("submit as alice: %v", err)
	}
	if _, err := s.DisableUserRecord(adminCtx, UserRecordOwner, alice, "test"); err != nil {
		t.Fatalf("DisableUserRecord: %v", err)
	}
	if err := submit(); err == nil {
		t.Error("a disabled user's submit was accepted")
	}
	if _, err := s.EnableUserRecord(adminCtx, UserRecordOwner, alice); err != nil {
		t.Fatalf("EnableUserRecord: %v", err)
	}
	if err := submit(); err != nil {
		t.Errorf("submit as alice after enabling: %v", err)
	}
}
