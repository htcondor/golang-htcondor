package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
	"github.com/htcondor/golang-htcondor/webapi/scim"
)

// accessClock is a settable clock for the access group tests.
type accessClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *accessClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *accessClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// accessEnv is a server with the db group source, the web interface open to
// ap-login and access:provisional, and the admin pages to condor-admins.
type accessEnv struct {
	s     *Server
	recs  *recordsFake
	clock *accessClock
	audit *recordingAppAudit
}

// recordingAppAudit keeps the app events recorded.
type recordingAppAudit struct{ fakeAuditRecorder }

func (r *recordingAppAudit) of(typ string) []audit.AppEvent { return r.ofType(typ) }

func newAccessEnv(t *testing.T) *accessEnv {
	t.Helper()
	srv, err := NewServer(Config{
		Logger:               newTestLogger(t),
		ScheddName:           "ap.example",
		ScheddAddr:           testnet.HangUpAddr(t),
		OAuth2DBPath:         t.TempDir() + "/oauth2.db",
		SigningKeyPath:       writeTestSigningKey(t),
		TrustDomain:          "test.domain",
		UIDDomain:            "ap.example",
		SessionTTL:           time.Hour,
		IdentityGroupSources: []string{"db"},
		WebUIAccessGroups:    "ap-login, access:provisional",
		WebUIAdminGroup:      "condor-admins",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	e := &accessEnv{s: srv, recs: newRecordsFake(), clock: &accessClock{now: time.Unix(1_900_000_000, 0)}, audit: &recordingAppAudit{}}
	srv.access.now = e.clock.Now
	srv.placementOnboard.records = e.recs
	srv.SetAuditRecorder(e.audit)
	e.recs.add(t, `[User = "pat@ap.example"]`)
	srv.setupRoutes()
	return e
}

func (e *accessEnv) session(t *testing.T, sd SessionData) string {
	t.Helper()
	sid, _, err := e.s.sessionStore.CreateSession(sd)
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

func (e *accessEnv) lookup(sid string) (*SessionData, bool) {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.AddCookie(testSessionCookie(sid))
	return e.s.getAnySessionFromRequest(req)
}

func (e *accessEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	sid := e.session(t, SessionData{Username: "root", Groups: []string{"condor-admins"}})
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	req.AddCookie(testSessionCookie(sid))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	return rec
}

func TestAccessEntriesMatchDatabaseGroupsOnly(t *testing.T) {
	t.Parallel()
	p := newPrincipalSet("ap-login, access:provisional", "")
	if p.allows("pat", []string{"access:provisional"}) {
		t.Error("a site group named access:provisional matched the access: entry")
	}
	if !p.allowsWithAccess("pat", nil, []string{"access:provisional"}) {
		t.Error("the database group did not match its entry")
	}
	if p.allowsWithAccess("pat", nil, []string{"ap-login"}) {
		t.Error("a database group matched a site entry")
	}
	if !p.allows("pat", []string{"ap-login"}) {
		t.Error("the site group did not match its entry")
	}
	// Every other setting is a plain group list: an access: entry there
	// matches nothing at all.
	if groupListMatches([]string{"access:provisional"}, []string{"access:provisional"}) {
		t.Error("groupListMatches matched an access: entry")
	}
}

func TestAccessGroupsRefusedInPowerSettings(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]HandlerConfig{
		"admin":            {WebUIAdminGroup: "admins, access:provisional"},
		"superuser":        {SuperuserGroup: "access:x"},
		"anyuser read":     {AnyUserReadGroups: "ACCESS:provisional"},
		"anyuser write":    {AnyUserWriteGroups: "access:y"},
		"leads group":      {ProjectLeadsGroup: "access:{project}"},
		"mcp read":         {MCPReadGroups: "readers, access:provisional"},
		"mcp write":        {MCPWriteGroups: "access:provisional"},
		"app only":         {WebUIAppOnlyGroup: "access:lab"},
		"site agent":       {SiteAgent: SiteAgentConfig{Groups: "access:provisional"}},
		"job idtoken":      {JobIDTokenGroups: "access:provisional"},
		"provisional name": {ProvisionalGroup: "provisional"},
		"default past max": {ProvisionalDefaultDuration: 100 * 24 * time.Hour},
	} {
		if err := checkAccessGroupSettings(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	leads := filepath.Join(t.TempDir(), "leads")
	if err := os.WriteFile(leads, []byte("physics alice %access:provisional\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkAccessGroupSettings(HandlerConfig{ProjectLeadsFile: leads}); err == nil {
		t.Error("a %access: group in the leads file was accepted")
	}
	if err := checkAccessGroupSettings(HandlerConfig{WebUIAccessGroups: "access:provisional", MCPAccessGroups: "access:x"}); err != nil {
		t.Errorf("access: entries in the access settings: %v", err)
	}
	// The leads file parser skips such a group on a re-read, too.
	entries, warnings, err := readProjectLeadsFile(leads)
	if err != nil || len(entries["physics"].groups) != 0 || len(warnings) == 0 {
		t.Errorf("leads file: %+v %v %v", entries["physics"], warnings, err)
	}

	// At reconfigure the running value is kept.
	e := newAccessEnv(t)
	e.s.SetWebUIAdminGroups("access:provisional")
	if e.s.webuiAdminGroups.String() != "condor-admins" {
		t.Errorf("admin groups after a refused reconfigure: %q", e.s.webuiAdminGroups.String())
	}
	e.s.SetAnyUserReadGroups("access:provisional")
	if e.s.anyUserRead.configured() {
		t.Error("anyuser read took an access: group at reconfigure")
	}
	e.s.SetMCPReadGroups("readers")
	e.s.SetMCPReadGroups("access:provisional")
	e.s.SetMCPWriteGroups("writers")
	e.s.SetMCPWriteGroups("access:provisional")
	e.s.SetWebUIAppOnlyGroups("lab")
	e.s.SetWebUIAppOnlyGroups("access:lab")
	if got := e.s.mcpReadGroups.groups.String(); got != "readers" {
		t.Errorf("MCP read groups after a refused reconfigure: %q", got)
	}
	if got := e.s.mcpWriteGroups.groups.String(); got != "writers" {
		t.Errorf("MCP write groups after a refused reconfigure: %q", got)
	}
	if got := e.s.webuiAppOnlyGroups.String(); got != "lab" {
		t.Errorf("app-only groups after a refused reconfigure: %q", got)
	}
}

func TestProvisionalGrantRules(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	admin := accessActor{Name: "root", Role: "admin"}
	now := e.clock.Now()

	m, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat", time.Time{}, "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Account != "pat@ap.example" || !m.ExpiresAt.Equal(now.Add(DefaultProvisionalDuration)) {
		t.Errorf("membership = %+v", m)
	}
	if got := recattrs.ProvisionalExpiry(e.recs.owners["pat@ap.example"]); !got.Equal(m.ExpiresAt) {
		t.Errorf("_htc_ProvisionalExpires = %v", got)
	}
	if ev := e.audit.of(audit.AppAccessGrant); len(ev) != 1 || ev[0].Details["Role"] != "admin" || ev[0].Details["RequestID"] != "req-1" {
		t.Errorf("grant events = %+v", ev)
	}
	// At most 90 days ahead at any time; the boundary itself is allowed.
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat", now.Add(DefaultProvisionalMaxDuration+time.Second), ""); err == nil {
		t.Error("an expiry past the maximum was accepted")
	}
	if ev := e.audit.of(audit.AppAccessGrant); len(ev) != 2 || ev[1].Outcome != audit.OutcomeDenied {
		t.Errorf("a refused extension was not audited: %+v", ev)
	}
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat", now.Add(DefaultProvisionalMaxDuration), ""); err != nil {
		t.Errorf("an expiry at the maximum: %v", err)
	}
	if ev := e.audit.of(audit.AppAccessExtend); len(ev) != 1 {
		t.Errorf("extend events = %+v", ev)
	}
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat", now.Add(-time.Minute), ""); !errors.Is(err, errAccessPast) {
		t.Errorf("a past expiry: %v", err)
	}
	if _, err := e.s.grantAccess(ctx, admin, "access:nosuch", "pat", time.Time{}, ""); !errors.Is(err, errAccessNoGroup) {
		t.Errorf("a group that does not exist: %v", err)
	}
	if _, err := e.s.grantAccess(ctx, admin, "physics", "pat", time.Time{}, ""); !errors.Is(err, errAccessBadName) {
		t.Errorf("a name outside access: %v", err)
	}
	// The db source off: nothing to grant.
	e.s.access.enabled = false
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat", time.Time{}, ""); !errors.Is(err, errAccessDisabled) {
		t.Errorf("with db off: %v", err)
	}
}

// A session admitted by provisional access ends at the first lookup past the
// expiry, before the sweeper has run.
func TestProvisionalSessionEndsAtExpiry(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	m, err := e.s.grantAccess(ctx, accessActor{Role: "admin"}, "access:provisional", "pat@ap.example", time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	mapping := loginMapping{subject: "pat@ap.example"}
	if _, err := e.s.webUILoginAccess(loginIdentity{}, &mapping); err != nil {
		t.Fatalf("a provisional account was refused: %v", err)
	}
	if len(mapping.accessGroups) != 1 || mapping.accessGroups[0] != "access:provisional" {
		t.Fatalf("access groups = %v", mapping.accessGroups)
	}
	sid := e.session(t, browserSessionData(loginIdentity{}, mapping))
	site := e.session(t, SessionData{Username: "bob", Groups: []string{"ap-login"}})
	if _, ok := e.lookup(sid); !ok {
		t.Fatal("the provisional session cannot be read back")
	}
	e.clock.now = m.ExpiresAt
	if _, ok := e.lookup(sid); ok {
		t.Error("the provisional session survived its expiry")
	}
	if _, ok := e.lookup(site); !ok {
		t.Error("a session admitted by a site group ended")
	}
	// No membership at all: refused.
	other := loginMapping{subject: "stranger@ap.example"}
	if _, err := e.s.webUILoginAccess(loginIdentity{}, &other); err == nil {
		t.Error("an account with no access group was admitted")
	}
}

// A re-check that cannot read the database refuses the one request and
// ends nothing: not the session, not a refresh grant. A request whose
// client went away mid-request -- its context canceled -- is the everyday
// case, and it used to sign the user out.
func TestProvisionalReadErrorEndsNothing(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	sid := e.session(t, SessionData{Username: "bob", Groups: []string{"ap-login"}})

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(canceled, http.MethodGet, "/", nil)
	req.AddCookie(testSessionCookie(sid))
	if _, ok := e.s.getAnySessionFromRequest(req); ok {
		t.Error("a lookup whose re-check could not read the database was served")
	}
	if e.s.sessionStore.GetFresh(sid) == nil {
		t.Fatal("a re-check that could not read the database ended the session")
	}
	if _, ok := e.lookup(sid); !ok {
		t.Error("the session is unusable after a failed re-check")
	}
	if n := len(e.audit.of(audit.AppSessionEnded)); n != 0 {
		t.Errorf("session-ended events = %d, want 0", n)
	}

	_, refusal, err := e.s.reevaluateSubject(canceled, "bob", []string{"ap-login"}, []string{"mcp:read"}, "req")
	if refusal != "" {
		t.Errorf("a refresh whose re-check could not read the database was refused for good: %q", refusal)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("reevaluateSubject error = %v, want context.Canceled", err)
	}
}

// Revoking ends the account's access sessions at once.
func TestRevokeEndsAccessSessions(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	if _, err := e.s.grantAccess(ctx, accessActor{Role: "admin"}, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	sid := e.session(t, SessionData{Username: "pat@ap.example", AccessGroups: []string{"access:provisional"}})
	if err := e.s.revokeAccess(ctx, accessActor{Role: "admin"}, "access:provisional", "pat@ap.example"); err != nil {
		t.Fatal(err)
	}
	if e.s.sessionStore.GetFresh(sid) != nil {
		t.Error("revoke left the access session in the store")
	}
	if len(e.audit.of(audit.AppAccessRevoke)) != 1 {
		t.Error("revoke was not audited")
	}
	if err := e.s.revokeAccess(ctx, accessActor{Role: "admin"}, "access:provisional", "pat@ap.example"); !errors.Is(err, errAccessNotMember) {
		t.Errorf("a second revoke: %v", err)
	}
}

// At expiry the sweeper disables the owner record and marks it; a renewal
// re-enables only a record it marked.
func TestSweeperDisablesAndReenables(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	admin := accessActor{Name: "root", Role: "admin"}
	e.recs.add(t, `[User = "held@ap.example"; Enabled = 0; DisableReason = "Account review"]`)
	for _, acct := range []string{"pat@ap.example", "held@ap.example"} {
		if _, err := e.s.grantAccess(ctx, admin, "access:provisional", acct, time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	sid := e.session(t, SessionData{Username: "pat@ap.example", AccessGroups: []string{"access:provisional"}})

	// Unreachable schedd: the expiry is recorded, the disable is owed.
	e.clock.advance(DefaultProvisionalDuration + time.Second)
	e.recs.err = errors.New("schedd down")
	e.s.sweepAccess(ctx)
	if m, _ := e.s.accessMembership(ctx, "access:provisional", "pat@ap.example"); m.State != accessExpired || m.RecordState != recordDisable {
		t.Fatalf("after a sweep with the schedd down: %+v", m)
	}
	if e.s.sessionStore.GetFresh(sid) != nil {
		t.Error("the sweeper left the expired session")
	}
	if len(e.audit.of(audit.AppAccessExpire)) != 2 {
		t.Errorf("expire events = %d", len(e.audit.of(audit.AppAccessExpire)))
	}
	e.recs.err = nil
	e.s.sweepAccess(ctx)
	pat := e.recs.owners["pat@ap.example"]
	if recordEnabled(pat) || !recattrs.Flag(pat, recattrs.ProvisionalDisabled) {
		t.Fatalf("pat's record after the sweep: %v", pat)
	}
	if v, _ := pat.EvaluateAttrString("DisableReason"); v != provisionalDisableReason {
		t.Errorf("DisableReason = %q", v)
	}
	// An administrator's disable is left as it is, and not marked.
	held := e.recs.owners["held@ap.example"]
	if recattrs.Flag(held, recattrs.ProvisionalDisabled) {
		t.Error("an administrator's disable was marked as the sweeper's")
	}
	if v, _ := held.EvaluateAttrString("DisableReason"); v != "Account review" {
		t.Errorf("the administrator's reason became %q", v)
	}

	// Renewal: pat's record comes back; held's stays disabled.
	for _, acct := range []string{"pat@ap.example", "held@ap.example"} {
		if _, err := e.s.grantAccess(ctx, admin, "access:provisional", acct, time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if !recordEnabled(pat) || recattrs.Flag(pat, recattrs.ProvisionalDisabled) {
		t.Errorf("pat's record after renewal: %v", pat)
	}
	if recordEnabled(held) {
		t.Error("a renewal re-enabled a record the sweeper did not disable")
	}
	// A record whose marker an administrator removed is theirs now: a
	// renewal after the next expiry leaves it disabled.
	e.clock.advance(DefaultProvisionalDuration + time.Second)
	e.s.sweepAccess(ctx)
	if recordEnabled(pat) {
		t.Fatal("the second expiry did not disable pat's record")
	}
	pat.Delete(recattrs.ProvisionalDisabled)
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	if recordEnabled(pat) {
		t.Error("a renewal re-enabled a record without the sweeper's marker")
	}

	// Nothing is owed any more; another sweep writes nothing.
	before := e.recs.writes
	e.s.sweepAccess(ctx)
	if e.recs.writes != before {
		t.Errorf("an idle sweep wrote %d times", e.recs.writes-before)
	}
}

// Tokens minted for a provisional account never outlive its access.
func TestGrantTokensCappedAtProvisionalExpiry(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	e.clock.now = time.Now()
	m, err := e.s.grantAccess(ctx, accessActor{Role: "admin"}, "access:provisional", "pat@ap.example", e.clock.now.Add(10*time.Second), "")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := e.s.mintGrantIDToken(grantIDTokenRequest{
		username: "pat@ap.example", scopes: []string{"mcp:read"},
		issuedAt: e.clock.now, expiresAt: e.clock.now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if exp, _ := jsonNumberClaim(mintedClaims(t, token), "exp"); exp != m.ExpiresAt.Unix() {
		t.Errorf("exp = %d, want %d", exp, m.ExpiresAt.Unix())
	}
	// Past the expiry, before any sweep, the membership no longer counts
	// anywhere: no access group, nothing on /auth/me or in SCIM.
	e.clock.advance(time.Minute)
	if until, ended := e.s.provisionalStanding(ctx, "pat@ap.example"); !until.IsZero() || !ended {
		t.Errorf("past expiry: until %v, ended %v; want ended", until, ended)
	}
	if got := e.s.dbAccessGroups(ctx, "pat@ap.example"); len(got) != 0 {
		t.Errorf("access groups past expiry = %v", got)
	}
	if got := e.s.authMeAccess(ctx, "pat@ap.example"); len(got) != 0 {
		t.Errorf("/auth/me access past expiry = %v", got)
	}
	if got, _ := (scimAccess{h: e.s.Handler}).AccessOf(ctx, "pat@ap.example"); len(got) != 0 {
		t.Errorf("SCIM access past expiry = %v", got)
	}
}

func TestPromoteMovesProvisionalAccess(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	admin := accessActor{Name: "root", Role: "admin"}
	if rec := e.do(t, http.MethodPost, accessGroupsAdminPath, `{"name":"access:staff","description":"Staff"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, http.MethodPost, accessGroupsAdminPath+"/access:provisional/members/pat@ap.example/promote", `{"to":"access:staff"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("promote = %d %s", rec.Code, rec.Body.String())
	}
	if got := e.s.dbAccessGroups(ctx, "pat@ap.example"); len(got) != 1 || got[0] != "access:staff" {
		t.Errorf("groups after promotion = %v", got)
	}
	if _, ok := e.recs.owners["pat@ap.example"].Lookup(recattrs.ProvisionalExpires); ok {
		t.Error("promotion left _htc_ProvisionalExpires")
	}
	if ev := e.audit.of(audit.AppAccessPromote); len(ev) != 1 || ev[0].Details["To"] != "access:staff" {
		t.Errorf("promote events = %+v", ev)
	}
	// A standing membership has no expiry and nothing sweeps it.
	e.clock.advance(365 * 24 * time.Hour)
	e.s.sweepAccess(ctx)
	if got := e.s.dbAccessGroups(ctx, "pat@ap.example"); len(got) != 1 {
		t.Errorf("standing membership after a year = %v", got)
	}
}

func TestAccessGroupsAdminAPI(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	rec := e.do(t, http.MethodPut, accessGroupsAdminPath+"/access:provisional/members/pat@ap.example", `{"days":10}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("grant = %d %s", rec.Code, rec.Body.String())
	}
	var m accessMembership
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if !m.ExpiresAt.Equal(e.clock.Now().Add(10 * 24 * time.Hour)) {
		t.Errorf("expires = %v", m.ExpiresAt)
	}
	if rec := e.do(t, http.MethodPut, accessGroupsAdminPath+"/access:provisional/members/pat@ap.example", `{"days":91}`); rec.Code != http.StatusBadRequest {
		t.Errorf("91 days = %d", rec.Code)
	}
	rec = e.do(t, http.MethodGet, accessGroupsAdminPath, "")
	var list struct {
		Groups []accessGroupSummary `json:"groups"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK || len(list.Groups) != 1 || list.Groups[0].Members != 1 || list.Groups[0].Expiring != 1 {
		t.Errorf("list = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.do(t, http.MethodPost, accessGroupsAdminPath, `{"name":"staff"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("a name outside access: = %d", rec.Code)
	}
	if rec := e.do(t, http.MethodDelete, accessGroupsAdminPath+"/access:provisional/members/pat@ap.example", ""); rec.Code != http.StatusNoContent {
		t.Errorf("revoke = %d %s", rec.Code, rec.Body.String())
	}
	// Not an administrator: refused.
	sid := e.session(t, SessionData{Username: "sam@ap.example", Groups: []string{"ap-login"}})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut,
		accessGroupsAdminPath+"/access:provisional/members/pat@ap.example", strings.NewReader(`{}`))
	req.AddCookie(testSessionCookie(sid))
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("a non-administrator's grant = %d", w.Code)
	}
}

func TestSCIMAccessAttribute(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	a := scimAccess{h: e.s.Handler}
	exp := e.clock.Now().Add(20 * 24 * time.Hour).Truncate(time.Second)
	if err := a.SetAccess(ctx, "pat@ap.example", []scim.AccessGrant{{Group: "access:provisional", Expires: exp}}); err != nil {
		t.Fatal(err)
	}
	got, err := a.AccessOf(ctx, "pat@ap.example")
	if err != nil || len(got) != 1 || !got[0].Expires.Equal(exp) {
		t.Fatalf("AccessOf = %+v, %v", got, err)
	}
	if ev := e.audit.of(audit.AppAccessGrant); len(ev) != 1 || ev[0].Details["Role"] != "scim" {
		t.Errorf("grant events = %+v", ev)
	}
	if err := a.SetAccess(ctx, "pat@ap.example", []scim.AccessGrant{{Group: "access:provisional", Expires: e.clock.Now().Add(200 * 24 * time.Hour)}}); err == nil {
		t.Error("SCIM extended past the maximum")
	}
	if err := a.SetAccess(ctx, "pat@ap.example", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.AccessOf(ctx, "pat@ap.example"); len(got) != 0 {
		t.Errorf("after an empty list = %+v", got)
	}
}

func TestGroupSourceDB(t *testing.T) {
	for in, want := range map[string]string{
		"token, db":  "db",
		"db":         "db",
		"system, db": "system,db",
		"db, db":     "db",
	} {
		got, err := ParseGroupSources(in)
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%q: %v, %v", in, got, err)
		}
	}
	if got := localGroupSources([]string{"system", "db"}); strings.Join(got, ",") != "system" {
		t.Errorf("localGroupSources = %v", got)
	}
}

// recordEnabled reads a fake record's Enabled; absent is enabled.
func recordEnabled(ad interface {
	EvaluateAttrInt(string) (int64, bool)
}) bool {
	if v, ok := ad.EvaluateAttrInt("Enabled"); ok {
		return v != 0
	}
	return true
}

// Once provisional access expires or is revoked, the account is refused
// every token and its sessions end, before any sweep, until its access is
// renewed or promoted. An account that never held provisional access, or
// was promoted, is untouched.
func TestProvisionalEndedRefusesTokensAndSessions(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	admin := accessActor{Name: "root", Role: "admin"}
	e.clock.now = time.Now()
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat@ap.example", e.clock.now.Add(10*time.Second), ""); err != nil {
		t.Fatal(err)
	}
	mints := func(account string) map[string]error {
		_, _, grantErr := e.s.mintGrantIDToken(grantIDTokenRequest{username: account, scopes: []string{"mcp:read"},
			issuedAt: time.Now(), expiresAt: time.Now().Add(time.Hour)})
		_, _, reqErr := e.s.mintRequestToken(context.Background(), account, "session")
		_, refusal, reauthErr := e.s.reevaluateSubject(ctx, account, []string{"ap-login"}, []string{"mcp:read"}, "req")
		if refusal != "" {
			reauthErr = errors.New(refusal)
		}
		return map[string]error{"grant IDTOKEN": grantErr, "request token": reqErr, "refresh": reauthErr}
	}
	for what, err := range mints("pat@ap.example") {
		if err != nil {
			t.Errorf("before expiry, %s: %v", what, err)
		}
	}
	// A session that signed in through a site group still rests on the
	// account.
	sid := e.session(t, SessionData{Username: "pat@ap.example", Groups: []string{"ap-login"}})

	e.clock.advance(time.Minute) // past the expiry; no sweep
	for what, err := range mints("pat@ap.example") {
		if err == nil {
			t.Errorf("after expiry, %s was not refused", what)
		}
	}
	if _, ok := e.lookup(sid); ok {
		t.Error("the session outlived the provisional access")
	}
	for what, err := range mints("other@ap.example") {
		if err != nil {
			t.Errorf("an account that never held provisional access, %s: %v", what, err)
		}
	}

	// Renewal restores it.
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	for what, err := range mints("pat@ap.example") {
		if err != nil {
			t.Errorf("after renewal, %s: %v", what, err)
		}
	}
	// Revocation ends it as expiry does.
	if err := e.s.revokeAccess(ctx, admin, "access:provisional", "pat@ap.example"); err != nil {
		t.Fatal(err)
	}
	for what, err := range mints("pat@ap.example") {
		if err == nil {
			t.Errorf("after revocation, %s was not refused", what)
		}
	}
	// Promotion of the ended membership clears it.
	if err := e.s.promoteAccess(ctx, admin, "pat@ap.example", ""); err != nil {
		t.Fatal(err)
	}
	for what, err := range mints("pat@ap.example") {
		if err != nil {
			t.Errorf("after promotion, %s: %v", what, err)
		}
	}
}

// A records-mapped account whose provisional access ended is refused its
// placement token and its sign-in, before any sweep.
func TestUserrecProvisionalEndedRefusesPlacementToken(t *testing.T) {
	t.Parallel()
	s, _ := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil
	s.access.enabled = true
	s.access.provisionalGroup = DefaultProvisionalGroup
	s.access.defaultDuration = DefaultProvisionalDuration
	s.access.maxDuration = DefaultProvisionalMaxDuration
	clock := &accessClock{now: time.Now()}
	s.access.now = clock.Now
	ctx := context.Background()
	m, err := s.grantAccess(ctx, accessActor{Role: "admin"}, DefaultProvisionalGroup, recAcct, clock.now.Add(10*time.Second), "")
	if err != nil {
		t.Fatal(err)
	}
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
	mint := func() (int, placementMeTokenResponse) {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/placement/me/token",
			strings.NewReader(`{"project":"lab","authorizations":["READ"]}`))
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("X-Requested-With", "test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		var tok placementMeTokenResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &tok)
		return rec.Code, tok
	}
	code, tok := mint()
	if code != http.StatusCreated || tok.ExpiresAt == nil || tok.ExpiresAt.After(m.ExpiresAt) {
		t.Fatalf("before expiry: %d, expires %v (access ends %v)", code, tok.ExpiresAt, m.ExpiresAt)
	}
	clock.advance(time.Minute)
	if code, tok := mint(); code == http.StatusCreated || tok.ExpiresAt != nil {
		t.Errorf("after expiry the placement token was minted, expires %v", tok.ExpiresAt)
	}
	if _, err := s.lookupUserrecAccount(ctx, recIdentity); !userrecStops(err) {
		t.Errorf("record lookup after expiry = %v, want a refusal", err)
	}
}

// Credential renewal mints a placementd session's token with no session
// lookup: an ended provisional membership refuses it there too.
func TestPlacementdSessionTokenRefusedAfterProvisionalEnds(t *testing.T) {
	t.Parallel()
	s := placementSSOServer(t, map[string]any{"sub": "x", "eppn": aliceIdentity})
	mapWith(s, idmap.StrategyPlacementd)
	s.access.enabled = true
	s.access.provisionalGroup = DefaultProvisionalGroup
	s.access.defaultDuration = DefaultProvisionalDuration
	s.access.maxDuration = DefaultProvisionalMaxDuration
	clock := &accessClock{now: time.Now()}
	s.access.now = clock.Now
	ctx := context.Background()
	if _, err := s.grantAccess(ctx, accessActor{Role: "admin"}, DefaultProvisionalGroup, aliceAcct, clock.now.Add(10*time.Second), ""); err != nil {
		t.Fatal(err)
	}
	sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
	if _, _, err := s.mintPlacementSessionToken(ctx, sid, sd); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	if _, _, err := s.mintPlacementSessionToken(ctx, sid, sd); !errors.Is(err, errProvisionalEnded) {
		t.Errorf("after expiry: %v, want the provisional refusal", err)
	}
}

// A renewal re-enables only a record the sweeper disabled with nothing
// since: one disabled again elsewhere with its own reason (condor_qusers)
// stays disabled, though the sweeper's marker is still on it.
func TestRenewalLeavesARecordDisabledAgainElsewhere(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	admin := accessActor{Name: "root", Role: "admin"}
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	e.clock.advance(DefaultProvisionalDuration + time.Second)
	e.s.sweepAccess(ctx)
	pat := e.recs.owners["pat@ap.example"]
	if recordEnabled(pat) || !recattrs.Flag(pat, recattrs.ProvisionalDisabled) {
		t.Fatalf("after expiry: %v", pat)
	}
	e.recs.set("pat@ap.example", "DisableReason", `"Abuse report 17"`)
	if _, err := e.s.grantAccess(ctx, admin, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	if recordEnabled(pat) {
		t.Error("a renewal re-enabled a record disabled again with another reason")
	}
}

// A renewal or promotion that lands while the sweeper's disable is on its
// way to the schedd does not leave the account locked out: the disable is
// undone.
func TestRenewalDuringTheSweepersDisable(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(e *accessEnv) error{
		"renewal": func(e *accessEnv) error {
			_, err := e.s.grantAccess(context.Background(), accessActor{Name: "root", Role: "admin"},
				"access:provisional", "pat@ap.example", time.Time{}, "")
			return err
		},
		"promotion": func(e *accessEnv) error {
			return e.s.promoteAccess(context.Background(), accessActor{Name: "root", Role: "admin"}, "pat@ap.example", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAccessEnv(t)
			ctx := context.Background()
			if _, err := e.s.grantAccess(ctx, accessActor{Name: "root", Role: "admin"}, "access:provisional", "pat@ap.example", time.Time{}, ""); err != nil {
				t.Fatal(err)
			}
			e.clock.advance(DefaultProvisionalDuration + time.Second)
			var raced error
			e.recs.beforeUpdateIf = func() { raced = change(e) }
			e.s.sweepAccess(ctx)
			if raced != nil {
				t.Fatal(raced)
			}
			pat := e.recs.owners["pat@ap.example"]
			if !recordEnabled(pat) || recattrs.Flag(pat, recattrs.ProvisionalDisabled) {
				t.Errorf("the account is left disabled: %v", pat)
			}
			if m, _ := e.s.accessMembership(ctx, "access:provisional", "pat@ap.example"); m.RecordState != recordNothing {
				t.Errorf("record state owed = %q", m.RecordState)
			}
		})
	}
}

// Every change to the access groups is audited, refusals and failures too.
func TestAccessGroupChangesAreAudited(t *testing.T) {
	t.Parallel()
	e := newAccessEnv(t)
	ctx := context.Background()
	admin := accessActor{Name: "root", Role: "admin"}
	outcomes := func(typ string) []string {
		var out []string
		for _, ev := range e.audit.of(typ) {
			out = append(out, ev.Outcome+":"+ev.Subject)
		}
		return out
	}
	e.do(t, http.MethodPost, accessGroupsAdminPath, `{"name":"access:staff"}`)
	e.do(t, http.MethodPost, accessGroupsAdminPath, `{"name":"access:staff"}`)
	e.do(t, http.MethodPost, accessGroupsAdminPath, `{"name":"staff"}`)
	if got, want := strings.Join(outcomes(audit.AppAccessGroupCreate), " "),
		"success:access:staff denied:access:staff denied:staff"; got != want {
		t.Errorf("create events = %q, want %q", got, want)
	}
	if _, err := e.s.grantAccess(ctx, admin, "access:staff", "pat@ap.example", time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	e.do(t, http.MethodDelete, accessGroupsAdminPath+"/access:staff", "")
	e.do(t, http.MethodDelete, accessGroupsAdminPath+"/access:nosuch", "")
	if err := e.s.revokeAccess(ctx, admin, "access:staff", "pat@ap.example"); err != nil {
		t.Fatal(err)
	}
	e.do(t, http.MethodDelete, accessGroupsAdminPath+"/access:staff", "")
	if got, want := strings.Join(outcomes(audit.AppAccessGroupDelete), " "),
		"denied:access:staff denied:access:nosuch success:access:staff"; got != want {
		t.Errorf("delete events = %q, want %q", got, want)
	}

	// Grant errors: no such group, a bad name, an expiry in the past.
	before := len(e.audit.of(audit.AppAccessGrant))
	for _, g := range []struct {
		group   string
		expires time.Time
	}{{"access:nosuch", time.Time{}}, {"staff", time.Time{}}, {"access:provisional", e.clock.Now().Add(-time.Hour)}} {
		if _, err := e.s.grantAccess(ctx, admin, g.group, "pat@ap.example", g.expires, ""); err == nil {
			t.Fatalf("grant of %s accepted", g.group)
		}
	}
	evs := e.audit.of(audit.AppAccessGrant)[before:]
	if len(evs) != 3 {
		t.Fatalf("grant refusals audited = %d, want 3", len(evs))
	}
	for _, ev := range evs {
		if ev.Outcome != audit.OutcomeDenied || ev.Reason == "" || ev.Target != "pat@ap.example" {
			t.Errorf("refusal event = %+v", ev)
		}
	}
	// Revoke and promote errors too.
	_ = e.s.revokeAccess(ctx, admin, "access:provisional", "nobody@ap.example")
	_ = e.s.promoteAccess(ctx, admin, "nobody@ap.example", "")
	for _, typ := range []string{audit.AppAccessRevoke, audit.AppAccessPromote} {
		evs := e.audit.of(typ)
		if len(evs) == 0 || evs[len(evs)-1].Outcome != audit.OutcomeDenied {
			t.Errorf("%s refusal not audited: %+v", typ, evs)
		}
	}
}
