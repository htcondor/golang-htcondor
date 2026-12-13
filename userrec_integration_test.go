package htcondor

import (
	"context"
	"testing"
	"time"
)

// Against a real schedd: several owner and project records come back from
// one query. The schedd sends every record and the summary in one CEDAR
// message, so a reader that took each ad as a message of its own failed as
// soon as one record existed.
func TestUserRecordsQueryRealSchedd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// The schedd keeps project records only with this set.
	h := SetupCondorHarnessWithConfig(t, "PERSISTENT_PROJECT_RECORDS = true\n")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	loc, err := NewCollector(h.GetCollectorAddr()).LocateDaemon(ctx, DaemonSchedd, "")
	if err != nil {
		t.Fatalf("locating the schedd: %v", err)
	}
	s := NewSchedd(loc.Name, loc.Address)
	users := []string{"alice@test.example", "bob@test.example", "carol@test.example"}
	for i, u := range users {
		if _, err := s.CreateUserRecord(ctx, u, i != 1, UserRecordAttrs{"ScimExternalId": "x" + u}); err != nil {
			t.Fatalf("CreateUserRecord %s: %v", u, err)
		}
	}
	for _, p := range []string{"lab-a", "lab-b"} {
		res, err := s.CreateProjectRecord(ctx, p, true, nil)
		if err != nil {
			t.Fatalf("CreateProjectRecord %s: %v", p, err)
		}
		if res.NumAds != 1 {
			t.Fatalf("CreateProjectRecord %s: NumAds %d", p, res.NumAds)
		}
	}

	recs, err := s.QueryUserRecords(ctx, &UserRecordQueryOptions{Constraint: `regexp("@test\\.example$", User)`})
	if err != nil {
		t.Fatalf("QueryUserRecords: %v", err)
	}
	got := map[string]UserRecord{}
	for _, r := range recs {
		got[r.User] = r
	}
	if len(got) != len(users) {
		t.Fatalf("got %d owner records, want %d: %+v", len(got), len(users), recs)
	}
	bob, alice := got["bob@test.example"], got["alice@test.example"]
	if !bob.IsDisabled() || alice.IsDisabled() {
		t.Errorf("Enabled was not read back: %+v", got)
	}
	projects, err := s.QueryProjectRecords(ctx, &UserRecordQueryOptions{Constraint: `regexp("^lab-", Name)`})
	if err != nil {
		t.Fatalf("QueryProjectRecords: %v", err)
	}
	if len(projects) != 2 {
		t.Fatalf("got %d project records, want 2: %+v", len(projects), projects)
	}
	r, err := s.GetUserRecord(ctx, "carol@test.example")
	if err != nil || r == nil || r.User != "carol@test.example" {
		t.Fatalf("GetUserRecord = %+v, %v", r, err)
	}

	// Edit and delete through the new wrappers, seen by the next query.
	if _, err := s.EditUserRecord(ctx, UserRecordOwner, "carol@test.example", UserRecordAttrs{"ScimExternalId": nil}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetUserRecord(ctx, "carol@test.example"); r == nil {
		t.Fatal("carol vanished")
	} else if _, ok := r.Ad.Lookup("ScimExternalId"); ok {
		t.Error("EditUserRecord with nil did not delete the attribute")
	}
	if _, err := s.DeleteUserRecord(ctx, UserRecordOwner, "carol@test.example", ""); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetUserRecord(ctx, "carol@test.example"); r != nil {
		t.Errorf("carol has no jobs and survived DeleteUserRecord: %+v", r)
	}
}
