package htcondor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
)

// htcondor-api reads and writes user and project records with an IDTOKEN it
// mints for the schedd's administrator identity, limited to READ and
// ADMINISTRATOR. A real schedd must accept that token for QUERY_USERREC_ADS
// (READ) and for ENABLE_USERREC, EDIT_USERREC and DISABLE_USERREC
// (ADMINISTRATOR), and refuse the writes to an identity ALLOW_ADMINISTRATOR
// does not name, or to a token limited to READ.
func TestUserRecordsWithScopedAdminTokenRealSchedd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	admin := "condor@" + HarnessTrustDomain
	h := SetupCondorHarnessWithConfig(t, "PERSISTENT_PROJECT_RECORDS = true\n"+
		"ALLOW_ADMINISTRATOR = "+admin+"\n"+
		"SCHEDD.ALLOW_ADMINISTRATOR = "+admin+"\n")
	if err := h.WaitForDaemons(); err != nil {
		t.Fatalf("daemons failed to start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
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
	refused := func(t *testing.T, err error, what string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s succeeded", what)
		}
		var authzErr *security.AuthorizationError
		if !errors.As(err, &authzErr) {
			t.Errorf("%s failed with %T (%v), want *security.AuthorizationError", what, err, err)
		}
	}

	adminCtx := as(t, admin, "READ", "ADMINISTRATOR")
	if _, err := s.CreateUserRecord(adminCtx, "alice@test.example", true, UserRecordAttrs{"_htc_CreatedBy": "self"}); err != nil {
		t.Fatalf("CreateUserRecord as %s: %v", admin, err)
	}
	if _, err := s.CreateProjectRecord(adminCtx, "lab", true, nil); err != nil {
		t.Fatalf("CreateProjectRecord as %s: %v", admin, err)
	}
	if _, err := s.EditUserRecord(adminCtx, UserRecordOwner, "alice@test.example", UserRecordAttrs{"_htc_DefaultProject": "lab"}); err != nil {
		t.Fatalf("EditUserRecord as %s: %v", admin, err)
	}
	if _, err := s.DisableUserRecord(adminCtx, UserRecordProject, "lab", "test"); err != nil {
		t.Fatalf("DisableUserRecord as %s: %v", admin, err)
	}
	recs, err := s.QueryUserRecords(adminCtx, &UserRecordQueryOptions{Constraint: `User == "alice@test.example"`})
	if err != nil {
		t.Fatalf("QueryUserRecords as %s: %v", admin, err)
	}
	if len(recs) != 1 {
		t.Fatalf("QueryUserRecords returned %d records, want 1", len(recs))
	}
	if _, err := s.QueryProjectRecords(adminCtx, &UserRecordQueryOptions{Constraint: "true"}); err != nil {
		t.Fatalf("QueryProjectRecords as %s: %v", admin, err)
	}

	t.Run("identity ALLOW_ADMINISTRATOR does not name", func(t *testing.T) {
		other := as(t, "mallory@"+HarnessTrustDomain, "READ", "ADMINISTRATOR")
		_, err := s.CreateUserRecord(other, "mallory@test.example", true, nil)
		refused(t, err, "CreateUserRecord as mallory")
	})
	t.Run("administrator token limited to READ", func(t *testing.T) {
		readOnly := as(t, admin, "READ")
		if _, err := s.QueryUserRecords(readOnly, &UserRecordQueryOptions{Constraint: "true"}); err != nil {
			t.Fatalf("QueryUserRecords with a READ token: %v", err)
		}
		_, err := s.CreateUserRecord(readOnly, "bob@test.example", true, nil)
		refused(t, err, "CreateUserRecord with a READ token")
	})
}
