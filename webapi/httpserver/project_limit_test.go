package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// A new route must say what it does for a caller limited to a project;
// until it does, such a caller is refused it.
func TestEveryRouteIsClassifiedForProjectLimits(t *testing.T) {
	srv := routedServerForContract(t)
	registered := map[string]bool{}
	for _, p := range srv.routePatterns {
		registered[p] = true
		if _, ok := projectRoutes[p]; !ok {
			t.Errorf("%s is not in projectRoutes. Is every job it reads or changes confined by the request context's "+
				"scope (jobsOwnerScope, scopeToActor, ownerKeyClause)? If so it is projectRouteLimited; if it serves no "+
				"project's data, projectRouteOpen; otherwise projectRouteRefused.", p)
		}
	}
	for p := range projectRoutes {
		if !registered[p] {
			t.Errorf("projectRoutes names %s, which is not a route", p)
		}
	}
	checked := 0
	for _, p := range openAPIPaths(t) {
		sub, ok := strings.CutPrefix(p, "/api/v1/jobs/{")
		if !ok {
			continue
		}
		_, sub, _ = strings.Cut(sub, "}")
		action, _, _ := strings.Cut(strings.TrimPrefix(sub, "/"), "/")
		checked++
		if _, ok := projectJobRoutes[action]; !ok {
			t.Errorf("%s: %q is not in projectJobRoutes", p, action)
		}
	}
	if checked < 15 {
		t.Errorf("only %d per-job paths checked", checked)
	}
}

func TestProjectRouteOf(t *testing.T) {
	for _, c := range []struct {
		pattern, method, path string
		want                  projectRoute
	}{
		{"/api/v1/jobs/", "GET", "/api/v1/jobs/1.0", projectRouteLimited},
		{"/api/v1/jobs/", "POST", "/api/v1/jobs/hold", projectRouteLimited},
		{"/api/v1/jobs/", "GET", "/api/v1/jobs/1.0/output/share", projectRouteLimited},
		{"/api/v1/jobs/", "POST", "/api/v1/jobs/1.0/jobfile/share", projectRouteLimited},
		{"/api/v1/jobs/", "GET", "/api/v1/jobs/1.0/dag", projectRouteRefused},
		{"/api/v1/jobs/", "GET", "/api/v1/jobs/1.0/something-new", projectRouteRefused},
		{"/api/v1/collector/", "GET", "/api/v1/collector/ads", projectRouteOpen},
		{"/api/v1/collector/", "POST", "/api/v1/collector/advertise", projectRouteRefused},
		{"/api/v1/something-new", "GET", "/api/v1/something-new", projectRouteRefused},
		{"", "GET", "/api/v1/x", projectRouteRefused},
	} {
		if got := projectRouteOf(c.pattern, c.method, c.path); got != c.want {
			t.Errorf("%s %s = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

// limitEnv is projectsEnv with MCP and OAuth2 on, and the schedd's job
// queries answered from jobs.
type limitEnv struct {
	*projectsEnv
	jobs []*classad.ClassAd
}

func newLimitEnv(t *testing.T) *limitEnv {
	t.Helper()
	srv, err := NewServer(Config{
		Logger:         newTestLogger(t),
		ScheddName:     "ap.example",
		ScheddAddr:     testnet.HangUpAddr(t),
		EnableMCP:      true,
		OAuth2DBPath:   t.TempDir() + "/oauth2.db",
		OAuth2Issuer:   "http://localhost:8080",
		SigningKeyPath: writeTestSigningKey(t),
		TrustDomain:    "test.domain",
		UIDDomain:      "ap.example",
		SessionTTL:     time.Hour,
		// Grants of the cross-user scopes are honoured for these.
		WebUIAdminGroup: "condor-admins",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	recs := newRecordsFake()
	srv.placementOnboard.records = recs
	srv.accountDirectory = AccountDirectoryRecords
	srv.projectLeads.dbLeads = srv.dbLedProjects
	srv.setupRoutes()
	recs.add(t, `[User = "mo@ap.example"]`)
	recs.add(t, `[Name = "lab"; _htc_Members = {"mo@ap.example"}; _htc_MembersVersion = 1]`)
	recs.add(t, `[Name = "second"; _htc_Members = {"mo@ap.example"}; _htc_MembersVersion = 1]`)
	recs.add(t, `[Name = "other"; _htc_Members = {"nia@ap.example"}; _htc_MembersVersion = 1]`)
	e := &limitEnv{projectsEnv: &projectsEnv{&recordsEnv{accessEnv: &accessEnv{s: srv, recs: recs}}}}
	for i, project := range []string{"Lab", "second", ""} {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i+1))
		ad.InsertAttr("ProcId", 0)
		ad.InsertAttr("JobStatus", 2)
		ad.InsertAttrString("Owner", "mo")
		ad.InsertAttrString("User", mo)
		if project != "" {
			ad.InsertAttrString("ProjectName", project)
		}
		e.jobs = append(e.jobs, ad)
	}
	srv.jobQueryOverride = func(_ context.Context, constraint string, opts *htcondor.QueryOptions) ([]*classad.ClassAd, error) {
		var out []*classad.ClassAd
		for _, ad := range e.jobs {
			if evalConstraint(t, constraint, ad) {
				out = append(out, projectAd(ad, opts.Projection))
			}
		}
		return out, nil
	}
	return e
}

var limitScopes = []string{"openid", "mcp:read", "mcp:write", "condor:/READ", "condor:/WRITE"}

func (e *limitEnv) token(t *testing.T, scopes ...string) string {
	t.Helper()
	return mintRESTAccessToken(t, e.s.Handler, mo, append(append([]string(nil), limitScopes...), scopes...))
}

func (e *limitEnv) bearer(t *testing.T, tok, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	return rec
}

// Every route that does not apply the limit refuses a limited bearer before
// a handler runs, for every method.
func TestProjectLimitedBearerIsRefusedUnlimitedRoutes(t *testing.T) {
	e := newLimitEnv(t)
	tok := e.token(t, projectScope("lab"))
	refused := 0
	for _, p := range e.s.routePatterns {
		paths := []string{p}
		if strings.HasSuffix(p, "/") {
			paths = append(paths, p+"x")
		}
		for _, path := range append(paths, "/api/v1/jobs/1.0/dag") {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
				_, pattern := e.s.mux.Handler(httptest.NewRequestWithContext(context.Background(), method, path, nil))
				if projectRouteOf(pattern, method, path) != projectRouteRefused {
					continue
				}
				refused++
				rec := e.bearer(t, tok, method, path, "{}")
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "limited to project lab") {
					t.Errorf("%s %s = %d %s", method, path, rec.Code, rec.Body.String())
				}
			}
		}
	}
	if refused < 300 {
		t.Errorf("only %d requests checked", refused)
	}
}

// whoami names the project, and an unlimited grant has none.
func TestProjectLimitInWhoAmI(t *testing.T) {
	e := newLimitEnv(t)
	for scope, want := range map[string]string{projectScope("lab"): "lab", "offline_access": ""} {
		rec := e.bearer(t, e.token(t, scope), http.MethodGet, "/api/v1/whoami", "")
		var got WhoAmIResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Project != want || got.User != mo {
			t.Errorf("%s: whoami = %d %s", scope, rec.Code, rec.Body.String())
		}
	}
}

// The limit lasts only while the account is in the project, on REST and on
// MCP alike, and an unlimited grant does not depend on it.
func TestProjectLimitEndsWithMembership(t *testing.T) {
	e := newLimitEnv(t)
	submits := 0
	var seen context.Context
	e.s.submitHook = func(ctx context.Context, _ string) (int, []*classad.ClassAd, error) {
		submits++
		seen = ctx
		return 7, nil, nil
	}
	const submit = `{"submit_file":"executable = /bin/true\nqueue"}`
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	limited, open, foreign := e.token(t, projectScope("LAB")), e.token(t), e.token(t, projectScope("other"))

	if rec := e.bearer(t, limited, http.MethodPost, "/api/v1/jobs", submit); rec.Code != http.StatusCreated {
		t.Fatalf("submit = %d %s", rec.Code, rec.Body.String())
	}
	// Named as the record spells it, for reads and submissions both.
	if got := ownerscope.Project(seen); got != "lab" {
		t.Errorf("the submission's read limit is %q", got)
	}
	if got := htcondor.SubmitProjectFromContext(seen); got != "lab" {
		t.Errorf("the submission's project is %q", got)
	}
	if rec := e.bearer(t, foreign, http.MethodPost, "/api/v1/jobs", submit); rec.Code != http.StatusForbidden {
		t.Errorf("a project the account is not in: %d %s", rec.Code, rec.Body.String())
	}
	if code, body := mcpRPC(t, e.s, limited, list); code != http.StatusOK ||
		!strings.Contains(body, `"query_jobs"`) || strings.Contains(body, `"submit_dag"`) {
		t.Errorf("tools/list = %d, query_jobs %v, submit_dag %v", code,
			strings.Contains(body, `"query_jobs"`), strings.Contains(body, `"submit_dag"`))
	}

	e.recs.set("lab", "_htc_Members", `{}`)
	e.s.projectLimits.mu.Lock()
	e.s.projectLimits.entries = nil // a minute later
	e.s.projectLimits.mu.Unlock()
	if rec := e.bearer(t, limited, http.MethodPost, "/api/v1/jobs", submit); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "not a member of project lab") {
		t.Errorf("after leaving: %d %s", rec.Code, rec.Body.String())
	}
	if code, _ := mcpRPC(t, e.s, limited, list); code != http.StatusForbidden {
		t.Errorf("MCP after leaving = %d", code)
	}
	if submits != 1 {
		t.Errorf("%d submissions went through, want 1", submits)
	}
	if rec := e.bearer(t, open, http.MethodPost, "/api/v1/jobs", submit); rec.Code != http.StatusCreated {
		t.Errorf("an unlimited grant after leaving: %d %s", rec.Code, rec.Body.String())
	}
	if got := ownerscope.Project(seen); got != "" {
		t.Errorf("an unlimited grant is limited to %q", got)
	}
}

// A request still being served when the account leaves the project ends.
func TestProjectLimitEndsALongRequest(t *testing.T) {
	e := newLimitEnv(t)
	e.s.projectLimits.recheck = 5 * time.Millisecond
	ctx, done := e.s.endWithProjectLimit(context.Background(), projectLimit{project: "lab", username: mo})
	defer done()
	time.Sleep(30 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("the request ended while the account was in the project")
	}
	e.recs.set("lab", "_htc_Members", `{}`)
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the request outlived the account's membership")
	}
}

// A live job outside the project is not found, and one in it is let
// through; both by a route that reaches the job by its id alone.
func TestProjectLimitOnLiveJobs(t *testing.T) {
	e := newLimitEnv(t)
	limited, open := e.token(t, projectScope("lab")), e.token(t)
	const notFound = "Job not found"
	for _, route := range []string{"peek", "ssh", "warm", "vnc", "proxy/8080/"} {
		for id, outside := range map[string]bool{"1.0": false, "2.0": true, "3.0": true, "9.0": true} {
			method := http.MethodGet
			if route == "warm" {
				method = http.MethodPost
			}
			path := "/api/v1/jobs/" + id + "/" + route
			rec := e.bearer(t, limited, method, path, "")
			if got := rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), notFound); got != outside {
				t.Errorf("limited %s = %d %s", path, rec.Code, rec.Body.String())
			}
		}
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs/2.0/peek", nil)
	req.Header.Set("Authorization", "Bearer "+open)
	if !e.s.projectJobLive(httptest.NewRecorder(), req, "2.0") {
		t.Error("an unlimited caller was refused its own job")
	}
}

// Share URLs outlive the sign-in, so they are minted only for the
// project's jobs.
func TestProjectLimitOnShareURLs(t *testing.T) {
	e := newLimitEnv(t)
	tok := e.token(t, projectScope("lab"))
	for id, want := range map[string]int{"1.0": http.StatusOK, "2.0": http.StatusNotFound, "3.0": http.StatusNotFound} {
		for _, share := range []struct{ route, body string }{
			{"output/share", "{}"},
			{"jobfile/share", `{"path": "out.png"}`},
		} {
			rec := e.bearer(t, tok, http.MethodPost, "/api/v1/jobs/"+id+"/"+share.route, share.body)
			if (rec.Code == http.StatusNotFound) != (want == http.StatusNotFound) || (want == http.StatusOK && rec.Code/100 != 2) {
				t.Errorf("%s of %s = %d %s", share.route, id, rec.Code, rec.Body.String())
			}
		}
	}
}

// No scope, group or lead role widens a limited caller past its project,
// and every clause the handlers build names it.
func TestProjectLimitConfinesEveryScope(t *testing.T) {
	e := newLimitEnv(t)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs", nil)
	free := withAPIKeyScopes(htcondor.WithAuthenticatedUser(context.Background(), mo),
		[]string{scopeMCPAdmin, scopeMCPSuperuser, scopeAnyUserRead, scopeAnyUserWrite})
	lab := ownerscope.WithProject(free, "lab")
	for _, tier := range []jobScopeTier{jobScopeRead, jobScopeMutate} {
		if !e.s.seesAllJobs(free, req, tier) {
			t.Fatal("the scopes grant nothing without a limit; this test would prove nothing")
		}
		if e.s.seesAllJobs(lab, req, tier) {
			t.Errorf("tier %d: a limited caller sees every job", tier)
		}
		got, err := e.s.jobsOwnerScope(lab, req, "true", tier)
		if err != nil {
			t.Fatal(err)
		}
		for i, want := range []bool{true, false, false} {
			if evalConstraint(t, got, e.jobs[i]) != want {
				t.Errorf("tier %d: %s matches job %d: %v", tier, got, i+1, !want)
			}
		}
	}
	for _, ctx := range []context.Context{lab, ownerscope.WithUserScope(lab)} {
		got := ownerKeyClause(ctx, ownerKey(ctx, mo))
		for i, want := range []bool{true, false, false} {
			if evalConstraint(t, got, e.jobs[i]) != want {
				t.Errorf("%s matches job %d: %v", got, i+1, !want)
			}
		}
	}

	if got := limitProjects(lab, []string{"second", "LAB"}); len(got) != 1 || got[0] != "lab" {
		t.Errorf("a lead of both reads %v", got)
	}
	if got := limitProjects(lab, []string{"second"}); len(got) != 0 {
		t.Errorf("a lead of another project reads %v", got)
	}
	if got := limitProjects(free, []string{"second", "lab"}); len(got) != 2 {
		t.Errorf("with no limit, a lead reads %v", got)
	}
}

// A limited submission takes no connected data, and refusals for the limit
// are 403s.
func TestProjectLimitRefusals(t *testing.T) {
	e := newLimitEnv(t)
	lab := ownerscope.WithProject(context.Background(), "lab")
	if _, err := e.s.prepareConnectorInputs(lab, "executable = a\ntransfer_input_files = webapi-builtin-gdrive+gdrive2://FILEID/data.csv\nqueue\n"); !errors.Is(err, htcondor.ErrOutsideProject) {
		t.Errorf("a connector input: %v", err)
	}
	if _, err := e.s.prepareConnectorInputs(lab, "executable = a\ntransfer_input_files = data.csv\nqueue\n"); err != nil {
		t.Errorf("a plain input: %v", err)
	}
	if _, _, err := e.s.prepareOutputBinding(lab, nil, &SubmitOutputSheet{}, ""); !errors.Is(err, htcondor.ErrOutsideProject) {
		t.Errorf("an output sheet: %v", err)
	}

	tok := e.token(t, projectScope("lab"))
	e.s.submitHook = func(context.Context, string) (int, []*classad.ClassAd, error) {
		return 0, nil, fmt.Errorf("submit: %w", htcondor.ErrOutsideProject)
	}
	if rec := e.bearer(t, tok, http.MethodPost, "/api/v1/jobs", `{"submit_file":"executable = /bin/true\nqueue"}`); rec.Code != http.StatusForbidden {
		t.Errorf("submit outside the project = %d %s", rec.Code, rec.Body.String())
	}
	const edit = `{"constraint":"true","attributes":{"projectName":"\"second\""}}`
	if rec := e.bearer(t, tok, http.MethodPatch, "/api/v1/jobs", edit); rec.Code != http.StatusForbidden {
		t.Errorf("bulk edit of ProjectName = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.bearer(t, tok, http.MethodPatch, "/api/v1/jobs/1.0", edit); rec.Code != http.StatusForbidden {
		t.Errorf("edit of ProjectName = %d %s", rec.Code, rec.Body.String())
	}
}

// A token exchanged from a limited one is limited to the same project,
// whether or not the exchange asks for the scope.
func TestTokenExchangeKeepsTheProjectLimit(t *testing.T) {
	server, _ := newProvenanceServer(t)
	secret := insertConfidentialClient(t, server, "gateway", []string{tokenExchangeGrantType}, []string{"condor:/READ", projectScopeRoot})
	subject := mintSubjectToken(t, server, "alice", []string{"condor:/READ", projectScope("lab")})
	for _, scope := range []string{"", "condor:/READ"} {
		form := url.Values{
			"grant_type": {tokenExchangeGrantType}, "client_id": {"gateway"}, "client_secret": {secret},
			"subject_token": {subject}, "subject_token_type": {tokenTypeAccessToken},
		}
		if scope != "" {
			form.Set("scope", scope)
		}
		rec := postTokenExchange(t, server, form)
		var resp struct {
			AccessToken string `json:"access_token"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
			t.Fatalf("exchange for %q: %d %s", scope, rec.Code, rec.Body.String())
		}
		ar, err := server.oauth2Provider.IntrospectAccessToken(context.Background(), resp.AccessToken)
		if err != nil || grantProjectLimit(ar) != "lab" {
			t.Errorf("exchange for %q: grant %v, %v", scope, ar, err)
		}
	}
}

// An administrator can narrow a limited grant, and cannot lift its limit.
func TestAdminCannotLiftAProjectLimit(t *testing.T) {
	s := identityServer(t)
	mintGrantToken(t, s.Handler, "alice", "mcp:read", "mcp:write", projectScope("lab"))
	var sig string
	if err := s.oauth2Provider.GetStorage().GetDB().QueryRowContext(context.Background(),
		"SELECT signature FROM oauth2_access_tokens WHERE subject = 'alice' AND active = 1 LIMIT 1").Scan(&sig); err != nil {
		t.Fatal(err)
	}
	admin := s.userCookie(t, "operator", "", "condor-admins")
	for _, c := range []struct {
		scopes []string
		want   int
	}{
		{[]string{"mcp:read", "mcp:write"}, http.StatusConflict},
		{[]string{"mcp:read", projectScope("lab")}, http.StatusOK},
	} {
		body, _ := json.Marshal(AdminSetTokenScopesRequest{Kind: "access", Fingerprint: sig[:8], Scopes: c.scopes})
		if rec := s.do(t, admin, http.MethodPost, "/api/v1/admin/oauth2/tokens/scopes", string(body)); rec.Code != c.want {
			t.Errorf("setting %v: %d %s, want %d", c.scopes, rec.Code, rec.Body.String(), c.want)
		}
	}
}
