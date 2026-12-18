package httpserver

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/golang-jwt/jwt/v5"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/apaccess"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

const apTokenAlice = "alice@" + pilotTestUIDDomain

// apTokenHandler is a handler with the feature on and a credd that keeps
// what each user stores.
func apTokenHandler(t *testing.T) (*Handler, *memCredd) {
	t.Helper()
	h, _ := idTokenTestHandler(t)
	credd := newMemCredd()
	h.tokenCache = NewTokenCache()
	h.setCredd(credd)
	h.creddAvailable.Store(true)
	h.jobAPToken = true
	h.jobAPTokenLifetime = DefaultJobAPTokenLifetime
	h.placementOnboard.records = &recordsFake{owners: map[string]*classad.ClassAd{}}
	return h, credd
}

// userRecord gives the schedd a record of a user.
func userRecord(h *Handler, user string, enabled bool, reason string) {
	ad := classad.New()
	_ = ad.Set("User", user)
	_ = ad.Set("Enabled", enabled)
	_ = ad.Set("DisableReason", reason)
	h.placementOnboard.records.(*recordsFake).owners[user] = ad
}

func asUser(user string) context.Context {
	return htcondor.WithAuthenticatedUser(context.Background(), user)
}

func (m *memCredd) raw(user string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return string(m.creds[user+"/"+apaccess.Service])
}

const apTokenSubmit = "executable = /bin/true\nuse_oauth_services = htcondor_ap\nqueue\n" //nolint:gosec // a submit file, not a credential

func TestJobAPTokenIsStoredForTheSubmitter(t *testing.T) {
	h, credd := apTokenHandler(t)
	if err := h.prepareJobAPToken(asUser("alice"), apTokenSubmit); err != nil {
		t.Fatal(err)
	}
	stored := credd.raw(apTokenAlice)
	// The tools read the file as a token file: one bare token per line.
	if strings.Count(stored, "\n") != 1 || !strings.HasSuffix(stored, "\n") {
		t.Fatalf("the stored credential is not one line")
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(strings.TrimSpace(stored), claims); err != nil {
		t.Fatalf("the stored credential is not a bare token: %v", err)
	}
	if claims["sub"] != apTokenAlice || claims["iss"] != pilotTestTrustDomain || claims["scope"] != "condor:/READ condor:/WRITE" {
		t.Errorf("sub %v, iss %v, scope %v", claims["sub"], claims["iss"], claims["scope"])
	}
	exp, _ := claims["exp"].(float64)
	if left := time.Until(time.Unix(int64(exp), 0)); left < 119*time.Minute || left > 121*time.Minute {
		t.Errorf("expires in %s, want the default two hours", left)
	}
}

func TestJobAPTokenOnlyWhenAskedForAndOn(t *testing.T) {
	h, credd := apTokenHandler(t)
	if err := h.prepareJobAPToken(asUser("alice"), "use_oauth_services = box\nqueue\n"); err != nil {
		t.Fatal(err)
	}
	h.jobAPToken = false
	if err := h.prepareJobAPToken(asUser("alice"), apTokenSubmit); err != nil {
		t.Errorf("with the feature off the submission was refused: %v", err)
	}
	if _, ok := h.jobAPSession(asUser("alice")); ok {
		t.Error("with the feature off a session was set up")
	}
	h.jobAPToken, h.multi = true, &multiAPMode{}
	if err := h.prepareJobAPToken(asUser("alice"), apTokenSubmit); err != nil {
		t.Errorf("in multi-AP mode the submission was refused: %v", err)
	}
	if credd.puts != 0 {
		t.Errorf("stored %d credentials, want none", credd.puts)
	}
}

func TestJobAPTokenRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx  context.Context
		with func(*Handler)
		says string
	}{
		"nobody":               {ctx: context.Background(), says: "no authenticated user"},
		"root":                 {ctx: asUser("root"), says: "account root"},
		"condor":               {ctx: asUser("Condor@" + pilotTestUIDDomain), says: "account Condor"},
		"another domain":       {ctx: asUser("alice@elsewhere.example"), says: "not an account of"},
		"directory's user":     {ctx: ownerscope.WithUserScope(asUser("alice")), says: "assigned by a directory"},
		"limited to a project": {ctx: ownerscope.WithProject(asUser("alice"), "lab"), says: "limited to one project, lab"},
		"no credd":             {ctx: asUser("alice"), with: func(h *Handler) { h.creddAvailable.Store(false) }, says: "credd is not available"},
		"disabled": {ctx: asUser("alice"), says: "disabled: left the project", with: func(h *Handler) {
			userRecord(h, apTokenAlice, false, "left the project")
		}},
		"name in two domains": {ctx: asUser("alice"), says: "in use in another domain", with: func(h *Handler) {
			userRecord(h, apTokenAlice, true, "")
			userRecord(h, "alice@elsewhere.example", true, "")
		}},
		"no user records": {ctx: asUser("alice"), says: "user records", with: func(h *Handler) {
			h.placementOnboard.records = &fakeRecords{err: errors.New("denied")}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h, credd := apTokenHandler(t)
			if tc.with != nil {
				tc.with(h)
			}
			err := h.prepareJobAPToken(tc.ctx, apTokenSubmit)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("got %v, want an error saying %q", err, tc.says)
			}
			if credd.puts != 0 {
				t.Error("a credential was stored")
			}
		})
	}
}

// One token serves until half its life, for submits and the refresher
// alike, unless it has gone from the credd.
func TestJobAPTokenReuse(t *testing.T) {
	h, credd := apTokenHandler(t)
	userRecord(h, apTokenAlice, true, "")
	userRecord(h, "bob@elsewhere.example", true, "")
	submit := func() error { return h.prepareJobAPToken(asUser("alice"), apTokenSubmit) }
	renew := func() error {
		return h.renewJobAPTokens(context.Background(), map[string]bool{apTokenAlice: true})
	}
	age := func(d time.Duration) {
		at := time.Now().Add(-d)
		h.jobAPTokens.put(apTokenAlice, jobAPTokenStored{at: at, expires: at.Add(2 * time.Hour)})
	}
	remove := func() {
		if err := credd.DeleteServiceCred(asUser(apTokenAlice), htcondor.CredTypeOAuth, apaccess.Service, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		name   string
		before func()
		do     func() error
		want   int
	}{
		{"first submit", nil, submit, 1},
		{"second submit", nil, submit, 1},
		{"a fresh token", nil, renew, 1},
		{"renewal before half-life", func() { age(50 * time.Minute) }, renew, 1},
		{"submit before half-life", nil, submit, 1},
		{"renewal past half-life", func() { age(61 * time.Minute) }, renew, 2},
		{"just renewed", nil, renew, 2},
		{"submit past half-life", func() { age(61 * time.Minute) }, submit, 3},
		{"renewal of one removed", remove, renew, 4},
		{"submit on one removed", remove, submit, 5},
	} {
		if step.before != nil {
			step.before()
		}
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if credd.puts != step.want {
			t.Errorf("%s: %d stores, want %d", step.name, credd.puts, step.want)
		}
	}
}

// The directory's account of the same name counts before it has submitted
// anything, when the schedd does not know it.
func TestJobAPTokenNameSharedWithADirectorysAccount(t *testing.T) {
	h, credd := apTokenHandler(t)
	h.db = newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	for _, subject := range []string{"alice2@elsewhere.example", "Alice@elsewhere.example"} {
		if _, err := h.db.ExecContext(context.Background(), `INSERT INTO placement_oauth_subjects
			(subject, identity, authorizations, project, updated_at) VALUES (?, 'https://idp.example#1', 'READ', 'lab', 0)`,
			subject); err != nil {
			t.Fatal(err)
		}
		err := h.prepareJobAPToken(asUser("alice"), apTokenSubmit)
		if want := subject != "alice2@elsewhere.example"; errors.Is(err, errJobAPTokenShared) != want {
			t.Errorf("with %s: %v, refused should be %v", subject, err, want)
		}
		h.jobAPTokens.stored = nil
	}
	if credd.puts != 1 {
		t.Errorf("%d stores, want the one before the name was shared", credd.puts)
	}
}

// What is stored for jobs is not handed out or replaced through the
// credential API, under either way of naming it. It can be removed.
func TestJobAPTokenNotThroughTheCredentialAPI(t *testing.T) {
	ps := newProfileServer(t)
	ps.jobAPToken = true
	credd := newMemCredd()
	ps.setCredd(credd)
	ps.creddAvailable.Store(true)
	base := "/api/v1/creds/service/"
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "htcondor_ap/credential", ""},
		{http.MethodGet, "htcondor/ap/credential", ""},
		{http.MethodPost, "htcondor_ap", `{"cred_type":"oauth","credential":"{}"}`},
		{http.MethodPost, "htcondor", `{"cred_type":"oauth","credential":"{}","handle":"ap"}`},
	} {
		if code := ps.do(t, tc.method, base+tc.path, tc.body, nil).Code; code != http.StatusForbidden {
			t.Errorf("%s %s: status %d, want 403", tc.method, tc.path, code)
		}
	}
	if code := ps.do(t, http.MethodGet, base+"htcondor_ap", "", nil).Code; code != http.StatusOK {
		t.Errorf("status of the credential: %d, want 200", code)
	}
	ps.jobAPToken = false
	if code := ps.do(t, http.MethodGet, base+"htcondor_ap/credential", "", nil).Code; code == http.StatusForbidden {
		t.Error("refused with the feature off")
	}
}

// ask records an account as having asked through this server.
func ask(t *testing.T, h *Handler, account string, at time.Time) {
	t.Helper()
	if _, err := h.db.ExecContext(context.Background(),
		`INSERT INTO job_ap_token_accounts (account, asked_at) VALUES (?, ?)`, account, at.Unix()); err != nil {
		t.Fatal(err)
	}
}

// What a directory lets an account do, for which project and until when, is
// known at its sign-in and not from the queue.
func TestJobAPTokenNotForADirectorysAccount(t *testing.T) {
	h, credd := apTokenHandler(t)
	h.db = newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := h.db.ExecContext(context.Background(), `INSERT INTO placement_oauth_subjects
		(subject, identity, authorizations, project, updated_at) VALUES (?, 'https://idp.example#1', 'READ WRITE', 'lab', 0)`,
		apTokenAlice); err != nil {
		t.Fatal(err)
	}
	if err := h.prepareJobAPToken(asUser("alice"), apTokenSubmit); !errors.Is(err, errJobAPTokenDirectory) {
		t.Errorf("a submit: %v, want it refused", err)
	}
	ask(t, h, apTokenAlice, time.Now())
	if err := h.renewJobAPTokens(context.Background(), map[string]bool{apTokenAlice: true}); err != nil {
		t.Fatal(err)
	}
	if credd.puts != 0 {
		t.Error("a token was stored for the directory's account")
	}
}

// After a restart the refresher renews for accounts that asked through
// this server, and for no other name it finds in the queue.
func TestRenewJobAPTokensAfterARestart(t *testing.T) {
	before, credd := apTokenHandler(t)
	before.db = newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	if err := before.prepareJobAPToken(asUser("alice"), apTokenSubmit); err != nil {
		t.Fatal(err)
	}
	h, _ := apTokenHandler(t)
	h.db = before.db
	h.setCredd(credd)
	bob, carol := "bob@"+pilotTestUIDDomain, "carol@"+pilotTestUIDDomain
	ask(t, h, "root@"+pilotTestUIDDomain, time.Now())
	ask(t, h, "dave@elsewhere.example", time.Now())
	ask(t, h, carol, time.Now().Add(-2*jobAPTokenForget))
	if err := h.renewJobAPTokens(context.Background(), map[string]bool{
		apTokenAlice: true, bob: true, "root@" + pilotTestUIDDomain: true, "dave@elsewhere.example": true,
	}); err != nil {
		t.Fatal(err)
	}
	if credd.puts != 2 {
		t.Errorf("%d stores, want alice's submit and alice's renewal", credd.puts)
	}
	if credd.raw(bob) != "" {
		t.Error("a token was stored for someone who never asked")
	}
	asked, err := h.jobAPTokenAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := asked[carol]; ok {
		t.Error("an account with no job left was not forgotten")
	}
	if _, ok := asked[apTokenAlice]; !ok {
		t.Error("alice was forgotten")
	}
}

func TestJobAPTokenUsers(t *testing.T) {
	now := time.Now()
	expr, err := classad.ParseExpr(jobAPTokenConstraint())
	if err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	type job struct {
		services string
		status   int64
		since    time.Duration
	}
	for name, tc := range map[string]struct {
		jobs          []job
		asks, current bool
	}{
		"idle":              {[]job{{"htcondor_ap", 1, 0}}, true, true},
		"running, of many":  {[]job{{"box, HTCondor_AP", 2, 30 * day}}, true, true},
		"other service":     {[]job{{"box", 2, 0}}, false, false},
		"similar name":      {[]job{{"htcondor_ap2", 2, 0}}, false, false},
		"completed":         {[]job{{"htcondor_ap", 4, 0}}, false, false},
		"removed":           {[]job{{"htcondor_ap", 3, 0}}, false, false},
		"held today":        {[]job{{"htcondor_ap", 5, time.Hour}}, true, true},
		"held last week":    {[]job{{"htcondor_ap", 5, 7 * day}}, true, false},
		"held, and running": {[]job{{"htcondor_ap", 2, 0}, {"htcondor_ap", 5, 7 * day}}, true, true},
		"running, and held": {[]job{{"htcondor_ap", 5, 7 * day}, {"htcondor_ap", 2, 0}}, true, true},
		"no service":        {[]job{{"", 2, 0}}, false, false},
	} {
		var ads []*classad.ClassAd
		for _, j := range tc.jobs {
			ad := classad.New()
			_ = ad.Set("User", apTokenAlice)
			if j.services != "" {
				_ = ad.Set("OAuthServicesNeeded", j.services)
			}
			_ = ad.Set("JobStatus", j.status)
			_ = ad.Set("EnteredCurrentStatus", now.Add(-j.since).Unix())
			if matched, err := expr.Eval(ad).BoolValue(); err == nil && matched {
				ads = append(ads, ad)
			}
		}
		current, asks := jobAPTokenUsers(ads, now)[apTokenAlice]
		if asks != tc.asks || current != tc.current {
			t.Errorf("%s: asks %v, current %v; want %v, %v", name, asks, current, tc.asks, tc.current)
		}
	}
}

// A job held too long to keep the token current takes it up again when it
// is released, however long after its owner last asked.
func TestJobAPTokenAfterALongHold(t *testing.T) {
	h, credd := apTokenHandler(t)
	h.db = newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	ask(t, h, apTokenAlice, time.Now().Add(-30*24*time.Hour))
	for _, step := range []struct {
		released bool
		want     int
	}{{false, 0}, {true, 1}} {
		if err := h.renewJobAPTokens(context.Background(), map[string]bool{apTokenAlice: step.released}); err != nil {
			t.Fatal(err)
		}
		if credd.puts != step.want {
			t.Errorf("released=%v: %d stores, want %d", step.released, credd.puts, step.want)
		}
	}
}

func TestJobAPTokenLifetime(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0: DefaultJobAPTokenLifetime, -time.Hour: DefaultJobAPTokenLifetime,
		time.Minute: MinJobAPTokenLifetime, 5 * time.Hour: 5 * time.Hour,
	} {
		if got := jobAPTokenLifetimeOrDefault(in); got != want {
			t.Errorf("%s gives %s, want %s", in, got, want)
		}
	}
}

// Every submission this server makes goes through submitApplied, so a job
// whose credential cannot be stored is refused there and never queued.
func TestSubmitRefusedWithoutItsAPCredential(t *testing.T) {
	h, _ := apTokenHandler(t)
	h.creddAvailable.Store(false)
	_, _, err := h.submitApplied(asUser("alice"), apTokenSubmit)
	if !errors.Is(err, errCreddUnavailable) {
		t.Errorf("got %v, want the credd's unavailability", err)
	}
}

// The web sessions: each kind asks for the credential, and is marked, only
// when the feature is on and the session can be given it.
func TestWebSessionsUseTheirAccessPoint(t *testing.T) {
	prev := jupyterHelperBytesFor
	jupyterHelperBytesFor = func(string, string) ([]byte, error) { return []byte("#!/bin/true\n"), nil }
	t.Cleanup(func() { jupyterHelperBytesFor = prev })
	for _, on := range []bool{false, true} {
		ps := newProfileServer(t)
		ps.jobAPToken = on
		ps.jobAPTokenLifetime = DefaultJobAPTokenLifetime
		ps.setCredd(newMemCredd())
		ps.creddAvailable.Store(true)
		ps.placementOnboard.records = &fakeRecords{}
		ps.jobAPTokens.settings = apaccess.Settings{Schedd: "ap@example.edu", Collector: "cm.example.edu"}
		ps.jobAPTokens.settingsAt = time.Now()
		for _, kind := range []struct{ path, body string }{
			{"/api/v1/interactive/terminal", `{}`},
			{"/api/v1/apps", `{"type":"code-server"}`},
			{"/api/v1/apps", `{"type":"desktop"}`},
			{"/api/v1/jupyter/instances", `{}`},
		} {
			before := ps.submitCount()
			// Spooling to a schedd that is not there fails, after the submit.
			rr := ps.do(t, http.MethodPost, kind.path, kind.body, nil)
			if ps.submitCount() != before+1 {
				t.Errorf("%s %s submitted nothing: %d %s", kind.path, kind.body, rr.Code, rr.Body)
				continue
			}
			submit := ps.lastSubmit(t)
			if got := apaccess.Requested(submit) && strings.Contains(submit, "+"+apaccess.SessionAttr+" = true"); got != on {
				t.Errorf("%s %s with the feature %v: asks for the credential = %v\n%s", kind.path, kind.body, on, got, submit)
			}
		}
	}
}

// JupyterLab's terminals are login shells, which would lose the PATH the
// launcher set up.
func TestJupyterTerminalsUseTheLoginScript(t *testing.T) {
	script := buildJupyterLaunchScript(jupyterLaunchScriptArgs{UpstreamURL: "wss://example/x"})
	for _, want := range []string{apaccess.LoginScript, "--ServerApp.terminado_settings="} {
		if !strings.Contains(script, want) {
			t.Errorf("the launcher does not mention %s", want)
		}
	}
	for _, s := range []string{script, interactive.BuildWatchdogScript(interactive.DefaultTerminalWatchdog)} {
		if !strings.HasPrefix(s, "#!") {
			t.Error("a session's script does not start with its #! line, which AddToScript requires")
		}
	}
}

// The stored token names no project, or where every token must name one,
// the account's default, else its only project; with neither it is not
// stored.
func TestJobAPTokenProject(t *testing.T) {
	for _, tc := range []struct {
		name     string
		required bool
		def      string
		projects []string
		want     string
		refused  bool
	}{
		{name: "not required", def: "lab", projects: []string{"lab", "other"}},
		{name: "default", required: true, def: "other", projects: []string{"lab", "other"}, want: "other"},
		{name: "only project", required: true, projects: []string{"lab"}, want: "lab"},
		{name: "neither", required: true, projects: []string{"lab", "other"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, credd := apTokenHandler(t)
			recs := newRecordsFake()
			recs.add(t, `[User = "`+apTokenAlice+`"; _htc_DefaultProject = "`+tc.def+`"]`)
			for _, p := range tc.projects {
				recs.add(t, `[Name = "`+p+`"; _htc_Members = {"`+apTokenAlice+`"}]`)
			}
			h.placementOnboard.records = recs
			h.tokenRequireProject = tc.required
			err := h.prepareJobAPToken(asUser("alice"), apTokenSubmit)
			if tc.refused {
				if !errors.Is(err, errProjectRequired) || credd.puts != 0 {
					t.Fatalf("stored %d, err %v; want errProjectRequired", credd.puts, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			claims := jwt.MapClaims{}
			if _, _, err := jwt.NewParser().ParseUnverified(strings.TrimSpace(credd.raw(apTokenAlice)), claims); err != nil {
				t.Fatal(err)
			}
			if got, _ := claims["project"].(string); got != tc.want {
				t.Errorf("the token names %q, want %q", got, tc.want)
			}
		})
	}
}
