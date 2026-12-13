package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
	"github.com/htcondor/golang-htcondor/webapi/vscode"
)

// The fake schedd ignores FetchMyJobs, as a real one does for a
// connection it authenticates as a queue superuser. These reads must be
// confined by their constraint, so they hold against it.

func TestDashboardWalkIsConfinedByItsConstraint(t *testing.T) {
	f := twoOwnerScheddServer(t)
	now := time.Now().Unix()
	for _, j := range []struct {
		cluster int
		owner   string
	}{{3, "alice"}, {4, "bob"}} {
		ad := fakeschedd.JobAd(j.cluster, 0, j.owner, 1)
		ad.InsertAttr("QDate", now)
		f.schedd.AddJobs(ad)
	}

	total := func(path string, auth func(*http.Request)) int {
		t.Helper()
		w := f.do(t, http.MethodGet, path, "", auth)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d: %s", path, w.Code, w.Body.String())
		}
		var resp DashboardResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return resp.JobsTotal
	}
	submitters := func(path string, auth func(*http.Request)) []string {
		t.Helper()
		w := f.do(t, http.MethodGet, path, "", auth)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d: %s", path, w.Code, w.Body.String())
		}
		var resp DashboardActivityResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		var got []string
		for _, j := range resp.Activity.RecentlySubmitted {
			got = append(got, j.Owner)
		}
		slices.Sort(got)
		return got
	}

	for _, who := range []string{"alice", "bob"} {
		session := f.session(t, who)
		if got := total("/api/v1/dashboard", session); got != 2 {
			t.Errorf("%s's dashboard counted %d jobs, want their own 2", who, got)
		}
		if _, constraint := f.schedd.JobQueries(); !strings.Contains(constraint, `Owner == "`+who+`"`) {
			t.Errorf("%s's dashboard walk sent constraint %q, want it confined to Owner == %q", who, constraint, who)
		}
		if got := submitters("/api/v1/dashboard/activity", session); !slices.Equal(got, []string{who}) {
			t.Errorf("%s's recently submitted list holds owners %v, want only [%s]", who, got, who)
		}
	}

	// An administrator who asks for everyone's still gets everyone's.
	root := f.bearer(t, "root")
	if got := total("/api/v1/dashboard?owned_by_me=false", root); got != 4 {
		t.Errorf("admin pool-wide dashboard counted %d jobs, want all 4", got)
	}
	if got := submitters("/api/v1/dashboard/activity?owned_by_me=false", root); !slices.Equal(got, []string{"alice", "bob"}) {
		t.Errorf("admin pool-wide recently submitted holds owners %v, want both", got)
	}
}

func TestSSHGatewayDiagnoseIsConfinedToTheCaller(t *testing.T) {
	f := twoOwnerScheddServer(t)
	held := func(cluster int, owner, reason string) {
		ad := fakeschedd.JobAd(cluster, 0, owner, 5)
		ad.InsertAttrString("HoldReason", reason)
		ad.InsertAttr("HoldReasonCode", int64(1))
		f.schedd.AddJobs(ad)
	}
	held(5, "alice", "alice's own hold")
	held(6, "bob", "bob's private hold")

	h := f.s.Handler
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	actx, err := h.sshGatewayCredential(ctx, "alice", sshGatewayScopes)
	if err != nil {
		t.Fatalf("sshGatewayCredential: %v", err)
	}

	own := h.sshGatewayDiagnose(actx, jobssh.Key{Owner: "alice", Cluster: 5}, nil)
	if own == nil || !strings.Contains(own.Error(), "alice's own hold") {
		t.Errorf("alice's held job: explanation %v, want her hold reason", own)
	}
	if _, constraint := f.schedd.JobQueries(); !strings.Contains(constraint, `Owner == "alice"`) {
		t.Errorf("diagnose sent constraint %q, want it confined to Owner == \"alice\"", constraint)
	}

	other := h.sshGatewayDiagnose(actx, jobssh.Key{Owner: "alice", Cluster: 6}, nil)
	if other != nil && strings.Contains(other.Error(), "bob's private hold") {
		t.Errorf("alice's connect to bob's job explained with bob's hold reason: %v", other)
	}
	if other == nil || !strings.Contains(other.Error(), "no longer in the queue") {
		t.Errorf("alice's connect to bob's job: explanation %v, want the not-in-queue answer a job she cannot see gets", other)
	}
}

func TestAppLookupIsConfinedToTheCaller(t *testing.T) {
	f := twoOwnerScheddServer(t)
	app := func(cluster int, owner, id string) {
		ad := fakeschedd.JobAd(cluster, 0, owner, 2)
		ad.InsertAttrString(vscode.AppAttr, vscode.AppAttrValue)
		ad.InsertAttrString("JobBatchName", vscode.BatchName(id))
		f.schedd.AddJobs(ad)
	}
	app(300, "alice", "a1")
	app(302, "bob", "b1")
	alice := f.bearer(t, "alice")

	if w := f.do(t, http.MethodGet, "/api/v1/apps/a1", "", alice); w.Code != http.StatusOK {
		t.Errorf("alice GET her own app: status %d: %s", w.Code, w.Body.String())
	}
	if _, constraint := f.schedd.JobQueries(); !strings.Contains(constraint, `Owner == "alice"`) {
		t.Errorf("app lookup sent constraint %q, want it confined to Owner == \"alice\"", constraint)
	}
	if w := f.do(t, http.MethodGet, "/api/v1/apps/b1", "", alice); w.Code != http.StatusNotFound {
		t.Errorf("alice GET bob's app: status %d, want 404: %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodDelete, "/api/v1/apps/b1", "", alice); w.Code != http.StatusNotFound {
		t.Errorf("alice DELETE bob's app: status %d, want 404: %s", w.Code, w.Body.String())
	}
	if acted := f.schedd.ActedOn(); len(acted) != 0 {
		t.Errorf("alice's delete of bob's app acted on %v", acted)
	}
}
