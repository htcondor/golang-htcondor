package recattrs

import (
	"slices"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

func ad(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	a, err := classad.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestLevels(t *testing.T) {
	cases := map[string][]string{
		`[User = "a@b"]`:                {"READ", "WRITE"},
		`[_htc_TokenLevels = {"read"}]`: {"READ"},
		`[_htc_TokenLevels = {"WRITE", "ADMINISTRATOR", "read"}]`: {"READ", "WRITE"},
		`[_htc_TokenLevels = {}]`:                                 {},
		`[_htc_TokenLevels = "WRITE"]`:                            {"WRITE"},
		`[_htc_TokenLevels = 3]`:                                  {},
	}
	for text, want := range cases {
		if got := Levels(ad(t, text)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
	if !AllLevels([]string{"write", "READ"}) || AllLevels([]string{"READ"}) {
		t.Error("AllLevels")
	}
}

func TestIdentitiesAndFlags(t *testing.T) {
	a := ad(t, `[_htc_SignInIdentities = {"Alice@idp", "bob@idp"}; _htc_ProvisionalExpires = 1900000000; _htc_ProvisionalDisabled = 1]`)
	if !HasIdentity(a, "Alice@idp") || HasIdentity(a, "alice@idp") {
		t.Error("HasIdentity must compare exactly")
	}
	if got := ProvisionalExpiry(a); !got.Equal(time.Unix(1900000000, 0)) {
		t.Errorf("ProvisionalExpiry = %v", got)
	}
	if !Flag(a, ProvisionalDisabled) || Flag(a, "Missing") {
		t.Error("Flag")
	}
	if Deleted(a) {
		t.Error("Deleted on an unmarked record")
	}
	if !Deleted(ad(t, `[ScimDeleted = true]`)) || Deleted(ad(t, `[ScimDeleted = true; _htc_ScimDeleted = false]`)) {
		t.Error("Deleted must read the old name only where the new one is absent")
	}
	if ProvisionalExpiry(ad(t, `[X = 1]`)) != (time.Time{}) {
		t.Error("ProvisionalExpiry of a record without one")
	}
}

func TestConstraintsQuote(t *testing.T) {
	c := IdentityConstraint(`x"y\z`)
	if _, err := classad.ParseExpr(c); err != nil {
		t.Fatalf("%s: %v", c, err)
	}
	a := ad(t, `[_htc_SignInIdentities = {"x\"y\\z"}]`)
	e, _ := classad.ParseExpr(c)
	if b, err := e.Eval(a).BoolValue(); err != nil || !b {
		t.Errorf("%s does not select the record", c)
	}
	if _, err := classad.ParseExpr(MemberConstraint(`a"b`)); err != nil {
		t.Error(err)
	}
}

func TestNormalizeIdentity(t *testing.T) {
	for in, want := range map[string]string{
		"Alice@IDP.Example":                    "Alice@idp.example",
		"a@b@C.org":                            "a@b@c.org",
		"HTTP://CILogon.Org/serverA/users/ABC": "http://cilogon.org/serverA/users/ABC",
		"https://Host.Example":                 "https://host.example",
		" plain ":                              "plain", //nolint:gocritic // the spaces are the input
	} {
		if got := NormalizeIdentity(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	a := ad(t, `[_htc_SignInIdentities = {"Alice@IDP.example"}]`)
	if !HasIdentity(a, "Alice@idp.EXAMPLE") || HasIdentity(a, "alice@idp.example") {
		t.Error("HasIdentity must ignore the domain's case and keep the user part's")
	}
}
