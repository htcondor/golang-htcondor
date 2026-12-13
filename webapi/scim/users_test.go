package scim

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// env is a SCIM handler over fake sources.
type env struct {
	t      *testing.T
	schedd *fakeSchedd
	mirror *fakeMirror
	place  *fakePlacement
	clock  *fakeClock
	audit  *recordingAudit
	caller *Caller
	h      *Handler
	dir    *APDirectory
	reads  []string
}

type envOpts struct {
	mirror       bool
	placement    bool
	assignOsUser func(ctx context.Context, user string) (string, error)
}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	e := &env{
		t:      t,
		schedd: newFakeSchedd(),
		clock:  &fakeClock{now: time.Unix(1_800_000_000, 0)},
		audit:  &recordingAudit{},
		caller: &Caller{Holder: "root@ap.example", Credential: "apikey:k1", Read: true, Write: true, Constraint: true},
	}
	cfg := APDirectoryConfig{Records: e.schedd, Domain: testDomain, Now: e.clock.Now, AssignOsUser: o.assignOsUser}
	if o.mirror {
		e.mirror = &fakeMirror{schedd: e.schedd}
		e.mirror.setHeartbeat(1, 2, true)
		cfg.Mirror = e.mirror
	}
	if o.placement {
		e.place = newFakePlacement()
		cfg.Placement = e.place
	}
	e.dir = NewAPDirectory(cfg)
	e.dir.b.onRead = func(s string) { e.reads = append(e.reads, s) }
	e.h = NewHandler(Config{
		Directory: e.dir, Authorizer: authFunc(func(*http.Request) (*Caller, *Error) {
			if e.caller == nil {
				return nil, errorf(http.StatusUnauthorized, "", "no credential")
			}
			c := *e.caller
			return &c, nil
		}),
		BasePath: "/scim/v2", BaseURL: "https://ap.example.edu/scim/v2", Audit: e.audit,
	})
	return e
}

// primeMirror lets the directory see the mirror's heartbeat advance, which
// is what makes it fresh: one sight, then the next number a second later.
func (e *env) primeMirror() {
	e.t.Helper()
	ctx := e.t.Context()
	e.dir.b.observeHeartbeat(ctx)
	e.mirror.setHeartbeat(e.mirror.seq+1, e.mirror.lag, true)
	e.clock.advance(time.Second)
	e.dir.b.observeHeartbeat(ctx)
}

type authFunc func(*http.Request) (*Caller, *Error)

func (f authFunc) Authorize(r *http.Request) (*Caller, *Error) { return f(r) }

type resp struct {
	code   int
	header http.Header
	body   map[string]any
	raw    string
}

func (e *env) do(method, path, body string, hdr ...string) resp {
	e.t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequestWithContext(e.t.Context(), method, "https://ap.example.edu/scim/v2"+path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/scim+json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out.body); err != nil {
			e.t.Fatalf("%s %s: body is not JSON: %v\n%s", method, path, err, rec.Body.String())
		}
	}
	return out
}

func (e *env) must(r resp, code int) resp {
	e.t.Helper()
	if r.code != code {
		e.t.Fatalf("status %d, want %d: %s", r.code, code, r.raw)
	}
	return r
}

func ext(body map[string]any) map[string]any {
	m, _ := body[SchemaUserExtension].(map[string]any)
	return m
}

func TestUserMappingFromRecords(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.schedd.addOwner(t, `[User = "alice@ap.example"; Enabled = 0; DisableReason = "Account review"; ScimExternalId = "comanage:1234"]`)
	e.schedd.addOwner(t, `[User = "bob@ap.example"]`)
	e.schedd.addOwner(t, `[User = "carol@other.example"]`)
	e.schedd.addOwner(t, `[User = "dave@ap.example"; Enabled = true]`)

	a := e.must(e.do("GET", "/Users/alice", ""), 200).body
	if a["id"] != "alice" || a["userName"] != "alice" || a["active"] != false || a["externalId"] != "comanage:1234" {
		t.Errorf("alice = %v", a)
	}
	if ext(a)["disableReason"] != "Account review" {
		t.Errorf("disableReason = %v", ext(a))
	}
	meta := a["meta"].(map[string]any)
	if meta["location"] != "https://ap.example.edu/scim/v2/Users/alice" || meta["resourceType"] != "User" || meta["version"] == "" {
		t.Errorf("meta = %v", meta)
	}
	if _, ok := a["groups"]; ok {
		t.Error("groups served without a placementd")
	}
	// An absent Enabled is enabled.
	if b := e.must(e.do("GET", "/Users/bob", ""), 200).body; b["active"] != true {
		t.Errorf("bob active = %v", b["active"])
	}
	// Another domain's records are not served.
	e.must(e.do("GET", "/Users/carol", ""), 404)
	// ids are exact, though ClassAd == is not.
	e.must(e.do("GET", "/Users/ALICE", ""), 404)

	list := e.must(e.do("GET", "/Users", ""), 200).body
	if list["totalResults"] != float64(3) {
		t.Fatalf("list = %v", list)
	}
	ids := []string{}
	for _, r := range list["Resources"].([]any) {
		ids = append(ids, r.(map[string]any)["id"].(string))
	}
	if strings.Join(ids, ",") != "alice,bob,dave" {
		t.Errorf("ids = %v, want sorted alice,bob,dave", ids)
	}
}

// The lifecycle: POST, condor_qusers -disable seen by GET, PATCH active,
// DELETE then 404, POST takes the user back.
func TestUserLifecycle(t *testing.T) { //nolint:gocyclo // one story, told in order
	e := newEnv(t, envOpts{})
	created := e.must(e.do("POST", "/Users", `{"schemas":["`+SchemaUser+`"],"userName":"alice","externalId":"comanage:1","name":{"givenName":"A"}}`), 201)
	if created.header.Get("Location") != "https://ap.example.edu/scim/v2/Users/alice" {
		t.Errorf("Location = %q", created.header.Get("Location"))
	}
	if created.header.Get("ETag") != created.body["meta"].(map[string]any)["version"] {
		t.Error("the ETag header and meta.version differ")
	}
	rec := e.schedd.owner("alice@ap.example")
	if rec == nil || !recordEnabled(rec) {
		t.Fatalf("record = %v", rec)
	}
	if v, _ := rec.EvaluateAttrString(AttrExternalID); v != "comanage:1" {
		t.Errorf("_htc_ScimExternalId = %q", v)
	}
	if ev := e.audit.last(); ev.Type != audit.AppSCIMUser || ev.Details["Op"] != "create" || ev.Target != "alice" ||
		ev.Actor != "root@ap.example" || ev.Subject != "apikey:k1" || ev.Outcome != audit.OutcomeSuccess {
		t.Errorf("audit = %+v", ev)
	}

	// A second POST is a uniqueness conflict.
	r := e.must(e.do("POST", "/Users", `{"userName":"alice"}`), 409)
	if r.body["scimType"] != ScimTypeUniqueness || r.body["status"] != "409" {
		t.Errorf("409 body = %v", r.body)
	}

	// condor_qusers -disable, seen at once by an authoritative GET.
	e.schedd.disable("alice@ap.example", "Account review")
	g := e.must(e.do("GET", "/Users/alice", ""), 200).body
	if g["active"] != false || ext(g)["disableReason"] != "Account review" {
		t.Errorf("after qusers -disable: %v", g)
	}
	e.schedd.enable("alice@ap.example")
	if g := e.must(e.do("GET", "/Users/alice", ""), 200).body; g["active"] != true || ext(g) != nil {
		t.Errorf("after qusers -enable: %v", g)
	}

	// PATCH active false with a reason; condor_qusers sees it at once.
	p := e.must(e.do("PATCH", "/Users/alice", `{"schemas":["`+SchemaPatchOp+`"],"Operations":[
		{"op":"replace","path":"active","value":false},
		{"op":"replace","path":"`+SchemaUserExtension+`:disableReason","value":"Ticket 5678"}]}`), 200)
	if p.body["active"] != false || ext(p.body)["disableReason"] != "Ticket 5678" {
		t.Errorf("PATCH answer = %v", p.body)
	}
	rec = e.schedd.owner("alice@ap.example")
	if recordEnabled(rec) {
		t.Error("the record is still enabled")
	}
	if v, _ := rec.EvaluateAttrString("DisableReason"); v != "Ticket 5678" {
		t.Errorf("DisableReason = %q", v)
	}
	if ev := e.audit.last(); ev.Details["Op"] != "deactivate" || ev.Details["DisableReason"] != "Ticket 5678" {
		t.Errorf("audit = %+v", ev)
	}
	// An edit that leaves active alone keeps the reason.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","value":{"externalId":"comanage:2"}}]}`), 200)
	rec = e.schedd.owner("alice@ap.example")
	if v, _ := rec.EvaluateAttrString("DisableReason"); v != "Ticket 5678" {
		t.Errorf("DisableReason after an unrelated edit = %q", v)
	}
	// Azure-style: op in capitals, a string boolean, no path.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"Replace","value":{"active":"True"}}]}`), 200)
	if !recordEnabled(e.schedd.owner("alice@ap.example")) {
		t.Error("PATCH active True did not enable")
	}
	if ev := e.audit.last(); ev.Details["Op"] != "activate" {
		t.Errorf("audit op = %v", ev.Details["Op"])
	}

	// DELETE: disabled, marked, and 404 from then on.
	e.must(e.do("DELETE", "/Users/alice", ""), 204)
	rec = e.schedd.owner("alice@ap.example")
	if rec == nil || recordEnabled(rec) || !recordFlag(rec, AttrDeleted) {
		t.Fatalf("deleted record = %v", rec)
	}
	if v, _ := rec.EvaluateAttrString("DisableReason"); v != reasonDeleted {
		t.Errorf("DisableReason = %q", v)
	}
	e.must(e.do("GET", "/Users/alice", ""), 404)
	if l := e.must(e.do("GET", "/Users", ""), 200).body; l["totalResults"] != float64(0) {
		t.Errorf("a deleted user is listed: %v", l)
	}
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"active","value":true}]}`), 404)

	// POST takes it back: marker cleared, request's values applied.
	back := e.must(e.do("POST", "/Users", `{"userName":"alice","externalId":"comanage:3"}`), 201).body
	if back["active"] != true || back["externalId"] != "comanage:3" {
		t.Errorf("taken back = %v", back)
	}
	rec = e.schedd.owner("alice@ap.example")
	if recordFlag(rec, AttrDeleted) || !recordEnabled(rec) {
		t.Errorf("record after retake = %v", rec)
	}
	if ev := e.audit.last(); ev.Details["Op"] != "retake" {
		t.Errorf("audit op = %v", ev.Details["Op"])
	}
}

func TestUserPutAndMutability(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.schedd.addOwner(t, `[User = "alice@ap.example"; ScimExternalId = "x"]`)
	r := e.must(e.do("PUT", "/Users/alice", `{"userName":"alice","active":false}`), 200).body
	if r["active"] != false || r["externalId"] != nil {
		t.Errorf("PUT answer = %v", r)
	}
	if ext(r)["disableReason"] != reasonDisabled {
		t.Errorf("a disabled user got no default reason: %v", ext(r))
	}
	for body, typ := range map[string]string{
		`{"userName":"bob"}`:              ScimTypeMutability,
		`{"userName":"alice","id":"bob"}`: ScimTypeMutability,
		`{"active":true}`:                 ScimTypeInvalidValue,
		`{"active":"maybe"}`:              ScimTypeInvalidValue,
		`{"externalId":3}`:                ScimTypeInvalidValue,
		`{"externalId":"a\\b"}`:           ScimTypeInvalidValue,
		`not json`:                        ScimTypeInvalidSyntax,
	} {
		got := e.must(e.do("PUT", "/Users/alice", body), 400).body
		if got["scimType"] != typ {
			t.Errorf("PUT %s: scimType %v, want %s", body, got["scimType"], typ)
		}
	}
	for body, typ := range map[string]string{
		`{"Operations":[{"op":"replace","path":"userName","value":"bob"}]}`:     ScimTypeMutability,
		`{"Operations":[{"op":"add","path":"groups","value":[{"value":"g"}]}]}`: ScimTypeMutability,
		`{"Operations":[{"op":"replace","path":"nonsense","value":1}]}`:         ScimTypeInvalidPath,
		`{"Operations":[{"op":"remove"}]}`:                                      ScimTypeNoTarget,
		`{"Operations":[{"op":"move","path":"active"}]}`:                        ScimTypeInvalidSyntax,
		`{"Operations":[]}`: ScimTypeInvalidSyntax,
		`{"schemas":["urn:x"],"Operations":[{"op":"replace","path":"active","value":true}]}`: ScimTypeInvalidSyntax,
	} {
		got := e.must(e.do("PATCH", "/Users/alice", body), 400).body
		if got["scimType"] != typ {
			t.Errorf("PATCH %s: scimType %v, want %s", body, got["scimType"], typ)
		}
	}
	// Removing a disabled user's reason clears it; active is required and
	// cannot be removed.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"`+SchemaUserExtension+`:disableReason","value":"r"}]}`), 200)
	r2 := e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"remove","path":"`+SchemaUserExtension+`:disableReason"}]}`), 200).body
	if r2["active"] != false || ext(r2) != nil {
		t.Errorf("after removing the reason: %v", r2)
	}
	if r2 := e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"remove","path":"active"}]}`), 400).body; r2["scimType"] != ScimTypeInvalidValue {
		t.Errorf("removing active: %v", r2)
	}
	// Attributes the subset does not keep are accepted and dropped.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"name.givenName","value":"A"},{"op":"add","path":"emails","value":[{"value":"a@b"}]}]}`), 200)
	// Invalid names are refused at creation.
	for _, n := range []string{"", "-x", ".x", "a b", "a@b", strings.Repeat("a", 129)} {
		got := e.must(e.do("POST", "/Users", `{"userName":`+jsonString(n)+`}`), 400).body
		if got["scimType"] != ScimTypeInvalidValue {
			t.Errorf("POST userName %q: %v", n, got)
		}
	}
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestConditionalUserWrites(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.schedd.addOwner(t, `[User = "alice@ap.example"]`)
	g := e.must(e.do("GET", "/Users/alice", ""), 200)
	etag := g.header.Get("ETag")

	// If-None-Match with the current ETag: 304.
	e.must(e.do("GET", "/Users/alice", "", "If-None-Match", etag), 304)

	// A stale If-Match: 412 with the current ETag, audited as refused.
	e.schedd.disable("alice@ap.example", "someone else")
	r := e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"externalId","value":"x"}]}`, "If-Match", etag), 412)
	cur := e.must(e.do("GET", "/Users/alice", ""), 200).header.Get("ETag")
	if r.header.Get("ETag") != cur || cur == etag {
		t.Errorf("412 ETag %q, current %q, stale %q", r.header.Get("ETag"), cur, etag)
	}
	if ev := e.audit.last(); ev.Outcome != audit.OutcomeDenied || !strings.HasPrefix(ev.Reason, "412") {
		t.Errorf("refused write audit = %+v", ev)
	}
	if v, _ := e.schedd.owner("alice@ap.example").EvaluateAttrString(AttrExternalID); v != "" {
		t.Error("a write with a stale If-Match was applied")
	}
	// A weak ETag never matches If-Match.
	e.must(e.do("PUT", "/Users/alice", `{"userName":"alice"}`, "If-Match", "W/"+cur), 412)
	// The current one writes, and the answer's ETag is that of the next
	// authoritative GET.
	w := e.must(e.do("PUT", "/Users/alice", `{"userName":"alice","externalId":"y"}`, "If-Match", cur), 200)
	next := e.must(e.do("GET", "/Users/alice", "", "Cache-Control", "no-cache"), 200)
	if w.header.Get("ETag") != next.header.Get("ETag") {
		t.Errorf("write ETag %s, next GET %s", w.header.Get("ETag"), next.header.Get("ETag"))
	}
	// DELETE honours If-Match too.
	e.must(e.do("DELETE", "/Users/alice", "", "If-Match", cur), 412)
	e.must(e.do("DELETE", "/Users/alice", "", "If-Match", next.header.Get("ETag")), 204)
}

func TestPagingAndTooMany(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.h.maxResults = 3
	for _, n := range []string{"e", "a", "d", "c", "b"} {
		e.schedd.addOwner(t, `[User = "`+n+`@ap.example"]`)
	}
	r := e.must(e.do("GET", "/Users", ""), 400).body
	if r["scimType"] != ScimTypeTooMany {
		t.Errorf("unpaged list = %v", r)
	}
	p := e.must(e.do("GET", "/Users?startIndex=2&count=2", ""), 200).body
	if p["totalResults"] != float64(5) || p["startIndex"] != float64(2) || p["itemsPerPage"] != float64(2) {
		t.Fatalf("page = %v", p)
	}
	rs := p["Resources"].([]any)
	if rs[0].(map[string]any)["id"] != "b" || rs[1].(map[string]any)["id"] != "c" {
		t.Errorf("page holds %v", rs)
	}
	// A count over maxResults is clamped.
	if p := e.must(e.do("GET", "/Users?count=50", ""), 200).body; p["itemsPerPage"] != float64(3) {
		t.Errorf("clamped page = %v", p)
	}
	if p := e.must(e.do("GET", "/Users?count=0", ""), 200).body; p["itemsPerPage"] != float64(0) || p["totalResults"] != float64(5) {
		t.Errorf("count=0 page = %v", p)
	}
	e.must(e.do("GET", "/Users?count=x", ""), 400)
	// A filter narrows below the cap.
	if p := e.must(e.do("GET", `/Users?filter=userName+sw+%22a%22`, ""), 200).body; p["totalResults"] != float64(1) {
		t.Errorf("filtered = %v", p)
	}
}

func TestUnsupportedEndpoints(t *testing.T) {
	e := newEnv(t, envOpts{})
	for _, p := range []string{"/Bulk", "/Me", "/.search", "/Users/.search"} {
		e.must(e.do("POST", p, `{}`), 501)
	}
	e.must(e.do("GET", "/Nope", ""), 404)
	e.must(e.do("PUT", "/Users", `{}`), 405)
	// Groups without a placementd.
	e.must(e.do("GET", "/Groups", ""), 404)
}

func TestAuthorizationOutcomes(t *testing.T) {
	e := newEnv(t, envOpts{mirror: true})
	e.schedd.addOwner(t, `[User = "alice@ap.example"]`)
	e.mirror.sync()

	e.caller = nil
	r := e.must(e.do("GET", "/Users", ""), 401)
	if r.header.Get("WWW-Authenticate") == "" {
		t.Error("401 without WWW-Authenticate")
	}

	e.caller = &Caller{Holder: "h", Credential: "c", Read: true}
	e.must(e.do("GET", "/Users/alice", ""), 200)
	e.must(e.do("POST", "/Users", `{"userName":"bob"}`), 403)
	e.must(e.do("DELETE", "/Users/alice", ""), 403)
	if e.schedd.commands != 0 {
		t.Fatalf("a read-only credential reached %d schedd commands", e.schedd.commands)
	}
	// constraint needs the administrator check on this request.
	e.must(e.do("GET", "/Users?constraint=true", ""), 403)
	e.caller.Constraint = true
	e.must(e.do("GET", "/Users?constraint=true", ""), 200)

	e.caller = &Caller{Holder: "h", Credential: "c"}
	e.must(e.do("GET", "/Users", ""), 403)
	e.must(e.do("GET", "/ServiceProviderConfig", ""), 403)
}

// Protected accounts are refused every write, and the refusal is audited;
// reads still work.
func TestProtectedAccountsAndRefusalAudit(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.h.protected = ProtectedAccounts{Domain: testDomain, Names: []string{"root", "condor"}, Globs: []string{"svc-*"}}.Check
	e.schedd.addOwner(t, `[User = "condor@ap.example"]`)
	e.must(e.do("GET", "/Users/condor", ""), 200)
	for _, req := range []struct{ method, path, body string }{
		{"POST", "/Users", `{"userName":"root"}`},
		{"POST", "/Users", `{"userName":"svc-backup"}`},
		{"PATCH", "/Users/condor", `{"Operations":[{"op":"replace","path":"active","value":false}]}`},
		{"PUT", "/Users/condor", `{"userName":"condor","active":false}`},
		{"DELETE", "/Users/condor", ""},
	} {
		before := len(e.audit.events)
		r := e.must(e.do(req.method, req.path, req.body), 403).body
		if !strings.Contains(r["detail"].(string), "protected") {
			t.Errorf("%s %s: %v", req.method, req.path, r)
		}
		if len(e.audit.events) != before+1 || e.audit.last().Outcome != "denied" || e.audit.last().Details["Op"] != "refused" {
			t.Errorf("%s %s: refusal not audited: %+v", req.method, req.path, e.audit.last())
		}
	}
	if e.schedd.commands != 0 || !recordEnabled(e.schedd.owner("condor@ap.example")) {
		t.Fatal("a protected account was changed")
	}
	// A refused write for any other reason is audited too.
	before := len(e.audit.events)
	e.must(e.do("POST", "/Users", `not json`), 400)
	if len(e.audit.events) != before+1 || e.audit.last().Outcome != "failure" {
		t.Errorf("a malformed write was not audited: %+v", e.audit.last())
	}
	e.caller.Write = false
	before = len(e.audit.events)
	e.must(e.do("DELETE", "/Users/alice", ""), 403)
	if len(e.audit.events) != before+1 {
		t.Error("a write from a read-only credential was not audited")
	}
}

// Records written before the _htc_ prefix carry ScimExternalId and
// ScimDeleted. They are read under those names until the next release, and
// the first write that sets externalId or the deleted marker moves them to
// the prefixed names.
func TestUsersReadPrePrefixAttributes(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.schedd.addOwner(t, `[User = "old@ap.example"; ScimExternalId = "legacy:1"]`)
	e.schedd.addOwner(t, `[User = "gone@ap.example"; Enabled = 0; ScimDeleted = true]`)
	e.schedd.addOwner(t, `[User = "back@ap.example"; ScimDeleted = true; _htc_ScimDeleted = false]`)

	u := e.must(e.do("GET", "/Users/old", ""), 200).body
	if u["externalId"] != "legacy:1" {
		t.Errorf("externalId from ScimExternalId = %v", u["externalId"])
	}
	l := e.must(e.do("GET", `/Users?filter=externalId+eq+%22legacy:1%22`, ""), 200).body
	if l["totalResults"] != float64(1) {
		t.Errorf("filter on the old name matched %v", l["totalResults"])
	}
	e.must(e.do("GET", "/Users/gone", ""), 404)
	// The prefixed name wins where both are present.
	e.must(e.do("GET", "/Users/back", ""), 200)

	e.must(e.do("PATCH", "/Users/old", `{"Operations":[{"op":"replace","path":"externalId","value":"new:2"}]}`), 200)
	rec := e.schedd.owner("old@ap.example")
	if v, _ := rec.EvaluateAttrString(AttrExternalID); v != "new:2" {
		t.Errorf("%s = %q", AttrExternalID, v)
	}
	if _, ok := rec.Lookup(legacyAttrExternalID); ok {
		t.Errorf("the write left %s behind", legacyAttrExternalID)
	}
	// A POST takes back the user deleted under the old name, removing it.
	e.must(e.do("POST", "/Users", `{"userName":"gone"}`), 201)
	rec = e.schedd.owner("gone@ap.example")
	if _, ok := rec.Lookup(legacyAttrDeleted); ok {
		t.Errorf("the retake left %s behind", legacyAttrDeleted)
	}
	e.must(e.do("DELETE", "/Users/old", ""), 204)
	rec = e.schedd.owner("old@ap.example")
	if !recordFlag(rec, AttrDeleted) {
		t.Errorf("DELETE did not set %s: %v", AttrDeleted, rec)
	}
}
