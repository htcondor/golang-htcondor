package scim

import (
	"encoding/json"
	"strings"
	"testing"
)

// RFC 8785's own examples (section 3.2.2 and appendix B).
func TestCanonicalJSONMatchesRFC8785(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"numbers":[333333333.33333329,1E30,4.50,2e-3,0.000000000000000000000000001],"string":"\u20ac$\u000F\u000aA'\u0042\u0022\u005c\\\"\/","literals":[null,true,false]}`,
			`{"literals":[null,true,false],"numbers":[333333333.3333333,1e+30,4.5,0.002,1e-27],"string":"€$\u000f\nA'B\"\\\\\"/"}`},
		{`{"\u20ac":"Euro Sign","\r":"Carriage Return","\ufb33":"Hebrew Letter Dalet With Dagesh","1":"One","\ud83d\ude00":"Emoji: Grinning Face","\u0080":"Control","\u00f6":"Latin Small Letter O With Diaeresis"}`,
			"{\"\\r\":\"Carriage Return\",\"1\":\"One\",\"\u0080\":\"Control\",\"\u00f6\":\"Latin Small Letter O With Diaeresis\",\"\u20ac\":\"Euro Sign\",\"\U0001f600\":\"Emoji: Grinning Face\",\"\ufb33\":\"Hebrew Letter Dalet With Dagesh\"}"},
	}
	for _, c := range cases {
		var v any
		if err := json.Unmarshal([]byte(c.in), &v); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		canonicalJSON(&b, v)
		if b.String() != c.want {
			t.Errorf("canonical form\n got %s\nwant %s", b.String(), c.want)
		}
	}
}

func TestETagIsStrongAndIgnoresMeta(t *testing.T) {
	u := &User{ID: "alice", Active: false, ExternalID: "comanage:1234", DisableReason: "Account review",
		GroupsServed: true, Groups: []string{"physics-lab"}}
	rep := userRepresentation(u)
	e1 := computeETag(rep)
	if !strings.HasPrefix(e1, `"`) || strings.HasPrefix(e1, "W/") || len(e1) != 24 {
		t.Fatalf("ETag %s is not a quoted 128-bit base64url value", e1)
	}
	rep["meta"] = map[string]any{"location": "https://elsewhere/x", "version": "whatever"}
	if e2 := computeETag(rep); e2 != e1 {
		t.Errorf("meta changed the ETag: %s vs %s", e1, e2)
	}
	// Map iteration order is random; the canonical form is not.
	for range 50 {
		if computeETag(userRepresentation(u)) != e1 {
			t.Fatal("the ETag of one state differs between computations")
		}
	}
}

// Any change to an attribute served changes the ETag.
func TestETagChangesWithEveryServedAttribute(t *testing.T) {
	base := func() *User {
		return &User{ID: "alice", Active: true, ExternalID: "x", GroupsServed: true, Groups: []string{"a"},
			APs: []APState{{Name: "ap1", Active: true}}}
	}
	ref := computeETag(userRepresentation(base()))
	mutations := map[string]func(*User){
		"id":            func(u *User) { u.ID = "bob" },
		"active":        func(u *User) { u.Active = false },
		"externalId":    func(u *User) { u.ExternalID = "y" },
		"no externalId": func(u *User) { u.ExternalID = "" },
		"disableReason": func(u *User) { u.DisableReason = "r" },
		"groups":        func(u *User) { u.Groups = []string{"a", "b"} },
		"no groups":     func(u *User) { u.Groups = nil },
		"aps":           func(u *User) { u.APs[0].Active = false },
		"aps reason":    func(u *User) { u.APs[0].DisableReason = "r" },
	}
	for name, m := range mutations {
		u := base()
		m(u)
		if computeETag(userRepresentation(u)) == ref {
			t.Errorf("changing %s left the ETag unchanged", name)
		}
	}
	g := &Group{ID: "lab", Members: []string{"alice"}, Enabled: true}
	gref := computeETag(groupRepresentation(g))
	for name, m := range map[string]func(*Group){
		"members":     func(g *Group) { g.Members = []string{"alice", "bob"} },
		"description": func(g *Group) { g.Description = "d" },
		"enabled":     func(g *Group) { g.Enabled = false },
		"reason":      func(g *Group) { g.DisableReason = "r" },
	} {
		cp := *g
		m(&cp)
		if computeETag(groupRepresentation(&cp)) == gref {
			t.Errorf("changing %s left the group ETag unchanged", name)
		}
	}
	// Source-side versions are not part of the representation.
	cp := *g
	cp.projectVersion = 99
	if computeETag(groupRepresentation(&cp)) != gref {
		t.Error("the placementd version leaked into the ETag")
	}
}

func TestETagComparison(t *testing.T) {
	cur := `"abc"`
	if !strongMatch(parseETagList(`"x", "abc"`), cur) {
		t.Error("a listed strong tag did not match")
	}
	if strongMatch(parseETagList(`W/"abc"`), cur) {
		t.Error("If-Match matched a weak tag; RFC 9110 strong comparison never does")
	}
	if !strongMatch(parseETagList(`*`), cur) {
		t.Error("* did not match an existing resource")
	}
	if !weakMatch(parseETagList(`W/"abc"`), cur) {
		t.Error("If-None-Match's weak comparison did not match")
	}
	if weakMatch(parseETagList(`"abd"`), cur) {
		t.Error("a different tag matched")
	}
}
