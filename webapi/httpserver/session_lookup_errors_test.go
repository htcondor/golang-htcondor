package httpserver

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/vscode"
)

// A session page polls its lookup and gives the session up on a 404.
// A schedd that could not be asked, as during a rolling restart, has not
// said the session is gone, so a failed query must not answer 404.

// unreachableScheddServer is twoOwnerScheddServer with nothing listening
// at the schedd's address: a schedd, or the network to it, that is down.
func unreachableScheddServer(t *testing.T) *twoOwnerFixture {
	t.Helper()
	f := twoOwnerScheddServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatal(err)
	}
	dead := fmt.Sprintf("<%s>", ln.Addr().String())
	_ = ln.Close()
	cfg := newTestConfig(t)
	cfg.ScheddAddr = dead
	cfg.SigningKeyPath = f.keyFile
	cfg.TrustDomain = "test.domain"
	cfg.UIDDomain = "test.domain"
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.setupRoutes()
	return &twoOwnerFixture{s: s, keyFile: f.keyFile}
}

func TestAppLookupQueryFailureIsNotNotFound(t *testing.T) {
	f := twoOwnerScheddServer(t)
	ad := fakeschedd.JobAd(300, 0, "alice", 2)
	ad.InsertAttrString(vscode.AppAttr, vscode.AppAttrValue)
	ad.InsertAttrString("JobBatchName", vscode.BatchName("a1"))
	f.schedd.AddJobs(ad)
	alice := f.bearer(t, "alice")
	if w := f.do(t, http.MethodGet, "/api/v1/apps/a1", "", alice); w.Code != http.StatusOK {
		t.Fatalf("GET with the schedd answering: status %d: %s", w.Code, w.Body.String())
	}
	// A lookup the schedd did answer, with nothing, is still 404.
	if w := f.do(t, http.MethodGet, "/api/v1/apps/nope", "", alice); w.Code != http.StatusNotFound {
		t.Errorf("GET of an app that does not exist: status %d, want 404: %s", w.Code, w.Body.String())
	}

	// Refused, as by a schedd whose READ policy excludes the caller.
	f.schedd.RefuseRead(true)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if w := f.do(t, method, "/api/v1/apps/a1", "", alice); w.Code != http.StatusBadGateway {
			t.Errorf("%s with the schedd refusing the query: status %d, want 502: %s", method, w.Code, w.Body.String())
		}
	}
	if acted := f.schedd.ActedOn(); len(acted) != 0 {
		t.Errorf("a DELETE whose lookup failed acted on %v", acted)
	}

	// Unreachable.
	down := unreachableScheddServer(t)
	alice = down.bearer(t, "alice")
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if w := down.do(t, method, "/api/v1/apps/a1", "", alice); w.Code != http.StatusBadGateway {
			t.Errorf("%s with the schedd unreachable: status %d, want 502: %s", method, w.Code, w.Body.String())
		}
	}
}

// The terminal page reads the job and the list reads the queue; neither
// may say "not found" for a query that failed.
func TestTerminalLookupQueryFailureIsNotNotFound(t *testing.T) {
	f := unreachableScheddServer(t)
	alice := f.bearer(t, "alice")

	if w := f.do(t, http.MethodGet, "/api/v1/jobs/1.0", "", alice); w.Code == http.StatusNotFound || w.Code < 500 {
		t.Errorf("job GET with the schedd query failing: status %d, want a 5xx: %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodGet, "/api/v1/interactive/terminal", "", alice); w.Code != http.StatusBadGateway {
		t.Errorf("terminal list with the schedd query failing: status %d, want 502: %s", w.Code, w.Body.String())
	}
}

// A Jupyter session is known by the registry, which a restarted process
// fills from the database. Until it has read the database, an id it does
// not have may be one of the sessions it has yet to read back.
func TestJupyterLookupBeforeAdoptionIsNotNotFound(t *testing.T) {
	stubJupyterHelper(t)
	dbPath := filepath.Join(t.TempDir(), "app.db")
	schedd := newJupyterFakeSchedd()

	first := newJupyterRestartHandler(t, dbPath, schedd)
	created := createJupyterSession(t, first)

	// The next process cannot read the stored sessions.
	second := newJupyterRestartHandler(t, dbPath, schedd)
	if _, err := second.db.ExecContext(context.Background(),
		`ALTER TABLE jupyter_sessions RENAME TO jupyter_sessions_away`); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/jupyter/instances/" + created.InstanceID
	if w := jupyterRequest(t, second, http.MethodGet, path, nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("GET before the stored sessions could be read: status %d, want 503: %s", w.Code, w.Body.String())
	}

	// Once it can, the session is there.
	if _, err := second.db.ExecContext(context.Background(),
		`ALTER TABLE jupyter_sessions_away RENAME TO jupyter_sessions`); err != nil {
		t.Fatal(err)
	}
	if w := jupyterRequest(t, second, http.MethodGet, path, nil); w.Code != http.StatusOK {
		t.Errorf("GET once the stored sessions were read: status %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := jupyterRequest(t, second, http.MethodGet, "/api/v1/jupyter/instances/nope", nil); w.Code != http.StatusNotFound {
		t.Errorf("GET of an instance that does not exist: status %d, want 404: %s", w.Code, w.Body.String())
	}
}

// The registry knows a session whose job the schedd could not be asked
// about: that is not a session that has gone.
func TestJupyterLookupQueryFailureIsNotNotFound(t *testing.T) {
	stubJupyterHelper(t)
	schedd := newJupyterFakeSchedd()
	h := newJupyterRestartHandler(t, filepath.Join(t.TempDir(), "app.db"), schedd)
	created := createJupyterSession(t, h)

	schedd.mu.Lock()
	schedd.queryErr = errFakeScheddDown
	schedd.mu.Unlock()
	path := "/api/v1/jupyter/instances/" + created.InstanceID
	if w := jupyterRequest(t, h, http.MethodGet, path, nil); w.Code != http.StatusOK {
		t.Errorf("GET with the schedd query failing: status %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := listJupyterSessions(t, h); len(got) != 1 {
		t.Errorf("list with the schedd query failing: %d sessions, want the 1 still running", len(got))
	}
}
