package scim

import (
	"net/http"
	"strings"
	"testing"
)

// Three members, one down: a write answers 503 naming it and the others
// keep it; a retry once it is back succeeds; aps shows each member.
func TestMultiAPWritesAndReads(t *testing.T) {
	scheds := map[string]*fakeSchedd{"ap1": newFakeSchedd(), "ap2": newFakeSchedd(), "ap3": newFakeSchedd()}
	dir := NewMultiAPDirectory(MultiAPConfig{
		Domain: testDomain,
		Members: func() []Member {
			var out []Member
			for _, n := range []string{"ap1", "ap2", "ap3"} {
				out = append(out, Member{Name: n, Records: scheds[n]})
			}
			return out
		},
	})
	e := &env{t: t, audit: &recordingAudit{}, caller: &Caller{Holder: "root", Credential: "apikey:k", Read: true, Write: true, Constraint: true}}
	e.h = NewHandler(Config{Directory: dir, BasePath: "/scim/v2", BaseURL: "https://ap.example.edu/scim/v2", Audit: e.audit,
		Authorizer: authFunc(func(*http.Request) (*Caller, *Error) { c := *e.caller; return &c, nil })})

	scheds["ap3"].down = true
	r := e.must(e.do("POST", "/Users", `{"userName":"alice"}`), 503)
	if !strings.Contains(r.body["detail"].(string), "ap3") || strings.Contains(r.body["detail"].(string), "ap1,") {
		t.Errorf("503 detail = %v", r.body["detail"])
	}
	if ev := e.audit.last(); ev.Details["APs"] == nil || ev.Outcome == "success" {
		t.Errorf("partial write audit = %+v", ev)
	}
	for _, n := range []string{"ap1", "ap2"} {
		if scheds[n].owner("alice@ap.example") == nil {
			t.Errorf("%s did not keep the write", n)
		}
	}
	// Reads go on with the members that answer.
	g := e.must(e.do("GET", "/Users/alice", ""), 200).body
	if aps := ext(g)["aps"].([]any); len(aps) != 2 {
		t.Errorf("aps with ap3 down = %v", aps)
	}

	// ap3 back: PATCH sets the state on every member, creating the record
	// ap3 never got.
	scheds["ap3"].down = false
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"active","value":false}]}`), 200)
	for n, s := range scheds {
		if rec := s.owner("alice@ap.example"); rec == nil || recordEnabled(rec) {
			t.Errorf("%s after the retry: %v", n, rec)
		}
	}

	// Disabled on one member only: active is true (enabled on any), and
	// aps shows which.
	scheds["ap1"].enable("alice@ap.example")
	g = e.must(e.do("GET", "/Users/alice", ""), 200).body
	if g["active"] != true {
		t.Errorf("enabled on ap1 only: active = %v", g["active"])
	}
	aps := ext(g)["aps"].([]any)
	if len(aps) != 3 || aps[0].(map[string]any)["name"] != "ap1" || aps[0].(map[string]any)["active"] != true ||
		aps[1].(map[string]any)["active"] != false {
		t.Errorf("aps = %v", aps)
	}
	// A filter is evaluated on the merged representation.
	if l := e.must(e.do("GET", "/Users?filter=active+eq+false", ""), 200).body; l["totalResults"] != float64(0) {
		t.Errorf("active eq false matched a user enabled on ap1: %v", l)
	}
	if l := e.must(e.do("GET", "/Users?filter=active+eq+true", ""), 200).body; l["totalResults"] != float64(1) {
		t.Errorf("active eq true = %v", l)
	}
	// DELETE reaches every member.
	e.must(e.do("DELETE", "/Users/alice", ""), 204)
	for n, s := range scheds {
		if rec := s.owner("alice@ap.example"); !recordFlag(rec, AttrDeleted) {
			t.Errorf("%s not deleted", n)
		}
	}
	e.must(e.do("GET", "/Users/alice", ""), 404)
	// Every member down: 503.
	for _, s := range scheds {
		s.down = true
	}
	e.must(e.do("GET", "/Users/alice", ""), 503)
	e.must(e.do("GET", "/Groups", ""), 404)
}

// A member that cannot be reached (absent, untrusted) keeps a write from
// reporting success; reads go on without it. More members than SCIM
// addresses is an error, not a silent cut.
func TestMultiAPUnreachableMembersAndCap(t *testing.T) {
	up := newFakeSchedd()
	members := []Member{{Name: "ap1", Records: up}, {Name: "ap2", Unavailable: "untrusted"}}
	dir := NewMultiAPDirectory(MultiAPConfig{Domain: testDomain, Members: func() []Member { return members }})
	e := &env{t: t, audit: &recordingAudit{}, caller: &Caller{Holder: "root", Credential: "apikey:k", Read: true, Write: true}}
	e.h = NewHandler(Config{Directory: dir, BasePath: "/scim/v2", Audit: e.audit,
		Authorizer: authFunc(func(*http.Request) (*Caller, *Error) { c := *e.caller; return &c, nil })})
	r := e.must(e.do("POST", "/Users", `{"userName":"alice"}`), 503)
	if d := r.body["detail"].(string); !strings.Contains(d, "ap2") || !strings.Contains(d, "untrusted") {
		t.Errorf("503 detail = %q", d)
	}
	if up.owner("alice@ap.example") == nil {
		t.Error("the reachable member did not keep the write")
	}
	if ev := e.audit.last(); ev.Details["APs"].(map[string]any)["ap2"] == "ok" {
		t.Errorf("audit says the unreachable member applied it: %+v", ev.Details)
	}
	e.must(e.do("GET", "/Users/alice", ""), 200)

	members = nil
	for i := range maxMembers + 1 {
		members = append(members, Member{Name: "ap" + itoa(i), Records: newFakeSchedd()})
	}
	e.must(e.do("GET", "/Users", ""), 500)
	e.must(e.do("POST", "/Users", `{"userName":"bob"}`), 500)
}
