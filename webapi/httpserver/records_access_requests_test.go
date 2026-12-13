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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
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
	for _, bad := range []string{"root", "gen%04d:5-1", "gen%04d", "a:b", "gen%s:1-2", "x%d:1-200000", "bad name!"} {
		if _, err := ParseGenericOSUsers(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// recordsEnv is a server whose account directory is the records, with a
// generic account pool and provisional access.
type recordsEnv struct {
	*accessEnv
	apConfig map[string]string
}

func newRecordsEnv(t *testing.T, pool string) *recordsEnv {
	t.Helper()
	e := newAccessEnv(t)
	e.s.accountDirectory = AccountDirectoryRecords
	e.s.genericOS.spec = pool
	re := &recordsEnv{accessEnv: e, apConfig: map[string]string{}}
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
	if err != nil || info.Account != "zoe@ap.example" || info.Project != "physics" {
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
	err := e.s.editProjectMembers(ctx, "lab", func(members []string) ([]string, bool) {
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
	if err := e.s.addProjectMember(ctx, "lab", "a@ap.example"); err != nil || e.recs.writes != before {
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
