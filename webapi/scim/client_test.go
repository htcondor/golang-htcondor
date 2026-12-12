package scim

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/scim/scimclient"
)

// The client package against the handler.
func TestScimClient(t *testing.T) {
	e := newEnv(t, envOpts{mirror: true})
	e.h.baseURL = ""
	for _, n := range []string{"alice", "bob", "carol"} {
		e.schedd.addOwner(t, `[User = "`+n+`@ap.example"; ScimExternalId = "ext-`+n+`"]`)
	}
	e.mirror.sync()
	e.primeMirror()
	mux := http.NewServeMux()
	mux.Handle("/scim/v2/", e.h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &scimclient.Client{BaseURL: srv.URL + "/scim/v2", Token: "t"}

	u, err := c.GetUser(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != "alice" || !u.Active || u.ExternalID != "ext-alice" || u.Age < 0 || u.Version == "" {
		t.Errorf("GetUser = %+v", u)
	}
	c.NoCache = true
	if u, _ := c.GetUser(t.Context(), "alice"); u.Age != -1 {
		t.Errorf("a no-cache read carried Age %d", u.Age)
	}
	if _, err := c.GetUser(t.Context(), "nobody"); !scimclient.IsNotFound(err) {
		t.Errorf("missing user: %v", err)
	}
	us, err := c.FindUsers(t.Context(), `externalId eq "ext-bob"`)
	if err != nil || len(us) != 1 || us[0].ID != "bob" {
		t.Fatalf("FindUsers = %+v, %v", us, err)
	}
	all, err := c.FindUsers(t.Context(), "")
	if err != nil || len(all) != 3 {
		t.Fatalf("FindUsers all = %d, %v", len(all), err)
	}
	off, err := c.SetActive(t.Context(), "bob", false, "review", u.Version)
	if err == nil {
		t.Fatalf("SetActive with alice's version succeeded on bob: %+v", off)
	}
	var se *scimclient.Error
	if !strings.Contains(err.Error(), "412") {
		t.Errorf("err = %v (%T)", err, se)
	}
	off, err = c.SetActive(t.Context(), "bob", false, "review", "")
	if err != nil || off.Active || off.DisableReason != "review" {
		t.Fatalf("SetActive = %+v, %v", off, err)
	}
	if rec := e.schedd.owner("bob@ap.example"); recordEnabled(rec) {
		t.Error("the schedd record is still enabled")
	}
}
