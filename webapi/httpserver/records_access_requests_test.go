package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
	"github.com/htcondor/golang-htcondor/webapi/scim"
)

func TestParseGenericOSUsers(t *testing.T) {
	got, err := ParseGenericOSUsers("gen%03d:8-11, extra gen%03d:10-12\tzz")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"extra", "gen008", "gen009", "gen010", "gen011", "gen012", "zz"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	if got, _ := ParseGenericOSUsers("u%d:1-3"); !slices.Equal(got, []string{"u1", "u2", "u3"}) {
		t.Errorf("unpadded = %q", got)
	}
	for _, bad := range []string{"root", "gen%04d:5-1", "gen%04d", "a:b", "gen%s:1-2", "x%d:1-200000", "bad name!",
		// Refused before anything is expanded: a width past the name
		// length, a width that is not a number, and ranges that
		// together name too many accounts.
		"g%0999999999d:1-2", "g%099999999999999999999d:1-2", "g%080d:1-2",
		strings.Repeat("g%05d:1-99999 ", 3)} {
		if _, err := ParseGenericOSUsers(bad); err == nil {
			t.Errorf("%.40q accepted", bad)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _ = ParseGenericOSUsers("g%0999999999d:1-2")
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 64<<20 {
		t.Errorf("a refused width allocated %d MB", grew>>20)
	}
	if got, err := ParseGenericOSUsers("g%060d:1-1"); err != nil || len(got) != 1 || len(got[0]) != 61 {
		t.Errorf("a 61-character name: %q %v", got, err)
	}
}

// The pool is checked against the schedd's AP_GENERIC_OS_USERS as the
// schedd reads it, any name included; a list that cannot be read assigns
// nothing.
func TestGenericPoolApartFromTheSchedds(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	ctx := context.Background()
	e.apConfig["AP_GENERIC_OS_USERS"] = "nobody gen01,\tgen02"
	names, overlap, err := e.s.genericPoolNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"gen03"}) || !slices.Equal(overlap, []string{"gen01", "gen02"}) {
		t.Errorf("names %q, overlap %q", names, overlap)
	}
	e.s.genericOS.configVal = func(context.Context, string) (string, bool, error) {
		return "", false, errors.New("schedd unreachable")
	}
	if _, _, err := e.s.genericPoolNames(ctx); err == nil || !strings.Contains(err.Error(), "AP_GENERIC_OS_USERS") {
		t.Errorf("unreadable AP_GENERIC_OS_USERS: %v", err)
	}
	if _, err := e.s.assignGenericOSUser(ctx, "x@ap.example", "", func(context.Context, string) error {
		t.Error("assigned with AP_GENERIC_OS_USERS unread")
		return nil
	}, nil); err == nil {
		t.Error("assignment went ahead")
	}
}

// recordsEnv is a server whose account directory is the records, with a
// generic account pool and provisional access.
type recordsEnv struct {
	*accessEnv
	apConfig map[string]string
	// osUIDs are the uids of OS accounts, -1 for one the host does not
	// know; others are uid 5000.
	osUIDs map[string]int
}

func newRecordsEnv(t *testing.T, pool string) *recordsEnv {
	t.Helper()
	e := newAccessEnv(t)
	e.s.accountDirectory = AccountDirectoryRecords
	e.s.genericOS.spec = pool
	re := &recordsEnv{accessEnv: e, apConfig: map[string]string{}, osUIDs: map[string]int{}}
	// OS accounts this host knows: any name a test does not list is an
	// ordinary user account.
	e.s.osUserLookup = func(name string) (int, error) {
		if uid, ok := re.osUIDs[name]; ok {
			if uid < 0 {
				return 0, errors.New("unknown user " + name)
			}
			return uid, nil
		}
		return 5000, nil
	}
	e.s.genericOS.configVal = func(_ context.Context, name string) (string, bool, error) {
		v, ok := re.apConfig[name]
		return v, ok, nil
	}
	return re
}

func (e *recordsEnv) request(t *testing.T, identity string, projects ...string) int64 {
	t.Helper()
	req, err := e.s.placementOnboard.requests.create(context.Background(), placementAccessRequest{
		Identity: identity, IDPSubject: "subject-of-" + identity, Projects: projects,
	})
	if err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func (e *recordsEnv) approve(t *testing.T, id int64, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/placement/admin/requests/%d/approve", id), body)
}

func (e *recordsEnv) status(t *testing.T, id int64) string {
	t.Helper()
	req, err := e.s.placementOnboard.requests.get(context.Background(), id)
	if err != nil || req == nil {
		t.Fatalf("request %d: %v", id, err)
	}
	return req.Status
}

func TestGenericFreeList(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-6")
	e.recs.add(t, `[User = "a@ap.example"; OsUser = "gen01"]`)
	e.recs.add(t, `[User = "b@ap.example"; OsUser = "gen03@ap.example"]`)
	e.apConfig["AP_GENERIC_OS_USERS"] = "gen05"
	ctx := context.Background()
	if err := e.s.quarantineOSUser(ctx, "gen02", "old@ap.example", "root"); err != nil {
		t.Fatal(err)
	}
	free, state, err := e.s.genericFreeList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(free, []string{"gen04", "gen06"}) || state.Size != 5 || state.Overlap != 1 || state.Quarantined != 1 {
		t.Errorf("free = %q, state = %+v", free, state)
	}
	// Read from the AP's knob instead.
	e.s.genericOS.spec, e.s.genericOS.knob = "", "SITE_GENERIC_USERS"
	e.apConfig["SITE_GENERIC_USERS"] = "gen%02d:1-2"
	if free, _, err := e.s.genericFreeList(ctx); err != nil || len(free) != 0 {
		t.Errorf("from the knob: %q, %v", free, err)
	}
	delete(e.apConfig, "SITE_GENERIC_USERS")
	if _, _, err := e.s.genericFreeList(ctx); err == nil {
		t.Error("a knob the AP does not define gave a pool")
	}
}

func TestAssignGenericOSUser(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	ctx := context.Background()
	create := func(user string) genericCreate {
		return func(ctx context.Context, os string) error {
			_, err := e.recs.CreateUserRecord(ctx, user, true, map[string]any{"OsUser": os})
			return err
		}
	}
	undo := func(user string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := e.recs.DeleteUserRecord(ctx, "Owner", user, "")
			return err
		}
	}
	got, err := e.s.assignGenericOSUser(ctx, "a@ap.example", "", create("a@ap.example"), undo("a@ap.example"))
	if err != nil || got != "gen01" {
		t.Fatalf("first = %q, %v", got, err)
	}
	// An administrator's pick must be free, and is refused before anything
	// is written.
	before := e.recs.writes
	if _, err := e.s.assignGenericOSUser(ctx, "b@ap.example", "gen01", create("b@ap.example"), undo("b@ap.example")); !errors.Is(err, errNotFree) {
		t.Errorf("a taken pick: %v", err)
	}
	if e.recs.writes != before {
		t.Errorf("a taken pick wrote %d times", e.recs.writes-before)
	}
	if got, err := e.s.assignGenericOSUser(ctx, "b@ap.example", "gen03", create("b@ap.example"), undo("b@ap.example")); err != nil || got != "gen03" {
		t.Errorf("a free pick = %q, %v", got, err)
	}
	// Somebody sets gen02 by hand while c's record is being written: the
	// re-read finds two holders, c's record is undone and gen02 is not
	// handed out; the pool is then empty.
	sneaky := func(ctx context.Context, os string) error {
		e.recs.add(t, `[User = "hand@ap.example"; OsUser = "`+os+`"]`)
		return create("c@ap.example")(ctx, os)
	}
	_, err = e.s.assignGenericOSUser(ctx, "c@ap.example", "", sneaky, undo("c@ap.example"))
	var exhausted errPoolExhaustedSize
	if !errors.As(err, &exhausted) || exhausted.size != 3 {
		t.Errorf("after the duplicate: %v", err)
	}
	if e.recs.owners["c@ap.example"] != nil {
		t.Error("the duplicate's record was left in place")
	}
	if !errors.Is(err, errPoolExhausted) {
		t.Errorf("exhaustion does not unwrap: %v", err)
	}
}

// The lease keeps concurrent assignments apart.
func TestAssignGenericOSUserConcurrently(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-8")
	ctx := context.Background()
	var wg sync.WaitGroup
	got := make([]string, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			user := fmt.Sprintf("u%d@ap.example", i)
			os, err := e.s.assignGenericOSUser(ctx, user, "", func(ctx context.Context, os string) error {
				time.Sleep(time.Millisecond) // widen the window between choosing and writing
				_, err := e.recs.CreateUserRecord(ctx, user, true, map[string]any{"OsUser": os})
				return err
			}, func(context.Context) error { return nil })
			if err != nil {
				t.Errorf("%s: %v", user, err)
			}
			got[i] = os
		}()
	}
	wg.Wait()
	slices.Sort(got)
	if len(slices.Compact(slices.Clone(got))) != 8 {
		t.Errorf("an account was handed out twice: %q", got)
	}
}

func TestRecordsApprovalCreatesTheAccount(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	id := e.request(t, "zoe@uni.example", "physics")

	rec := e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/placement/admin/requests/%d/proposal", id), "")
	var p recordsProposal
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if rec.Code != http.StatusOK || p.OsUser != OsUserPoolValue || p.Pool == nil || p.Pool.Free != 3 {
		t.Fatalf("proposal = %d %s", rec.Code, rec.Body.String())
	}

	rec = e.approve(t, id, `{"account":"zoe@ap.example","projects":["physics"],"default_project":"physics"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	zoe := e.recs.owners["zoe@ap.example"]
	if zoe == nil {
		t.Fatal("no record")
	}
	if os, _ := zoe.EvaluateAttrString("OsUser"); os != "gen01" {
		t.Errorf("OsUser = %q", os)
	}
	if !recattrs.HasIdentity(zoe, "zoe@uni.example") {
		t.Errorf("identities = %q", recattrs.Identities(zoe))
	}
	if v, _ := zoe.EvaluateAttrString(recattrs.DefaultProject); v != "physics" {
		t.Errorf("default project = %q", v)
	}
	if recattrs.ProvisionalExpiry(zoe).IsZero() {
		t.Error("no _htc_ProvisionalExpires")
	}
	if got := e.s.dbAccessGroups(context.Background(), "zoe@ap.example"); !slices.Equal(got, []string{"access:provisional"}) {
		t.Errorf("access groups = %q", got)
	}
	if got := recattrs.MembersOf(e.recs.projects["physics"]); !slices.Equal(got, []string{"zoe@ap.example"}) {
		t.Errorf("physics members = %q", got)
	}
	if v, _ := e.recs.projects["physics"].EvaluateAttrInt(recattrs.MembersVersion); v != 1 {
		t.Errorf("members version = %d", v)
	}
	if e.status(t, id) != accessRequestApproved {
		t.Errorf("request status = %s", e.status(t, id))
	}
	// The identity now maps: it signs in as the account.
	info, err := e.s.lookupUserrecAccount(context.Background(), "zoe@uni.example")
	if err != nil || info.Account != "zoe@ap.example" || !slices.Equal(info.Projects, []string{"physics"}) || info.Project != "" {
		t.Errorf("lookup = %+v, %v", info, err)
	}

	// A second request from the same identity is refused at filing, and
	// an approval of one is an identity that exists.
	id2 := e.request(t, "zoe@uni.example")
	if rec := e.approve(t, id2, `{"account":"zoe2@ap.example"}`); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "identity_exists") {
		t.Errorf("an already-mapped identity = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRecordsApprovalRefusals(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	e.recs.add(t, `[User = "taken@ap.example"; OsUser = "taken"; _htc_SignInIdentities = {"t@uni.example"}]`)

	id := e.request(t, "new@uni.example")
	for body, want := range map[string]int{
		`{"account":"root@ap.example"}`:                         http.StatusBadRequest,
		`{"account":"condor@ap.example"}`:                       http.StatusBadRequest,
		`{"account":"x@ap.example","os_user":"root"}`:           http.StatusBadRequest,
		`{"account":"x@ap.example","authorizations":["ADMIN"]}`: http.StatusBadRequest,
		`{"account":"x@ap.example","projects":["access:x"]}`:    http.StatusBadRequest,
	} {
		if rec := e.approve(t, id, body); rec.Code != want {
			t.Errorf("%s = %d, want %d: %s", body, rec.Code, want, rec.Body.String())
		}
	}
	if e.status(t, id) != accessRequestPending {
		t.Fatalf("a refused approval changed the request: %s", e.status(t, id))
	}

	// An existing account needs the administrator's confirmation, and
	// then gains the identity.
	if rec := e.approve(t, id, `{"account":"taken@ap.example"}`); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "account_exists") {
		t.Errorf("an existing account without confirmation = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.approve(t, id, `{"account":"taken@ap.example","attach_to_existing":true}`); rec.Code != http.StatusOK {
		t.Fatalf("attach = %d %s", rec.Code, rec.Body.String())
	}
	if got := recattrs.Identities(e.recs.owners["taken@ap.example"]); !slices.Equal(got, []string{"t@uni.example", "new@uni.example"}) {
		t.Errorf("identities after attach = %q", got)
	}

	// The pool's one account goes to the first; the second answers 409
	// and is pending again with nothing granted.
	a := e.request(t, "a@uni.example")
	b := e.request(t, "b@uni.example")
	if rec := e.approve(t, a, `{"account":"a@ap.example"}`); rec.Code != http.StatusOK {
		t.Fatalf("a = %d %s", rec.Code, rec.Body.String())
	}
	rec := e.approve(t, b, `{"account":"b@ap.example"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "1 accounts") {
		t.Errorf("exhausted = %d %s", rec.Code, rec.Body.String())
	}
	if e.status(t, b) != accessRequestPending || e.recs.owners["b@ap.example"] != nil {
		t.Errorf("an exhausted approval left status %s and record %v", e.status(t, b), e.recs.owners["b@ap.example"])
	}
	if got := e.s.dbAccessGroups(context.Background(), "b@ap.example"); len(got) != 0 {
		t.Errorf("an exhausted approval granted %v", got)
	}
}

// A failure after the record is written leaves it disabled and the request
// pending.
func TestRecordsApprovalFailureAfterTheRecord(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	e.recs.noProjects = true
	id := e.request(t, "p@uni.example", "lab")
	rec := e.approve(t, id, `{"account":"p@ap.example","projects":["lab"]}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "PERSISTENT_PROJECT_RECORDS") {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	p := e.recs.owners["p@ap.example"]
	if p == nil || recordEnabled(p) {
		t.Errorf("record after a failed approval = %v", p)
	}
	if e.status(t, id) != accessRequestPending {
		t.Errorf("status = %s", e.status(t, id))
	}
}

func TestRetireQuarantinesTheGenericAccount(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	id := e.request(t, "r@uni.example")
	if rec := e.approve(t, id, `{"account":"r@ap.example"}`); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	e.recs.inUse = map[string]bool{"r@ap.example": true}
	rec := e.do(t, http.MethodPost, "/api/v1/admin/users/r@ap.example/retire", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pending":true`) {
		t.Fatalf("retire = %d %s", rec.Code, rec.Body.String())
	}
	if got := e.s.dbAccessGroups(context.Background(), "r@ap.example"); len(got) != 0 {
		t.Errorf("a retired account keeps %v", got)
	}
	// Quarantined: not free though the record is still there.
	free, _, err := e.s.genericFreeList(context.Background())
	if err != nil || len(free) != 0 {
		t.Errorf("free after retire = %q, %v", free, err)
	}
	// Jobs gone: the retried delete is taken; still quarantined.
	e.recs.inUse = nil
	e.s.retryRetirements(context.Background())
	if e.recs.owners["r@ap.example"] != nil {
		t.Error("the retried delete was not taken")
	}
	if free, _, _ := e.s.genericFreeList(context.Background()); len(free) != 0 {
		t.Errorf("a quarantined account is free: %q", free)
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/admin/generic-accounts/gen01/cleaned", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cleaned = %d %s", rec.Code, rec.Body.String())
	}
	if free, _, _ := e.s.genericFreeList(context.Background()); !slices.Equal(free, []string{"gen01"}) {
		t.Errorf("free after cleaning = %q", free)
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/admin/users/root@ap.example/retire", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("retiring root = %d", rec.Code)
	}
}

// Requests are filed and resolved on the records, with no placementd.
func TestRecordsFilingAndResolve(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.s.placementd = nil
	file := func(identity string) *httptest.ResponseRecorder {
		sid := e.session(t, SessionData{PlacementIdentity: identity, Scope: sessionScopePlacement})
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/placement/me/request",
			strings.NewReader(`{"projects":["lab"],"note":"hi"}`))
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("X-Requested-With", "test")
		rec := httptest.NewRecorder()
		e.s.ServeHTTP(rec, req)
		return rec
	}
	if rec := file("new@uni.example"); rec.Code != http.StatusCreated {
		t.Fatalf("file = %d %s", rec.Code, rec.Body.String())
	}
	e.recs.add(t, `[User = "m@ap.example"; _htc_SignInIdentities = {"mapped@uni.example"}]`)
	if rec := file("mapped@uni.example"); rec.Code != http.StatusConflict {
		t.Errorf("a mapped identity filing = %d", rec.Code)
	}
	e.recs.add(t, `[User = "x@ap.example"; Enabled = 0; _htc_SignInIdentities = {"expired@uni.example"}]`)
	if rec := file("expired@uni.example"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "expired") {
		t.Errorf("a disabled identity filing = %d %s", rec.Code, rec.Body.String())
	}
	// Resolve: only once the identity maps.
	id := e.request(t, "later@uni.example")
	if rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/placement/admin/requests/%d/resolve", id), "{}"); rec.Code != http.StatusConflict {
		t.Errorf("resolve before mapping = %d", rec.Code)
	}
	e.recs.add(t, `[User = "later@ap.example"; _htc_SignInIdentities = {"later@uni.example"}]`)
	if rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/placement/admin/requests/%d/resolve", id), "{}"); rec.Code != http.StatusOK {
		t.Errorf("resolve after mapping = %d %s", rec.Code, rec.Body.String())
	}
	// The list says approvals go to the records.
	rec := e.do(t, http.MethodGet, "/api/v1/placement/admin/requests", "")
	if !strings.Contains(rec.Body.String(), `"directory":"records"`) || !strings.Contains(rec.Body.String(), `"can_approve":true`) {
		t.Errorf("list = %s", rec.Body.String())
	}
}

func TestProjectMembersCompareAndSet(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	ctx := context.Background()
	e.recs.add(t, `[Name = "lab"; _htc_Members = {"a@ap.example"}; _htc_MembersVersion = 4]`)
	// Somebody else writes between our read and our write, once: the
	// write is retried on the fresh version and keeps their change.
	raced := false
	err := e.s.editProjectMembers(ctx, "lab", "admin:root@ap.example", func(members []string) ([]string, bool) {
		if !raced {
			raced = true
			e.recs.set("lab", "_htc_Members", `{"a@ap.example", "z@ap.example"}`)
			e.recs.set("lab", "_htc_MembersVersion", "5")
		}
		return append(slices.Clone(members), "b@ap.example"), true
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := recattrs.MembersOf(e.recs.projects["lab"]); !slices.Equal(got, []string{"a@ap.example", "z@ap.example", "b@ap.example"}) {
		t.Errorf("members = %q", got)
	}
	if v, _ := e.recs.projects["lab"].EvaluateAttrInt("_htc_MembersVersion"); v != 6 {
		t.Errorf("version = %d", v)
	}
	// Adding a member already there writes nothing.
	before := e.recs.writes
	if err := e.s.addProjectMember(ctx, "lab", "a@ap.example", "admin:root@ap.example"); err != nil || e.recs.writes != before {
		t.Errorf("re-adding: %v, %d writes", err, e.recs.writes-before)
	}
}

// Somebody the local strategies map gets their own account as OsUser, not
// a generic one.
func TestRecordsApprovalPrefersTheSiteAccount(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	e.s.localIdentity = newLocalIdentity([]idmap.Strategy{idmap.StrategyGecos}, nil, writePasswd(t), time.Minute, false, testLogger(t))
	req, err := e.s.placementOnboard.requests.create(context.Background(), placementAccessRequest{
		Identity: "tt@uni.example", IDPSubject: "tatannen",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/placement/admin/requests/%d/proposal", req.ID), "")
	var p recordsProposal
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.SiteAccount != "tannenba" || p.OsUser != "tannenba" || p.Account != "tannenba@ap.example" {
		t.Errorf("proposal = %+v", p)
	}
	if rec := e.approve(t, req.ID, `{"account":"tannenba@ap.example"}`); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if os, _ := e.recs.owners["tannenba@ap.example"].EvaluateAttrString("OsUser"); os != "tannenba" {
		t.Errorf("OsUser = %q", os)
	}
	if free, _, _ := e.s.genericFreeList(context.Background()); !slices.Equal(free, []string{"gen01"}) {
		t.Errorf("the site account took a generic one: free = %q", free)
	}
}

// The lease admits one holder at a time.
func TestGenericLockIsExclusive(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	ctx := context.Background()
	var inside, overlap atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := e.s.withGenericLock(ctx, func() error {
				if inside.Add(1) > 1 {
					overlap.Add(1)
				}
				time.Sleep(20 * time.Millisecond)
				inside.Add(-1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if overlap.Load() != 0 {
		t.Errorf("%d holders overlapped", overlap.Load())
	}
}

// Records are found as the schedd keeps them -- project names regardless
// of case -- and a create that finds a record already there neither
// enables it nor reports a write it did not make.
func TestRecordCreatesFindExistingRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("project in another case", func(t *testing.T) {
		e := newRecordsEnv(t, "gen01")
		e.recs.add(t, `[Name = "Lab"; Enabled = 0; _htc_Members = {"x@ap.example"}; _htc_MembersVersion = 1]`)
		if err := e.s.addProjectMember(ctx, "lab", "a@ap.example", "admin:root@ap.example"); err != nil {
			t.Fatal(err)
		}
		lab := e.recs.projects["Lab"]
		if got := recattrs.MembersOf(lab); !slices.Equal(got, []string{"x@ap.example", "a@ap.example"}) || recordEnabled(lab) || len(e.recs.projects) != 1 {
			t.Errorf("Lab = %v; %d project records", lab, len(e.recs.projects))
		}
	})
	t.Run("project created meanwhile", func(t *testing.T) {
		e := newRecordsEnv(t, "gen01")
		e.recs.beforeCreate = func() {
			e.recs.add(t, `[Name = "lab"; Enabled = 0; _htc_Members = {"x@ap.example"}; _htc_MembersVersion = 3]`)
		}
		if err := e.s.addProjectMember(ctx, "lab", "a@ap.example", "admin:root@ap.example"); err != nil {
			t.Fatal(err)
		}
		lab := e.recs.projects["lab"]
		if got := recattrs.MembersOf(lab); !slices.Equal(got, []string{"x@ap.example", "a@ap.example"}) || recordEnabled(lab) {
			t.Errorf("lab = %v", lab)
		}
		if _, ok := lab.Lookup(recattrs.CreateNonce); ok {
			t.Error("the create marker was left")
		}
	})
	t.Run("new project", func(t *testing.T) {
		e := newRecordsEnv(t, "gen01")
		if err := e.s.addProjectMember(ctx, "lab", "a@ap.example", "admin:root@ap.example"); err != nil {
			t.Fatal(err)
		}
		lab := e.recs.projects["lab"]
		if !recordEnabled(lab) || !slices.Equal(recattrs.MembersOf(lab), []string{"a@ap.example"}) {
			t.Errorf("lab = %v", lab)
		}
		if _, ok := lab.Lookup(recattrs.CreateNonce); ok {
			t.Error("the create marker was left")
		}
	})
	t.Run("owner record created meanwhile", func(t *testing.T) {
		e := newRecordsEnv(t, "gen01")
		id := e.request(t, "q@uni.example")
		e.recs.beforeCreate = func() {
			e.recs.add(t, `[User = "q@ap.example"; Enabled = 0; DisableReason = "held"]`)
		}
		rec := e.approve(t, id, `{"account":"q@ap.example"}`)
		if rec.Code != http.StatusConflict {
			t.Errorf("approve = %d %s", rec.Code, rec.Body.String())
		}
		q := e.recs.owners["q@ap.example"]
		if recordEnabled(q) || recattrs.HasIdentity(q, "q@uni.example") {
			t.Errorf("the existing record was changed: %v", q)
		}
		if v, _ := q.EvaluateAttrString("DisableReason"); v != "held" {
			t.Errorf("DisableReason = %q", v)
		}
		if e.status(t, id) != accessRequestPending {
			t.Errorf("status = %s", e.status(t, id))
		}
	})
}

// The OS account an approval writes is not a system account, and is the
// one the site's identity mapping gives the person or one the
// administrator names; this host need not know it. With neither, nothing
// is assigned. An explicit SCIM osUser may not be a generic account.
func TestApprovalOSAccountRules(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.osUIDs["daemon"] = 1
	e.osUIDs["bin"] = 2
	e.osUIDs["ghost"] = -1
	e.osUIDs["newperson"] = -1
	for body, want := range map[string]int{
		`{"account":"d1@ap.example","os_user":"daemon"}`: http.StatusBadRequest,
		`{"account":"d2@ap.example","os_user":"ghost"}`:  http.StatusOK,
		// No pool, no site account: the account name's local part is
		// never used, whether it exists or not.
		`{"account":"bin@ap.example"}`:       http.StatusBadRequest,
		`{"account":"newperson@ap.example"}`: http.StatusBadRequest,
		`{"account":"alice@ap.example"}`:     http.StatusBadRequest,
		// A named account; os_user_verified is accepted and ignored.
		`{"account":"d3@ap.example","os_user":"carol"}`:                        http.StatusOK,
		`{"account":"d4@ap.example","os_user":"dave","os_user_verified":true}`: http.StatusOK,
	} {
		id := e.request(t, strings.Split(body, `"`)[3]+".id@uni.example")
		if rec := e.approve(t, id, body); rec.Code != want {
			t.Errorf("%s = %d, want %d: %s", body, rec.Code, want, rec.Body.String())
		}
	}

	p := newRecordsEnv(t, "gen%02d:1-2")
	if err := p.s.scimCheckOsUser(context.Background(), "gen01"); err == nil {
		t.Error("SCIM named a generic account outside the pool path")
	}
	if err := p.s.scimCheckOsUser(context.Background(), "alice"); err != nil {
		t.Errorf("SCIM named an ordinary account: %v", err)
	}
	p.s.genericOS.configVal = func(context.Context, string) (string, bool, error) { return "", false, errors.New("down") }
	if err := p.s.scimCheckOsUser(context.Background(), "alice"); err == nil {
		t.Error("an unreadable pool let an osUser through")
	}
}

// SCIM's create of a user record, the pool's included, refuses a record
// created meanwhile rather than enabling it.
func TestSCIMCreateFindsARecordCreatedMeanwhile(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	r := scimRecords{h: e.s.Handler}
	e.recs.beforeCreate = func() { e.recs.add(t, `[User = "s@ap.example"; Enabled = 0; DisableReason = "held"]`) }
	_, err := r.CreateUserRecord(context.Background(), "s@ap.example", true, htcondor.UserRecordAttrs{"OsUser": "gen01"})
	var se *scim.Error
	if !errors.As(err, &se) || se.Status != http.StatusConflict {
		t.Errorf("create over a record created meanwhile: %v", err)
	}
	if s := e.recs.owners["s@ap.example"]; recordEnabled(s) {
		t.Errorf("the record was enabled: %v", s)
	}
	if _, err := r.CreateUserRecord(context.Background(), "t@ap.example", false, htcondor.UserRecordAttrs{"DisableReason": "pending"}); err != nil {
		t.Fatal(err)
	}
	if tr := e.recs.owners["t@ap.example"]; recordEnabled(tr) {
		t.Errorf("a record asked disabled was enabled: %v", tr)
	}
}

// A retire left pending while jobs still name the record deletes it only
// while it is still disabled for that retire: re-enabled, disabled again
// for another reason, or written through SCIM, the record stays.
func TestPendingRetireYieldsToLaterChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]func(e *recordsEnv){
		"enabled with condor_qusers": func(e *recordsEnv) { e.recs.set("zed@ap.example", "Enabled", "1") },
		"disabled again":             func(e *recordsEnv) { e.recs.set("zed@ap.example", "DisableReason", `"Abuse review"`) },
		"written through SCIM": func(e *recordsEnv) {
			scimRecords{h: e.s.Handler}.wrote(ctx, htcondor.UserRecordOwner, "zed@ap.example", nil)
		},
		"unsuspended": func(e *recordsEnv) {
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
			w := httptest.NewRecorder()
			e.s.handlePlacementRecordSuspend(w, req, htcondor.UserRecordOwner, "zed@ap.example", false, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("unsuspend = %d %s", w.Code, w.Body.String())
			}
			// The fake's enable keeps nothing: the record still reads as
			// disabled for the retire, and only the dropped retire keeps
			// it.
		},
		"unchanged": nil,
	} {
		t.Run(name, func(t *testing.T) {
			e := newRecordsEnv(t, "gen%02d:1-3")
			e.recs.add(t, `[User = "zed@ap.example"; OsUser = "gen01"]`)
			e.recs.inUse = map[string]bool{"zed@ap.example": true}
			if rec := e.do(t, http.MethodPost, "/api/v1/admin/users/zed@ap.example/retire", ""); rec.Code != http.StatusOK {
				t.Fatalf("retire = %d %s", rec.Code, rec.Body.String())
			}
			zed := e.recs.owners["zed@ap.example"]
			if v, _ := zed.EvaluateAttrString("DisableReason"); recordEnabled(zed) || v != retireReason {
				t.Fatalf("pending retire left %v", zed)
			}
			if change != nil {
				change(e)
			}
			e.recs.inUse = nil // the jobs drain
			e.s.retryRetirements(ctx)
			if gone := e.recs.owners["zed@ap.example"] == nil; gone != (change == nil) {
				t.Errorf("record deleted = %v", gone)
			}
			var n int
			_ = e.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_retirements`).Scan(&n)
			if n != 0 {
				t.Errorf("%d retires still pending", n)
			}
		})
	}
}

// Every refused or incomplete approval on the records is audited, with why.
func TestRecordsApprovalRefusalsAreAudited(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen01")
	e.recs.add(t, `[User = "taken@ap.example"; _htc_SignInIdentities = {"t@uni.example"}]`)
	denied := func() []string {
		var out []string
		for _, ev := range e.audit.of(audit.AppPlacementAccessRequest) {
			if ev.Outcome == audit.OutcomeDenied {
				out = append(out, ev.Reason)
			}
		}
		return out
	}
	id := e.request(t, "new@uni.example")
	e.approve(t, id, `{"account":"root@ap.example"}`)  // protected
	e.approve(t, id, `{"account":"taken@ap.example"}`) // exists, not confirmed
	mapped := e.request(t, "t@uni.example")
	e.approve(t, mapped, `{"account":"other@ap.example"}`) // identity mapped
	e.approve(t, id, `{"account":"a@ap.example"}`)         // takes gen01
	b := e.request(t, "b@uni.example")
	e.approve(t, b, `{"account":"b@ap.example"}`) // pool exhausted
	got := denied()
	if len(got) != 4 {
		t.Fatalf("denied events = %q", got)
	}
	for i, want := range []string{"reserved", "attaching", "already mapped", "free"} {
		if !strings.Contains(got[i], want) {
			t.Errorf("event %d = %q, want it to mention %q", i, got[i], want)
		}
	}
}

// An approval stamps the records it creates with who created and approved
// them and when, and the request; attaching to an existing record, and
// later edits, change none of it.
func TestApprovalCreationMetadata(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	id := e.request(t, "zoe@uni.example", "physics")
	if rec := e.approve(t, id, `{"account":"zoe@ap.example","projects":["physics"]}`); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	zoe := e.recs.owners["zoe@ap.example"]
	at, by := recattrs.Created(zoe)
	appAt, appBy := recattrs.Approved(zoe)
	if at.IsZero() || by != "admin:root" || appAt.IsZero() || appBy != "admin:root" {
		t.Errorf("owner record: created %v %q, approved %v %q", at, by, appAt, appBy)
	}
	if v, _ := zoe.EvaluateAttrInt(recattrs.AccessRequest); v != id {
		t.Errorf("_htc_AccessRequest = %d, want %d", v, id)
	}
	if pat, pby := recattrs.Created(e.recs.projects["physics"]); pat.IsZero() || pby != "admin:root" {
		t.Errorf("the project the approval created: %v %q", pat, pby)
	}
	// A second identity attached to the account, and a project member
	// added later: the metadata stays.
	id2 := e.request(t, "z2@uni.example", "physics")
	if rec := e.approve(t, id2, `{"account":"zoe@ap.example","attach_to_existing":true}`); rec.Code != http.StatusOK {
		t.Fatalf("attach = %d %s", rec.Code, rec.Body.String())
	}
	if err := e.s.addProjectMember(context.Background(), "physics", "x@ap.example", "admin:other"); err != nil {
		t.Fatal(err)
	}
	at2, by2 := recattrs.Created(zoe)
	appAt2, appBy2 := recattrs.Approved(zoe)
	if !at2.Equal(at) || by2 != by || !appAt2.Equal(appAt) || appBy2 != appBy {
		t.Errorf("after attach: created %v %q, approved %v %q", at2, by2, appAt2, appBy2)
	}
	if _, pby := recattrs.Created(e.recs.projects["physics"]); pby != "admin:root" {
		t.Errorf("project creator after a member was added = %q", pby)
	}
}

func TestRecordViewShowsCreationMetadata(t *testing.T) {
	t.Parallel()
	ad, err := classad.Parse(`[User = "z@ap.example"; _htc_CreateTime = 1900000000; _htc_CreatedBy = "admin:root"; _htc_ApprovedTime = 1900000001; _htc_ApprovedBy = "lead:lab:lena@ap.example"]`)
	if err != nil {
		t.Fatal(err)
	}
	v := placementRecordView(htcondor.UserRecordOwner, "z@ap.example", &htcondor.UserRecord{User: "z@ap.example", Ad: ad}, nil)
	if v.CreatedBy != "admin:root" || v.CreatedAt == nil || v.CreatedAt.Unix() != 1900000000 ||
		v.ApprovedBy != "lead:lab:lena@ap.example" || v.ApprovedAt == nil {
		t.Errorf("view = %+v", v)
	}
}

// Attaching an identity to an account leaves the access the account has as
// it is: none added to a standing one, none moved on a provisional one. Only
// access that has ended is renewed.
func TestAttachKeepsTheAccountsExpiration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const account = "taken@ap.example"
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		// granted is the provisional access the account starts with, age how
		// long ago; want is its expiry from now after the attach, 0 for none.
		granted, age, want time.Duration
		ended              bool
	}{
		"standing":    {},
		"provisional": {granted: 10 * day, want: 10 * day},
		"expired":     {granted: day, age: 2 * day, want: 5 * day, ended: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newRecordsEnv(t, "")
			e.recs.add(t, `[User = "taken@ap.example"; OsUser = "taken"; Enabled = 1]`)
			if tc.granted > 0 {
				if _, err := e.s.grantAccess(ctx, accessActor{Name: "root", Role: "admin"}, DefaultProvisionalGroup, account,
					e.clock.Now().Add(tc.granted), ""); err != nil {
					t.Fatal(err)
				}
			}
			e.clock.advance(tc.age)
			e.s.sweepAccess(ctx)

			id := e.request(t, "new@uni.example")
			rec := e.approve(t, id, `{"account":"`+account+`"}`)
			var refusal struct {
				Account struct {
					Ended bool `json:"ended"`
				} `json:"account"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil || rec.Code != http.StatusConflict || refusal.Account.Ended != tc.ended {
				t.Fatalf("without confirmation = %d %s", rec.Code, rec.Body.String())
			}
			// The form sends an expiry whatever the account.
			if rec := e.approve(t, id, fmt.Sprintf(`{"account":%q,"attach_to_existing":true,"expires_at":%q}`, account,
				e.clock.Now().Add(5*day).UTC().Format(time.RFC3339))); rec.Code != http.StatusOK {
				t.Fatalf("attach = %d %s", rec.Code, rec.Body.String())
			}
			until, ended := e.s.provisionalStanding(ctx, account)
			if want := e.clock.Now().Add(tc.want); ended || until.IsZero() != (tc.want == 0) || (tc.want != 0 && !until.Equal(want)) {
				t.Errorf("after the attach: until %v ended %v, want %v from now", until, ended, tc.want)
			}
			e.s.sweepAccess(ctx)
			own, err := e.s.ownerRecord(ctx, account)
			if err != nil || own == nil || own.IsDisabled() || !recattrs.HasIdentity(own.Ad, "new@uni.example") {
				t.Errorf("record after the attach: %+v %v", own, err)
			}
		})
	}
}
