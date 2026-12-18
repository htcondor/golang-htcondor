package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// projectsEnv has a project "lab" led (in the database) by lena, with
// member mo, and users nia and pat who are in no project.
type projectsEnv struct {
	*recordsEnv
}

func newProjectsEnv(t *testing.T) *projectsEnv {
	t.Helper()
	e := &projectsEnv{newRecordsEnv(t, "gen%02d:1-3")}
	e.s.projectLeads.dbLeads = e.s.dbLedProjects
	for _, u := range []string{"lena", "mo", "nia"} {
		e.recs.add(t, `[User = "`+u+`@ap.example"]`)
	}
	e.recs.add(t, `[Name = "lab"; _htc_Members = {"mo@ap.example"}; _htc_MembersVersion = 1]`)
	e.recs.add(t, `[Name = "other"; _htc_Members = {"nia@ap.example"}; _htc_MembersVersion = 1]`)
	if err := e.s.setMemberMeta(context.Background(), "lab", "lena@ap.example", projectRoleLead, time.Time{}, "root"); err != nil {
		t.Fatal(err)
	}
	return e
}

// as performs a request as user, an administrator when admin.
func (e *projectsEnv) as(t *testing.T, user string, admin bool, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	groups := []string{"ap-login"}
	if admin {
		groups = append(groups, "condor-admins")
	}
	sid := e.session(t, SessionData{Username: user, Groups: groups})
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	req.AddCookie(testSessionCookie(sid))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	return rec
}

const lena, mo, nia = "lena@ap.example", "mo@ap.example", "nia@ap.example"

func TestProjectsListByRole(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	names := func(rec *httptest.ResponseRecorder) []string {
		var body struct {
			Projects []projectView `json:"projects"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		var out []string
		for _, p := range body.Projects {
			out = append(out, p.Name+":"+p.Role)
		}
		return out
	}
	if got := names(e.as(t, "root", true, http.MethodGet, projectsPath, "")); !slices.Equal(got, []string{"lab:admin", "other:admin"}) {
		t.Errorf("admin sees %v", got)
	}
	if got := names(e.as(t, lena, false, http.MethodGet, projectsPath, "")); !slices.Equal(got, []string{"lab:lead"}) {
		t.Errorf("lead sees %v", got)
	}
	if got := names(e.as(t, mo, false, http.MethodGet, projectsPath, "")); !slices.Equal(got, []string{"lab:member"}) {
		t.Errorf("member sees %v", got)
	}
	if got := names(e.as(t, "pat@ap.example", false, http.MethodGet, projectsPath, "")); len(got) != 0 {
		t.Errorf("an outsider sees %v", got)
	}
	// A member reads the member list only.
	rec := e.as(t, mo, false, http.MethodGet, projectsPath+"/lab", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "account_state") {
		t.Errorf("member detail = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.as(t, "pat@ap.example", false, http.MethodGet, projectsPath+"/lab", ""); rec.Code != http.StatusForbidden {
		t.Errorf("an outsider's read = %d", rec.Code)
	}
	// The db lead source counts as leadership everywhere.
	if got := e.s.projectLeads.LedProjects(lena, nil); !slices.Equal(got, []string{"lab"}) {
		t.Errorf("LedProjects = %v", got)
	}
}

// What a lead may do, and the never-list.
func TestProjectLeadPowers(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	in30 := e.clock.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	in400 := e.clock.Now().Add(400 * 24 * time.Hour).UTC().Format(time.RFC3339)
	allowed := []struct{ method, path, body string }{
		{http.MethodPatch, "/lab", `{"description":"Edited"}`},
		{http.MethodPost, "/lab/members", `{"account":"nia@ap.example","expires_at":"` + in30 + `"}`},
		{http.MethodPut, "/lab/members/nia@ap.example", `{"expires_at":"` + in30 + `"}`},
		{http.MethodDelete, "/lab/members/nia@ap.example", ``},
	}
	for _, c := range allowed {
		if rec := e.as(t, lena, false, c.method, projectsPath+c.path, c.body); rec.Code/100 != 2 {
			t.Errorf("lead %s %s = %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	refused := []struct{ method, path, body string }{
		{http.MethodPost, "", `{"name":"newproj"}`},
		{http.MethodDelete, "/lab", ``},
		{http.MethodPatch, "/lab", `{"enabled":false}`},
		{http.MethodPost, "/lab/leads", `{"account":"mo@ap.example"}`},
		{http.MethodDelete, "/lab/leads/lena@ap.example", ``},
		{http.MethodPost, "/lab/members", `{"account":"nia@ap.example","role":"lead","expires_at":"` + in30 + `"}`},
		{http.MethodPost, "/lab/members", `{"account":"nia@ap.example"}`},                              // no expiry
		{http.MethodPost, "/lab/members", `{"account":"nia@ap.example","expires_at":"` + in400 + `"}`}, // past the maximum
		{http.MethodPut, "/lab/members/mo@ap.example", `{"role":"lead","expires_at":"` + in30 + `"}`},
		{http.MethodGet, "/other", ``}, // not their project
		{http.MethodPost, "/other/members", `{"account":"pat@ap.example","expires_at":"` + in30 + `"}`},
	}
	for _, c := range refused {
		if rec := e.as(t, lena, false, c.method, projectsPath+c.path, c.body); rec.Code/100 == 2 {
			t.Errorf("lead %s %s %s was allowed: %d", c.method, c.path, c.body, rec.Code)
		}
	}
	if len(e.audit.of(audit.AppProjectMember)) == 0 {
		t.Error("lead actions were not audited")
	}
	denied := 0
	for _, ev := range e.audit.of(audit.AppProjectMember) {
		if ev.Outcome == audit.OutcomeDenied {
			denied++
			if ev.Details["Role"] != "lead:lab" {
				t.Errorf("a lead's refusal recorded role %v", ev.Details["Role"])
			}
		}
	}
	if denied == 0 {
		t.Error("no refused lead attempt was audited")
	}
	// A plain member may do none of it.
	if rec := e.as(t, mo, false, http.MethodPatch, projectsPath+"/lab", `{"description":"x"}`); rec.Code != http.StatusForbidden {
		t.Errorf("member edit = %d", rec.Code)
	}
	// Removing the appointment ends the powers at the next action.
	if rec := e.as(t, "root", true, http.MethodDelete, projectsPath+"/lab/leads/lena@ap.example", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("remove lead = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.as(t, lena, false, http.MethodPatch, projectsPath+"/lab", `{"description":"again"}`); rec.Code != http.StatusForbidden {
		t.Errorf("an ex-lead's edit = %d", rec.Code)
	}
}

func TestProjectAdminActions(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	if rec := e.as(t, "root", true, http.MethodPost, projectsPath, `{"name":"access:x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("a project named like an access group = %d", rec.Code)
	}
	if rec := e.as(t, "root", true, http.MethodPost, projectsPath, `{"name":"chem","description":"Chemistry"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if v, _ := e.recs.projects["chem"].EvaluateAttrString(recattrs.Description); v != "Chemistry" {
		t.Errorf("description = %q", v)
	}
	if rec := e.as(t, "root", true, http.MethodPost, projectsPath+"/chem/members", `{"account":"ghost@ap.example"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("a non-user member = %d", rec.Code)
	}
	if rec := e.as(t, "root", true, http.MethodPost, projectsPath+"/chem/members", `{"account":"root@ap.example"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("a reserved member = %d", rec.Code)
	}
	if rec := e.as(t, "root", true, http.MethodPost, projectsPath+"/chem/members", `{"account":"nia@ap.example"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("add = %d %s", rec.Code, rec.Body.String())
	}
	if got := recattrs.MembersOf(e.recs.projects["chem"]); !slices.Equal(got, []string{nia}) {
		t.Errorf("chem members = %q", got)
	}
	if rec := e.as(t, "root", true, http.MethodPatch, projectsPath+"/chem", `{"enabled":false,"disable_reason":"paused"}`); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d %s", rec.Code, rec.Body.String())
	}
	if recordEnabled(e.recs.projects["chem"]) {
		t.Error("the project is still enabled")
	}
	// In use: disabled instead of deleted.
	e.recs.inUse = map[string]bool{"chem": true}
	rec := e.as(t, "root", true, http.MethodDelete, projectsPath+"/chem", "")
	if rec.Code != http.StatusNoContent && !strings.Contains(rec.Body.String(), `"disabled":true`) {
		t.Errorf("delete = %d %s", rec.Code, rec.Body.String())
	}
}

// Member expiry: the sweeper removes the member, and no token names the
// project past the expiry even before it runs.
func TestProjectMemberExpiry(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	ctx := context.Background()
	e.recs.add(t, `[User = "zed@ap.example"; _htc_SignInIdentities = {"zed@uni.example"}; _htc_DefaultProject = "lab"]`)
	exp := e.clock.Now().Add(time.Hour)
	if err := e.s.addMember(ctx, "lab", "zed@ap.example", projectRoleMember, exp, "root", "admin:root"); err != nil {
		t.Fatal(err)
	}
	info, err := e.s.lookupUserrecAccount(ctx, "zed@uni.example")
	if err != nil || !slices.Equal(info.Projects, []string{"lab"}) {
		t.Fatalf("before expiry = %+v, %v", info, err)
	}
	if _, err := e.s.tokenProject(ctx, "zed@ap.example", "lab"); err != nil {
		t.Errorf("a token naming lab before expiry: %v", err)
	}
	e.clock.advance(2 * time.Hour)
	info, err = e.s.lookupUserrecAccount(ctx, "zed@uni.example")
	if err != nil || len(info.Projects) != 0 {
		t.Errorf("past the expiry, before the sweep: %+v, %v", info, err)
	}
	if _, err := e.s.tokenProject(ctx, "zed@ap.example", "lab"); !errors.Is(err, errProjectRefused) {
		t.Errorf("a token naming lab past the expiry: %v", err)
	}
	e.s.sweepProjectMembers(ctx)
	if got := recattrs.MembersOf(e.recs.projects["lab"]); slices.Contains(got, "zed@ap.example") {
		t.Errorf("the sweeper left the expired member: %q", got)
	}
	if ms, _ := e.s.projectMeta(ctx, `account = ?`, "zed@ap.example"); len(ms) != 0 {
		t.Errorf("the expired member's row remains: %+v", ms)
	}
	// A row for a member the record no longer lists goes too.
	if err := e.s.setMemberMeta(ctx, "lab", "ghost@ap.example", projectRoleMember, time.Time{}, "root"); err != nil {
		t.Fatal(err)
	}
	e.s.sweepProjectMembers(ctx)
	if ms, _ := e.s.projectMeta(ctx, `account = ?`, "ghost@ap.example"); len(ms) != 0 {
		t.Errorf("a row for an unlisted member remains")
	}
	// The appointed lead is not listed and stays.
	if got := e.s.dbLedProjects(lena); !slices.Equal(got, []string{"lab"}) {
		t.Errorf("lena's leadership after the sweep = %v", got)
	}
}

// A lead approves a request naming their project: the account is
// proposed, the OS account auto-assigned, and the person added to that
// project only.
func TestProjectLeadApproval(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	id := e.request(t, "new@uni.example", "lab", "other")
	other := e.request(t, "x@uni.example", "other")
	rec := e.as(t, lena, false, http.MethodGet, projectsPath+"/lab/requests", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "new@uni.example") || strings.Contains(rec.Body.String(), "x@uni.example") {
		t.Errorf("lead's requests = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/requests/"+itoa64(other)+"/approve", "{}"); rec.Code != http.StatusForbidden {
		t.Errorf("approving a request for another project = %d", rec.Code)
	}
	// A lead chooses nothing about the account.
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/requests/"+itoa64(id)+"/approve", `{"account":"chosen@ap.example"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("a lead naming the account = %d", rec.Code)
	}
	e.s.placementOnboard.prefillDomains = map[string]bool{"uni.example": true}
	rec = e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/requests/"+itoa64(id)+"/approve", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("lead approval = %d %s", rec.Code, rec.Body.String())
	}
	acct := e.recs.owners["new@ap.example"]
	if acct == nil {
		t.Fatal("no record")
	}
	if os, _ := acct.EvaluateAttrString("OsUser"); os != "gen01" {
		t.Errorf("OsUser = %q", os)
	}
	if got := recattrs.MembersOf(e.recs.projects["other"]); slices.Contains(got, "new@ap.example") {
		t.Error("a lead's approval added the person to another project")
	}
	if got := recattrs.MembersOf(e.recs.projects["lab"]); !slices.Contains(got, "new@ap.example") {
		t.Error("a lead's approval did not add the person to the project")
	}
	grants := e.audit.of(audit.AppAccessGrant)
	if len(grants) == 0 || grants[len(grants)-1].Details["Role"] != "lead:lab" {
		t.Errorf("provisional grant audited as %+v", grants)
	}
	// Granted for lab: lab's lead may renew it.
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/members/new@ap.example/access", `{"days":10}`); rec.Code != http.StatusOK {
		t.Errorf("renewing access the lead's approval granted = %d %s", rec.Code, rec.Body.String())
	}
}

// A lead extends provisional access of their members, within the maximum,
// and only for an account that has held it.
func TestProjectLeadExtendsProvisionalAccess(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	ctx := context.Background()
	if _, err := e.s.grantAccessForProjects(ctx, accessActor{Role: "admin"}, "access:provisional", mo, time.Time{}, "", []string{"lab"}); err != nil {
		t.Fatal(err)
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/members/mo@ap.example/access", `{"days":60}`); rec.Code != http.StatusOK {
		t.Fatalf("extend = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/members/mo@ap.example/access", `{"days":120}`); rec.Code != http.StatusBadRequest {
		t.Errorf("past the maximum = %d", rec.Code)
	}
	// Never held it: a lead cannot grant it.
	e.recs.set("lab", "_htc_Members", `{"mo@ap.example", "nia@ap.example"}`)
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/members/nia@ap.example/access", `{"days":10}`); rec.Code != http.StatusForbidden {
		t.Errorf("granting fresh provisional access = %d", rec.Code)
	}
	// Not a member of the lead's project.
	if _, err := e.s.grantAccess(ctx, accessActor{Role: "admin"}, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/members/pat@ap.example/access", `{"days":10}`); rec.Code != http.StatusForbidden {
		t.Errorf("extending a non-member = %d", rec.Code)
	}
}

func itoa64(n int64) string { return strconvFormat(n) }

func strconvFormat(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// A lead renews only provisional access granted for their project, current
// or expired; access an administrator revoked, or granted otherwise, is
// renewed by an administrator. A renewal never re-enables a record an
// administrator suspended.
func TestProjectLeadExtensionLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	extend := func(e *projectsEnv, who string, admin bool) int {
		return e.as(t, who, admin, http.MethodPost, projectsPath+"/lab/members/mo@ap.example/access", `{"days":30}`).Code
	}
	t.Run("revoked", func(t *testing.T) {
		e := newProjectsEnv(t)
		if _, err := e.s.grantAccessForProjects(ctx, accessActor{Role: "admin"}, "access:provisional", mo, time.Time{}, "", []string{"lab"}); err != nil {
			t.Fatal(err)
		}
		if err := e.s.revokeAccess(ctx, accessActor{Name: "root", Role: "admin"}, "access:provisional", mo); err != nil {
			t.Fatal(err)
		}
		if code := extend(e, lena, false); code != http.StatusForbidden {
			t.Errorf("a lead renewing revoked access = %d", code)
		}
		if got := e.s.dbAccessGroups(ctx, mo); len(got) != 0 {
			t.Errorf("groups = %v", got)
		}
		if code := extend(e, "root", true); code != http.StatusOK {
			t.Errorf("an administrator renewing revoked access = %d", code)
		}
	})
	t.Run("granted for another project", func(t *testing.T) {
		e := newProjectsEnv(t)
		if _, err := e.s.grantAccessForProjects(ctx, accessActor{Role: "admin"}, "access:provisional", mo, time.Time{}, "", []string{"other"}); err != nil {
			t.Fatal(err)
		}
		if code := extend(e, lena, false); code != http.StatusForbidden {
			t.Errorf("a lead renewing access granted for another project = %d", code)
		}
		// A grant with no projects keeps those recorded.
		if _, err := e.s.grantAccess(ctx, accessActor{Role: "admin"}, "access:provisional", mo, time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
		if code := extend(e, lena, false); code != http.StatusForbidden {
			t.Errorf("after a renewal with no projects = %d", code)
		}
	})
	t.Run("expired, then suspended", func(t *testing.T) {
		e := newProjectsEnv(t)
		if _, err := e.s.grantAccessForProjects(ctx, accessActor{Role: "admin"}, "access:provisional", mo, time.Time{}, "", []string{"lab"}); err != nil {
			t.Fatal(err)
		}
		e.clock.advance(DefaultProvisionalDuration + time.Second)
		e.s.sweepAccess(ctx)
		if recordEnabled(e.recs.owners[mo]) {
			t.Fatal("the sweeper did not disable the record")
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
		w := httptest.NewRecorder()
		e.s.handlePlacementRecordSuspend(w, req, htcondor.UserRecordOwner, mo, true, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
		}
		if code := extend(e, lena, false); code != http.StatusOK {
			t.Fatalf("a lead renewing expired access = %d", code)
		}
		if recordEnabled(e.recs.owners[mo]) {
			t.Error("a lead's renewal re-enabled a record an administrator suspended")
		}
	})
}

// A lead's approval needs provisional access to grant, and an OS account
// that is the person's own or a generic one.
func TestProjectLeadApprovalNeeds(t *testing.T) {
	t.Parallel()
	approve := func(e *projectsEnv, id int64) *httptest.ResponseRecorder {
		return e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/requests/"+itoa64(id)+"/approve", "{}")
	}
	e := newProjectsEnv(t)
	e.s.placementOnboard.prefillDomains = map[string]bool{"uni.example": true}
	e.s.access.enabled = false
	id := e.request(t, "a@uni.example", "lab")
	if rec := approve(e, id); rec.Code != http.StatusForbidden {
		t.Errorf("without provisional access = %d %s", rec.Code, rec.Body.String())
	}
	e.s.access.enabled = true
	e.s.genericOS.spec = ""
	if rec := approve(e, id); rec.Code != http.StatusForbidden {
		t.Errorf("with no pool and no site account = %d %s", rec.Code, rec.Body.String())
	}
	if e.recs.owners["a@ap.example"] != nil {
		t.Error("a refused approval wrote a record")
	}
}

// Creating a project that exists in another case -- found first, or
// created meanwhile -- is a conflict, and never enables the one there.
func TestR2AdminCreateCaseVariantReenables(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.recs.set("lab", "Enabled", "0")
	e.recs.set("lab", "DisableReason", `"abuse"`)
	if rec := e.do(t, http.MethodPost, projectsPath, `{"name":"LAB"}`); rec.Code != http.StatusConflict {
		t.Errorf("create LAB = %d %s", rec.Code, rec.Body.String())
	}
	if recordEnabled(e.recs.projects["lab"]) {
		t.Error("creating LAB enabled the disabled project lab")
	}
	// Found under either case.
	if rec := e.do(t, http.MethodGet, projectsPath+"/LAB", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"lab"`) {
		t.Errorf("GET LAB = %d %s", rec.Code, rec.Body.String())
	}
	// Created meanwhile, between the check and the create.
	e.recs.beforeCreate = func() { e.recs.add(t, `[Name = "Fresh"; Enabled = 0; DisableReason = "held"]`) }
	if rec := e.do(t, http.MethodPost, projectsPath, `{"name":"fresh"}`); rec.Code != http.StatusConflict {
		t.Errorf("create fresh = %d %s", rec.Code, rec.Body.String())
	}
	if recordEnabled(e.recs.projects["Fresh"]) || len(e.recs.projects) != 3 {
		t.Errorf("Fresh = %v; %d project records", e.recs.projects["Fresh"], len(e.recs.projects))
	}
}

// Projects and accounts created on the projects page and by a lead's
// approval carry who created (and approved) them.
func TestProjectCreationMetadata(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	rec := e.do(t, http.MethodPost, projectsPath, `{"name":"bio"}`)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"created_by":"admin:root"`) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if at, by := recattrs.Created(e.recs.projects["bio"]); at.IsZero() || by != "admin:root" {
		t.Errorf("bio = %v %q", at, by)
	}
	labAt, labBy := recattrs.Created(e.recs.projects["lab"])
	// Adding members does not change a record's metadata.
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/members",
		`{"account":"nia@ap.example","expires_at":"`+e.clock.Now().Add(24*time.Hour).UTC().Format(time.RFC3339)+`"}`); rec.Code/100 != 2 {
		t.Fatalf("add member = %d %s", rec.Code, rec.Body.String())
	}
	e.s.placementOnboard.prefillDomains = map[string]bool{"uni.example": true}
	id := e.request(t, "new@uni.example", "lab")
	if rec := e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/requests/"+itoa64(id)+"/approve", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("lead approval = %d %s", rec.Code, rec.Body.String())
	}
	if at, by := recattrs.Created(e.recs.projects["lab"]); !at.Equal(labAt) || by != labBy {
		t.Errorf("lab after member changes: %v %q", at, by)
	}
	if at, by := recattrs.Created(e.recs.projects["lab"]); !at.Equal(labAt) || by != labBy {
		t.Errorf("lab after member changes: %v %q", at, by)
	}
	acct := e.recs.owners["new@ap.example"]
	if _, by := recattrs.Created(acct); by != "lead:lab:lena@ap.example" {
		t.Errorf("created by %q", by)
	}
	if _, by := recattrs.Approved(acct); by != "lead:lab:lena@ap.example" {
		t.Errorf("approved by %q", by)
	}
}

// A project's row carries the schedd's live counters and sums its usage
// counters: the Hourly lists (the last day) and the Daily ones (the
// completed days before it), as schedd_daily_usage_stats publishes them.
func TestProjectsListUsage(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.recs.add(t, `[Name = "busy"; _htc_Members = {}; _htc_MembersVersion = 1;
		NumRunning = 4; NumIdle = 5; NumHeld = 6;
		HourlyStatsStartTime = 1700000000; HourlyStatsUnitSize = 14400;
		HourlyJobsSlotTime = {3600, 7200, 0}; DailyJobsSlotTime = {36000, 0, 18000};
		HourlyJobsWeightedIdle = {0.5, 1.25};
		HourlyJobsLaunched = {2, 1}; DailyJobsLaunched = {10};
		HourlyJobsFailedToStart = {0, 1}; DailyJobsRequeued = {3, 4};
		HourlyJobsHeld = {1}; DailyJobsHeld = {}]`)
	rec := e.as(t, "root", true, http.MethodGet, projectsPath, "")
	var body struct {
		Projects []projectView `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	byName := map[string]projectView{}
	for _, p := range body.Projects {
		byName[p.Name] = p
	}
	busy := byName["busy"]
	if busy.Running != 4 || busy.Idle != 5 || busy.Held != 6 {
		t.Errorf("counters = %d/%d/%d", busy.Running, busy.Idle, busy.Held)
	}
	want := projectUsage{
		LastDay:  usageCounts{SlotSeconds: 10800, Launched: 3, FailedToStart: 1, Held: 1},
		Days:     3,
		PastDays: usageCounts{SlotSeconds: 54000, Launched: 10, Requeued: 7},
	}
	if busy.Usage == nil || *busy.Usage != want {
		t.Errorf("usage = %+v, want %+v", busy.Usage, want)
	}
	if lab := byName["lab"]; lab.Usage != nil || lab.Held != 0 {
		t.Errorf("a record with no counters: %+v", lab)
	}
	if !strings.Contains(rec.Body.String(), `"held":6`) || !strings.Contains(rec.Body.String(), `"slot_seconds":10800`) {
		t.Errorf("wire form: %s", rec.Body.String())
	}
}
