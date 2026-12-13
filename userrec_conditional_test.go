package htcondor

import (
	"slices"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
)

// A []string goes out as a ClassAd list of string literals, quoted so a
// value holding a quote or a backslash arrives as itself.
func TestUserRecordAttrsStringList(t *testing.T) {
	f := newFakeUserRecSchedd(t, okReply(t))
	s := NewSchedd("test", f.addr)
	want := []string{"alice@id.example", `odd"name\x`, ""}
	if _, err := s.EditUserRecord(placementTestContext(t), UserRecordOwner, "alice@ap.example",
		UserRecordAttrs{"_htc_SignInIdentities": want}); err != nil {
		t.Fatalf("EditUserRecord: %v", err)
	}
	got, ok := ClassAdStringList(f.ads[0], "_htc_SignInIdentities")
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("list = %q, %v; want %q", got, ok, want)
	}
}

// EditUserRecordIf selects the record by Requirements -- the key and the
// caller's condition, each scoped to TARGET -- so the schedd applies it only
// to a record still matching.
func TestEditUserRecordIfWireFormat(t *testing.T) {
	f := newFakeUserRecSchedd(t, okReply(t))
	s := NewSchedd("test", f.addr)
	if _, err := s.EditUserRecordIf(placementTestContext(t), UserRecordProject, `phys"ics`,
		"TARGET._htc_MembersVersion =?= 7",
		UserRecordAttrs{"_htc_MembersVersion": 8, "_htc_Members": []string{"a@x"}}); err != nil {
		t.Fatalf("EditUserRecordIf: %v", err)
	}
	if f.cmd != commands.EDIT_USERREC {
		t.Fatalf("cmd = %d", f.cmd)
	}
	ad := f.ads[0]
	if _, ok := ad.Lookup("Requirements"); !ok {
		t.Fatal("no Requirements")
	}
	// Evaluate it against candidate records rather than comparing text.
	match := func(name string, version int64) bool {
		target := classad.New()
		target.InsertAttrString("Name", name)
		target.InsertAttr("_htc_MembersVersion", version)
		m := classad.NewMatchClassAd(ad, target)
		v := m.EvaluateAttrLeft("Requirements")
		b, err := v.BoolValue()
		return err == nil && b
	}
	if !match(`phys"ics`, 7) {
		t.Error("the record at the expected version does not match")
	}
	if match(`phys"ics`, 8) {
		t.Error("a record at another version matches")
	}
	if match("other", 7) {
		t.Error("another record matches")
	}

	f.ads = nil
	on := true
	if _, err := s.UpdateUserRecordIf(placementTestContext(t), UserRecordOwner, "a@x",
		"TARGET._htc_ProvisionalDisabled =?= true", &on,
		UserRecordAttrs{"_htc_ProvisionalDisabled": nil}); err != nil {
		t.Fatalf("UpdateUserRecordIf: %v", err)
	}
	if f.cmd != commands.ENABLE_USERREC {
		t.Fatalf("cmd = %d", f.cmd)
	}
	if v, ok := f.ads[0].EvaluateAttrBool("_userrec_opt_update"); !ok || !v {
		t.Error("update option missing")
	}
	if !isDeleteRef(f.ads[0], "_htc_ProvisionalDisabled") {
		t.Error("the flag was not sent as a delete")
	}

	if _, err := s.EditUserRecordIf(placementTestContext(t), UserRecordOwner, "a@x", "TARGET.(", UserRecordAttrs{"X": 1}); err == nil {
		t.Error("a requirements expression that does not parse was sent")
	}
}

func TestClassAdStringList(t *testing.T) {
	ad := classad.New()
	ad.InsertAttrString("Csv", "a, b c")
	e, _ := classad.ParseExpr(`{"x", 3, "y"}`)
	ad.InsertExpr("L", e)
	ad.InsertAttr("N", 3)
	if got, ok := ClassAdStringList(ad, "Csv"); !ok || !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("Csv = %q", got)
	}
	if got, ok := ClassAdStringList(ad, "L"); !ok || !slices.Equal(got, []string{"x", "y"}) {
		t.Errorf("L = %q", got)
	}
	if got, ok := ClassAdStringList(ad, "N"); !ok || len(got) != 0 {
		t.Errorf("N = %q, %v", got, ok)
	}
	if _, ok := ClassAdStringList(ad, "Missing"); ok {
		t.Error("a missing attribute was reported present")
	}
}
