package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// editEnv is a records server with dee@ap.example on generic account
// gen01, a member of lab with lab as default, and projects lab, Other and
// third.
func editEnv(t *testing.T) *recordsEnv {
	t.Helper()
	e := newRecordsEnv(t, "gen%02d:1-3")
	e.recs.add(t, `[User = "dee@ap.example"; OsUser = "gen01"; Enabled = 1; _htc_DefaultProject = "lab"]`)
	e.recs.add(t, `[Name = "lab"; Enabled = 1; _htc_Members = {"dee@ap.example", "pat@ap.example"}; _htc_MembersVersion = 3]`)
	e.recs.add(t, `[Name = "Other"; Enabled = 1; _htc_Members = {"pat@ap.example"}]`)
	e.recs.add(t, `[Name = "third"; Enabled = 1]`)
	return e
}

func editView(t *testing.T, rec interface{ Bytes() []byte }) accountEditView {
	t.Helper()
	var v accountEditView
	if err := json.Unmarshal(rec.Bytes(), &v); err != nil {
		t.Fatalf("decoding %s: %v", rec.Bytes(), err)
	}
	return v
}

func (e *recordsEnv) members(project string) []string {
	e.recs.mu.Lock()
	defer e.recs.mu.Unlock()
	return recattrs.MembersOf(e.recs.record(htcondor.UserRecordProject, project))
}

func (e *recordsEnv) defaultProject(user string) string {
	e.recs.mu.Lock()
	defer e.recs.mu.Unlock()
	v, _ := e.recs.owners[user].EvaluateAttrString(recattrs.DefaultProject)
	return v
}

const deeEdit = "/api/v1/admin/users/dee@ap.example/edit"

func TestAccountEditShowsTheAccount(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	rec := e.do(t, http.MethodGet, deeEdit, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	v := editView(t, rec.Body)
	if v.OsUser != "gen01" || !v.Generic || v.DefaultProject != "lab" || !v.Enabled || v.Protected != "" {
		t.Errorf("view = %+v", v)
	}
	if !slices.Equal(v.Projects, []string{"lab"}) || !slices.Equal(v.AvailableProjects, []string{"lab", "Other", "third"}) {
		t.Errorf("projects %q, available %q", v.Projects, v.AvailableProjects)
	}
	if rec := e.do(t, http.MethodGet, "/api/v1/admin/users/nobody@ap.example/edit", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET of a missing account = %d", rec.Code)
	}
}

// Joins, then the default, then leaves: the default moves to a project
// joined in the same edit before the old one is left.
func TestAccountEditMovesProjectsAndDefault(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	rec := e.do(t, http.MethodPost, deeEdit, `{"add_projects":["other"],"remove_projects":["lab"],"default_project":"OTHER"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}
	v := editView(t, rec.Body)
	if !slices.Equal(v.Projects, []string{"Other"}) || v.DefaultProject != "Other" {
		t.Errorf("after the edit: %+v", v)
	}
	if got := e.members("Other"); !slices.Equal(got, []string{"pat@ap.example", "dee@ap.example"}) {
		t.Errorf("Other's members = %q", got)
	}
	if got := e.members("lab"); !slices.Equal(got, []string{"pat@ap.example"}) {
		t.Errorf("lab's members = %q", got)
	}
	ops := []string{}
	for _, ev := range e.audit.of(audit.AppProjectMember) {
		ops = append(ops, ev.Details["Op"].(string)+":"+ev.Subject)
	}
	if !slices.Equal(ops, []string{"member_add:Other", "member_remove:lab"}) {
		t.Errorf("member audit = %q", ops)
	}
	recEvents := e.audit.of(audit.AppPlacementRecord)
	if len(recEvents) != 1 || recEvents[0].Details["DefaultProject"] != "Other" || recEvents[0].Details["OldDefaultProject"] != "lab" {
		t.Errorf("record audit = %+v", recEvents)
	}

	// Clearing the default.
	if rec := e.do(t, http.MethodPost, deeEdit, `{"default_project":""}`); rec.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", rec.Code, rec.Body.String())
	}
	if got := e.defaultProject("dee@ap.example"); got != "" {
		t.Errorf("default after clearing = %q", got)
	}
}

func TestAccountEditRefusals(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	for name, tc := range map[string]struct {
		body string
		code int
		want string
	}{
		"leaving the default":       {`{"remove_projects":["lab"]}`, http.StatusBadRequest, "is the default project"},
		"default not a project":     {`{"default_project":"third"}`, http.StatusBadRequest, "not one of the account's projects"},
		"no such project":           {`{"add_projects":["nope"]}`, http.StatusBadRequest, "no project named nope"},
		"bad project name":          {`{"add_projects":["a b"]}`, http.StatusBadRequest, "not a project name"},
		"added and removed":         {`{"add_projects":["third"],"remove_projects":["Third"]}`, http.StatusBadRequest, "both added and removed"},
		"unknown field":             {`{"projects":["lab"]}`, http.StatusBadRequest, "Invalid request body"},
		"a Unix account":            {`{"os_user":"gen02"}`, http.StatusBadRequest, "Invalid request body"},
		"leave a project not in it": {`{"remove_projects":["Other"],"default_project":"lab"}`, http.StatusOK, ""},
	} {
		rec := e.do(t, http.MethodPost, deeEdit, tc.body)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want %d containing %q", name, rec.Code, rec.Body.String(), tc.code, tc.want)
		}
	}
	// Nothing was written by any of them.
	if got := e.members("lab"); !slices.Equal(got, []string{"dee@ap.example", "pat@ap.example"}) {
		t.Errorf("lab's members = %q", got)
	}
	if got := e.defaultProject("dee@ap.example"); got != "lab" {
		t.Errorf("default = %q", got)
	}
	e.recs.mu.Lock()
	os, _ := e.recs.owners["dee@ap.example"].EvaluateAttrString("OsUser")
	e.recs.mu.Unlock()
	if os != "gen01" {
		t.Errorf("OsUser = %q", os)
	}
	if n := len(e.audit.of(audit.AppProjectMember)) + len(e.audit.of(audit.AppPlacementRecord)); n != 0 {
		t.Errorf("%d audit events for refused or empty edits", n)
	}
}

func TestAccountEditRefusesProtectedAccounts(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	e.recs.add(t, `[User = "root@ap.example"; Enabled = 1]`)
	rec := e.do(t, http.MethodPost, "/api/v1/admin/users/root@ap.example/edit", `{"add_projects":["lab"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("editing root = %d %s", rec.Code, rec.Body.String())
	}
	if slices.Contains(e.members("lab"), "root@ap.example") {
		t.Error("root was added to lab")
	}
	// Shown, with why it is not editable.
	rec = e.do(t, http.MethodGet, "/api/v1/admin/users/root@ap.example/edit", "")
	if rec.Code != http.StatusOK || editView(t, rec.Body).Protected == "" {
		t.Errorf("GET root = %d %s", rec.Code, rec.Body.String())
	}
}

// A failure partway says which step failed and what was done before it,
// and is audited.
func TestAccountEditReportsTheFailedStep(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	// The join goes through; the default project write (EditUserRecord)
	// fails.
	failing := &failingEdits{recordsFake: e.recs}
	e.s.placementOnboard.records = failing
	rec := e.do(t, http.MethodPost, deeEdit, `{"add_projects":["Other"],"default_project":"Other"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Could not set the default project to Other") || !strings.Contains(body, "Done before that: added to Other") {
		t.Errorf("message = %s", body)
	}
	evs := e.audit.of(audit.AppPlacementRecord)
	if len(evs) != 1 || evs[0].Outcome != audit.OutcomeFailure || evs[0].Details["Step"] != "set the default project to Other" {
		t.Errorf("failure audit = %+v", evs)
	}
	if got := e.defaultProject("dee@ap.example"); got != "lab" {
		t.Errorf("default = %q", got)
	}
}

// failingEdits refuses EditUserRecord, the owner record write.
type failingEdits struct{ *recordsFake }

func (*failingEdits) EditUserRecord(context.Context, htcondor.UserRecordKind, string, htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return nil, errors.New("schedd said no")
}

// Placementd mode offers no editing.
func TestAccountEditOnlyOnTheRecords(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	e.s.accountDirectory = AccountDirectoryPlacementd
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		if rec := e.do(t, m, deeEdit, `{"add_projects":["Other"]}`); rec.Code != http.StatusNotImplemented {
			t.Errorf("%s in placementd mode = %d %s", m, rec.Code, rec.Body.String())
		}
	}
	if slices.Contains(e.members("Other"), "dee@ap.example") {
		t.Error("joined a project in placementd mode")
	}
}

// Joining keeps a lead's metadata row as it is.
func TestAccountEditKeepsALeadsRow(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	if err := e.s.setMemberMeta(t.Context(), "third", "dee@ap.example", projectRoleLead, time.Time{}, "root"); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, http.MethodPost, deeEdit, `{"add_projects":["third"]}`); rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}
	ms, _ := e.s.projectMeta(t.Context(), `project = ? AND account = ?`, "third", "dee@ap.example")
	if len(ms) != 1 || ms[0].Role != projectRoleLead {
		t.Errorf("rows = %+v", ms)
	}
	if !slices.Contains(e.members("third"), "dee@ap.example") {
		t.Error("not added to third")
	}
}

// Removing a sign-in identity: the record keeps the others, the identity's
// sessions end and the account's other sessions do not.
func TestAccountEditRemovesAnIdentity(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	e.recs.set("dee@ap.example", recattrs.SignInIdentities, `{"Dee@IdP.example", "dee2@idp.example"}`)
	viaRecord := func(identity string) string {
		return e.session(t, SessionData{Username: "dee@ap.example", PlacementIdentity: identity, IdentitySource: identitySourceUserrec,
			Placement: &PlacementAccountInfo{Account: "dee@ap.example", Directory: directoryRecords}})
	}
	gone, other := viaRecord("Dee@idp.example"), viaRecord("dee2@idp.example")
	local := e.session(t, SessionData{Username: "dee@ap.example", PlacementIdentity: "Dee@idp.example"})

	if v := editView(t, e.do(t, http.MethodGet, deeEdit, "").Body); !slices.Equal(v.Identities, []string{"Dee@IdP.example", "dee2@idp.example"}) {
		t.Errorf("identities shown = %q", v.Identities)
	}
	// An approval adds one between the read and the write: it is kept.
	e.recs.beforeUpdateIf = func() {
		e.recs.set("dee@ap.example", recattrs.SignInIdentities, `{"Dee@IdP.example", "dee2@idp.example", "new@idp.example"}`)
	}
	rec := e.do(t, http.MethodPost, deeEdit, `{"remove_identities":["Dee@idp.example"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}
	if v := editView(t, rec.Body); !slices.Equal(v.Identities, []string{"dee2@idp.example", "new@idp.example"}) || !v.Enabled ||
		!slices.Equal(v.Projects, []string{"lab"}) {
		t.Errorf("after the edit: %+v", v)
	}
	for name, tc := range map[string]struct {
		sid  string
		live bool
	}{"the identity's": {gone, false}, "another identity's": {other, true}, "a local strategy's": {local, true}} {
		if _, ok := e.lookup(tc.sid); ok != tc.live {
			t.Errorf("%s session live = %v, want %v", name, ok, tc.live)
		}
	}
	evs := e.audit.of(audit.AppPlacementRecord)
	if len(evs) != 1 || evs[0].Details["State"] != "identity_removed" || evs[0].Details["Identity"] != "Dee@IdP.example" || evs[0].Details["SessionsEnded"] != 1 {
		t.Errorf("audit = %+v", evs)
	}

	// The last ones, and one that is not there.
	rec = e.do(t, http.MethodPost, deeEdit, `{"remove_identities":["dee2@idp.example","new@idp.example","nobody@idp.example"]}`)
	if v := editView(t, rec.Body); rec.Code != http.StatusOK || len(v.Identities) != 0 {
		t.Errorf("removing the last: %d %+v", rec.Code, v)
	}
}

// An expiration set on a standing account disables it when it comes; one
// cleared, before or after that, leaves the account enabled.
func TestAccountEditExpiration(t *testing.T) {
	t.Parallel()
	e := editEnv(t)
	view := func() accountEditView {
		t.Helper()
		e.s.sweepAccess(context.Background())
		return editView(t, e.do(t, http.MethodGet, deeEdit, "").Body)
	}
	post := func(expires string, want int) {
		t.Helper()
		if rec := e.do(t, http.MethodPost, deeEdit, `{"expires_at":"`+expires+`"}`); rec.Code != want {
			t.Fatalf("expires_at %q = %d %s, want %d", expires, rec.Code, rec.Body.String(), want)
		}
	}
	in := func(d time.Duration) time.Time { return e.clock.Now().Add(d).UTC().Truncate(time.Second) }
	day := 24 * time.Hour

	if v := view(); v.ExpiresAt != nil || v.Expired || v.MaxExpiresAt == nil || !v.MaxExpiresAt.Equal(in(DefaultProvisionalMaxDuration)) {
		t.Errorf("a standing account: %+v", v)
	}
	post("", http.StatusOK) // nothing to clear
	for _, bad := range []string{"tomorrow", in(-day).Format(time.RFC3339), in(DefaultProvisionalMaxDuration + day).Format(time.RFC3339)} {
		post(bad, http.StatusBadRequest)
	}
	if evs := e.audit.of(audit.AppAccessGrant); len(evs) != 0 {
		t.Errorf("refused changes were written: %+v", evs)
	}

	// Set, then moved.
	post(in(day).Format(time.RFC3339), http.StatusOK)
	until := in(2 * day)
	post(until.Format(time.RFC3339), http.StatusOK)
	if v := view(); v.ExpiresAt == nil || !v.ExpiresAt.Equal(until) || !v.Enabled {
		t.Errorf("after setting it: %+v", v)
	}
	// The same again writes nothing.
	extends := len(e.audit.of(audit.AppAccessExtend))
	post(until.Format(time.RFC3339), http.StatusOK)
	if got := len(e.audit.of(audit.AppAccessExtend)); extends != 1 || got != extends {
		t.Errorf("extends: %d, then %d after an unchanged expiration", extends, got)
	}

	// Cleared before it comes.
	post("", http.StatusOK)
	e.clock.advance(3 * day)
	if v := view(); !v.Enabled || v.Expired || v.ExpiresAt != nil {
		t.Errorf("past a cleared expiration: %+v", v)
	}

	// It comes: disabled. Cleared afterwards, the account is back; so it is
	// when a new one is set.
	for _, again := range []func() string{
		func() string { return "" },
		func() string { return in(day).Format(time.RFC3339) },
	} {
		post(in(day).Format(time.RFC3339), http.StatusOK)
		e.clock.advance(2 * day)
		if v := view(); v.Enabled || !v.Expired {
			t.Errorf("past the expiration: %+v", v)
		}
		post(again(), http.StatusOK)
		if v := view(); !v.Enabled || v.Expired {
			t.Errorf("after expires_at %q: %+v", again(), v)
		}
	}
}
