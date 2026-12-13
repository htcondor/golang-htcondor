package scim

import (
	"slices"
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
)

func gext(body map[string]any) map[string]any {
	m, _ := body[SchemaGroupExtension].(map[string]any)
	return m
}

func memberIDs(body map[string]any) []string {
	var out []string
	ms, _ := body["members"].([]any)
	for _, m := range ms {
		out = append(out, m.(map[string]any)["value"].(string))
	}
	return out
}

func groupEnv(t *testing.T) *env {
	e := newEnv(t, envOpts{mirror: true, placement: true})
	for _, n := range []string{"alice", "bob", "carol"} {
		e.schedd.addOwner(t, `[User = "`+n+`@ap.example"]`)
	}
	e.place.addProject("physics-lab", "Physics")
	e.place.addProject("chem", "")
	e.place.addAccount("alice@ap.example", htcondor.PlacementSourceInternal, "physics-lab")
	e.place.addAccount("bob@ap.example", htcondor.PlacementSourceInternal, "physics-lab", "chem")
	e.place.addAccount("mapped@ap.example", htcondor.PlacementSourceMapfile, "chem")
	e.place.addAccount("remote@other.example", htcondor.PlacementSourceInternal, "chem")
	e.schedd.addProject(t, `[Name = "chem"; Enabled = 0; DisableReason = "audit"]`)
	e.mirror.sync()
	return e
}

func TestGroupMapping(t *testing.T) {
	e := groupEnv(t)
	g := e.must(e.do("GET", "/Groups/physics-lab", ""), 200).body
	if g["id"] != "physics-lab" || g["displayName"] != "physics-lab" || gext(g)["description"] != "Physics" || gext(g)["enabled"] != true {
		t.Errorf("physics-lab = %v", g)
	}
	if got := memberIDs(g); strings.Join(got, ",") != "alice,bob" {
		t.Errorf("members = %v", got)
	}
	c := e.must(e.do("GET", "/Groups/chem", ""), 200).body
	if gext(c)["enabled"] != false || gext(c)["disableReason"] != "audit" {
		t.Errorf("chem = %v", c)
	}
	// Accounts outside the domain are not Users, so not members.
	if got := memberIDs(c); strings.Join(got, ",") != "bob,mapped" {
		t.Errorf("chem members = %v", got)
	}
	e.must(e.do("GET", "/Groups/nope", ""), 404)
	// A User's groups come from its account.
	u := e.must(e.do("GET", "/Users/bob", ""), 200).body
	gs := u["groups"].([]any)
	if len(gs) != 2 || gs[0].(map[string]any)["value"] != "chem" {
		t.Errorf("bob groups = %v", gs)
	}
	// Filters on the project record; a project with no record is enabled.
	l := e.must(e.do("GET", "/Groups?filter=enabled+eq+true", ""), 200).body
	if l["totalResults"] != float64(1) || l["Resources"].([]any)[0].(map[string]any)["id"] != "physics-lab" {
		t.Errorf("enabled groups = %v", l)
	}
	l = e.must(e.do("GET", `/Groups?filter=displayName+sw+%22CH%22`, ""), 200).body
	if l["totalResults"] != float64(1) {
		t.Errorf("sw CH = %v", l)
	}
	// A constraint sees records as stored: physics-lab has none.
	l = e.must(e.do("GET", `/Groups?constraint=true`, ""), 200).body
	if l["totalResults"] != float64(1) {
		t.Errorf("constraint=true = %v", l)
	}
}

func TestGroupLifecycle(t *testing.T) {
	e := groupEnv(t)
	// POST a user creates its account, with no grants.
	e.must(e.do("POST", "/Users", `{"userName":"dave"}`), 201)
	if a := e.place.accounts["dave@ap.example"]; a == nil || len(a.Projects) != 0 {
		t.Fatalf("account for dave = %+v", a)
	}

	created := e.must(e.do("POST", "/Groups", `{"displayName":"bio","members":[{"value":"alice"},{"value":"dave"}],
		"`+SchemaGroupExtension+`":{"description":"Biology","enabled":false,"disableReason":"setup"}}`), 201).body
	if strings.Join(memberIDs(created), ",") != "alice,dave" || gext(created)["enabled"] != false || gext(created)["description"] != "Biology" {
		t.Fatalf("created = %v", created)
	}
	if rec := e.schedd.projects["bio"]; rec == nil || recordEnabled(rec) {
		t.Fatalf("schedd project record = %v", rec)
	}
	if !slices.Contains(e.place.comments, "scim apikey:k1") {
		t.Errorf("placementd history comments = %v", e.place.comments)
	}
	e.must(e.do("POST", "/Groups", `{"displayName":"bio"}`), 409)
	// Members must be users.
	if r := e.must(e.do("PATCH", "/Groups/bio", `{"Operations":[{"op":"add","path":"members","value":[{"value":"ghost"}]}]}`), 400); r.body["scimType"] != ScimTypeInvalidValue {
		t.Errorf("ghost member = %v", r.body)
	}

	// add, remove by value path, enable.
	r := e.must(e.do("PATCH", "/Groups/bio", `{"schemas":["`+SchemaPatchOp+`"],"Operations":[
		{"op":"add","path":"members","value":[{"value":"bob"}]},
		{"op":"remove","path":"members[value eq \"alice\"]"},
		{"op":"replace","path":"`+SchemaGroupExtension+`:enabled","value":true}]}`), 200).body
	if strings.Join(memberIDs(r), ",") != "bob,dave" || gext(r)["enabled"] != true {
		t.Errorf("after PATCH = %v", r)
	}
	if slices.Contains(e.place.accounts["alice@ap.example"].Projects, "bio") {
		t.Error("alice still holds bio")
	}
	// A member whose DefaultProject is the group loses it with the grant.
	e.place.accounts["bob@ap.example"].DefaultProject = "bio"
	e.must(e.do("PATCH", "/Groups/bio", `{"Operations":[{"op":"remove","path":"members","value":[{"value":"bob"}]}]}`), 200)
	if a := e.place.accounts["bob@ap.example"]; a.DefaultProject != "" || slices.Contains(a.Projects, "bio") {
		t.Errorf("bob after removal = %+v", a)
	}
	if ev := e.audit.last(); ev.Type != audit.AppSCIMGroup || ev.Details["Op"] != "member_remove" {
		t.Errorf("audit = %+v", ev)
	}
	// PUT replaces members and the extension.
	p := e.must(e.do("PUT", "/Groups/bio", `{"displayName":"bio","members":[{"value":"carol"}]}`), 200).body
	if strings.Join(memberIDs(p), ",") != "carol" || gext(p)["description"] != nil {
		t.Errorf("after PUT = %v", p)
	}
	e.must(e.do("PUT", "/Groups/bio", `{"displayName":"bio2"}`), 400)

	// DELETE: placementd project gone with its grants, record disabled.
	e.must(e.do("DELETE", "/Groups/bio", ""), 204)
	if e.place.projects["bio"] != nil || slices.Contains(e.place.accounts["carol@ap.example"].Projects, "bio") {
		t.Error("the placementd still has bio")
	}
	if rec := e.schedd.projects["bio"]; recordEnabled(rec) {
		t.Error("the schedd project record is still enabled")
	}
	e.must(e.do("GET", "/Groups/bio", ""), 404)
}

func TestMapfileOwnedAccountIsMutability(t *testing.T) {
	e := groupEnv(t)
	r := e.must(e.do("PATCH", "/Groups/chem", `{"Operations":[{"op":"remove","path":"members[value eq \"mapped\"]"}]}`), 409).body
	if r["scimType"] != ScimTypeMutability || !strings.Contains(r["detail"].(string), "mapfile") {
		t.Errorf("409 = %v", r)
	}
}

// Without If-Match a version mismatch is retried; with it, the versions
// read in step 1 go with the write and a mismatch is 412.
func TestGroupMembershipVersions(t *testing.T) {
	e := groupEnv(t)
	e.place.addAccount("carol@ap.example", htcondor.PlacementSourceInternal)
	e.place.bumpBefore = 2
	e.must(e.do("PATCH", "/Groups/physics-lab", `{"Operations":[{"op":"add","path":"members","value":[{"value":"carol"}]}]}`), 200)
	if n := len(e.place.edits); n != 3 {
		t.Errorf("%d edit attempts, want 3 (two mismatches, then success)", n)
	}
	e.place.edits = nil
	e.place.bumpBefore = membershipRetries
	e.must(e.do("PATCH", "/Groups/physics-lab", `{"Operations":[{"op":"remove","path":"members[value eq \"carol\"]"}]}`), 409)
	if n := len(e.place.edits); n != membershipRetries {
		t.Errorf("%d attempts, want %d", n, membershipRetries)
	}

	g := e.must(e.do("GET", "/Groups/physics-lab", "", "Cache-Control", "no-cache"), 200)
	etag := g.header.Get("ETag")
	e.place.edits = nil
	e.place.bumpBefore = 1
	r := e.must(e.do("PATCH", "/Groups/physics-lab", `{"Operations":[{"op":"remove","path":"members[value eq \"alice\"]"}]}`, "If-Match", etag), 412)
	if len(e.place.edits) != 1 || r.header.Get("ETag") == "" {
		t.Errorf("conditional mismatch: %d attempts, ETag %q", len(e.place.edits), r.header.Get("ETag"))
	}
	if !slices.Contains(e.place.accounts["alice@ap.example"].Projects, "physics-lab") {
		t.Error("a conditional write that failed was applied")
	}
	// A conditional write with a current ETag goes through.
	etag = e.must(e.do("GET", "/Groups/physics-lab", "", "Cache-Control", "no-cache"), 200).header.Get("ETag")
	e.must(e.do("PATCH", "/Groups/physics-lab", `{"Operations":[{"op":"replace","path":"`+SchemaGroupExtension+`:description","value":"New"}]}`, "If-Match", etag), 200)
	if e.place.projects["physics-lab"].Description != "New" {
		t.Error("the description was not written")
	}
}

// POST /Groups onto a schedd project someone disabled is 409, and the
// project stays disabled; onto an enabled one it is taken up.
func TestCreateGroupOntoExistingRecord(t *testing.T) {
	e := groupEnv(t)
	e.schedd.addProject(t, `[Name = "old"; Enabled = 0; DisableReason = "closed"]`)
	r := e.must(e.do("POST", "/Groups", `{"displayName":"old"}`), 409).body
	if r["scimType"] != ScimTypeUniqueness {
		t.Errorf("409 = %v", r)
	}
	if recordEnabled(e.schedd.projects["old"]) || e.place.projects["old"] != nil {
		t.Error("a refused create changed the project")
	}
	e.schedd.addProject(t, `[Name = "used"; Enabled = 1]`)
	e.must(e.do("POST", "/Groups", `{"displayName":"used"}`), 201)
}

// The mapfile owns an account's and a project's state, not only their
// membership.
func TestMapfileOwnedStateIsMutability(t *testing.T) {
	e := groupEnv(t)
	e.schedd.addOwner(t, `[User = "mapped@ap.example"]`)
	for _, req := range []struct{ method, body string }{
		{"PATCH", `{"Operations":[{"op":"replace","path":"active","value":false}]}`},
		{"PUT", `{"userName":"mapped","externalId":"x"}`},
		{"DELETE", ""},
	} {
		r := e.must(e.do(req.method, "/Users/mapped", req.body), 409).body
		if r["scimType"] != ScimTypeMutability || !strings.Contains(r["detail"].(string), "mapfile") {
			t.Errorf("%s: %v", req.method, r)
		}
	}
	if !recordEnabled(e.schedd.owner("mapped@ap.example")) {
		t.Error("a mapfile-owned user was disabled")
	}
	e.place.projects["chem"].Source = htcondor.PlacementSourceMapfile
	e.must(e.do("PATCH", "/Groups/chem", `{"Operations":[{"op":"replace","path":"`+SchemaGroupExtension+`:enabled","value":true}]}`), 409)
	e.must(e.do("DELETE", "/Groups/chem", ""), 409)
	if e.place.projects["chem"] == nil {
		t.Error("a mapfile-owned project was deleted")
	}
}
