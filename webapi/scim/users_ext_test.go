package scim

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

func extList(u map[string]any, attr string) []string {
	var out []string
	l, _ := ext(u)[attr].([]any)
	for _, v := range l {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

// The account attributes go onto the owner record under their _htc_ names
// and come back in the extension.
func TestUserAccountAttributes(t *testing.T) {
	e := newEnv(t, envOpts{})
	body := `{"userName":"alice","` + SchemaUserExtension + `":{"identities":["alice@idp.example","http://cilogon.org/u/1"],` +
		`"defaultProject":"lab","levels":["read"],"osUser":"alice2"}}`
	u := e.must(e.do("POST", "/Users", body), 201).body
	rec := e.schedd.owner("alice@ap.example")
	ids, _ := htcondor.ClassAdStringList(rec, recattrs.SignInIdentities)
	if !slices.Equal(ids, []string{"alice@idp.example", "http://cilogon.org/u/1"}) {
		t.Errorf("%s = %q", recattrs.SignInIdentities, ids)
	}
	if v, _ := rec.EvaluateAttrString(recattrs.DefaultProject); v != "lab" {
		t.Errorf("%s = %q", recattrs.DefaultProject, v)
	}
	if v := recattrs.Levels(rec); !slices.Equal(v, []string{"READ"}) {
		t.Errorf("levels = %q", v)
	}
	if v, _ := rec.EvaluateAttrString("OsUser"); v != "alice2" {
		t.Errorf("OsUser = %q", v)
	}
	if got := extList(u, "identities"); len(got) != 2 {
		t.Errorf("identities = %v", got)
	}
	if ext(u)["defaultProject"] != "lab" || ext(u)["osUser"] != "alice2" || fmt.Sprint(ext(u)["levels"]) != "[READ]" {
		t.Errorf("extension = %v", ext(u))
	}
	if _, ok := ext(u)["provisional"]; ok {
		t.Errorf("a user with no provisional expiry shows provisional: %v", ext(u))
	}

	// A PUT that leaves the extension out changes none of them.
	e.must(e.do("PUT", "/Users/alice", `{"userName":"alice","active":true}`), 200)
	if got := recattrs.Identities(e.schedd.owner("alice@ap.example")); len(got) != 2 {
		t.Errorf("a PUT without the extension changed identities: %q", got)
	}

	// PATCH add extends the list; replace sets it; remove clears it.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"add","path":"`+SchemaUserExtension+`:identities","value":["third@idp.example"]}]}`), 200)
	if got := recattrs.Identities(e.schedd.owner("alice@ap.example")); !slices.Equal(got,
		[]string{"alice@idp.example", "http://cilogon.org/u/1", "third@idp.example"}) {
		t.Errorf("after add: %q", got)
	}
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"`+SchemaUserExtension+`:identities","value":["only@idp.example"]}]}`), 200)
	if got := recattrs.Identities(e.schedd.owner("alice@ap.example")); !slices.Equal(got, []string{"only@idp.example"}) {
		t.Errorf("after replace: %q", got)
	}
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"remove","path":"`+SchemaUserExtension+`:identities"}]}`), 200)
	if _, ok := e.schedd.owner("alice@ap.example").Lookup(recattrs.SignInIdentities); ok {
		t.Error("remove left the identities")
	}

	// Levels back to both removes the narrowing.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"`+SchemaUserExtension+`:levels","value":["READ","WRITE"]}]}`), 200)
	if _, ok := e.schedd.owner("alice@ap.example").Lookup(recattrs.TokenLevels); ok {
		t.Error("levels READ, WRITE left _htc_TokenLevels on the record")
	}
	// Empty levels are kept as such: the account may be minted nothing.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"`+SchemaUserExtension+`:levels","value":[]}]}`), 200)
	if v := recattrs.Levels(e.schedd.owner("alice@ap.example")); len(v) != 0 {
		t.Errorf("empty levels read back as %q", v)
	}
}

func TestUserAccountAttributesRefused(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.must(e.do("POST", "/Users", `{"userName":"alice","`+SchemaUserExtension+`":{"identities":["shared@idp.example"],"osUser":"alice"}}`), 201)
	cases := map[string]string{
		"an identity another account holds": `{"userName":"bob","` + SchemaUserExtension + `":{"identities":["shared@idp.example"]}}`,
		"a level that is not READ or WRITE": `{"userName":"bob","` + SchemaUserExtension + `":{"levels":["ADMINISTRATOR"]}}`,
		"a reserved osUser":                 `{"userName":"bob","` + SchemaUserExtension + `":{"osUser":"root"}}`,
		"an osUser that is not a name":      `{"userName":"bob","` + SchemaUserExtension + `":{"osUser":"a b"}}`,
		"pool with no pool":                 `{"userName":"bob","` + SchemaUserExtension + `":{"osUser":"pool"}}`,
		"a default project with a colon":    `{"userName":"bob","` + SchemaUserExtension + `":{"defaultProject":"access:provisional"}}`,
		"an empty identity":                 `{"userName":"bob","` + SchemaUserExtension + `":{"identities":[""]}}`,
	}
	for name, body := range cases {
		r := e.do("POST", "/Users", body)
		if r.code/100 != 4 {
			t.Errorf("%s: status %d", name, r.code)
		}
		if e.schedd.owner("bob@ap.example") != nil {
			t.Fatalf("%s: the record was created", name)
		}
	}
	if r := e.do("POST", "/Users", cases["an identity another account holds"]); r.code != 409 {
		t.Errorf("identity conflict: status %d, want 409", r.code)
	}
	// The identity check covers records in other domains too: an identity
	// maps to one account wherever it is.
	e.schedd.addOwner(t, `[User = "carol@other.example"; _htc_SignInIdentities = {"carol@idp.example"}]`)
	e.must(e.do("POST", "/Users", `{"userName":"carol","`+SchemaUserExtension+`":{"identities":["carol@idp.example"]}}`), 409)

	// osUser is set at create only.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"`+SchemaUserExtension+`:osUser","value":"other"}]}`), 400)
	e.must(e.do("PUT", "/Users/alice", `{"userName":"alice","`+SchemaUserExtension+`":{"osUser":"other"}}`), 400)
	// Repeating it is fine, as a full representation does.
	e.must(e.do("PUT", "/Users/alice", `{"userName":"alice","`+SchemaUserExtension+`":{"osUser":"alice","identities":["shared@idp.example"]}}`), 200)
	// Read-only attributes cannot be patched.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"`+SchemaUserExtension+`:provisionalExpires","value":"2030-01-01T00:00:00Z"}]}`), 400)
	// A user keeps its own identities on a rewrite.
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"add","path":"`+SchemaUserExtension+`:identities","value":"shared@idp.example"}]}`), 200)
}

// osUser "pool" takes an account from the pool's assigner.
func TestUserOsUserPool(t *testing.T) {
	var asked []string
	e := newEnv(t, envOpts{assignOsUser: func(ctx context.Context, user string, create func(context.Context, string) error, _ func(context.Context) error) (string, error) {
		asked = append(asked, user)
		return "gen0007", create(ctx, "gen0007")
	}})
	u := e.must(e.do("POST", "/Users", `{"userName":"dave","`+SchemaUserExtension+`":{"osUser":"pool"}}`), 201).body
	if ext(u)["osUser"] != "gen0007" || !slices.Equal(asked, []string{"dave@ap.example"}) {
		t.Errorf("osUser = %v, asked %v", ext(u)["osUser"], asked)
	}
	// A failed assignment creates nothing.
	e2 := newEnv(t, envOpts{assignOsUser: func(context.Context, string, func(context.Context, string) error, func(context.Context) error) (string, error) {
		return "", errorf(409, "", "the pool is exhausted")
	}})
	e2.must(e2.do("POST", "/Users", `{"userName":"erin","`+SchemaUserExtension+`":{"osUser":"pool"}}`), 409)
	if e2.schedd.owner("erin@ap.example") != nil {
		t.Error("a record was created without an account")
	}
}

// The provisional attributes come from the record and are read-only.
func TestUserProvisionalReadOnly(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.schedd.addOwner(t, `[User = "pat@ap.example"; _htc_ProvisionalExpires = 1900000000]`)
	u := e.must(e.do("GET", "/Users/pat", ""), 200).body
	if ext(u)["provisional"] != true || ext(u)["provisionalExpires"] != "2030-03-17T17:46:40Z" {
		t.Errorf("extension = %v", ext(u))
	}
	// Echoed in a PUT, they are ignored.
	e.must(e.do("PUT", "/Users/pat", `{"userName":"pat","`+SchemaUserExtension+`":{"provisional":false,"provisionalExpires":"2031-01-01T00:00:00Z"}}`), 200)
	if v, _ := e.schedd.owner("pat@ap.example").EvaluateAttrInt(recattrs.ProvisionalExpires); v != 1900000000 {
		t.Errorf("a PUT changed the provisional expiry: %d", v)
	}
}

// An explicit osUser is refused when another record runs jobs as it, or
// when the server's check refuses it; identities are stored with their
// domain lower-cased and compared that way.
func TestUserOsUserAndIdentityRules(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.schedd.addOwner(t, `[User = "victim@ap.example"; OsUser = "victim"]`)
	e.dir.checkOsUser = func(_ context.Context, os string) error {
		if os == "daemon" {
			return errorf(400, ScimTypeInvalidValue, "osUser %q is a system account", os)
		}
		return nil
	}
	e.must(e.do("POST", "/Users", `{"userName":"mallory","`+SchemaUserExtension+`":{"osUser":"victim"}}`), 409)
	e.must(e.do("POST", "/Users", `{"userName":"mallory","`+SchemaUserExtension+`":{"osUser":"daemon"}}`), 400)
	if e.schedd.owner("mallory@ap.example") != nil {
		t.Fatal("a refused osUser created the record")
	}
	e.must(e.do("POST", "/Users", `{"userName":"mallory","`+SchemaUserExtension+`":{"osUser":"mallory2","identities":["M@IDP.Example","https://CILogon.org/serverA/users/7"]}}`), 201)
	if got := recattrs.Identities(e.schedd.owner("mallory@ap.example")); !slices.Equal(got, []string{"M@idp.example", "https://cilogon.org/serverA/users/7"}) {
		t.Errorf("identities = %q", got)
	}
	e.must(e.do("POST", "/Users", `{"userName":"other","`+SchemaUserExtension+`":{"identities":["M@idp.EXAMPLE"]}}`), 409)
}

// The directory's own disable, enable or delete takes a record the
// provisional-expiry sweeper disabled away from the sweeper: its marker
// goes, so renewing provisional access never re-enables the record. A write
// that leaves the record's state alone keeps the marker.
func TestDirectoryWritesClearTheProvisionalMarker(t *testing.T) {
	marked := func(e *env) bool {
		return recattrs.Flag(e.schedd.owner("alice@ap.example"), recattrs.ProvisionalDisabled)
	}
	sweeperDisabled := func(t *testing.T) *env {
		t.Helper()
		e := newEnv(t, envOpts{})
		e.schedd.addOwner(t, `[User = "alice@ap.example"; Enabled = false; DisableReason = "Provisional access expired"; _htc_ProvisionalDisabled = true]`)
		return e
	}
	t.Run("unrelated edit keeps it", func(t *testing.T) {
		e := sweeperDisabled(t)
		e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","value":{"externalId":"x:1"}}]}`), 200)
		if !marked(e) {
			t.Error("an edit that left the state alone removed the marker")
		}
	})
	for name, ops := range map[string]string{
		"new reason": `[{"op":"replace","path":"` + SchemaUserExtension + `:disableReason","value":"Ticket 9"}]`,
		"enable":     `[{"op":"replace","path":"active","value":true}]`,
	} {
		t.Run(name, func(t *testing.T) {
			e := sweeperDisabled(t)
			e.must(e.do("PATCH", "/Users/alice", `{"Operations":`+ops+`}`), 200)
			if marked(e) {
				t.Error("the marker survived the directory's write")
			}
		})
	}
	t.Run("delete", func(t *testing.T) {
		e := sweeperDisabled(t)
		e.must(e.do("DELETE", "/Users/alice", ""), 204)
		if marked(e) {
			t.Error("the marker survived the delete")
		}
	})
	t.Run("disable", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.schedd.addOwner(t, `[User = "alice@ap.example"; _htc_ProvisionalDisabled = true]`)
		e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"active","value":false}]}`), 200)
		if marked(e) {
			t.Error("the marker survived the directory's disable")
		}
	})
}

// A record SCIM creates carries its creation metadata, shown read-only in
// the extension and as meta.created. A client cannot set it, and later
// writes -- edits, a delete and a take-back -- leave it as it was.
func TestUserCreationMetadata(t *testing.T) {
	e := newEnv(t, envOpts{})
	created := e.must(e.do("POST", "/Users", `{"userName":"alice"}`), 201).body
	rec := e.schedd.owner("alice@ap.example")
	at, by := recattrs.Created(rec)
	if at.IsZero() || by != "scim:apikey:k1" {
		t.Fatalf("creation metadata = %v %q", at, by)
	}
	if ext(created)["createdBy"] != "scim:apikey:k1" || ext(created)["created"] != at.Format(time.RFC3339) ||
		created["meta"].(map[string]any)["created"] != at.Format(time.RFC3339) {
		t.Errorf("representation = %v", created)
	}
	for _, body := range []string{
		`{"Operations":[{"op":"replace","path":"` + SchemaUserExtension + `:createdBy","value":"admin:x"}]}`,
		`{"Operations":[{"op":"replace","path":"` + SchemaUserExtension + `:created","value":"2020-01-01T00:00:00Z"}]}`,
	} {
		if r := e.must(e.do("PATCH", "/Users/alice", body), 400); !strings.Contains(r.raw, "read-only") {
			t.Errorf("PATCH of creation metadata: %s", r.raw)
		}
	}
	// A full representation echoed back, read-only attributes and all,
	// is accepted, and they are not taken from it.
	put := e.must(e.do("GET", "/Users/alice", ""), 200).body
	delete(put, "meta")
	ext(put)["createdBy"] = "admin:mallory"
	raw, _ := json.Marshal(put)
	e.must(e.do("PUT", "/Users/alice", string(raw)), 200)
	e.clock.advance(time.Hour)
	e.must(e.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"active","value":false}]}`), 200)
	e.must(e.do("DELETE", "/Users/alice", ""), 204)
	e.must(e.do("POST", "/Users", `{"userName":"alice"}`), 201)
	if at2, by2 := recattrs.Created(e.schedd.owner("alice@ap.example")); !at2.Equal(at) || by2 != by {
		t.Errorf("after edits and a take-back: %v %q, want %v %q", at2, by2, at, by)
	}
}
