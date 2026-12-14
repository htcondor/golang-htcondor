package htcondor

import (
	"context"
	"slices"
	"testing"
	"time"
)

// htcondor-api keeps its own record attributes under the _htc_ prefix. The
// schedd must take them on ENABLE_USERREC and EDIT_USERREC, hand them back
// on QUERY_USERREC_ADS, and keep them across a restart (the job queue log).
// A Requirements that names the record and a version applies the edit only
// while the record is still at that version: the compare-and-set project
// membership rests on.
func TestUserRecordHTCAttributesRealSchedd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := SetupCondorHarnessWithConfig(t, "PERSISTENT_PROJECT_RECORDS = true\n")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	locate := func() (*Schedd, error) {
		loc, err := NewCollector(h.GetCollectorAddr()).LocateDaemon(ctx, DaemonSchedd, "")
		if err != nil {
			return nil, err
		}
		return NewSchedd(loc.Name, loc.Address), nil
	}
	s, err := locate()
	if err != nil {
		t.Fatalf("locating the schedd: %v", err)
	}
	// GetUserRecord projects a few attributes; read the whole record.
	alice := func(s *Schedd) (*UserRecord, error) {
		recs, err := s.QueryUserRecords(ctx, &UserRecordQueryOptions{Constraint: `User == "alice@test.example"`})
		if err != nil || len(recs) == 0 {
			return nil, err
		}
		return &recs[0], nil
	}

	ids := []string{"alice@idp.example", "http://cilogon.org/serverA/users/1"}
	if _, err := s.CreateUserRecord(ctx, "alice@test.example", true, UserRecordAttrs{
		"_htc_SignInIdentities": ids,
		"_htc_DefaultProject":   "lab",
		"_htc_TokenLevels":      []string{"READ"},
	}); err != nil {
		t.Fatalf("CreateUserRecord: %v", err)
	}
	if _, err := s.CreateProjectRecord(ctx, "lab", true, UserRecordAttrs{
		"_htc_Members":        []string{"alice@test.example"},
		"_htc_MembersVersion": 1,
		"_htc_Description":    "a lab",
	}); err != nil {
		t.Fatalf("CreateProjectRecord: %v", err)
	}

	// Compare-and-set: the stale version changes nothing, the current one
	// applies.
	stale, err := s.EditUserRecordIf(ctx, UserRecordProject, "lab", "TARGET._htc_MembersVersion =?= 0",
		UserRecordAttrs{"_htc_Members": []string{"mallory@test.example"}, "_htc_MembersVersion": 2})
	if err != nil {
		t.Fatalf("stale EditUserRecordIf: %v", err)
	}
	if stale.NumAds != 0 {
		t.Fatalf("a stale compare-and-set applied: NumAds %d", stale.NumAds)
	}
	cur, err := s.EditUserRecordIf(ctx, UserRecordProject, "lab", "TARGET._htc_MembersVersion =?= 1",
		UserRecordAttrs{"_htc_Members": []string{"alice@test.example", "bob@test.example"}, "_htc_MembersVersion": 2})
	if err != nil {
		t.Fatalf("EditUserRecordIf: %v", err)
	}
	if cur.NumAds != 1 {
		t.Fatalf("the current compare-and-set did not apply: NumAds %d", cur.NumAds)
	}
	// An unmatched condition on an owner record is a no-op too.
	off := false
	res, err := s.UpdateUserRecordIf(ctx, UserRecordOwner, "alice@test.example",
		"TARGET._htc_ProvisionalDisabled =?= true", &off, UserRecordAttrs{"DisableReason": "x"})
	if err != nil || res.NumAds != 0 {
		t.Fatalf("UpdateUserRecordIf on an unmarked record = %+v, %v", res, err)
	}

	check := func(s *Schedd, when string) {
		t.Helper()
		u, err := alice(s)
		if err != nil || u == nil {
			t.Fatalf("%s: GetUserRecord = %v, %v", when, u, err)
		}
		if u.IsDisabled() {
			t.Errorf("%s: the unmatched conditional update disabled the record", when)
		}
		if got, _ := u.StringList("_htc_SignInIdentities"); !slices.Equal(got, ids) {
			t.Errorf("%s: _htc_SignInIdentities = %q", when, got)
		}
		if got, _ := u.Ad.EvaluateAttrString("_htc_DefaultProject"); got != "lab" {
			t.Errorf("%s: _htc_DefaultProject = %q", when, got)
		}
		if got, _ := u.StringList("_htc_TokenLevels"); !slices.Equal(got, []string{"READ"}) {
			t.Errorf("%s: _htc_TokenLevels = %q", when, got)
		}
		projects, err := s.QueryProjectRecords(ctx, &UserRecordQueryOptions{
			Constraint: `member("bob@test.example", _htc_Members)`,
		})
		if err != nil || len(projects) != 1 {
			t.Fatalf("%s: project by member = %+v, %v", when, projects, err)
		}
		p := projects[0]
		if got, _ := p.StringList("_htc_Members"); !slices.Equal(got, []string{"alice@test.example", "bob@test.example"}) {
			t.Errorf("%s: _htc_Members = %q", when, got)
		}
		if v, _ := p.Ad.EvaluateAttrInt("_htc_MembersVersion"); v != 2 {
			t.Errorf("%s: _htc_MembersVersion = %d", when, v)
		}
		if got, _ := p.Ad.EvaluateAttrString("_htc_Description"); got != "a lab" {
			t.Errorf("%s: _htc_Description = %q", when, got)
		}
	}
	check(s, "before restart")

	runCondorTool(t, h, "condor_restart", "-fast", "-schedd")
	deadline := time.Now().Add(60 * time.Second)
	for {
		if s2, err := locate(); err == nil {
			if u, err := alice(s2); err == nil && u != nil {
				s = s2
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the schedd did not come back after the restart")
		}
		time.Sleep(time.Second)
	}
	check(s, "after restart")
}
