package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// queueRows is GET /api/v1/project-requests as user, each row as
// "project:identity", and the count.
func queueRows(t *testing.T, e *projectsEnv, user string, admin bool) ([]string, int) {
	t.Helper()
	rec := e.as(t, user, admin, http.MethodGet, projectRequestsPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("queue as %s = %d %s", user, rec.Code, rec.Body.String())
	}
	var body struct {
		Requests []projectRequestJSON `json:"requests"`
		Count    int                  `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, r := range body.Requests {
		out = append(out, r.Project+":"+r.Identity)
	}
	return out, body.Count
}

func queueCount(t *testing.T, e *projectsEnv, user string, admin bool) int {
	t.Helper()
	rec := e.as(t, user, admin, http.MethodGet, projectRequestsPath+"/count", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("count as %s = %d %s", user, rec.Code, rec.Body.String())
	}
	var body struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Count == nil {
		t.Fatalf("count body %s", rec.Body.String())
	}
	return *body.Count
}

// seedQueue files requests naming lab and other, one naming a project with
// no record, and one naming lab in another case.
func seedQueue(t *testing.T, e *projectsEnv) {
	t.Helper()
	e.request(t, "a@uni.example", "lab", "other")
	e.request(t, "b@uni.example", "other")
	e.request(t, "c@uni.example", "ghost")
	e.request(t, "d@uni.example", "LAB")
}

// The queue holds what the caller may approve: an administrator every
// project's, a lead their projects', a member nothing.
func TestProjectRequestQueueByRole(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	seedQueue(t, e)

	rows, n := queueRows(t, e, "root", true)
	want := []string{"lab:a@uni.example", "lab:d@uni.example", "other:a@uni.example", "other:b@uni.example"}
	if !slices.Equal(rows, want) || n != 3 {
		t.Errorf("admin's queue = %v (%d), want %v (3)", rows, n, want)
	}
	if c := queueCount(t, e, "root", true); c != 3 {
		t.Errorf("admin's count = %d", c)
	}

	rows, n = queueRows(t, e, lena, false)
	want = []string{"lab:a@uni.example", "lab:d@uni.example"}
	if !slices.Equal(rows, want) || n != 2 {
		t.Errorf("lead's queue = %v (%d), want %v (2)", rows, n, want)
	}
	if c := queueCount(t, e, lena, false); c != 2 {
		t.Errorf("lead's count = %d", c)
	}

	for _, u := range []string{mo, nia, "pat@ap.example"} {
		if rows, n := queueRows(t, e, u, false); len(rows) != 0 || n != 0 {
			t.Errorf("%s's queue = %v (%d)", u, rows, n)
		}
		if c := queueCount(t, e, u, false); c != 0 {
			t.Errorf("%s's count = %d", u, c)
		}
	}

	// Leads approve nothing without provisional access, so their queue
	// is empty; an administrator's is not.
	e.s.access.enabled = false
	if rows, n := queueRows(t, e, lena, false); len(rows) != 0 || n != 0 {
		t.Errorf("lead's queue without provisional access = %v (%d)", rows, n)
	}
	if _, n := queueRows(t, e, "root", true); n != 3 {
		t.Errorf("admin's count without provisional access = %d", n)
	}
}

// The queue reads the project records once, whatever the number of
// projects, and not at all when nothing is pending.
func TestProjectRequestQueueCost(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	for i := range 50 {
		e.recs.add(t, fmt.Sprintf(`[Name = "p%02d"]`, i))
	}
	queries := func() int {
		e.recs.mu.Lock()
		defer e.recs.mu.Unlock()
		return e.recs.queries
	}
	before := queries()
	if c := queueCount(t, e, "root", true); c != 0 {
		t.Fatalf("count = %d", c)
	}
	if got := queries() - before; got != 0 {
		t.Errorf("an empty queue read the records %d times", got)
	}
	for i := range 50 {
		e.request(t, fmt.Sprintf("u%02d@uni.example", i), fmt.Sprintf("p%02d", i))
	}
	before = queries()
	if c := queueCount(t, e, "root", true); c != 50 {
		t.Fatalf("count = %d", c)
	}
	if got := queries() - before; got != 1 {
		t.Errorf("the queue read the records %d times, want 1", got)
	}
	// The queue itself also reads the account directory once, for the
	// suggested accounts.
	before = queries()
	if rows, _ := queueRows(t, e, "root", true); len(rows) != 50 {
		t.Fatalf("queue = %d rows", len(rows))
	}
	if got := queries() - before; got != 2 {
		t.Errorf("the queue read the records %d times, want 2", got)
	}
	before = queries()
	e.as(t, "root", true, http.MethodGet, projectsPath, "")
	if got := queries() - before; got != 1 {
		t.Errorf("the list with counts read the records %d times, want 1", got)
	}
}

// The project list counts each project's pending requests on the rows
// whose requests the caller may approve.
func TestProjectsListRequestCounts(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	seedQueue(t, e)
	counts := func(user string, admin bool) map[string]int {
		rec := e.as(t, user, admin, http.MethodGet, projectsPath, "")
		var body struct {
			Projects []projectView `json:"projects"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, p := range body.Projects {
			out[p.Name] = p.PendingRequests
		}
		return out
	}
	if got := counts("root", true); got["lab"] != 2 || got["other"] != 2 {
		t.Errorf("admin's counts = %v", got)
	}
	if got := counts(lena, false); got["lab"] != 2 || len(got) != 1 {
		t.Errorf("lead's counts = %v", got)
	}
	if got := counts(mo, false); got["lab"] != 0 {
		t.Errorf("member's counts = %v", got)
	}
	e.s.access.enabled = false
	if got := counts(lena, false); got["lab"] != 0 {
		t.Errorf("lead's counts without provisional access = %v", got)
	}
}

// Projects named like the queue's path stay projects, and the queue
// stays the queue.
func TestProjectRequestQueueRouteClash(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	e.recs.add(t, `[Name = "requests"]`)
	e.recs.add(t, `[Name = "project-requests"]`)
	e.request(t, "a@uni.example", "requests")

	for _, name := range []string{"requests", "project-requests"} {
		rec := e.as(t, "root", true, http.MethodGet, projectsPath+"/"+name, "")
		var p projectView
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Name != name {
			t.Errorf("GET project %q = %d %s", name, rec.Code, rec.Body.String())
		}
	}
	rec := e.as(t, "root", true, http.MethodGet, projectsPath+"/requests/requests", "")
	var list struct {
		Requests []placementAccessRequestJSON `json:"requests"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Requests) != 1 {
		t.Errorf("project requests' own requests = %d %s", rec.Code, rec.Body.String())
	}
	if rows, n := queueRows(t, e, "root", true); !slices.Equal(rows, []string{"requests:a@uni.example"}) || n != 1 {
		t.Errorf("queue = %v (%d)", rows, n)
	}
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodGet, projectRequestsPath + "/requests", http.StatusNotFound},
		{http.MethodGet, projectRequestsPath + "/count/x", http.StatusNotFound},
		{http.MethodPost, projectRequestsPath, http.StatusMethodNotAllowed},
		{http.MethodDelete, projectRequestsPath + "/count", http.StatusMethodNotAllowed},
	} {
		if rec := e.as(t, "root", true, tc.method, tc.path, ""); rec.Code != tc.code {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.code)
		}
	}
}

// The queue and the project's request list show a lead the account an
// approval would create, free in the directory, and the lead's approval
// creates it.
func TestProjectRequestQueueSuggestsAFreeAccount(t *testing.T) {
	t.Parallel()
	e := newProjectsEnv(t)
	id := e.request(t, "lena@uni.example", "lab")
	for _, path := range []string{projectRequestsPath, projectsPath + "/lab/requests"} {
		rec := e.as(t, lena, false, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
		var body struct {
			Requests []projectRequestJSON `json:"requests"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Requests) != 1 || body.Requests[0].SuggestedAccount != "lena2@ap.example" {
			t.Errorf("%s = %+v", path, body.Requests)
		}
	}
	rec := e.as(t, lena, false, http.MethodPost, fmt.Sprintf("%s/lab/requests/%d/approve", projectsPath, id), `{}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account":"lena2@ap.example"`) {
		t.Errorf("lead approval = %d %s", rec.Code, rec.Body.String())
	}
}
