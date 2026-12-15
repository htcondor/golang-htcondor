package httpserver

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/jupytertunnel"
)

// A restarted process fills its Jupyter registry from the database. Until
// it has, an id it lacks may be one of the sessions it has yet to read
// back, and every route that would say "no such instance" says "try
// again" instead.

// restartUnreadable is a second process over a database whose stored
// sessions cannot be read, retrying the read whenever asked.
func restartUnreadable(t *testing.T, dbPath string, schedd *jupyterFakeSchedd) *Handler {
	t.Helper()
	h := newJupyterRestartHandler(t, dbPath, schedd)
	h.jupyterAdopt.every = time.Nanosecond
	hideStoredSessions(t, h, true)
	return h
}

func hideStoredSessions(t *testing.T, h *Handler, hide bool) {
	t.Helper()
	q := `ALTER TABLE jupyter_sessions RENAME TO jupyter_sessions_away`
	if !hide {
		q = `ALTER TABLE jupyter_sessions_away RENAME TO jupyter_sessions`
	}
	if _, err := h.db.ExecContext(context.Background(), q); err != nil {
		t.Fatal(err)
	}
}

func TestJupyterLookupBeforeAdoptionIsNotNotFound(t *testing.T) {
	stubJupyterHelper(t)
	dbPath := filepath.Join(t.TempDir(), "app.db")
	schedd := newJupyterFakeSchedd()
	created := createJupyterSession(t, newJupyterRestartHandler(t, dbPath, schedd))

	second := restartUnreadable(t, dbPath, schedd)
	base := "/api/v1/jupyter/instances/" + created.InstanceID
	for _, path := range []string{base, base + "/events", base + "/proxy/lab", "/api/v1/jupyter/instances"} {
		if w := jupyterRequest(t, second, http.MethodGet, path, nil); w.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s before the stored sessions could be read: status %d, want 503: %s", path, w.Code, w.Body.String())
		}
	}

	// Once they can be read, the session is there.
	hideStoredSessions(t, second, false)
	if w := jupyterRequest(t, second, http.MethodGet, base, nil); w.Code != http.StatusOK {
		t.Errorf("GET once the stored sessions were read: status %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := listJupyterSessions(t, second); len(got) != 1 {
		t.Errorf("list once the stored sessions were read: %d sessions, want 1", len(got))
	}
	if w := jupyterRequest(t, second, http.MethodGet, "/api/v1/jupyter/instances/nope", nil); w.Code != http.StatusNotFound {
		t.Errorf("GET of an instance that does not exist: status %d, want 404: %s", w.Code, w.Body.String())
	}
}

// A database that stays down is not asked on every request, and is given
// up on: an unknown id is then unknown again.
func TestJupyterAdoptionRetryIsBoundedAndGivesUp(t *testing.T) {
	stubJupyterHelper(t)
	dbPath := filepath.Join(t.TempDir(), "app.db")
	schedd := newJupyterFakeSchedd()
	created := createJupyterSession(t, newJupyterRestartHandler(t, dbPath, schedd))
	path := "/api/v1/jupyter/instances/" + created.InstanceID

	second := restartUnreadable(t, dbPath, schedd)
	second.jupyterAdopt.every = time.Hour
	if w := jupyterRequest(t, second, http.MethodGet, path, nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET while the read fails: status %d, want 503", w.Code)
	}
	// Readable again, but the next try is not due: not asked again yet.
	hideStoredSessions(t, second, false)
	if w := jupyterRequest(t, second, http.MethodGet, path, nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("GET before the next try is due: status %d, want 503 (the read was retried at once)", w.Code)
	}

	third := restartUnreadable(t, dbPath, schedd)
	third.jupyterAdopt.giveUp = time.Nanosecond
	for range 2 {
		_ = jupyterRequest(t, third, http.MethodGet, path, nil)
	}
	if w := jupyterRequest(t, third, http.MethodGet, path, nil); w.Code != http.StatusNotFound {
		t.Errorf("GET after adoption gave up: status %d, want 404: %s", w.Code, w.Body.String())
	}
}

// A helper redialling a session from before the restart must be told to
// try again, not refused: a refusal makes it end the job.
func TestJupyterPendingAdoptionDefersTheHelper(t *testing.T) {
	stubJupyterHelper(t)
	dbPath := filepath.Join(t.TempDir(), "app.db")
	schedd := newJupyterFakeSchedd()
	first := newJupyterRestartHandler(t, dbPath, schedd)
	created := createJupyterSession(t, first)
	cluster := 4242
	schedd.setStatus(cluster, 2)
	helper := startJupyterTestHelper(t, created.InstanceID, schedd.token(t, cluster))
	srv1 := httptest.NewServer(http.HandlerFunc(first.handleJupyterPath))
	_ = helper.connect(t, srv1.URL)
	reg1, _ := first.getOrCreateJupyterRegistry()
	reg1.CloseInstance(created.InstanceID)
	helper.waitDisconnected(t)
	srv1.Close()

	second := restartUnreadable(t, dbPath, schedd)
	if w := jupyterRequest(t, second, http.MethodGet, "/api/v1/jupyter/instances/"+created.InstanceID, nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET: %d", w.Code)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(second.handleJupyterPath))
	defer srv2.Close()
	if _, err := helper.tryConnect(t, srv2.URL); jupytertunnel.IsRejection(err) {
		t.Errorf("the helper's dial while the stored sessions are unread was a permanent rejection (%v): the helper ends the session", err)
	}
}

// blockingSchedd parks SubmitRemote until released.
type blockingSchedd struct {
	*jupyterFakeSchedd
	entered chan struct{}
	release chan struct{}
}

func (b *blockingSchedd) SubmitRemote(ctx context.Context, f string) (int, []*classad.ClassAd, error) {
	close(b.entered)
	<-b.release
	return b.jupyterFakeSchedd.SubmitRemote(ctx, f)
}

func (b *blockingSchedd) SpoolJobFilesFromFS(ctx context.Context, p []*classad.ClassAd, f fs.FS) error {
	return b.jupyterFakeSchedd.SpoolJobFilesFromFS(ctx, p, f)
}

func (b *blockingSchedd) QueryWithOptions(ctx context.Context, c string, o *htcondor.QueryOptions) ([]*classad.ClassAd, *htcondor.PageInfo, error) {
	return b.jupyterFakeSchedd.QueryWithOptions(ctx, c, o)
}

// A retried read meets the row of a session this process is creating,
// written before its job was: that row is not one to drop.
func TestJupyterAdoptionRetryKeepsAnInFlightCreate(t *testing.T) {
	stubJupyterHelper(t)
	fake := newJupyterFakeSchedd()
	h := newJupyterRestartHandler(t, filepath.Join(t.TempDir(), "app.db"), fake)
	bs := &blockingSchedd{jupyterFakeSchedd: fake, entered: make(chan struct{}), release: make(chan struct{})}
	h.jupyterScheddOverride = bs
	if _, err := h.getOrCreateJupyterRegistry(); err != nil {
		t.Fatal(err)
	}

	done := make(chan JupyterCreateResponse)
	go func() { done <- createJupyterSession(t, h) }()
	<-bs.entered // the row exists, with no job yet

	// The read is to be retried (as after a failed first one), and a
	// concurrent request retries it.
	h.jupyterAdopt.begin()
	_ = jupyterRequest(t, h, http.MethodGet, "/api/v1/jupyter/instances", nil)

	close(bs.release)
	created := <-done
	if _, err := h.jupyterSessionStore().Get(context.Background(), created.InstanceID); err != nil {
		t.Errorf("the session created in this process lost its stored row (%v): it will not survive the next restart", err)
	}
}
