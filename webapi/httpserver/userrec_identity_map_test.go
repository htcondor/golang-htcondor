package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/ory/fosite"
)

// recordsFake is a schedd's owner and project records that evaluates each
// query's constraint, as the schedd does.
type recordsFake struct {
	mu       sync.Mutex
	owners   map[string]*classad.ClassAd
	projects map[string]*classad.ClassAd
	err      error
	queries  int
	writes   int
	// noProjects is a schedd without PERSISTENT_PROJECT_RECORDS; inUse
	// names owner records jobs still refer to.
	noProjects bool
	inUse      map[string]bool
	// beforeUpdateIf, when set, runs once before the next
	// UpdateUserRecordIf takes effect: a change racing the write.
	beforeUpdateIf func()
	// beforeCreate, when set, runs once before the next create: a record
	// appearing between a read and the create.
	beforeCreate func()
}

func newRecordsFake() *recordsFake {
	return &recordsFake{owners: map[string]*classad.ClassAd{}, projects: map[string]*classad.ClassAd{}}
}

func (f *recordsFake) add(t *testing.T, text string) {
	t.Helper()
	ad, err := classad.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := ad.EvaluateAttrString("User"); ok {
		f.owners[u] = ad
		return
	}
	n, _ := ad.EvaluateAttrString("Name")
	f.projects[n] = ad
}

func (f *recordsFake) set(user, attr, expr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ad := f.owners[user]
	if ad == nil {
		ad = f.projects[user]
	}
	e, err := classad.ParseExpr(expr)
	if err != nil {
		panic(err)
	}
	ad.InsertExpr(attr, e)
}

func (f *recordsFake) query(m map[string]*classad.ClassAd, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	if f.err != nil {
		return nil, f.err
	}
	constraint := opts.Constraint
	if constraint == "" {
		constraint = "true"
	}
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []htcondor.UserRecord
	for _, ad := range m {
		if b, err := expr.Eval(ad).BoolValue(); err == nil && b {
			cp, _ := classad.Parse(ad.String())
			rec := htcondor.UserRecord{Ad: cp}
			rec.User, _ = cp.EvaluateAttrString("User")
			if rec.User == "" {
				rec.User, _ = cp.EvaluateAttrString("Name")
			}
			if v, ok := cp.EvaluateAttrInt("Enabled"); ok {
				b := v != 0
				rec.Enabled = &b
			} else if v, ok := cp.EvaluateAttrBool("Enabled"); ok {
				rec.Enabled = &v
			}
			rec.DisableReason, _ = cp.EvaluateAttrString("DisableReason")
			out = append(out, rec)
		}
	}
	return out, nil
}

func (f *recordsFake) QueryUserRecords(_ context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	return f.query(f.owners, opts)
}

func (f *recordsFake) QueryProjectRecords(_ context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	return f.query(f.projects, opts)
}

func (f *recordsFake) EnableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string) (*htcondor.UserRecordActionResult, error) {
	on := true
	return f.UpdateUserRecordIf(ctx, kind, name, "", &on, nil)
}

func (f *recordsFake) DisableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	off := false
	return f.UpdateUserRecordIf(ctx, kind, name, "", &off, htcondor.UserRecordAttrs{"DisableReason": reason})
}

// record is the named record. Project names match regardless of case, as
// the schedd keeps them; owner names exactly.
func (f *recordsFake) record(kind htcondor.UserRecordKind, name string) *classad.ClassAd {
	if kind == htcondor.UserRecordProject {
		return f.projects[f.projectKey(name)]
	}
	return f.owners[name]
}

// projectKey is the key a project record named name is stored under: an
// existing one's, whatever its case.
func (f *recordsFake) projectKey(name string) string {
	for k := range f.projects {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	return name
}

func applyFakeAttrs(ad *classad.ClassAd, attrs htcondor.UserRecordAttrs) {
	for k, v := range attrs {
		switch val := v.(type) {
		case nil:
			ad.Delete(k)
		case string:
			ad.InsertAttrString(k, val)
		case bool:
			ad.InsertAttrBool(k, val)
		case int:
			ad.InsertAttr(k, int64(val))
		case int64:
			ad.InsertAttr(k, val)
		case []string:
			quoted := make([]string, len(val))
			for i, s := range val {
				quoted[i] = htcondor.QuoteClassAdString(s)
			}
			e, _ := classad.ParseExpr("{" + strings.Join(quoted, ",") + "}")
			ad.InsertExpr(k, e)
		}
	}
}

func (f *recordsFake) EditUserRecord(_ context.Context, kind htcondor.UserRecordKind, name string, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	ad := f.record(kind, name)
	if ad == nil {
		return nil, &htcondor.UserRecordError{Code: htcondor.UserRecordErrNotFound}
	}
	applyFakeAttrs(ad, attrs)
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

func (f *recordsFake) EditUserRecordIf(ctx context.Context, kind htcondor.UserRecordKind, name, requirements string,
	attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return f.UpdateUserRecordIf(ctx, kind, name, requirements, nil, attrs)
}

func (f *recordsFake) UpdateUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, enabled *bool,
	attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	res, err := f.UpdateUserRecordIf(ctx, kind, name, "", enabled, attrs)
	if err == nil && res.NumAds == 0 {
		return nil, &htcondor.UserRecordError{Code: htcondor.UserRecordErrNotFound}
	}
	return res, err
}

func (f *recordsFake) create(m map[string]*classad.ClassAd, key, keyAttr string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	race := f.beforeCreate
	f.beforeCreate = nil
	f.mu.Unlock()
	if race != nil {
		race()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	if f.err != nil {
		return nil, f.err
	}
	if f.noProjects && keyAttr == "Name" {
		return &htcondor.UserRecordActionResult{NumAds: 0}, nil
	}
	if keyAttr == "Name" {
		key = f.projectKey(key)
	}
	if ad := m[key]; ad != nil {
		// As the schedd does: a create of a record that exists applies no
		// attribute, and enables it unless asked not to.
		if enabled {
			ad.InsertAttr("Enabled", 1)
			ad.Delete("DisableReason")
		}
		return &htcondor.UserRecordActionResult{NumAds: 1}, nil
	}
	ad := classad.New()
	ad.InsertAttrString(keyAttr, key)
	if keyAttr == "User" {
		local, _, _ := strings.Cut(key, "@")
		ad.InsertAttrString("OsUser", local)
	}
	m[key] = ad
	if enabled {
		ad.InsertAttr("Enabled", 1)
	} else {
		ad.InsertAttr("Enabled", 0)
	}
	applyFakeAttrs(ad, attrs)
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

func (f *recordsFake) CreateUserRecord(_ context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return f.create(f.owners, user, "User", enabled, attrs)
}

func (f *recordsFake) CreateProjectRecord(_ context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return f.create(f.projects, name, "Name", enabled, attrs)
}

func (f *recordsFake) DeleteUserRecord(_ context.Context, kind htcondor.UserRecordKind, name, _ string) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	if f.err != nil {
		return nil, f.err
	}
	m := f.owners
	if kind == htcondor.UserRecordProject {
		m, name = f.projects, f.projectKey(name)
	}
	ad := m[name]
	if ad == nil {
		return &htcondor.UserRecordActionResult{NumAds: 0}, nil
	}
	if f.inUse[name] {
		// Jobs still name it: the schedd disables instead, and writes
		// no reason.
		ad.InsertAttr("Enabled", 0)
		return &htcondor.UserRecordActionResult{NumAds: 1}, nil
	}
	delete(m, name)
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

// UpdateUserRecordIf evaluates requirements on the record (TARGET. read as
// the record itself), then applies enabled and attrs as the schedd does.
func (f *recordsFake) UpdateUserRecordIf(_ context.Context, kind htcondor.UserRecordKind, name, requirements string,
	enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	race := f.beforeUpdateIf
	f.beforeUpdateIf = nil
	f.mu.Unlock()
	if race != nil {
		race()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	if f.err != nil {
		return nil, f.err
	}
	ad := f.record(kind, name)
	if ad == nil {
		return &htcondor.UserRecordActionResult{NumAds: 0}, nil
	}
	if requirements != "" {
		e, err := classad.ParseExpr(strings.ReplaceAll(requirements, "TARGET.", ""))
		if err != nil {
			return nil, err
		}
		if b, err := e.Eval(ad).BoolValue(); err != nil || !b {
			return &htcondor.UserRecordActionResult{NumAds: 0}, nil
		}
	}
	applyFakeAttrs(ad, attrs)
	if enabled != nil {
		if *enabled {
			ad.InsertAttr("Enabled", 1)
			ad.Delete("DisableReason")
		} else {
			ad.InsertAttr("Enabled", 0)
		}
	}
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

const (
	recIdentity = "carol@idp.example"
	recAcct     = "carol@ap.example"
)

// userrecServer is placementSSOServer with owner and project records:
// carol's record lists her identity, defaults to lab, and she is a member
// of lab and of other.
func userrecServer(t *testing.T, claims map[string]any, strategies ...idmap.Strategy) (*onboardingServer, *recordsFake) {
	t.Helper()
	s := placementSSOServer(t, claims)
	recs := newRecordsFake()
	recs.add(t, `[User = "carol@ap.example"; _htc_SignInIdentities = {"carol@idp.example", "c2@idp.example"}; _htc_DefaultProject = "lab"]`)
	recs.add(t, `[Name = "lab"; _htc_Members = {"carol@ap.example"}]`)
	recs.add(t, `[Name = "other"; _htc_Members = {"carol@ap.example", "x@ap.example"}]`)
	recs.add(t, `[Name = "notmine"; _htc_Members = {"x@ap.example"}]`)
	s.placementOnboard.records = recs
	mapWith(s, strategies...)
	return s, recs
}

// selectSessionProject selects project for the session sid, as the web
// UI's project switcher does; "" selects none.
func selectSessionProject(t *testing.T, s *onboardingServer, sid, project string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"project": project})
	return s.do(t, testSessionCookie(sid), http.MethodPost, "/api/v1/me/project", string(body))
}

// A records sign-in selects no project, whatever the account's default:
// its tokens carry no project claim until the person selects one.
func TestUserrecMappingSignsInAsTheAccount(t *testing.T) {
	t.Parallel()
	s, _ := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
	if !sd.IsUserrec() || sd.IsPlacementd() || sd.Username != recAcct || sd.PlacementIdentity != recIdentity {
		t.Fatalf("session = %+v", sd)
	}
	if sd.Placement.Project != "" || strings.Join(sd.Placement.Projects, ",") != "lab,other" {
		t.Errorf("projects = %v, selected %q", sd.Placement.Projects, sd.Placement.Project)
	}
	token, subject, err := s.mintPlacementSessionToken(context.Background(), sid, sd)
	if err != nil {
		t.Fatal(err)
	}
	c := mintedClaims(t, token)
	if subject != recAcct || c["sub"] != recAcct || c["scope"] != "condor:/READ condor:/WRITE" || c["project"] != nil {
		t.Errorf("claims = %v", c)
	}
	// Selecting a project puts it in the session's tokens; selecting none
	// takes it out again.
	for _, want := range []string{"other", ""} {
		if rec := selectSessionProject(t, s, sid, want); rec.Code != http.StatusOK {
			t.Fatalf("select %q: %d %s", want, rec.Code, rec.Body.String())
		}
		token, _, err = s.mintPlacementSessionToken(context.Background(), sid, s.sessionStore.Get(sid))
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := mintedClaims(t, token)["project"].(string); got != want {
			t.Errorf("after selecting %q the token names %q", want, got)
		}
	}
	// The bound is recorded for OAuth2 grants the session approves, as
	// coming from the records.
	b, err := s.placementSubjectBound(context.Background(), recAcct, recIdentity)
	if err != nil || b == nil || b.Directory != directoryRecords {
		t.Fatalf("bound = %+v, %v", b, err)
	}
}

// The record is read at every mint: a change takes effect on the next
// token, not after placementRevalidateEvery.
func TestUserrecEveryMintReadsTheRecord(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))

	recs.set(recAcct, "_htc_TokenLevels", `{"READ"}`)
	token, _, err := s.mintPlacementSessionToken(context.Background(), sid, s.sessionStore.Get(sid))
	if err != nil {
		t.Fatal(err)
	}
	if c := mintedClaims(t, token); c["scope"] != "condor:/READ" {
		t.Errorf("narrowed levels not taken up at once: %v", c["scope"])
	}
	// Dropped from the selected project: the session ends rather than
	// minting with no claim or moving to another project.
	if rec := selectSessionProject(t, s, sid, "lab"); rec.Code != http.StatusOK {
		t.Fatalf("select lab: %d %s", rec.Code, rec.Body.String())
	}
	recs.set("lab", "_htc_Members", `{"x@ap.example"}`)
	if _, _, err = s.mintPlacementSessionToken(context.Background(), sid, s.sessionStore.Get(sid)); !errors.Is(err, errProjectMembershipChanged) ||
		!errors.Is(err, errPlacementSessionEnded) {
		t.Fatalf("mint after leaving the project = %v", err)
	}
	if s.sessionStore.Get(sid) != nil {
		t.Fatal("the session outlived its project membership")
	}
	// Signing in again selects no project and offers the ones the account
	// is still in; a disabled project is not offered.
	sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
	if sd.Placement.Project != "" || strings.Join(sd.Placement.Projects, ",") != "other" {
		t.Errorf("after signing in again: projects %v, selected %q", sd.Placement.Projects, sd.Placement.Project)
	}
	recs.set("other", "Enabled", "0")
	sid2, sd2 := sessionOf(t, s, s.ssoCallback(t, "/"))
	if len(sd2.Placement.Projects) != 0 {
		t.Errorf("projects after disabling other = %+v", sd2.Placement.Projects)
	}
	_ = sid2
	recs.set("other", "Enabled", "1")

	// A schedd that cannot be asked refuses the mint and keeps the session.
	recs.err = errors.New("schedd down")
	if _, _, err := s.mintPlacementSessionToken(context.Background(), sid, s.sessionStore.Get(sid)); err == nil ||
		errors.Is(err, errPlacementSessionEnded) {
		t.Errorf("mint with the schedd down = %v", err)
	}
	if s.sessionStore.Get(sid) == nil {
		t.Error("an unreachable schedd ended the session")
	}
	recs.err = nil

	// Disabled: the next mint ends the session.
	recs.set(recAcct, "Enabled", "0")
	if _, _, err := s.mintPlacementSessionToken(context.Background(), sid, sd); !errors.Is(err, errPlacementSessionEnded) {
		t.Fatalf("mint for a disabled record = %v", err)
	}
	if s.sessionStore.Get(sid) != nil {
		t.Error("the session outlived its record's disable")
	}
}

func TestUserrecRecordChangesEndTheSession(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*recordsFake){
		"identity removed": func(r *recordsFake) { r.set(recAcct, "_htc_SignInIdentities", `{"c2@idp.example"}`) },
		"record deleted":   func(r *recordsFake) { r.set(recAcct, "_htc_ScimDeleted", "true") },
		"no levels":        func(r *recordsFake) { r.set(recAcct, "_htc_TokenLevels", "{}") },
		"identity moved": func(r *recordsFake) {
			r.set(recAcct, "_htc_SignInIdentities", `{}`)
			r.owners["dave@ap.example"], _ = classad.Parse(`[User = "dave@ap.example"; _htc_SignInIdentities = {"carol@idp.example"}]`)
		},
		"identity on two records": func(r *recordsFake) {
			r.owners["dave@ap.example"], _ = classad.Parse(`[User = "dave@ap.example"; _htc_SignInIdentities = {"carol@idp.example"}]`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
			sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
			change(recs)
			if _, _, err := s.mintPlacementSessionToken(context.Background(), sid, sd); !errors.Is(err, errPlacementSessionEnded) {
				t.Errorf("mint = %v", err)
			}
		})
	}
}

// A record that lists the identity but refuses it stops the identity map:
// a strategy listed later does not get to map the same person.
func TestUserrecRefusalStopsTheIdentityMap(t *testing.T) {
	t.Parallel()
	// tatannen is GECOS for the local tannenba.
	claims := map[string]any{"sub": "tatannen", "eppn": "tatannen"}
	for name, setup := range map[string]func(*recordsFake){
		"disabled": func(r *recordsFake) {
			r.owners["tt@ap.example"], _ = classad.Parse(`[User = "tt@ap.example"; Enabled = 0; DisableReason = "review"; _htc_SignInIdentities = {"tatannen"}]`)
		},
		"ambiguous": func(r *recordsFake) {
			r.owners["tt@ap.example"], _ = classad.Parse(`[User = "tt@ap.example"; _htc_SignInIdentities = {"tatannen"}]`)
			r.owners["tu@ap.example"], _ = classad.Parse(`[User = "tu@ap.example"; _htc_SignInIdentities = {"tatannen"}]`)
		},
		"no levels": func(r *recordsFake) {
			r.owners["tt@ap.example"], _ = classad.Parse(`[User = "tt@ap.example"; _htc_TokenLevels = {}; _htc_SignInIdentities = {"tatannen"}]`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, recs := userrecServer(t, claims, idmap.StrategyUserrec, idmap.StrategyGecos)
			s.placementOnboard.identityClaims = []string{"eppn"}
			setup(recs)
			rec := s.ssoCallback(t, "/")
			if c := sessionCookieFrom(rec); c != nil {
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
				req.AddCookie(c)
				if sd, ok := s.getAnySessionFromRequest(req); ok && !sd.IsPlacementOnly() {
					t.Fatalf("a refused record signed in as %+v", sd)
				}
			}
		})
	}

	// No record lists it: the next strategy maps it.
	s, _ := userrecServer(t, claims, idmap.StrategyUserrec, idmap.StrategyGecos)
	s.placementOnboard.identityClaims = []string{"eppn"}
	if _, sd := sessionOf(t, s, s.ssoCallback(t, "/")); sd.Username != "tannenba" || sd.IsDirectoryMapped() {
		t.Errorf("userrec,gecos with no record chose %+v", sd)
	}
	// Listed second, the records map only what gecos does not.
	s, recs := userrecServer(t, claims, idmap.StrategyGecos, idmap.StrategyUserrec)
	s.placementOnboard.identityClaims = []string{"eppn"}
	recs.owners["tt@ap.example"], _ = classad.Parse(`[User = "tt@ap.example"; _htc_SignInIdentities = {"tatannen"}]`)
	if _, sd := sessionOf(t, s, s.ssoCallback(t, "/")); sd.Username != "tannenba" {
		t.Errorf("gecos,userrec chose %+v", sd)
	}
	s, recs = userrecServer(t, map[string]any{"sub": "nobody-local", "eppn": recIdentity}, idmap.StrategyGecos, idmap.StrategyUserrec)
	if _, sd := sessionOf(t, s, s.ssoCallback(t, "/")); sd.Username != recAcct || !sd.IsUserrec() {
		t.Errorf("gecos,userrec fallback chose %+v", sd)
	}
	_ = recs
}

// Identities compare exactly: member() in the query folds case, the check
// after it does not.
func TestUserrecIdentityComparesExactly(t *testing.T) {
	t.Parallel()
	s, _ := userrecServer(t, map[string]any{"sub": "x", "eppn": "CAROL@idp.example"}, idmap.StrategyUserrec)
	rec := s.ssoCallback(t, "/")
	if c := sessionCookieFrom(rec); c != nil {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		req.AddCookie(c)
		if sd, ok := s.getAnySessionFromRequest(req); ok && sd.Username == recAcct {
			t.Fatalf("a differently-cased identity signed in as %+v", sd)
		}
	}
}

// An OAuth2 grant a userrec session approved is minted within the record as
// it is at each mint. It names no project but by its project limit: not the
// account's default, nor the one the session selected.
func TestUserrecGrantBoundReadsTheRecord(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
	if rec := selectSessionProject(t, s, sid, "other"); rec.Code != http.StatusOK {
		t.Fatalf("select other: %d %s", rec.Code, rec.Body.String())
	}
	token, err := s.generateGrantHTCondorToken(recAcct, recIdentity, []string{"mcp:read", "mcp:write"})
	if err != nil {
		t.Fatal(err)
	}
	if c := mintedClaims(t, token); !strings.Contains(c["scope"].(string), "condor:/READ") ||
		!strings.Contains(c["scope"].(string), "condor:/WRITE") || c["project"] != nil {
		t.Errorf("claims = %v", c)
	}
	token, err = s.generateGrantHTCondorToken(recAcct, recIdentity, []string{"mcp:read", projectScope("lab")})
	if err != nil || mintedClaims(t, token)["project"] != "lab" {
		t.Errorf("a grant limited to lab: %v", err)
	}
	recs.set(recAcct, "_htc_TokenLevels", `{"READ"}`)
	token, err = s.generateGrantHTCondorToken(recAcct, recIdentity, []string{"mcp:read", "mcp:write"})
	if err != nil || mintedClaims(t, token)["scope"] != "condor:/READ" {
		t.Errorf("a grant was not narrowed to the record's levels: %v", err)
	}
	recs.set(recAcct, "Enabled", "0")
	if _, err := s.generateGrantHTCondorToken(recAcct, recIdentity, []string{"mcp:read"}); !errors.Is(err, errNoAuthorizationLimits) {
		t.Errorf("a grant of a disabled record minted: %v", err)
	}
	if reason, err := s.reauthorizeUserrecIdentity(context.Background(), recIdentity, recAcct); err != nil || reason == "" {
		t.Errorf("refresh of a disabled record = %q, %v", reason, err)
	}
	recs.set(recAcct, "Enabled", "1")
	if reason, err := s.reauthorizeUserrecIdentity(context.Background(), recIdentity, recAcct); err != nil || reason != "" {
		t.Errorf("refresh of an enabled record = %q, %v", reason, err)
	}
	recs.err = errors.New("down")
	if _, err := s.reauthorizeUserrecIdentity(context.Background(), recIdentity, recAcct); err == nil {
		t.Error("an unreachable schedd neither continued nor revoked: want an error")
	}
}

// The placement token endpoints mint locally for a records identity.
func TestUserrecPlacementToken(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil // no placementd at all
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("X-Requested-With", "test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodGet, "/api/v1/placement/me", "")
	var me placementMeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /me = %d %s", rec.Code, rec.Body.String())
	}
	if !me.Authorized || me.Account != recAcct || len(me.Projects) != 2 || me.Projects[0].Name != "lab" || len(me.Authorizations) != 2 {
		t.Errorf("/me = %+v", me)
	}

	before := time.Now()
	rec = do(http.MethodPost, "/api/v1/placement/me/token", `{"project":"other","authorizations":["READ"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /me/token = %d %s", rec.Code, rec.Body.String())
	}
	var tok placementMeTokenResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &tok)
	c := mintedClaims(t, tok.Token)
	if c["sub"] != recAcct || c["scope"] != "condor:/READ" || c["project"] != "other" {
		t.Errorf("claims = %v", c)
	}
	if exp := tok.ExpiresAt; exp == nil || exp.Before(before.Add(DefaultPlacementTokenLifetime-time.Minute)) ||
		exp.After(before.Add(DefaultPlacementTokenLifetime+time.Minute)) {
		t.Errorf("expires = %v", tok.ExpiresAt)
	}

	for body, want := range map[string]int{
		`{"project":"notmine","authorizations":["READ"]}`:        http.StatusBadRequest,
		`{"project":"lab","authorizations":["ADMINISTRATOR"]}`:   http.StatusBadRequest,
		`{"project":"lab","authorizations":["READ"],"user":"x"}`: http.StatusBadRequest,
	} {
		if rec := do(http.MethodPost, "/api/v1/placement/me/token", body); rec.Code != want {
			t.Errorf("%s: %d, want %d: %s", body, rec.Code, want, rec.Body.String())
		}
	}
	// Narrowed to READ: WRITE is no longer on offer.
	recs.set(recAcct, "_htc_TokenLevels", `{"READ"}`)
	if rec := do(http.MethodPost, "/api/v1/placement/me/token", `{"project":"lab","authorizations":["WRITE"]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("WRITE after narrowing: %d", rec.Code)
	}
}

// HTTP_API_PLACEMENT_DISABLE turns off the placementd, not tokens for
// records accounts: the placement token endpoints and the device flow's
// placement scope stay on for them, every mint gated by the record. A
// disabled or SCIM-deleted record gets no token.
func TestUserrecTokensUnderPlacementDisable(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil
	s.placementDisabled = true
	if !s.userrecTokensEnabled() {
		t.Fatal("placement tokens are off for records accounts with HTTP_API_PLACEMENT_DISABLE")
	}
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
	mint := func() int {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/placement/me/token",
			strings.NewReader(`{"project":"lab","authorizations":["READ"]}`))
		req.AddCookie(testSessionCookie(sid))
		req.Header.Set("X-Requested-With", "test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := mint(); code != http.StatusCreated {
		t.Fatalf("placement token with placement off = %d", code)
	}
	// The device flow's placement scope is offered.
	rec := s.form(t, nil, s.oauth2EndpointPath("device/authorize"),
		url.Values{"client_id": {placementClientID}, "scope": {"placement"}})
	if rec.Code != http.StatusOK {
		t.Errorf("device authorize for placement = %d %s", rec.Code, rec.Body.String())
	}

	recs.set(recAcct, "Enabled", "0")
	if code := mint(); code == http.StatusCreated {
		t.Error("a disabled record got a placement token")
	}
	recs.set(recAcct, "Enabled", "1")
	recs.set(recAcct, "_htc_ScimDeleted", "true")
	if code := mint(); code == http.StatusCreated {
		t.Error("a SCIM-deleted record got a placement token")
	}

	// Without the records as a mapping there is nothing to mint for.
	mapWith(s, idmap.StrategyGecos)
	if s.userrecTokensEnabled() {
		t.Error("placement tokens are on with no records mapping")
	}
}

func TestIdentitySteps(t *testing.T) {
	cases := map[string][]identityStep{
		"gecos":                          {stepLocal},
		"userrec,gecos,username":         {stepUserrec, stepLocal},
		"gecos,userrec,placementd":       {stepLocal, stepUserrec, stepPlacementd},
		"placementd,userrec":             {stepPlacementd, stepUserrec},
		"gecos,placementd,username":      {stepLocal, stepPlacementd},
		"username,userrec,gecos,userrec": {stepLocal, stepUserrec},
	}
	for spec, want := range cases {
		strategies, err := idmap.ParseStrategies(spec)
		if err != nil {
			t.Fatal(err)
		}
		got := identitySteps(strategies)
		if len(got) != len(want) {
			t.Errorf("%s: %v, want %v", spec, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s: %v, want %v", spec, got, want)
			}
		}
	}
}

func TestParseAccountDirectory(t *testing.T) {
	for in, want := range map[string]string{"": "placementd", "placementd": "placementd", "RECORDS": "records"} {
		if got, err := ParseAccountDirectory(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	if _, err := ParseAccountDirectory("ldap"); err == nil {
		t.Error("ldap accepted")
	}
}

// When the owner records cannot be read, a sign-in is refused, not passed
// to a later strategy that might map the same person differently.
func TestUserrecUnreadableRecordsRefuseTheSignIn(t *testing.T) {
	t.Parallel()
	claims := map[string]any{"sub": "tatannen", "eppn": "tatannen"}
	s, recs := userrecServer(t, claims, idmap.StrategyUserrec, idmap.StrategyGecos)
	s.placementOnboard.identityClaims = []string{"eppn"}
	recs.err = errors.New("schedd down")
	rec := s.ssoCallback(t, "/")
	if c := sessionCookieFrom(rec); c != nil {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		req.AddCookie(c)
		if sd, ok := s.getAnySessionFromRequest(req); ok && !sd.IsPlacementOnly() {
			t.Fatalf("an unreadable record store let a later strategy sign in as %+v", sd)
		}
	}
}

// The identity's domain is compared without regard to case.
func TestUserrecIdentityDomainIgnoresCase(t *testing.T) {
	t.Parallel()
	s, _ := userrecServer(t, map[string]any{"sub": "x", "eppn": "carol@IDP.Example"}, idmap.StrategyUserrec)
	if _, sd := sessionOf(t, s, s.ssoCallback(t, "/")); sd.Username != recAcct {
		t.Errorf("signed in as %+v", sd)
	}
}

func TestOsUserRefusal(t *testing.T) {
	t.Parallel()
	h := &Handler{osUserLookup: func(name string) (int, error) {
		switch name {
		case "daemon":
			return 2, nil
		case "alice":
			return 20001, nil
		case "edge":
			return 1000, nil
		}
		return 0, errors.New("unknown user")
	}}
	for name, ok := range map[string]bool{"root": false, "Nobody": false, "daemon": false, "ghost": true, "alice": true, "edge": true} {
		if err := h.osUserRefusal(name); (err == nil) != ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	h.osUserMinUID = 20002
	if h.osUserRefusal("alice") == nil {
		t.Error("the minimum uid is not applied")
	}
}

// A session or grant bound to a project the account leaves is refused and
// ended, never re-minted with no project claim (which the schedd reads as
// any project).
func TestR2SessionTokenClaimDroppedOnRemoval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
	s.placementd = nil
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
	if rec := selectSessionProject(t, s, sid, "lab"); rec.Code != http.StatusOK {
		t.Fatalf("select lab: %d %s", rec.Code, rec.Body.String())
	}
	tok, _, err := s.mintPlacementSessionToken(ctx, sid, s.sessionStore.Get(sid))
	if err != nil || mintedClaims(t, tok)["project"] != "lab" {
		t.Fatalf("before: %v", err)
	}
	recs.set("lab", "_htc_Members", `{}`) // still in other
	if _, _, err := s.mintPlacementSessionToken(ctx, sid, s.sessionStore.Get(sid)); !errors.Is(err, errProjectMembershipChanged) {
		t.Errorf("session token after leaving lab = %v", err)
	}
	if s.sessionStore.Get(sid) != nil {
		t.Error("the session was not ended")
	}
	// A grant limited to lab is refused; one with no project limit is
	// not bound to the session's project and goes on, naming none.
	if _, _, err := s.mintGrantIDToken(grantIDTokenRequest{username: recAcct, identity: recIdentity,
		scopes: []string{"mcp:read", projectScope("lab")}, issuedAt: time.Now(), expiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, errProjectRefused) {
		t.Errorf("grant token limited to lab after leaving lab = %v", err)
	}
	tok, _, err = s.mintGrantIDToken(grantIDTokenRequest{username: recAcct, identity: recIdentity, scopes: []string{"mcp:read"},
		issuedAt: time.Now(), expiresAt: time.Now().Add(time.Hour)})
	if err != nil || mintedClaims(t, tok)["project"] != nil {
		t.Errorf("grant token with no project limit after leaving lab = %v", err)
	}
	if reason, err := s.reauthorizeUserrecIdentity(ctx, recIdentity, recAcct); err != nil || reason != "" {
		t.Errorf("refresh after leaving lab = %q, %v", reason, err)
	}
}

// The OS account check finds accounts through the server's user lookup.
func TestLookupOsUID(t *testing.T) {
	t.Parallel()
	if uid, err := lookupOsUID("root"); err != nil || uid != 0 {
		t.Errorf("root = %d, %v", uid, err)
	}
	if _, err := lookupOsUID("no-such-user-zz9"); err == nil {
		t.Error("an unknown account was found")
	}
}

// A grant approved from a local sign-in keeps working once another
// identity signs in to the account through its record: it is held to what
// the record allows, as that identity's own grants are.
func TestLocalGrantOfAnAccountTheRecordsMap(t *testing.T) {
	t.Parallel()
	s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec, idmap.StrategyGecos)
	s.uidDomain = "ap.example"
	ctx := context.Background()
	levels := func(identity string) (string, error) {
		t.Helper()
		// A local session's user name has no domain.
		user := "carol"
		if identity != "" {
			user = recAcct
		}
		tok, err := s.generateGrantHTCondorToken(user, identity, []string{"mcp:read", "mcp:write"})
		if err != nil {
			return "", err
		}
		scope, _ := mintedClaims(t, tok)["scope"].(string)
		held := strings.Fields(scope)
		slices.Sort(held)
		return strings.Join(held, " "), nil
	}
	refresh := func(user string) ([]string, error) {
		t.Helper()
		sess := DefaultOpenIDConnectSession(user)
		sess.AuthTime = time.Now()
		ar := fosite.NewAccessRequest(sess)
		ar.ID = "grant-" + user
		ar.GrantScope("mcp:read")
		return s.reauthorizeGrant(ctx, ar)
	}

	if got, err := levels(""); err != nil || got != "condor:/READ condor:/WRITE" {
		t.Fatalf("before the other identity signs in: %v %v", got, err)
	}
	sessionOf(t, s, s.ssoCallback(t, "/"))
	for _, want := range []struct{ levels, scope string }{
		{`{"READ", "WRITE"}`, "condor:/READ condor:/WRITE"}, {`{"READ"}`, "condor:/READ"},
	} {
		recs.set(recAcct, "_htc_TokenLevels", want.levels)
		for _, identity := range []string{"", recIdentity} {
			if got, err := levels(identity); err != nil || got != want.scope {
				t.Errorf("levels %s, identity %q: %v %v, want %s", want.levels, identity, got, err, want.scope)
			}
		}
	}
	for _, user := range []string{"carol", recAcct} {
		if scopes, err := refresh(user); err != nil || len(scopes) != 1 {
			t.Errorf("refreshing %s's grant: %v %v", user, scopes, err)
		}
	}

	// Disabled: neither minted for nor refreshed. An unreadable record
	// refuses without saying the grant is over.
	recs.err = errors.New("schedd down")
	if _, err := levels(""); err == nil || errors.Is(err, errPlacementGrantIdentity) {
		t.Errorf("with the schedd down: %v", err)
	}
	recs.err = nil
	recs.set(recAcct, "Enabled", "0")
	if got, err := levels(""); !errors.Is(err, errNoAuthorizationLimits) {
		t.Errorf("a disabled account: %v %v", got, err)
	}
	if scopes, err := refresh(recAcct); err == nil {
		t.Errorf("a disabled account's grant was refreshed: %v", scopes)
	}
	recs.set(recAcct, "Enabled", "1")

	// An identity that never signed in as the account still has no bound.
	if _, err := levels("stranger@idp.example"); !errors.Is(err, errPlacementGrantIdentity) {
		t.Errorf("a stranger's grant: %v", err)
	}
	// No local sign-in can have approved a grant of an account of another
	// domain, of any account where only directories map sign-ins, or one
	// the placementd bounds by identity.
	refused := func(why string) {
		t.Helper()
		if _, err := s.placementSubjectBound(ctx, recAcct, ""); !errors.Is(err, errPlacementGrantIdentity) {
			t.Errorf("%s: %v", why, err)
		}
	}
	s.uidDomain = "elsewhere.example"
	refused("another domain")
	s.uidDomain = "ap.example"
	if _, err := s.db.ExecContext(ctx, `UPDATE placement_oauth_subjects SET directory = ''`); err != nil {
		t.Fatal(err)
	}
	if b, err := s.placementSubjectBound(ctx, recAcct, ""); err != nil || b == nil {
		t.Errorf("a bound left by a placementd no longer used: %+v %v", b, err)
	}
	mapWith(s, idmap.StrategyPlacementd, idmap.StrategyGecos)
	refused("a placementd account")
	mapWith(s, idmap.StrategyUserrec)
	refused("directories alone")
}

// A records sign-in starts with no project, and may return to none --
// unless every token must name one: then it starts with the account's
// default, else its only project, and cannot select none.
func TestUserrecSignInProjectRequired(t *testing.T) {
	t.Parallel()
	optional := func(s *onboardingServer, sid string) bool {
		t.Helper()
		rec := s.do(t, testSessionCookie(sid), http.MethodGet, "/api/v1/auth/me", "")
		var me struct {
			Placement *PlacementSessionInfo `json:"placement"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.Placement == nil {
			t.Fatalf("auth/me = %d %s", rec.Code, rec.Body.String())
		}
		return me.Placement.ProjectOptional
	}
	mint := func(s *onboardingServer, sid string) (any, error) {
		t.Helper()
		tok, _, err := s.mintPlacementSessionToken(context.Background(), sid, s.sessionStore.Get(sid))
		if err != nil {
			return nil, err
		}
		return mintedClaims(t, tok)["project"], nil
	}
	for _, required := range []bool{false, true} {
		s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
		s.tokenRequireProject = required
		sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
		want := map[bool]string{false: "", true: "lab"}[required]
		if sd.Placement.Project != want {
			t.Errorf("required=%v: the session starts with %q, want %q", required, sd.Placement.Project, want)
		}
		if got, err := mint(s, sid); err != nil || (want == "" && got != nil) || (want != "" && got != want) {
			t.Errorf("required=%v: the session's token names %v, %v", required, got, err)
		}
		if optional(s, sid) == required {
			t.Errorf("required=%v: project_optional = %v", required, !required)
		}
		code := selectSessionProject(t, s, sid, "").Code
		if (code == http.StatusOK) == required {
			t.Errorf("required=%v: selecting no project = %d", required, code)
		}

		if !required {
			continue
		}
		// No default: the only project; with two and no default, none to
		// start with, and the session's tokens are refused.
		recs.set(recAcct, "_htc_DefaultProject", `""`)
		recs.set("other", "_htc_Members", `{"x@ap.example"}`)
		if _, sd := sessionOf(t, s, s.ssoCallback(t, "/")); sd.Placement.Project != "lab" {
			t.Errorf("the only project: the session starts with %q", sd.Placement.Project)
		}
		recs.set("other", "_htc_Members", `{"carol@ap.example", "x@ap.example"}`)
		sid, sd = sessionOf(t, s, s.ssoCallback(t, "/"))
		if sd.Placement.Project != "" {
			t.Errorf("two projects, no default: the session starts with %q", sd.Placement.Project)
		}
		if _, err := mint(s, sid); !errors.Is(err, errProjectRequired) {
			t.Errorf("two projects, no default: the session's token = %v", err)
		}
	}
}

// Switching a session's project, mid-request too, moves its schedd
// sessions to that project's cache; switching back returns to the first
// project's, never to the other's.
func TestSessionProjectSwitchKeepsSessionsApart(t *testing.T) {
	t.Parallel()
	for _, required := range []bool{false, true} {
		s, _ := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
		s.tokenRequireProject = required
		sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
		first := map[bool]string{false: "", true: "lab"}[required]
		request := func() context.Context {
			t.Helper()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
			req.AddCookie(testSessionCookie(sid))
			ctx, err := s.createAuthenticatedContext(req)
			if err != nil {
				t.Fatalf("required=%v: %v", required, err)
			}
			return ctx
		}
		cacheOf := func(ctx context.Context) *security.SessionCache {
			t.Helper()
			sc, ok := htcondor.GetSecurityConfigFromContext(ctx)
			if !ok || sc.SessionCache == nil {
				t.Fatal("no session cache")
			}
			return sc.SessionCache
		}
		held := request()
		a := cacheOf(held)
		if rec := selectSessionProject(t, s, sid, "other"); rec.Code != http.StatusOK {
			t.Fatalf("select other: %d %s", rec.Code, rec.Body.String())
		}
		b := cacheOf(request())
		if a == b {
			t.Errorf("required=%v: projects %q and other share a session cache", required, first)
		}
		// A request that began under the first project renews under the
		// one now selected, and its new sessions go to that project's cache.
		cred, ok := htcondor.CallerCredentialFromContext(held)
		if !ok {
			t.Fatal("no credential")
		}
		renewed, err := cred.Renew(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := cacheOf(renewed.Attach(context.Background())); got != b {
			t.Errorf("required=%v: the renewed credential kept the first project's session cache", required)
		}
		if rec := selectSessionProject(t, s, sid, first); rec.Code != http.StatusOK {
			t.Fatalf("select %q: %d %s", first, rec.Code, rec.Body.String())
		}
		if got := cacheOf(request()); got != a || got == b {
			t.Errorf("required=%v: switching back did not return to the first project's sessions", required)
		}
	}
}

// Where every token must name a project, a session with none to name --
// two projects, no default -- is answered 409 project_required, not the
// 401 the web UI reads as signed out. It still reads its session and
// selects a project, after which its requests go through.
func TestProjectRequiredSessionIsNotSignedOut(t *testing.T) {
	t.Parallel()
	for _, required := range []bool{false, true} {
		s, recs := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity}, idmap.StrategyUserrec)
		s.tokenRequireProject = required
		recs.set(recAcct, "_htc_DefaultProject", `""`)
		sid, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
		if sd.Placement.Project != "" {
			t.Fatalf("required=%v: the session starts with %q", required, sd.Placement.Project)
		}
		c := testSessionCookie(sid)
		jobs := s.do(t, c, http.MethodGet, "/api/v1/jobs", "")
		var body ErrorResponse
		_ = json.Unmarshal(jobs.Body.Bytes(), &body)
		if required && (jobs.Code != http.StatusConflict || body.Error != projectRequiredErrorCode) {
			t.Errorf("required: jobs = %d %s, want 409 project_required", jobs.Code, jobs.Body.String())
		}
		if !required && (jobs.Code == http.StatusConflict || body.Error == projectRequiredErrorCode) {
			t.Errorf("not required: jobs = %d %s", jobs.Code, jobs.Body.String())
		}
		me := s.do(t, c, http.MethodGet, "/api/v1/auth/me", "")
		var info struct {
			Placement *PlacementSessionInfo `json:"placement"`
		}
		if err := json.Unmarshal(me.Body.Bytes(), &info); err != nil || me.Code != http.StatusOK || info.Placement == nil {
			t.Fatalf("required=%v: auth/me = %d %s", required, me.Code, me.Body.String())
		}
		if info.Placement.ProjectRequired != required || info.Placement.Project != "" {
			t.Errorf("required=%v: auth/me placement = %+v", required, info.Placement)
		}
		if !required {
			continue
		}
		if rec := selectSessionProject(t, s, sid, "other"); rec.Code != http.StatusOK {
			t.Fatalf("select other: %d %s", rec.Code, rec.Body.String())
		}
		if rec := s.do(t, c, http.MethodGet, "/api/v1/jobs", ""); rec.Code == http.StatusConflict || rec.Code == http.StatusUnauthorized {
			t.Errorf("after selecting a project: jobs = %d %s", rec.Code, rec.Body.String())
		}
	}
}
