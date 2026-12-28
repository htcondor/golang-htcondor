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
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

const pat = "pat@ap.example"

// join performs method on the caller's request to join project.
func (e *projectsEnv) join(t *testing.T, user, method, project, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.as(t, user, false, method, projectsPath+"/"+project+"/join", body)
}

func joinState(t *testing.T, rec *httptest.ResponseRecorder) projectJoinState {
	t.Helper()
	var s projectJoinState
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("join state: %v: %s", err, rec.Body.String())
	}
	return s
}

// fileJoin files user's request to join project and returns its id.
func (e *projectsEnv) fileJoin(t *testing.T, user, project string) int64 {
	t.Helper()
	rec := e.join(t, user, http.MethodPost, project, `{"note":"For the course"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%s asking to join %s = %d %s", user, project, rec.Code, rec.Body.String())
	}
	return joinState(t, rec).Request.ID
}

func projectRequestPath(project string, id int64, action string) string {
	return fmt.Sprintf("%s/%s/requests/%d/%s", projectsPath, project, id, action)
}

// joinEvents are the audited decisions on join requests.
func (e *projectsEnv) joinEvents(decision, outcome string) []audit.AppEvent {
	var out []audit.AppEvent
	for _, ev := range e.audit.of(audit.AppPlacementAccessRequest) {
		if ev.Details["Kind"] == accessRequestKindJoin && ev.Details["Decision"] == decision && ev.Outcome == outcome {
			out = append(out, ev)
		}
	}
	return out
}

// Somebody with an account asks to join a project; the project's lead sees
// the request among those naming the project and approves it, which adds
// the account to the project and changes nothing else.
func TestProjectJoinRequest(t *testing.T) { //nolint:gocyclo // one request, filed, refused, approved and listed
	t.Parallel()
	e := newProjectsEnv(t)
	before := e.recs.owners[nia].String()

	// Not in the project, though nia may not read it.
	if rec := e.as(t, nia, false, http.MethodGet, projectsPath+"/lab", ""); rec.Code != http.StatusForbidden {
		t.Errorf("an outsider reads the project: %d", rec.Code)
	}
	if st := joinState(t, e.join(t, nia, http.MethodGet, "LAB", "")); st.Project != "lab" || st.Member || st.Request != nil {
		t.Errorf("before asking: %+v", st)
	}
	id := e.fileJoin(t, nia, "lab")
	if rec := e.join(t, nia, http.MethodPost, "lab", ""); rec.Code != http.StatusConflict {
		t.Errorf("asking twice = %d %s", rec.Code, rec.Body.String())
	}
	if st := joinState(t, e.join(t, nia, http.MethodGet, "lab", "")); st.Member || st.Request == nil || st.Request.Status != "pending" || st.Request.ID != id {
		t.Errorf("while pending: %+v", st.Request)
	}

	var listed struct {
		Requests []placementAccessRequestJSON `json:"requests"`
	}
	rec := e.as(t, lena, false, http.MethodGet, projectsPath+"/lab/requests", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &listed)
	if len(listed.Requests) != 1 || listed.Requests[0].ID != id || listed.Requests[0].Kind != "join" ||
		listed.Requests[0].Account != nia || listed.Requests[0].Note != "For the course" {
		t.Fatalf("the lead's requests = %d %s", rec.Code, rec.Body.String())
	}
	// The administrators' list marks it, and proposes no account for it.
	rec = e.do(t, http.MethodGet, "/api/v1/placement/admin/requests", "")
	if !strings.Contains(rec.Body.String(), `"kind":"join"`) || strings.Contains(rec.Body.String(), `"proposed"`) {
		t.Errorf("the administrators' list = %s", rec.Body.String())
	}

	// Approved with nothing asked: the membership lasts as provisional
	// access does.
	rec = e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), "{}")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"committed":true`) {
		t.Fatalf("lead approval = %d %s", rec.Code, rec.Body.String())
	}
	if got := recattrs.MembersOf(e.recs.projects["lab"]); !slices.Equal(got, []string{mo, nia}) {
		t.Errorf("members = %v", got)
	}
	ms, _ := e.s.projectMeta(context.Background(), `project = ? AND account = ?`, "lab", nia)
	if len(ms) != 1 || ms[0].Role != projectRoleMember || ms[0].AddedBy != lena ||
		!ms[0].ExpiresAt.Equal(e.clock.Now().Add(DefaultProvisionalDuration)) {
		t.Errorf("membership = %+v", ms)
	}
	if after := e.recs.owners[nia].String(); after != before {
		t.Errorf("the approval changed the account:\n%s\n%s", before, after)
	}
	if got := recattrs.MembersOf(e.recs.projects["other"]); !slices.Equal(got, []string{nia}) {
		t.Errorf("another project's members = %v", got)
	}
	st := joinState(t, e.join(t, nia, http.MethodGet, "lab", ""))
	if !st.Member || st.Request == nil || st.Request.Status != accessRequestApproved || st.Request.Account != nia {
		t.Errorf("after the approval: %+v %+v", st, st.Request)
	}
	if rec := e.join(t, nia, http.MethodPost, "lab", ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already a member") {
		t.Errorf("a member asking = %d %s", rec.Code, rec.Body.String())
	}
	if st := joinState(t, e.join(t, lena, http.MethodGet, "lab", "")); !st.Member {
		t.Error("the project's lead is not counted as in it")
	}

	evs := e.joinEvents("approve", audit.OutcomeSuccess)
	if len(evs) != 1 || evs[0].Actor != lena || evs[0].Target != nia || evs[0].Subject != "lab" ||
		evs[0].Details["Role"] != "lead:lab" || evs[0].Details["AccessRequest"] != id {
		t.Errorf("approval audited as %+v", evs)
	}
	added := 0
	for _, ev := range e.audit.of(audit.AppProjectMember) {
		if ev.Reason == "" && ev.Details["Op"] == "member_add" && ev.Target == nia && ev.Details["AccessRequest"] == id {
			added++
		}
	}
	if added != 1 {
		t.Errorf("membership audited %d times", added)
	}
}

// The queue across projects holds join requests too, and approves them as
// the Projects page does: with the revision the row showed.
func TestProjectJoinRequestInTheQueue(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	id := e.fileJoin(t, nia, "lab")
	var queue struct {
		Requests []projectRequestJSON `json:"requests"`
		Count    int                  `json:"count"`
	}
	read := func() {
		t.Helper()
		rec := e.as(t, lena, false, http.MethodGet, projectRequestsPath, "")
		queue.Requests = nil
		if err := json.Unmarshal(rec.Body.Bytes(), &queue); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("queue = %d %s", rec.Code, rec.Body.String())
		}
	}
	read()
	if queue.Count != 1 || len(queue.Requests) != 1 || queue.Requests[0].ID != id || queue.Requests[0].Project != "lab" ||
		queue.Requests[0].Kind != "join" || queue.Requests[0].Account != nia {
		t.Fatalf("the lead's queue = %+v", queue)
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), `{"revision":0}`); rec.Code != http.StatusOK {
		t.Fatalf("approval = %d %s", rec.Code, rec.Body.String())
	}
	if got := recattrs.MembersOf(e.recs.projects["lab"]); !slices.Contains(got, nia) {
		t.Errorf("members = %v", got)
	}
	if read(); queue.Count != 0 {
		t.Errorf("still queued: %+v", queue)
	}
}

func TestProjectJoinRequestWithdrawAndDeny(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	if rec := e.join(t, nia, http.MethodDelete, "lab", ""); rec.Code != http.StatusNotFound {
		t.Errorf("withdrawing nothing = %d", rec.Code)
	}
	id := e.fileJoin(t, nia, "lab")
	// Another project's request is its own.
	e.recs.add(t, `[Name = "cs.101"; _htc_Members = {}]`)
	e.fileJoin(t, nia, "cs.101")
	rec := e.join(t, nia, http.MethodDelete, "lab", "")
	if rec.Code != http.StatusOK || joinState(t, rec).Request.Status != accessRequestWithdrawn {
		t.Errorf("withdraw = %d %s", rec.Code, rec.Body.String())
	}
	if st := joinState(t, e.join(t, nia, http.MethodGet, "cs.101", "")); st.Request == nil || st.Request.Status != "pending" {
		t.Errorf("the other project's request = %+v", st.Request)
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), "{}"); rec.Code != http.StatusConflict {
		t.Errorf("approving a withdrawn request = %d %s", rec.Code, rec.Body.String())
	}

	id = e.fileJoin(t, nia, "lab")
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "deny"), "{}"); rec.Code != http.StatusBadRequest {
		t.Errorf("a denial without a reason = %d", rec.Code)
	}
	rec = e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "deny"), `{"reason":"Enrol first"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("denial = %d %s", rec.Code, rec.Body.String())
	}
	st := joinState(t, e.join(t, nia, http.MethodGet, "lab", ""))
	if st.Member || st.Request == nil || st.Request.Status != accessRequestDenied || st.Request.Reason != "Enrol first" {
		t.Errorf("after the denial: %+v %+v", st, st.Request)
	}
	if got := recattrs.MembersOf(e.recs.projects["lab"]); slices.Contains(got, nia) {
		t.Errorf("a denial added the account: %v", got)
	}
	if evs := e.joinEvents("deny", audit.OutcomeSuccess); len(evs) != 1 || evs[0].Actor != lena || evs[0].Target != nia {
		t.Errorf("denial audited as %+v", evs)
	}
	// They may ask again.
	e.fileJoin(t, nia, "lab")

	// An access request is an administrator's to deny.
	access := e.request(t, "new@uni.example", "lab")
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", access, "deny"), `{"reason":"no"}`); rec.Code != http.StatusConflict {
		t.Errorf("a lead denying an access request = %d %s", rec.Code, rec.Body.String())
	}
	if e.status(t, access) != accessRequestPending {
		t.Error("the access request was decided")
	}
}

// Only an account asks to join, and only a project it is not in; somebody
// with an account is refused an access request.
func TestProjectJoinRequestWho(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	onboarding := e.session(t, SessionData{PlacementIdentity: "new@uni.example", Scope: sessionScopePlacement})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequestWithContext(context.Background(), method, projectsPath+"/lab/join", strings.NewReader("{}"))
		req.AddCookie(testSessionCookie(onboarding))
		rec := httptest.NewRecorder()
		e.s.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("an onboarding session's %s = %d %s", method, rec.Code, rec.Body.String())
		}
	}
	// A session whose account the records do not hold.
	if rec := e.join(t, "ghost@ap.example", http.MethodPost, "lab", ""); rec.Code != http.StatusForbidden {
		t.Errorf("no account record: %d %s", rec.Code, rec.Body.String())
	}
	e.recs.add(t, `[User = "off@ap.example"; Enabled = 0]`)
	if rec := e.join(t, "off@ap.example", http.MethodPost, "lab", ""); rec.Code != http.StatusForbidden {
		t.Errorf("a disabled account: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.join(t, mo, http.MethodPost, "lab", ""); rec.Code != http.StatusConflict {
		t.Errorf("a member asking: %d", rec.Code)
	}
	if rec := e.join(t, lena, http.MethodPost, "lab", ""); rec.Code != http.StatusConflict {
		t.Errorf("a lead asking: %d", rec.Code)
	}
	if rec := e.join(t, nia, http.MethodPost, "nope", ""); rec.Code != http.StatusNotFound {
		t.Errorf("no such project: %d", rec.Code)
	}
	e.recs.add(t, `[Name = "closed"; Enabled = 0]`)
	if rec := e.join(t, nia, http.MethodPost, "closed", ""); rec.Code != http.StatusConflict {
		t.Errorf("a disabled project: %d", rec.Code)
	}

	// The access request of somebody who has an account already.
	e.recs.add(t, `[User = "zed@ap.example"; _htc_SignInIdentities = {"zed@uni.example"}]`)
	sid := e.session(t, SessionData{Username: "zed@ap.example", Groups: []string{"ap-login"}, PlacementIdentity: "zed@uni.example"})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/placement/me/request",
		strings.NewReader(`{"projects":["lab"]}`))
	req.AddCookie(testSessionCookie(sid))
	req.Header.Set("X-Requested-With", "test")
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("an account holder's access request = %d %s", rec.Code, rec.Body.String())
	}
	if all, err := e.s.placementOnboard.requests.list(context.Background(), ""); err != nil || len(all) != 0 {
		t.Errorf("requests stored: %+v, %v", all, err)
	}
}

// A lead decides only the requests to join their own project, within the
// expiry a lead may set; an administrator any, from either list.
func TestProjectJoinRequestScopesLeads(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	other := e.fileJoin(t, pat, "other")
	for _, c := range []struct{ user, project, action, body string }{
		{lena, "lab", "approve", "{}"},
		{lena, "other", "approve", "{}"},
		{lena, "lab", "deny", `{"reason":"no"}`},
		{lena, "other", "deny", `{"reason":"no"}`},
		{mo, "lab", "approve", "{}"},
		{nia, "other", "approve", "{}"}, // a member of it
	} {
		if rec := e.as(t, c.user, false, http.MethodPost, projectRequestPath(c.project, other, c.action), c.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s via %s = %d %s", c.user, c.action, c.project, rec.Code, rec.Body.String())
		}
	}
	if e.status(t, other) != accessRequestPending {
		t.Error("somebody else's request was decided")
	}

	id := e.fileJoin(t, nia, "lab")
	late := e.clock.Now().Add(e.s.projectMemberMax + time.Hour).UTC().Format(time.RFC3339)
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), `{"expires_at":"`+late+`"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("past the maximum = %d %s", rec.Code, rec.Body.String())
	}
	if evs := e.joinEvents("approve", audit.OutcomeDenied); len(evs) != 1 || evs[0].Details["Role"] != "lead:lab" {
		t.Errorf("refusal audited as %+v", evs)
	}
	if e.status(t, id) != accessRequestPending {
		t.Error("a refused approval decided the request")
	}

	// An administrator's approval with nothing asked lasts as provisional
	// access does, too.
	rec := e.as(t, "root", true, http.MethodPost, projectRequestPath("other", other, "approve"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("administrator's approval = %d %s", rec.Code, rec.Body.String())
	}
	if ms, _ := e.s.projectMeta(context.Background(), `project = ? AND account = ?`, "other", pat); len(ms) != 1 ||
		!ms[0].ExpiresAt.Equal(e.clock.Now().Add(DefaultProvisionalDuration)) {
		t.Errorf("membership = %+v", ms)
	}

	// From the administrators' Requests list.
	admin := func(action, body string) *httptest.ResponseRecorder {
		return e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/placement/admin/requests/%d/%s", id, action), body)
	}
	for action, body := range map[string]string{
		"edit":    `{"revision":0,"projects":["other"]}`,
		"resolve": `{}`,
	} {
		if rec := admin(action, body); rec.Code != http.StatusConflict {
			t.Errorf("%s of a join request = %d %s", action, rec.Code, rec.Body.String())
		}
	}
	if rec := admin("approve", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("approval from the list = %d %s", rec.Code, rec.Body.String())
	}
	if got := recattrs.MembersOf(e.recs.projects["lab"]); !slices.Contains(got, nia) {
		t.Errorf("members = %v", got)
	}
	id = e.fileJoin(t, pat, "lab")
	if rec := admin("deny", `{"reason":"Full"}`); rec.Code != http.StatusOK {
		t.Fatalf("denial from the list = %d %s", rec.Code, rec.Body.String())
	}
	if e.status(t, id) != accessRequestDenied {
		t.Error("not denied")
	}
}

// An approval that cannot add the member leaves the request pending.
func TestProjectJoinRequestApprovalFailure(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	id := e.fileJoin(t, nia, "lab")
	setErr := func(err error) {
		e.recs.mu.Lock()
		defer e.recs.mu.Unlock()
		e.recs.err = err
	}
	// The schedd goes away as the member list is written.
	e.recs.beforeUpdateIf = func() { setErr(errors.New("the schedd is away")) }
	rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), "{}")
	setErr(nil)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("approval = %d %s", rec.Code, rec.Body.String())
	}
	if e.status(t, id) != accessRequestPending {
		t.Errorf("status = %s", e.status(t, id))
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), "{}"); rec.Code != http.StatusOK {
		t.Errorf("retried approval = %d %s", rec.Code, rec.Body.String())
	}
}

// On the records a project may be named with '.': created so, and asked
// for, edited and approved in an access request. The placementd's rule is
// unchanged.
func TestRecordsProjectNamesTakeDots(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	if rec := e.as(t, "root", true, http.MethodPost, projectsPath, `{"name":"cs.101"}`); rec.Code != http.StatusCreated {
		t.Fatalf("creating cs.101 = %d %s", rec.Code, rec.Body.String())
	}
	for _, bad := range []string{".cs", "cs 101", "cs/101", "access:cs"} {
		if rec := e.as(t, "root", true, http.MethodPost, projectsPath, `{"name":"`+bad+`"}`); rec.Code != http.StatusBadRequest {
			t.Errorf("creating %q = %d", bad, rec.Code)
		}
	}
	sid := e.session(t, SessionData{PlacementIdentity: "new@uni.example", Scope: sessionScopePlacement})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/placement/me/request",
		strings.NewReader(`{"projects":["cs.101"]}`))
	req.AddCookie(testSessionCookie(sid))
	req.Header.Set("X-Requested-With", "test")
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("filing = %d %s", rec.Code, rec.Body.String())
	}
	var filed placementMeRequestResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &filed)
	id := filed.Request.ID
	if got := filed.Request.Projects; !slices.Equal(got, []string{"cs.101"}) {
		t.Errorf("filed for %v", got)
	}
	rec = e.edit(t, id, `{"revision":0,"projects":["cs.101","ml.lab"],"default_project":"cs.101","account":"new@ap.example"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.edit(t, id, `{"revision":1,"projects":[".cs"]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("editing in .cs = %d", rec.Code)
	}
	rec = e.approve(t, id, `{"account":"new@ap.example","projects":["cs.101","ml.lab"],"default_project":"cs.101","revision":1}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approval = %d %s", rec.Code, rec.Body.String())
	}
	for _, p := range []string{"cs.101", "ml.lab"} {
		if got := recattrs.MembersOf(e.recs.projects[p]); !slices.Contains(got, "new@ap.example") {
			t.Errorf("members of %s = %v", p, got)
		}
	}
	// A lead's approval of one project's request.
	if err := e.s.setMemberMeta(context.Background(), "cs.101", lena, projectRoleLead, time.Time{}, "root"); err != nil {
		t.Fatal(err)
	}
	if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("cs.101", e.fileJoin(t, nia, "cs.101"), "approve"), "{}"); rec.Code != http.StatusOK {
		t.Errorf("joining cs.101 = %d %s", rec.Code, rec.Body.String())
	}
	if got := sanitizePlacementProject("cs.101"); got != "cs_101" {
		t.Errorf("the placementd's name for cs.101 = %q", got)
	}
}

// A join approval's expiry: the provisional default when none is asked,
// a lead's no later than the member maximum (the default shortened to
// it), an administrator's any date asked.
func TestProjectJoinRequestExpiry(t *testing.T) {
	t.Parallel()
	expiry := func(t *testing.T, e *projectsEnv, project, account string) time.Time {
		t.Helper()
		ms, _ := e.s.projectMeta(context.Background(), `project = ? AND account = ?`, project, account)
		if len(ms) != 1 {
			t.Fatalf("membership of %s in %s = %+v", account, project, ms)
		}
		return ms[0].ExpiresAt
	}
	at := func(e *projectsEnv, d time.Duration) string {
		return e.clock.Now().Add(d).UTC().Format(time.RFC3339)
	}

	t.Run("lead within the maximum", func(t *testing.T) {
		t.Parallel()
		e := newProjectsEnv(t)
		if e.s.projectMemberMax != DefaultProvisionalMaxDuration {
			t.Fatalf("member maximum = %s, want the provisional maximum", e.s.projectMemberMax)
		}
		id := e.fileJoin(t, nia, "lab")
		rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), `{"expires_at":"`+at(e, 91*24*time.Hour)+`"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "90 days") {
			t.Errorf("91 days = %d %s", rec.Code, rec.Body.String())
		}
		rec = e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), `{"expires_at":"`+at(e, 90*24*time.Hour)+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("90 days = %d %s", rec.Code, rec.Body.String())
		}
		if got := expiry(t, e, "lab", nia); !got.Equal(e.clock.Now().Add(90 * 24 * time.Hour)) {
			t.Errorf("expiry = %s", got)
		}
	})

	t.Run("lead default shortened to the maximum", func(t *testing.T) {
		t.Parallel()
		e := newProjectsEnv(t)
		e.s.projectMemberMax = 7 * 24 * time.Hour
		id := e.fileJoin(t, nia, "lab")
		if rec := e.as(t, lena, false, http.MethodPost, projectRequestPath("lab", id, "approve"), "{}"); rec.Code != http.StatusOK {
			t.Fatalf("approval = %d %s", rec.Code, rec.Body.String())
		}
		if got := expiry(t, e, "lab", nia); !got.Equal(e.clock.Now().Add(7 * 24 * time.Hour)) {
			t.Errorf("expiry = %s", got)
		}
	})

	t.Run("administrator default and any date", func(t *testing.T) {
		t.Parallel()
		e := newProjectsEnv(t)
		e.s.projectMemberMax = 7 * 24 * time.Hour
		id := e.fileJoin(t, nia, "lab")
		if rec := e.as(t, "root", true, http.MethodPost, projectRequestPath("lab", id, "approve"), "{}"); rec.Code != http.StatusOK {
			t.Fatalf("approval = %d %s", rec.Code, rec.Body.String())
		}
		if got := expiry(t, e, "lab", nia); !got.Equal(e.clock.Now().Add(DefaultProvisionalDuration)) {
			t.Errorf("default expiry = %s", got)
		}
		id = e.fileJoin(t, pat, "lab")
		if rec := e.as(t, "root", true, http.MethodPost, projectRequestPath("lab", id, "approve"), `{"expires_at":"`+at(e, 400*24*time.Hour)+`"}`); rec.Code != http.StatusOK {
			t.Fatalf("approval for 400 days = %d %s", rec.Code, rec.Body.String())
		}
		if got := expiry(t, e, "lab", pat); !got.Equal(e.clock.Now().Add(400 * 24 * time.Hour)) {
			t.Errorf("asked expiry = %s", got)
		}
	})
}

// HTTP_API_PROJECT_MEMBER_MAX_DURATION, unset, follows
// HTTP_API_PROVISIONAL_MAX_DURATION, with or without database access
// groups; set, it stands.
func TestProjectMemberMaxFollowsProvisional(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                     string
		sources                  []string
		provisionalMax, override time.Duration
		want                     time.Duration
	}{
		{"defaults", []string{"db"}, 0, 0, DefaultProvisionalMaxDuration},
		{"no database groups", []string{"token"}, 0, 0, DefaultProvisionalMaxDuration},
		{"provisional maximum set", []string{"db"}, 60 * 24 * time.Hour, 0, 60 * 24 * time.Hour},
		{"own setting", []string{"db"}, 60 * 24 * time.Hour, 200 * 24 * time.Hour, 200 * 24 * time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv, err := NewServer(Config{
				Logger:                   newTestLogger(t),
				ScheddName:               "ap.example",
				ScheddAddr:               testnet.HangUpAddr(t),
				OAuth2DBPath:             t.TempDir() + "/oauth2.db",
				SigningKeyPath:           writeTestSigningKey(t),
				TrustDomain:              "test.domain",
				UIDDomain:                "ap.example",
				SessionTTL:               time.Hour,
				IdentityGroupSources:     c.sources,
				ProvisionalMaxDuration:   c.provisionalMax,
				ProjectMemberMaxDuration: c.override,
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			if srv.projectMemberMax != c.want {
				t.Errorf("member maximum = %s, want %s", srv.projectMemberMax, c.want)
			}
			if srv.access.defaultDuration != DefaultProvisionalDuration {
				t.Errorf("default = %s", srv.access.defaultDuration)
			}
		})
	}
}
