package scim

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// fakeAccessGroups is htcondor-api's access groups in memory.
type fakeAccessGroups struct {
	groups map[string]*AccessGroupInfo
}

func (f *fakeAccessGroups) ListAccessGroups(context.Context) ([]AccessGroupInfo, error) {
	var out []AccessGroupInfo
	for _, g := range f.groups {
		out = append(out, *g)
	}
	return out, nil
}

func (f *fakeAccessGroups) CreateAccessGroup(_ context.Context, name, description string) error {
	if f.groups[name] != nil {
		return errorf(http.StatusConflict, ScimTypeUniqueness, "exists")
	}
	f.groups[name] = &AccessGroupInfo{Name: name, Description: description}
	return nil
}

func (f *fakeAccessGroups) SetAccessGroupMembers(_ context.Context, name string, want []AccessGroupMember) error {
	g := f.groups[name]
	if g == nil {
		return errNotFound("Group", name)
	}
	g.Members = nil
	for _, m := range want {
		if m.Expires.IsZero() && name == "access:provisional" {
			m.Expires = time.Unix(1_900_000_000, 0)
		}
		g.Members = append(g.Members, m)
	}
	return nil
}

func (f *fakeAccessGroups) DeleteAccessGroup(_ context.Context, name string) error {
	delete(f.groups, name)
	return nil
}

type fakeDetails map[string]map[string]MemberDetail

func (f fakeDetails) MemberDetails(_ context.Context, project string) (map[string]MemberDetail, error) {
	return f[project], nil
}

func newRecordsGroupEnv(t *testing.T) (*env, *fakeAccessGroups) {
	t.Helper()
	e := newEnv(t, envOpts{})
	ag := &fakeAccessGroups{groups: map[string]*AccessGroupInfo{
		"access:provisional": {Name: "access:provisional", Members: []AccessGroupMember{
			{User: "pat@ap.example", Expires: time.Unix(1_900_000_000, 0)},
		}},
	}}
	e.dir = NewAPDirectory(APDirectoryConfig{
		Records: e.schedd, Domain: testDomain, Now: e.clock.Now, RecordGroups: true, AccessGroups: ag,
		MemberDetails: fakeDetails{"lab": {"alice@ap.example": {Role: "lead", Expires: time.Unix(1_950_000_000, 0)}}},
	})
	e.h.dir = e.dir
	e.schedd.addOwner(t, `[User = "alice@ap.example"]`)
	e.schedd.addOwner(t, `[User = "bob@ap.example"]`)
	e.schedd.addOwner(t, `[User = "pat@ap.example"]`)
	e.schedd.addProject(t, `[Name = "lab"; _htc_Members = {"alice@ap.example", "carol@other.example"}; _htc_MembersVersion = 3; _htc_Description = "A lab"]`)
	e.schedd.addProject(t, `[Name = "access:sneaky"; _htc_Members = {"bob@ap.example"}]`)
	return e, ag
}

func TestRecordGroupsReadBothTypes(t *testing.T) {
	e, _ := newRecordsGroupEnv(t)
	l := e.must(e.do("GET", "/Groups", ""), 200).body
	ids := []string{}
	for _, r := range l["Resources"].([]any) {
		ids = append(ids, r.(map[string]any)["id"].(string))
	}
	if !slices.Equal(ids, []string{"access:provisional", "lab"}) {
		t.Fatalf("groups = %v (a project record named access: must be left out)", ids)
	}
	lab := e.must(e.do("GET", "/Groups/lab", ""), 200).body
	ext := lab[SchemaGroupExtension].(map[string]any)
	if ext["type"] != "project" || ext["description"] != "A lab" {
		t.Errorf("lab extension = %v", ext)
	}
	if fmt.Sprint(ext["memberDetails"]) != "[map[expires:"+time.Unix(1_950_000_000, 0).UTC().Format(time.RFC3339)+" role:lead value:alice]]" {
		t.Errorf("memberDetails = %v", ext["memberDetails"])
	}
	if ms := lab["members"].([]any); len(ms) != 1 {
		t.Errorf("members outside the domain were served: %v", ms)
	}
	prov := e.must(e.do("GET", "/Groups/access:provisional", ""), 200).body
	if prov[SchemaGroupExtension].(map[string]any)["type"] != "access" {
		t.Errorf("provisional = %v", prov)
	}
	// The type filter selects one type.
	l = e.must(e.do("GET", `/Groups?filter=`+urlQuery(SchemaGroupExtension+`:type eq "project"`), ""), 200).body
	if l["totalResults"] != float64(1) {
		t.Errorf("type eq project matched %v", l["totalResults"])
	}
	// A user's groups are the projects and access groups listing them.
	u := e.must(e.do("GET", "/Users/pat", ""), 200).body
	if fmt.Sprint(u["groups"]) != "[map[display:access:provisional value:access:provisional]]" {
		t.Errorf("pat's groups = %v", u["groups"])
	}
}

func TestRecordGroupsWriteProjects(t *testing.T) {
	e, _ := newRecordsGroupEnv(t)
	// A new project: the record with its members and version 1.
	e.must(e.do("POST", "/Groups", `{"displayName":"physics","members":[{"value":"alice"}],"`+SchemaGroupExtension+`":{"description":"P"}}`), 201)
	rec := e.schedd.projects["physics"]
	if got := recattrs.MembersOf(rec); !slices.Equal(got, []string{"alice@ap.example"}) {
		t.Errorf("members = %q", got)
	}
	if v, _ := rec.EvaluateAttrInt(recattrs.MembersVersion); v != 1 {
		t.Errorf("version = %d", v)
	}
	e.must(e.do("POST", "/Groups", `{"displayName":"physics"}`), 409)
	e.must(e.do("POST", "/Groups", `{"displayName":"no.dots"}`), 400)
	e.must(e.do("POST", "/Groups", `{"displayName":"lab","members":[{"value":"nobody"}]}`), 409)
	e.must(e.do("POST", "/Groups", `{"displayName":"new2","members":[{"value":"nobody"}]}`), 400)

	// A PATCH add is a compare-and-set that keeps members outside the
	// domain.
	e.must(e.do("PATCH", "/Groups/lab", `{"Operations":[{"op":"add","path":"members","value":[{"value":"bob"}]}]}`), 200)
	lab := e.schedd.projects["lab"]
	if got := recattrs.MembersOf(lab); !slices.Contains(got, "bob@ap.example") || !slices.Contains(got, "carol@other.example") {
		t.Errorf("lab members = %q", got)
	}
	if v, _ := lab.EvaluateAttrInt(recattrs.MembersVersion); v != 4 {
		t.Errorf("lab version = %d", v)
	}

	// If-Match from before somebody else's change: 412, nothing written.
	g := e.must(e.do("GET", "/Groups/lab", "", "Cache-Control", "no-cache"), 200)
	etag := g.header.Get("ETag")
	if _, err := e.schedd.EditUserRecordIf(t.Context(), htcondor.UserRecordProject, "lab", "", htcondor.UserRecordAttrs{
		recattrs.Members: []string{"alice@ap.example", "bob@ap.example", "pat@ap.example", "carol@other.example"}, recattrs.MembersVersion: 5,
	}); err != nil {
		t.Fatal(err)
	}
	e.must(e.do("PATCH", "/Groups/lab", `{"Operations":[{"op":"remove","path":"members[value eq \"bob\"]"}]}`, "If-Match", etag), 412)
	if got := recattrs.MembersOf(lab); !slices.Contains(got, "bob@ap.example") {
		t.Errorf("a failed conditional write changed the members: %q", got)
	}
	// The compare-and-set itself: a write from a version that moved after
	// the read is refused when conditional, re-read and applied when not.
	stale, err := e.dir.getRecordGroup(t.Context(), "lab")
	if err != nil {
		t.Fatal(err)
	}
	e.schedd.mu.Lock()
	lab.InsertAttr(recattrs.MembersVersion, 9)
	e.schedd.mu.Unlock()
	w := GroupWrite{ID: "lab", Members: []string{"alice"}, Description: stale.Description, Enabled: true}
	if err := e.dir.casProject(t.Context(), stale, w, true); !errors.Is(err, errPreconditionFailed) {
		t.Errorf("conditional write from a stale version: %v", err)
	}
	if got := recattrs.MembersOf(lab); !slices.Contains(got, "pat@ap.example") {
		t.Errorf("the refused write changed the members: %q", got)
	}
	// Without If-Match it re-reads and applies.
	e.must(e.do("PATCH", "/Groups/lab", `{"Operations":[{"op":"remove","path":"members[value eq \"bob\"]"}]}`), 200)
	if got := recattrs.MembersOf(lab); slices.Contains(got, "bob@ap.example") {
		t.Errorf("bob was not removed: %q", got)
	}
	e.must(e.do("DELETE", "/Groups/physics", ""), 204)
	if e.schedd.projects["physics"] != nil {
		t.Error("the project record was not deleted")
	}
}

func TestRecordGroupsWriteAccessGroups(t *testing.T) {
	e, ag := newRecordsGroupEnv(t)
	e.must(e.do("POST", "/Groups", `{"displayName":"access:staff","members":[{"value":"bob"}]}`), 201)
	if g := ag.groups["access:staff"]; g == nil || len(g.Members) != 1 || g.Members[0].User != "bob@ap.example" {
		t.Fatalf("access:staff = %+v", g)
	}
	e.must(e.do("POST", "/Groups", `{"displayName":"access:bad name"}`), 400)
	// Granting provisional access by adding a member.
	e.must(e.do("PATCH", "/Groups/access:provisional", `{"Operations":[{"op":"add","path":"members","value":[{"value":"alice"}]}]}`), 200)
	prov := ag.groups["access:provisional"]
	if len(prov.Members) != 2 {
		t.Errorf("provisional members = %+v", prov.Members)
	}
	// pat keeps the expiry they had.
	for _, m := range prov.Members {
		if m.User == "pat@ap.example" && !m.Expires.Equal(time.Unix(1_900_000_000, 0)) {
			t.Errorf("pat's expiry changed: %v", m.Expires)
		}
	}
	e.must(e.do("PATCH", "/Groups/access:staff", `{"Operations":[{"op":"replace","path":"`+SchemaGroupExtension+`:description","value":"x"}]}`), 400)
	e.must(e.do("DELETE", "/Groups/access:staff", ""), 204)
	if ag.groups["access:staff"] != nil {
		t.Error("access:staff was not deleted")
	}
}

func urlQuery(s string) string {
	return strings.NewReplacer(" ", "+", `"`, "%22", ":", "%3A").Replace(s)
}

var _ = htcondor.UserRecordProject

// An unconditional membership write that loses the compare-and-set applies
// its own change to the group as read again: a member added meanwhile is
// kept, and the request's additions and removals still apply.
func TestUnconditionalMemberWriteKeepsConcurrentChanges(t *testing.T) {
	e, _ := newRecordsGroupEnv(t)
	ctx := context.Background()
	cur, err := e.dir.getRecordGroup(ctx, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cur.Members, "alice") {
		t.Fatalf("lab members = %q", cur.Members)
	}
	// Meanwhile bob is added on the projects page, moving the version.
	e.schedd.mu.Lock()
	ad := e.schedd.projects["lab"]
	v, _ := ad.EvaluateAttrInt(recattrs.MembersVersion)
	applyAttrs(ad, map[string]any{
		recattrs.Members:        append(recattrs.MembersOf(ad), "bob@ap.example"),
		recattrs.MembersVersion: v + 1,
	}, true)
	e.schedd.mu.Unlock()
	// SCIM adds pat and removes alice, from its stale read.
	want := slices.DeleteFunc(slices.Clone(cur.Members), func(m string) bool { return m == "alice" })
	w := GroupWrite{ID: "lab", Members: sortedUnique(append(want, "pat")), Description: cur.Description, Enabled: cur.Enabled}
	if _, err := e.dir.updateRecordGroup(ctx, cur, w, false); err != nil {
		t.Fatal(err)
	}
	got := recattrs.MembersOf(e.schedd.projects["lab"])
	if !slices.Contains(got, "bob@ap.example") || !slices.Contains(got, "pat@ap.example") || slices.Contains(got, "alice@ap.example") {
		t.Errorf("members = %q", got)
	}
}

// Project names are the schedd's, regardless of case: creating "LAB" while
// "lab" exists is a conflict, and lab -- disabled -- stays as it is.
func TestCreateProjectGroupInAnotherCase(t *testing.T) {
	e, _ := newRecordsGroupEnv(t)
	e.schedd.mu.Lock()
	e.schedd.projects["lab"].InsertAttr("Enabled", 0)
	e.schedd.mu.Unlock()
	e.must(e.do("POST", "/Groups", `{"displayName":"LAB"}`), 409)
	if recordEnabled(e.schedd.projects["lab"]) || len(e.schedd.projects) != 2 {
		t.Errorf("lab = %v; %d project records", e.schedd.projects["lab"], len(e.schedd.projects))
	}
	if g := e.must(e.do("GET", "/Groups/LAB", ""), 200).body; g["displayName"] != "lab" {
		t.Errorf("GET /Groups/LAB = %v", g)
	}
}

// A project SCIM creates carries its creation metadata, read-only; later
// writes leave it as it was.
func TestProjectGroupCreationMetadata(t *testing.T) {
	e, _ := newRecordsGroupEnv(t)
	g := e.must(e.do("POST", "/Groups", `{"displayName":"physics","members":[{"value":"alice"}]}`), 201).body
	at, by := recattrs.Created(e.schedd.projects["physics"])
	if at.IsZero() || by != "scim:apikey:k1" {
		t.Fatalf("creation metadata = %v %q", at, by)
	}
	gext, _ := g[SchemaGroupExtension].(map[string]any)
	if gext["createdBy"] != by || g["meta"].(map[string]any)["created"] != at.Format(time.RFC3339) {
		t.Errorf("representation = %v", g)
	}
	if r := e.must(e.do("PATCH", "/Groups/physics", `{"Operations":[{"op":"replace","path":"`+SchemaGroupExtension+`:createdBy","value":"x"}]}`), 400); !strings.Contains(r.raw, "read-only") {
		t.Errorf("PATCH createdBy: %s", r.raw)
	}
	e.clock.advance(time.Hour)
	e.must(e.do("PATCH", "/Groups/physics", `{"Operations":[{"op":"add","path":"members","value":[{"value":"bob"}]},
		{"op":"replace","path":"`+SchemaGroupExtension+`:description","value":"P2"}]}`), 200)
	if at2, by2 := recattrs.Created(e.schedd.projects["physics"]); !at2.Equal(at) || by2 != by {
		t.Errorf("after edits: %v %q", at2, by2)
	}
}
