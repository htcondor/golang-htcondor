package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
)

// fakeAuditRecorder keeps the application events it is given.
type fakeAuditRecorder struct {
	mu     sync.Mutex
	events []audit.AppEvent
}

func (f *fakeAuditRecorder) RecordApp(_ context.Context, e audit.AppEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *fakeAuditRecorder) ofType(typ string) []audit.AppEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []audit.AppEvent
	for _, e := range f.events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// one returns the only event of typ, failing the test otherwise.
func (f *fakeAuditRecorder) one(t *testing.T, typ string) audit.AppEvent {
	t.Helper()
	got := f.ofType(typ)
	if len(got) != 1 {
		t.Fatalf("%d %s events, want 1: %+v", len(got), typ, f.all())
	}
	return got[0]
}

func (f *fakeAuditRecorder) all() []audit.AppEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audit.AppEvent(nil), f.events...)
}

// assertNoSecrets fails if any recorded event, as the journal would
// write it, contains one of secrets.
func (f *fakeAuditRecorder) assertNoSecrets(t *testing.T, secrets ...string) {
	t.Helper()
	for _, e := range f.all() {
		line := audit.AppEventAd(e).String()
		for _, s := range secrets {
			if s != "" && strings.Contains(line, s) {
				t.Errorf("event %s carries a secret (%.12s...): %s", e.Type, s, line)
			}
		}
	}
}

func checkEvent(t *testing.T, e audit.AppEvent, outcome, actor, target, subject string) {
	t.Helper()
	if e.Outcome != outcome {
		t.Errorf("%s: Outcome = %q, want %q", e.Type, e.Outcome, outcome)
	}
	if e.Actor != actor {
		t.Errorf("%s: Actor = %q, want %q", e.Type, e.Actor, actor)
	}
	if e.Target != target {
		t.Errorf("%s: Target = %q, want %q", e.Type, e.Target, target)
	}
	if e.Subject != subject {
		t.Errorf("%s: Subject = %q, want %q", e.Type, e.Subject, subject)
	}
	if e.Time.IsZero() {
		t.Errorf("%s: no Time", e.Type)
	}
}

func TestAuditNilRecorderIsSafe(_ *testing.T) {
	var h *Handler
	h.recordApp(context.Background(), audit.NewAppEvent(audit.AppConsent, "x"))
	h = &Handler{}
	h.recordApp(context.Background(), audit.NewAppEvent(audit.AppConsent, "x"))
	h.SetAuditRecorder(nil)
	h.recordApp(context.Background(), audit.NewAppEvent(audit.AppConsent, "x"))
	var j *audit.Journal
	h.SetAuditRecorder(j) // a typed nil journal records nothing, and does not panic
	h.recordApp(context.Background(), audit.NewAppEvent(audit.AppConsent, "x"))
}

func TestAuditSuperuserActionSucceeds(t *testing.T) {
	env := newLeadTestEnv(t, "", "Physics alice\n", "")
	rec := &fakeAuditRecorder{}
	env.h.SetAuditRecorder(rec)
	env.ads = []*classad.ClassAd{leadJobAd(1, "bob", "Physics", 1)}
	sid := env.session("alice")
	if code, _ := env.arm(sid); code != http.StatusOK {
		t.Fatalf("arm: %d", code)
	}
	armed := rec.one(t, audit.AppSuperuserMode)
	if armed.Details["Action"] != "armed" || armed.Actor != "alice" {
		t.Errorf("arm event = %+v", armed)
	}

	if w, act := holdOne(env, sid, "1.0"); len(act.calls) != 1 {
		t.Fatalf("hold not performed: %d %s", w.Code, w.Body.String())
	}
	e := rec.one(t, audit.AppSuperuserAction)
	checkEvent(t, e, audit.OutcomeSuccess, "alice@example.org", "bob@example.org", "1.0")
	if e.OnBehalfOf == "" {
		t.Error("OnBehalfOf does not name the identity the action ran as")
	}
	if e.Details["Action"] != "hold" || e.Details["Scope"] != "project" || e.Details["Project"] != "Physics" {
		t.Errorf("Details = %v", e.Details)
	}
	if e.Peer == "" {
		t.Error("no Peer")
	}
	rec.assertNoSecrets(t, sid)
}

func TestAuditSuperuserActionFails(t *testing.T) {
	env := newLeadTestEnv(t, "", "Physics alice\n", "")
	rec := &fakeAuditRecorder{}
	env.h.SetAuditRecorder(rec)
	env.ads = []*classad.ClassAd{leadJobAd(1, "bob", "Physics", 1)}
	sid := env.session("alice")
	if code, _ := env.arm(sid); code != http.StatusOK {
		t.Fatalf("arm: %d", code)
	}
	failing := func(context.Context, string, string) (*htcondor.JobActionResults, error) {
		return nil, errors.New("schedd said no")
	}
	w := httptest.NewRecorder()
	env.h.handleSingleJobAction(w, env.request(http.MethodPost, "/api/v1/jobs/1.0/hold", sid,
		map[string]string{"reason": "r"}), "1.0", "Held", "hold", failing)

	e := rec.one(t, audit.AppSuperuserAction)
	checkEvent(t, e, audit.OutcomeFailure, "alice@example.org", "bob@example.org", "1.0")
	if !strings.Contains(e.Error, "schedd said no") {
		t.Errorf("Error = %q", e.Error)
	}
}

func TestAuditProjectLeadRefusal(t *testing.T) {
	env := newLeadTestEnv(t, "", "Physics alice\n", "")
	rec := &fakeAuditRecorder{}
	env.h.SetAuditRecorder(rec)
	env.ads = []*classad.ClassAd{leadJobAd(2, "bob", "Chem", 1)}
	sid := env.session("alice")
	if code, _ := env.arm(sid); code != http.StatusOK {
		t.Fatalf("arm: %d", code)
	}
	if w, _ := holdOne(env, sid, "2.0"); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	e := rec.one(t, audit.AppSuperuserRefused)
	checkEvent(t, e, audit.OutcomeDenied, "alice", "", "2.0")
	if e.Reason != leadRefusedOutsideLed {
		t.Errorf("Reason = %q, want %q", e.Reason, leadRefusedOutsideLed)
	}
	if len(rec.ofType(audit.AppSuperuserAction)) != 0 {
		t.Error("a refused action was recorded as taken")
	}
}

// apiKeyAuditEnv is a lead test env with an API key store and an
// administrator's session.
func apiKeyAuditEnv(t *testing.T) (*leadTestEnv, *fakeAuditRecorder, string) {
	t.Helper()
	env := &leadTestEnv{t: t, h: &Handler{
		logger:           testLogger(t),
		sessionStore:     createTestSessionStore(t, time.Hour),
		apiKeyStore:      &apiKeyStore{db: newTestDB(t, filepath.Join(t.TempDir(), "ak.db"))},
		webuiAdminGroups: newGroupSet("condor-admins"),
	}}
	rec := &fakeAuditRecorder{}
	env.h.SetAuditRecorder(rec)
	return env, rec, env.session("carol", "condor-admins")
}

func TestAuditAPIKeyCreateAndRevoke(t *testing.T) {
	env, rec, sid := apiKeyAuditEnv(t)

	w := httptest.NewRecorder()
	env.h.handleAdminCreateAPIKey(w, env.request(http.MethodPost, "/api/v1/admin/api-keys", sid,
		map[string]any{"name": "scraper", "scopes": []string{"metrics"}}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", w.Code, w.Body.String())
	}
	var created adminAPIKeyCreateResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	e := rec.one(t, audit.AppAPIKeyCreated)
	checkEvent(t, e, audit.OutcomeSuccess, "carol", "carol", created.APIKey.KeyID)
	if e.Details["Name"] != "scraper" {
		t.Errorf("Details = %v", e.Details)
	}

	// Somebody else's key is refused, and the refusal is recorded.
	w = httptest.NewRecorder()
	other := env.session("mallory", "condor-admins")
	env.h.handleAdminDeleteAPIKey(w, env.request(http.MethodDelete, "/api/v1/admin/api-keys/"+created.APIKey.KeyID, other, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("delete by another admin = %d", w.Code)
	}
	w = httptest.NewRecorder()
	env.h.handleAdminDeleteAPIKey(w, env.request(http.MethodDelete, "/api/v1/admin/api-keys/"+created.APIKey.KeyID, sid, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", w.Code, w.Body.String())
	}
	revoked := rec.ofType(audit.AppAPIKeyRevoked)
	if len(revoked) != 2 {
		t.Fatalf("%d revoke events, want 2", len(revoked))
	}
	checkEvent(t, revoked[0], audit.OutcomeFailure, "mallory", "", created.APIKey.KeyID)
	checkEvent(t, revoked[1], audit.OutcomeSuccess, "carol", "carol", created.APIKey.KeyID)

	rec.assertNoSecrets(t, created.Key, sid, other)
}

func TestAuditAPIKeyUseIsRecordedOncePerInterval(t *testing.T) {
	h := authTestHandler(t)
	rec := &fakeAuditRecorder{}
	h.SetAuditRecorder(rec)
	minted, err := apikey.Mint()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.apiKeyStore.Insert(context.Background(),
		minted.KeyID, minted.SecretHash, "bot", "alice", []string{"metrics"}, nil, false); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := h.authenticateAPIKey(requestWithBearer(t, minted.Full), minted.Full); err != nil {
			t.Fatalf("authenticateAPIKey: %v", err)
		}
	}
	e := rec.one(t, audit.AppAPIKeyUsed)
	checkEvent(t, e, audit.OutcomeSuccess, "alice", "alice", minted.KeyID)
	rec.assertNoSecrets(t, minted.Full)
}

func TestAuditSSHLoginConsent(t *testing.T) {
	for _, action := range []string{"approve", "deny"} {
		t.Run(action, func(t *testing.T) {
			f := newSSHConsentFixture(t)
			rec := &fakeAuditRecorder{}
			f.h.SetAuditRecorder(rec)
			userCode := f.startLogin(t, "work")
			v := f.view(t, "alice", userCode)
			resp := f.post(t, "alice", sshConsentDecision{
				UserCode: userCode, Action: action, ApprovalToken: v.ApprovalToken,
			})
			if resp.Code != http.StatusOK {
				t.Fatalf("%s = %d: %s", action, resp.Code, resp.Body.String())
			}
			want := audit.OutcomeSuccess
			if action == "deny" {
				want = audit.OutcomeDenied
			}
			e := rec.one(t, audit.AppConsent)
			checkEvent(t, e, want, "alice", "alice", sshGatewayClientID)
			if e.Details["Flow"] != consentSSHLogin {
				t.Errorf("Flow = %v", e.Details["Flow"])
			}
			rec.assertNoSecrets(t, userCode, v.ApprovalToken)
		})
	}
}

func TestAuditStaleConsentFormIsRefused(t *testing.T) {
	h := &Handler{logger: testLogger(t)}
	rec := &fakeAuditRecorder{}
	h.SetAuditRecorder(rec)
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp/oauth2/consent", nil)
	for range 3 {
		h.refuseStaleConsent(httptest.NewRecorder(), r, "alice", "authorization consent")
	}
	// A refusal a caller can repeat is recorded once a minute.
	e := rec.one(t, audit.AppConsent)
	checkEvent(t, e, audit.OutcomeFailure, "alice", "alice", "")
	if e.Reason != consentStaleForm || e.Details["Flow"] != consentAuthorize {
		t.Errorf("Reason = %q, Details = %v", e.Reason, e.Details)
	}
}

func TestAuditThrottle(t *testing.T) {
	var th auditThrottle
	now := time.Now()
	if !th.allow("k", time.Minute, now) {
		t.Fatal("first refused")
	}
	if th.allow("k", time.Minute, now.Add(30*time.Second)) {
		t.Error("second within the interval allowed")
	}
	if !th.allow("other", time.Minute, now) {
		t.Error("another key refused")
	}
	if !th.allow("k", time.Minute, now.Add(time.Minute)) {
		t.Error("refused after the interval")
	}
	for i := range auditThrottleMax + 10 {
		th.allow(string(rune(i))+"x", time.Hour, now)
	}
	if len(th.until) > auditThrottleMax {
		t.Errorf("throttle holds %d keys, more than %d", len(th.until), auditThrottleMax)
	}
}
