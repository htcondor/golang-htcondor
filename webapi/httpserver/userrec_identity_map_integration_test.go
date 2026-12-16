//go:build integration

package httpserver

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// The userrec lookup against a real schedd: the member() constraints select
// the records libclassad holds, the identity maps to its account with the
// member projects (default first), and a disable at the schedd refuses it
// at the next read.
func TestUserrecLookupRealSchedd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if _, err := exec.LookPath("condor_master"); err != nil {
		t.Skip("condor_master not found in PATH")
	}
	harness := htcondor.SetupCondorHarnessWithConfig(t, "PERSISTENT_PROJECT_RECORDS = true\n")
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	loc, err := htcondor.NewCollector(harness.GetCollectorAddr()).LocateDaemon(ctx, "Schedd", "")
	if err != nil {
		t.Fatal(err)
	}
	schedd := htcondor.NewSchedd(loc.Name, loc.Address)
	if _, err := schedd.CreateUserRecord(ctx, "carol@test.example", true, htcondor.UserRecordAttrs{
		recattrs.SignInIdentities: []string{"carol@idp.example", `odd"one@idp.example`},
		recattrs.DefaultProject:   "zlab",
		recattrs.TokenLevels:      []string{"READ"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"alab", "zlab", "off"} {
		if _, err := schedd.CreateProjectRecord(ctx, p, p != "off", htcondor.UserRecordAttrs{
			recattrs.Members: []string{"carol@test.example"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	h := &Handler{logger: newTestLogger(t)}
	h.placementOnboard.records = schedd
	for _, ident := range []string{"carol@idp.example", `odd"one@idp.example`} {
		info, err := h.lookupUserrecAccount(ctx, ident)
		if err != nil {
			t.Fatalf("%s: %v", ident, err)
		}
		if info.Account != "carol@test.example" || !slices.Equal(info.Projects, []string{"zlab", "alab"}) ||
			!slices.Equal(info.Levels(), []string{"READ"}) || info.Directory != directoryRecords {
			t.Errorf("%s: %+v", ident, info)
		}
	}
	if _, err := h.lookupUserrecAccount(ctx, "CAROL@idp.example"); !errors.Is(err, errNoUserrecAccount) {
		t.Errorf("a differently-cased identity: %v", err)
	}
	// One identity removed, by the conditional edit libclassad evaluates;
	// then the last, which takes the attribute away.
	if err := h.removeSignInIdentity(ctx, "carol@test.example", `odd"one@idp.example`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.lookupUserrecAccount(ctx, `odd"one@idp.example`); !errors.Is(err, errNoUserrecAccount) {
		t.Errorf("the removed identity: %v", err)
	}
	if _, err := h.lookupUserrecAccount(ctx, "carol@idp.example"); err != nil {
		t.Errorf("the identity kept: %v", err)
	}
	if err := h.removeSignInIdentity(ctx, "carol@test.example", "carol@idp.example"); err != nil {
		t.Fatal(err)
	}
	if rec, err := h.ownerRecord(ctx, "carol@test.example"); err != nil || rec == nil || len(recattrs.Identities(rec.Ad)) != 0 {
		t.Errorf("after the last identity: %v %v", rec, err)
	}
	if _, err := schedd.EditUserRecord(ctx, htcondor.UserRecordOwner, "carol@test.example",
		htcondor.UserRecordAttrs{recattrs.SignInIdentities: []string{"carol@idp.example"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := schedd.DisableUserRecord(ctx, htcondor.UserRecordOwner, "carol@test.example", "review"); err != nil {
		t.Fatal(err)
	}
	var refusal *userrecRefusal
	if _, err := h.lookupUserrecAccount(ctx, "carol@idp.example"); !errors.As(err, &refusal) || !refusal.disabled {
		t.Errorf("a disabled record: %v", err)
	}
}
