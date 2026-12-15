package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

func (e *recordsEnv) edit(t *testing.T, id int64, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/access-requests/%d/edit", id), body)
}

func decodeAdminRequest(t *testing.T, rec *httptest.ResponseRecorder) placementAccessRequestJSON {
	t.Helper()
	var out placementAccessRequestJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return out
}

// An edit changes the values the approval starts from; the requester's own
// values stay as they were, and the list shows both with the history.
func TestAccessRequestEditKeepsTheOriginal(t *testing.T) { //nolint:gocyclo // one request, edited, approved and swept
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	id := e.request(t, "zoe@uni.example", "phys1", "bogus")

	rec := e.edit(t, id, `{"revision":0,"projects":["physics"],"default_project":"chem","account":"zoe.s@ap.example",
		"os_user":"pool","comment":"fixed the project names"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeAdminRequest(t, rec)
	if !slices.Equal(got.Projects, []string{"physics", "chem"}) || !slices.Equal(got.RequestedProjects, []string{"phys1", "bogus"}) ||
		got.Revision != 1 || got.Current.Account != "zoe.s@ap.example" || got.Current.OsUser != OsUserPoolValue ||
		got.Current.DefaultProject != "chem" || got.Current.Comment != "fixed the project names" {
		t.Errorf("edited = %+v", got)
	}
	if len(got.Edits) != 1 || got.Edits[0].EditedBy != "root" || got.Edits[0].Revision != 1 ||
		!slices.Equal(got.Edits[0].Before.Projects, []string{"phys1", "bogus"}) ||
		!slices.Equal(got.Edits[0].Changed, []string{"projects", "default_project", "account", "os_user", "comment"}) {
		t.Errorf("edits = %+v", got.Edits)
	}

	stored, err := e.s.placementOnboard.requests.get(context.Background(), id)
	if err != nil || stored == nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored.RequestedProjects, []string{"phys1", "bogus"}) || !slices.Equal(stored.Projects, []string{"physics", "chem"}) {
		t.Errorf("stored = %+v", stored)
	}
	var raw string
	if err := e.s.placementOnboard.requests.db.QueryRowContext(context.Background(),
		`SELECT requested_projects FROM placement_access_requests WHERE id = ?`, id).Scan(&raw); err != nil || raw != `["phys1","bogus"]` {
		t.Errorf("requested_projects column = %q (%v)", raw, err)
	}

	// A second edit, from the first's revision.
	rec = e.edit(t, id, `{"revision":1,"projects":["physics"],"default_project":"physics","account":"zoe.s@ap.example","os_user":"pool"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("second edit = %d %s", rec.Code, rec.Body.String())
	}

	// The list: current values, the original and both edits; the proposed
	// account follows the edit.
	rec = e.do(t, http.MethodGet, "/api/v1/admin/access-requests", "")
	var list placementAccessRequestList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Requests) != 1 {
		t.Fatalf("list = %s (%v)", rec.Body.String(), err)
	}
	r := list.Requests[0]
	if !slices.Equal(r.Projects, []string{"physics"}) || !slices.Equal(r.RequestedProjects, []string{"phys1", "bogus"}) ||
		r.Revision != 2 || len(r.Edits) != 2 || !slices.Equal(r.Edits[1].Changed, []string{"projects", "default_project", "comment"}) {
		t.Errorf("listed = %+v", r)
	}
	if r.Proposed == nil || *r.Proposed != (accessRequestProposed{Account: "zoe.s@ap.example", OsUser: OsUserPoolValue}) {
		t.Errorf("proposed = %+v", r.Proposed)
	}
	// The approval form's proposal too.
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/access-requests/%d/proposal", id), "")
	var p recordsProposal
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Account != "zoe.s@ap.example" || p.OsUser != OsUserPoolValue {
		t.Errorf("proposal = %s", rec.Body.String())
	}
	// And the request read by id.
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/access-requests/%d", id), "")
	if one := decodeAdminRequest(t, rec); len(one.Edits) != 2 || one.Revision != 2 {
		t.Errorf("by id = %+v", one)
	}

	// The requester sees the projects in force and that it was edited.
	sid := e.session(t, SessionData{PlacementIdentity: "zoe@uni.example", Scope: sessionScopePlacement})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/placement/me/request", nil)
	req.AddCookie(testSessionCookie(sid))
	me := httptest.NewRecorder()
	e.s.ServeHTTP(me, req)
	mine := decodeMeRequest(t, me)
	if me.Code != http.StatusOK || mine.Request == nil || !mine.Request.Edited || !slices.Equal(mine.Request.Projects, []string{"physics"}) {
		t.Errorf("requester's view = %d %s", me.Code, me.Body.String())
	}
	if strings.Contains(me.Body.String(), "zoe.s@ap.example") || strings.Contains(me.Body.String(), "fixed the project") {
		t.Errorf("the requester sees the administrator's choices: %s", me.Body.String())
	}

	// An edit that changes nothing records nothing.
	rec = e.edit(t, id, `{"revision":2,"projects":["physics"],"default_project":"physics","account":"zoe.s@ap.example","os_user":"pool"}`)
	if rec.Code != http.StatusOK || decodeAdminRequest(t, rec).Revision != 2 {
		t.Errorf("a no-op edit = %d %s", rec.Code, rec.Body.String())
	}

	// Each edit is audited with what it changed.
	var edits []audit.AppEvent
	for _, ev := range e.audit.of(audit.AppPlacementAccessRequest) {
		if ev.Reason == "edit" && ev.Outcome == audit.OutcomeSuccess {
			edits = append(edits, ev)
		}
	}
	if len(edits) != 2 {
		t.Fatalf("edit events = %+v", edits)
	}
	if ev := edits[0]; ev.Actor != "root" || ev.Subject != "zoe@uni.example" || ev.Target != "zoe.s@ap.example" ||
		ev.Details["AccessRequest"] != id || ev.Details["Revision"] != int64(1) {
		t.Errorf("first edit event = %+v", ev)
	}
	after, _ := edits[0].Details["After"].(map[string]any)
	before, _ := edits[0].Details["Before"].(map[string]any)
	if after["account"] != "zoe.s@ap.example" || !slices.Equal(before["projects"].([]string), []string{"phys1", "bogus"}) {
		t.Errorf("first edit before %+v after %+v", before, after)
	}
	if second, _ := edits[1].Details["After"].(map[string]any); second["account"] != nil {
		t.Errorf("an unchanged field is audited: %+v", second)
	}

	// Approving uses what the form sends; the edit's values are there to
	// pre-fill it. The request is approved, the edits kept with it.
	rec = e.approve(t, id, `{"revision":2,"account":"zoe.s@ap.example","os_user":"pool","projects":["physics"],"default_project":"physics"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.recs.owners["zoe.s@ap.example"]; rec == nil || !recattrs.HasIdentity(rec, "zoe@uni.example") {
		t.Errorf("record = %v", rec)
	}

	// Retention deletes the edits with the request.
	e.s.placementOnboard.requests.now = func() time.Time { return time.Now().Add(365 * 24 * time.Hour) }
	if n, err := e.s.placementOnboard.requests.deleteClosedBefore(context.Background(), time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("deleted %d, %v", n, err)
	}
	var left int
	if err := e.s.placementOnboard.requests.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM placement_access_request_edits WHERE request_id = ?`, id).Scan(&left); err != nil || left != 0 {
		t.Errorf("edits left = %d (%v)", left, err)
	}
}

// An edit is checked as an approval checks the same values, and refused
// ones are audited.
func TestAccessRequestEditValidation(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.osUIDs["daemon"] = 1
	id := e.request(t, "new@uni.example", "physics")
	many := `"p1","p2","p3","p4","p5","p6","p7","p8","p9","p10","p11"`
	for body, want := range map[string]int{
		`{"revision":0,"projects":[],"account":"root@ap.example"}`:                   http.StatusBadRequest,
		`{"revision":0,"projects":[],"account":"no-domain"}`:                         http.StatusBadRequest,
		`{"revision":0,"projects":["access:x"]}`:                                     http.StatusBadRequest,
		`{"revision":0,"projects":[],"default_project":"a b"}`:                       http.StatusBadRequest,
		`{"revision":0,"projects":[` + many + `]}`:                                   http.StatusBadRequest,
		`{"revision":0,"projects":[],"os_user":"root"}`:                              http.StatusBadRequest,
		`{"revision":0,"projects":[],"os_user":"daemon"}`:                            http.StatusBadRequest,
		`{"revision":0,"projects":[],"os_user":"pool"}`:                              http.StatusBadRequest,
		`{"revision":0,"projects":[],"comment":"` + strings.Repeat("x", 3000) + `"}`: http.StatusBadRequest,
		`{"revision":0,"projects":[],"note":"the requester's"}`:                      http.StatusBadRequest,
		`{"projects":[]}`: http.StatusBadRequest,
		`{"revision":0}`:  http.StatusBadRequest,
	} {
		if rec := e.edit(t, id, body); rec.Code != want {
			t.Errorf("%.80s = %d, want %d: %s", body, rec.Code, want, rec.Body.String())
		}
	}
	if r, _ := e.s.placementOnboard.requests.get(context.Background(), id); r.Revision != 0 {
		t.Fatalf("a refused edit changed the request: %+v", r)
	}
	denied := 0
	for _, ev := range e.audit.of(audit.AppPlacementAccessRequest) {
		if ev.Outcome == audit.OutcomeDenied && ev.Details["Decision"] == "edit" {
			denied++
		}
	}
	if denied != 9 {
		t.Errorf("audited %d refused edits, want 9 (the checks on the values)", denied)
	}
	// An account the administrator names, whether or not this host
	// knows it.
	rec := e.edit(t, id, `{"revision":0,"projects":["physics"],"os_user":"alice"}`)
	if rec.Code != http.StatusOK || decodeAdminRequest(t, rec).Current.OsUser != "alice" {
		t.Errorf("a named account = %d %s", rec.Code, rec.Body.String())
	}
	e.osUIDs["elsewhere"] = -1
	rec = e.edit(t, id, `{"revision":1,"projects":["physics"],"os_user":"elsewhere","os_user_verified":true}`)
	if rec.Code != http.StatusOK || decodeAdminRequest(t, rec).Current.OsUser != "elsewhere" {
		t.Errorf("an account this host does not know = %d %s", rec.Code, rec.Body.String())
	}
}

// Only a pending request is edited, and an edit or approval made from an
// older revision is refused.
func TestAccessRequestEditConcurrency(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	id := e.request(t, "zoe@uni.example", "physics")
	if rec := e.edit(t, id, `{"revision":0,"projects":["chem"]}`); rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body.String())
	}
	// Another administrator's edit from the same revision.
	if rec := e.edit(t, id, `{"revision":0,"projects":["biology"]}`); rec.Code != http.StatusConflict {
		t.Errorf("a stale edit = %d %s", rec.Code, rec.Body.String())
	}
	// The store refuses it too, between the handler's read and its write.
	if _, _, err := e.s.placementOnboard.requests.edit(context.Background(), id, 0, "root", accessRequestValues{Projects: []string{"x"}}); !errors.Is(err, errAccessRequestStale) {
		t.Errorf("store edit from an old revision = %v", err)
	}
	// An approval from a form opened before the edit.
	if rec := e.approve(t, id, `{"revision":0,"account":"zoe@ap.example","projects":["physics"]}`); rec.Code != http.StatusConflict {
		t.Errorf("a stale approval = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.approve(t, id, `{"revision":0,"account":"zoe@ap.example","projects":["physics"],"dry_run":true}`); rec.Code != http.StatusConflict {
		t.Errorf("a stale dry run = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.s.placementOnboard.requests.beginApproval(context.Background(), id, "root", 0); !errors.Is(err, errAccessRequestStale) {
		t.Errorf("beginApproval from an old revision = %v", err)
	}
	if e.recs.owners["zoe@ap.example"] != nil || e.status(t, id) != accessRequestPending {
		t.Fatal("a stale approval changed something")
	}

	// Being approved, then approved: no more edits.
	if _, err := e.s.placementOnboard.requests.beginApproval(context.Background(), id, "root", 1); err != nil {
		t.Fatal(err)
	}
	if rec := e.edit(t, id, `{"revision":1,"projects":["x"]}`); rec.Code != http.StatusConflict {
		t.Errorf("editing a request being approved = %d %s", rec.Code, rec.Body.String())
	}
	if err := e.s.placementOnboard.requests.abandonApproval(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if rec := e.approve(t, id, `{"revision":1,"account":"zoe@ap.example","projects":["chem"]}`); rec.Code != http.StatusOK {
		t.Fatalf("approval from the current revision = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.edit(t, id, `{"revision":1,"projects":["x"]}`); rec.Code != http.StatusConflict {
		t.Errorf("editing an approved request = %d %s", rec.Code, rec.Body.String())
	}

	// Denied and withdrawn ones neither.
	denied := e.request(t, "d@uni.example")
	if rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/access-requests/%d/deny", denied), `{"reason":"no"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	withdrawn := e.request(t, "w@uni.example")
	if _, err := e.s.placementOnboard.requests.withdraw(context.Background(), "w@uni.example"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{denied, withdrawn} {
		if rec := e.edit(t, id, `{"revision":0,"projects":["x"]}`); rec.Code != http.StatusConflict {
			t.Errorf("editing request %d = %d %s", id, rec.Code, rec.Body.String())
		}
	}
	if rec := e.edit(t, 9999, `{"revision":0,"projects":["x"]}`); rec.Code != http.StatusNotFound {
		t.Errorf("editing no request = %d", rec.Code)
	}
}

// A lead sees, and approves, a request for their project only while the
// projects in force name it; a lead's approval uses the administrator's
// choice of account.
func TestAccessRequestEditScopesLeads(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.s.placementOnboard.prefillDomains = map[string]bool{"uni.example": true}
	id := e.request(t, "new@uni.example", "lab", "other")
	sees := func() bool {
		rec := e.as(t, lena, false, http.MethodGet, projectsPath+"/lab/requests", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("lead's requests = %d %s", rec.Code, rec.Body.String())
		}
		return strings.Contains(rec.Body.String(), "new@uni.example")
	}
	if !sees() {
		t.Fatal("the lead does not see a request naming the project")
	}
	if rec := e.edit(t, id, `{"revision":0,"projects":["other"]}`); rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body.String())
	}
	if sees() {
		t.Error("the lead still sees a request the administrator took the project off")
	}
	approve := func(body string) *httptest.ResponseRecorder {
		return e.as(t, lena, false, http.MethodPost, projectsPath+"/lab/requests/"+itoa64(id)+"/approve", body)
	}
	if rec := approve("{}"); rec.Code != http.StatusForbidden {
		t.Errorf("a lead approving for a project taken off = %d %s", rec.Code, rec.Body.String())
	}
	if e.recs.owners["new@ap.example"] != nil || slices.Contains(recattrs.MembersOf(e.recs.projects["lab"]), "new@ap.example") {
		t.Fatal("the refused approval wrote something")
	}

	// Put back, with an account the administrator chose.
	if rec := e.edit(t, id, `{"revision":1,"projects":["lab"],"account":"chosen@ap.example","comment":"for admins only"}`); rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body.String())
	}
	if !sees() {
		t.Error("the lead does not see the request put back on the project")
	}
	if rec := e.as(t, lena, false, http.MethodGet, projectsPath+"/lab/requests", ""); strings.Contains(rec.Body.String(), "for admins only") {
		t.Errorf("a lead sees the administrators' comment: %s", rec.Body.String())
	}
	if rec := approve(`{"revision":1}`); rec.Code != http.StatusConflict {
		t.Errorf("a lead's approval from before the edit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := approve(`{"revision":2}`); rec.Code != http.StatusOK {
		t.Fatalf("lead approval = %d %s", rec.Code, rec.Body.String())
	}
	if e.recs.owners["new@ap.example"] != nil {
		t.Error("the lead's approval used the suggested account, not the administrator's")
	}
	if rec := e.recs.owners["chosen@ap.example"]; rec == nil || !recattrs.HasIdentity(rec, "new@uni.example") {
		t.Errorf("chosen record = %v", rec)
	}
	if got := recattrs.MembersOf(e.recs.projects["other"]); slices.Contains(got, "chosen@ap.example") {
		t.Error("a lead's approval added the person to another project")
	}
}

// With the placementd as the directory: projects, account and comment are
// edited, the Unix account is not, and the requester sees the change.
func TestAccessRequestEditOnThePlacementd(t *testing.T) {
	t.Parallel()
	srv := newRequestsServer(t)
	newbie := srv.placementSession(t, requesterIdentity)
	id := srv.fileRequest(t, newbie).Request.ID
	admin := srv.admin(t)
	path := fmt.Sprintf("/api/v1/admin/access-requests/%d/edit", id)

	rec := srv.do(t, admin, "POST", path, `{"revision":0,"projects":["Physics"],"os_user":"alice"}`)
	mustStatus(t, rec, http.StatusBadRequest, "a Unix account on the placementd")
	rec = srv.do(t, admin, "POST", path, `{"revision":0,"projects":["Chemistry"],"account":"root@ap.example"}`)
	mustStatus(t, rec, http.StatusBadRequest, "a reserved account")
	rec = srv.do(t, admin, "POST", path, `{"revision":0,"projects":["Chemistry"],"default_project":"Chemistry","account":"nb@ap.example","comment":"per email"}`)
	mustStatus(t, rec, http.StatusOK, "edit")

	got := decodeMeRequest(t, srv.do(t, newbie, "GET", "/api/v1/placement/me/request", ""))
	if got.Request == nil || !got.Request.Edited || !slices.Equal(got.Request.Projects, []string{"Chemistry"}) || got.Request.Note != "PhD student" {
		t.Errorf("requester's view = %+v", got.Request)
	}
	if s := srv.stored(t, requesterIdentity); !slices.Equal(s.RequestedProjects, []string{"Physics"}) || s.Note != "PhD student" {
		t.Errorf("original = %+v", s)
	}

	before := srv.fake.editCount()
	rec = srv.do(t, admin, "POST", fmt.Sprintf("/api/v1/admin/access-requests/%d/approve", id),
		`{"revision":0,"account":"nb@ap.example","projects":["Chemistry"]}`)
	mustStatus(t, rec, http.StatusConflict, "a stale approval")
	if srv.fake.editCount() != before {
		t.Error("a stale approval edited the directory")
	}
}
