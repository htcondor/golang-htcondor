package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAccountBaseName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"bbockelm":                     "bbockelm",
		"BBockelm":                     "bbockelm",
		"first.last":                   "first.last",
		"first_last-2":                 "first_last-2",
		"o'brien":                      "obrien",
		"bob+htc":                      "bobhtc",
		"José":                         "jos",
		"a b\tc":                       "abc",
		"-._x.y_.-":                    "x.y",
		"名前":                           "",
		"":                             "",
		"...":                          "",
		strings.Repeat("a", 31) + ".b": strings.Repeat("a", 31),
		strings.Repeat("c", 40):        strings.Repeat("c", 32),
	} {
		if got := accountBaseName(in); got != want {
			t.Errorf("accountBaseName(%q) = %q, want %q", in, got, want)
		}
	}
}

// suggestions on the records: free in the directory, numbered past taken
// and reserved names, the prefill domain's person's own name even when it
// exists, the email's name when the identity has none.
func TestAccountSuggestionOnTheRecords(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.s.placementOnboard.prefillDomains = map[string]bool{"wisc.edu": true}
	for _, u := range []string{"bbockelm@ap.example", "alice@ap.example", "Alice2@other.example", "carol@ap.example"} {
		e.recs.add(t, `[User = "`+u+`"]`)
	}
	sg := e.s.newAccountSuggester(context.Background())
	for _, c := range []struct{ identity, email, want string }{
		{"bbockelm@wisc.edu", "", "bbockelm@ap.example"},
		{"BBockelm@wisc.edu", "", "bbockelm@ap.example"},
		{"bbockelm@gmail.com", "", "bbockelm2@ap.example"},
		{"alice@uni.example", "", "alice3@ap.example"},
		{"Dave.Smith+htc@uni.example", "", "dave.smithhtc@ap.example"},
		{"root@uni.example", "", "root2@ap.example"},
		{"root@wisc.edu", "", ""},
		{"http://cilogon.org/serverA/users/7", "carol@example.edu", "carol2@ap.example"},
		{"名前@uni.example", "erin@example.edu", "erin@ap.example"},
		{"opaque-subject", "", ""},
		{"@uni.example", "", ""},
	} {
		if got := sg.suggest(c.identity, c.email); got != c.want {
			t.Errorf("suggest(%q, %q) = %q, want %q", c.identity, c.email, got, c.want)
		}
	}
	if !sg.read || sg.names == nil {
		t.Errorf("the directory was not read: read %v names %v", sg.read, sg.names)
	}
}

// Every name up to the bound taken: nothing is suggested.
func TestAccountSuggestionGivesUp(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.recs.add(t, `[User = "zed@ap.example"]`)
	for n := 2; n <= accountSuggestionTries; n++ {
		e.recs.add(t, fmt.Sprintf(`[User = "zed%d@ap.example"]`, n))
	}
	if got := e.s.newAccountSuggester(context.Background()).suggest("zed@uni.example", ""); got != "" {
		t.Errorf("suggest with every name taken = %q", got)
	}
	e.recs.add(t, `[User = "yan@ap.example"]`)
	for n := 2; n < accountSuggestionTries; n++ {
		e.recs.add(t, fmt.Sprintf(`[User = "yan%d@ap.example"]`, n))
	}
	if got, want := e.s.newAccountSuggester(context.Background()).suggest("yan@uni.example", ""), fmt.Sprintf("yan%d@ap.example", accountSuggestionTries); got != want {
		t.Errorf("suggest with the last name free = %q, want %q", got, want)
	}
}

// The directory unreadable: the name as it is.
func TestAccountSuggestionDirectoryUnreadable(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.recs.add(t, `[User = "alice@ap.example"]`)
	e.recs.err = errors.New("schedd down")
	sg := e.s.newAccountSuggester(context.Background())
	if got := sg.suggest("alice@uni.example", ""); got != "alice@ap.example" {
		t.Errorf("suggest = %q", got)
	}
	if got := sg.suggest("root@uni.example", ""); got != "root2@ap.example" {
		t.Errorf("suggest for a reserved name = %q", got)
	}
}

func TestAccountSuggestionNeedsUIDDomain(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "")
	e.s.uidDomain = ""
	e.s.placementOnboard.prefillDomains = map[string]bool{"wisc.edu": true}
	sg := e.s.newAccountSuggester(context.Background())
	for _, id := range []string{"alice@uni.example", "bbockelm@wisc.edu"} {
		if got := sg.suggest(id, "x@example.edu"); got != "" {
			t.Errorf("suggest(%q) with no UID_DOMAIN = %q", id, got)
		}
	}
	if sg.read {
		t.Error("the directory was read with no UID_DOMAIN")
	}
}

// On the records the list's suggestion and proposal, and the approval
// form's proposal, are a free name; the list reads the directory once
// for all its requests.
func TestRecordsListSuggestsAFreeAccount(t *testing.T) {
	t.Parallel()
	e := newRecordsEnv(t, "gen%02d:1-3")
	e.recs.add(t, `[User = "alice@ap.example"]`)
	var ids []int64
	for _, d := range []string{"uni.example", "gmail.example", "other.example"} {
		ids = append(ids, e.request(t, "alice@"+d, "lab"))
	}
	before := e.recs.queryCount()
	rec := e.do(t, http.MethodGet, "/api/v1/placement/admin/requests", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var list placementAccessRequestList
	decodeBody(t, rec, &list)
	if len(list.Requests) != len(ids) {
		t.Fatalf("listed %d requests", len(list.Requests))
	}
	for _, r := range list.Requests {
		if r.SuggestedAccount != "alice2@ap.example" || r.Proposed == nil ||
			r.Proposed.Account != "alice2@ap.example" || r.Proposed.ExistingAccount {
			t.Errorf("request %s: suggested %q proposed %+v", r.Identity, r.SuggestedAccount, r.Proposed)
		}
	}
	// One directory read, then one owner-record read per proposal.
	if got := e.recs.queryCount() - before; got != 1+len(ids) {
		t.Errorf("the list read the records %d times, want %d", got, 1+len(ids))
	}

	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/placement/admin/requests/%d/proposal", ids[0]), "")
	var p recordsProposal
	decodeBody(t, rec, &p)
	if rec.Code != http.StatusOK || p.Account != "alice2@ap.example" || p.ExistingAccount {
		t.Errorf("proposal = %d %+v", rec.Code, p)
	}
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/v1/placement/admin/requests/%d", ids[0]), "")
	var one placementAccessRequestJSON
	decodeBody(t, rec, &one)
	if one.SuggestedAccount != "alice2@ap.example" {
		t.Errorf("request read by id suggests %q", one.SuggestedAccount)
	}

	// A decided request has no suggestion.
	rec = e.do(t, http.MethodPost, fmt.Sprintf("/api/v1/placement/admin/requests/%d/deny", ids[2]), `{"reason":"no"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("deny = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(t, http.MethodGet, "/api/v1/placement/admin/requests?status=all", "")
	list = placementAccessRequestList{}
	decodeBody(t, rec, &list)
	for _, r := range list.Requests {
		if r.Status != accessRequestPending && r.SuggestedAccount != "" {
			t.Errorf("%s request %d suggests %q", r.Status, r.ID, r.SuggestedAccount)
		}
	}

	// The directory unreadable: the list is still served, with the name
	// as it is.
	e.recs.mu.Lock()
	e.recs.err = errors.New("schedd down")
	e.recs.mu.Unlock()
	rec = e.do(t, http.MethodGet, "/api/v1/placement/admin/requests", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list with the records unreadable = %d %s", rec.Code, rec.Body.String())
	}
	list = placementAccessRequestList{}
	decodeBody(t, rec, &list)
	for _, r := range list.Requests {
		if r.SuggestedAccount != "alice@ap.example" {
			t.Errorf("request %s with the records unreadable: suggested %q", r.Identity, r.SuggestedAccount)
		}
	}
}

func (f *recordsFake) queryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries
}
