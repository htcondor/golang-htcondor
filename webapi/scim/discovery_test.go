package scim

import (
	"net/url"
	"testing"
)

func TestServiceProviderConfigClaimsTheSubset(t *testing.T) {
	e := newEnv(t, envOpts{})
	spc := e.must(e.do("GET", "/ServiceProviderConfig", ""), 200).body
	want := map[string]bool{"patch": true, "bulk": false, "filter": true, "changePassword": false, "sort": false, "etag": true}
	for k, v := range want {
		if got := spc[k].(map[string]any)["supported"]; got != v {
			t.Errorf("%s.supported = %v, want %v", k, got, v)
		}
	}
	if spc["filter"].(map[string]any)["maxResults"] != float64(DefaultMaxResults) {
		t.Errorf("maxResults = %v", spc["filter"])
	}
	if spc["documentationUri"] == "" {
		t.Error("no documentationUri")
	}
	schemes := spc["authenticationSchemes"].([]any)
	if len(schemes) != 1 || schemes[0].(map[string]any)["type"] != "oauthbearertoken" {
		t.Errorf("authenticationSchemes = %v", schemes)
	}
	if loc := spc["meta"].(map[string]any)["location"]; loc != "https://ap.example.edu/scim/v2/ServiceProviderConfig" {
		t.Errorf("location = %v", loc)
	}
}

func TestResourceTypesFollowGroupsServed(t *testing.T) {
	e := newEnv(t, envOpts{})
	rts := e.must(e.do("GET", "/ResourceTypes", ""), 200).body
	if rts["totalResults"] != float64(1) {
		t.Fatalf("without a placementd: %v", rts)
	}
	u := e.must(e.do("GET", "/ResourceTypes/User", ""), 200).body
	exts := u["schemaExtensions"].([]any)
	if len(exts) != 1 || exts[0].(map[string]any)["schema"] != SchemaUserExtension || exts[0].(map[string]any)["required"] != false {
		t.Errorf("User extensions = %v", exts)
	}
	e.must(e.do("GET", "/ResourceTypes/Group", ""), 404)
	schemas := e.must(e.do("GET", "/Schemas", ""), 200).body
	if schemas["totalResults"] != float64(2) {
		t.Errorf("schemas without Groups = %v", schemas["totalResults"])
	}

	g := newEnv(t, envOpts{placement: true})
	if rts := g.must(g.do("GET", "/ResourceTypes", ""), 200).body; rts["totalResults"] != float64(2) {
		t.Fatalf("with a placementd: %v", rts)
	}
	if s := g.must(g.do("GET", "/Schemas", ""), 200).body; s["totalResults"] != float64(4) {
		t.Errorf("schemas with Groups = %v", s["totalResults"])
	}
}

// The Schemas document claims this server's mutability: userName and the
// Group displayName immutable, groups read-only, every string caseExact
// false, and none of the core attributes the subset does not keep.
func TestSchemasClaimMutability(t *testing.T) {
	e := newEnv(t, envOpts{placement: true})
	user := e.must(e.do("GET", "/Schemas/"+url.PathEscape(SchemaUser), ""), 200).body
	attrs := map[string]map[string]any{}
	for _, a := range user["attributes"].([]any) {
		m := a.(map[string]any)
		attrs[m["name"].(string)] = m
	}
	if attrs["userName"]["mutability"] != "immutable" || attrs["groups"]["mutability"] != "readOnly" ||
		attrs["active"]["mutability"] != "readWrite" {
		t.Errorf("User attributes = %v", attrs)
	}
	for _, unkept := range []string{"name", "displayName", "emails", "password"} {
		if _, ok := attrs[unkept]; ok {
			t.Errorf("the Schemas document lists %s, which is not kept", unkept)
		}
	}
	for name, a := range attrs {
		if a["type"] == "string" && a["caseExact"] != false {
			t.Errorf("%s caseExact = %v", name, a["caseExact"])
		}
	}
	group := e.must(e.do("GET", "/Schemas/"+url.PathEscape(SchemaGroup), ""), 200).body
	for _, a := range group["attributes"].([]any) {
		m := a.(map[string]any)
		if m["name"] == "displayName" && m["mutability"] != "immutable" {
			t.Errorf("displayName mutability = %v", m["mutability"])
		}
	}
	e.must(e.do("GET", "/Schemas/urn:nope", ""), 404)
}
