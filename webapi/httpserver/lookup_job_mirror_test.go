package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

// TestLookupJobPrefersTheMirror: a job lookup by id is answered from the
// mirror -- its queue, then its history -- without asking the schedd.
// The fake schedd here answers no job query, so a lookup that reaches it
// fails: the mirror's jobs come back, and a job the mirror does not hold
// is still taken to the schedd rather than reported missing.
func TestLookupJobPrefersTheMirror(t *testing.T) {
	signingKey := writeSigningKey(t)
	cfg := tokenPoolConfig(filepath.Dir(signingKey))
	schedd := newFakeReadSchedd(t, cfg)

	ad := func(cluster, status int, cmd string) string {
		return fmt.Sprintf("ClusterId = %d\nProcId = 0\nOwner = \"alice\"\nUser = %q\nJobStatus = %d\nJobUniverse = 5\nCmd = %q\nQDate = %d\nEnteredHistoryTime = %d",
			cluster, localAlice, status, cmd, time.Now().Unix()-3600, time.Now().Unix()-60)
	}
	mirror := newFakeMirrorAds(t, cfg,
		[]string{ad(20, 2, "/home/alice/queued.sh")},
		[]string{ad(21, 4, "/home/alice/finished.sh")})

	server, err := NewServer(Config{
		ListenAddr:      "127.0.0.1:0",
		ScheddName:      "fake-schedd",
		ScheddAddr:      schedd.addr,
		ClientConfig:    cfg,
		HTCondorConfig:  cfg,
		SigningKeyPath:  signingKey,
		TrustDomain:     mirrorAuthzTrustDomain,
		UIDDomain:       mirrorAuthzTrustDomain,
		SessionTTL:      time.Hour,
		OAuth2DBPath:    filepath.Join(t.TempDir(), "oauth2.db"),
		Collector:       htcondor.NewCollector(testnet.HangUpSinful(t)),
		DBMirrorAddress: mirror.addr,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	server.setupRoutes()
	sid, _, err := server.sessionStore.Create("alice")
	if err != nil {
		t.Fatalf("session create: %v", err)
	}
	forJob := func(t *testing.T, id string) (int, UtilizationForJob) {
		t.Helper()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/utilization/for-job/"+id, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		var out UtilizationForJob
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decoding: %v (%s)", err, rec.Body.String())
			}
		}
		return rec.Code, out
	}

	for _, c := range []struct{ id, exe string }{
		{"20.0", "queued.sh"},   // the mirror's queue
		{"21.0", "finished.sh"}, // the mirror's history
	} {
		code, got := forJob(t, c.id)
		if code != http.StatusOK || got.Executable != c.exe {
			t.Errorf("%s: status %d, executable %q; want 200 and %q from the mirror", c.id, code, got.Executable, c.exe)
		}
	}
	// Not in the mirror: taken to the schedd (which here cannot answer),
	// not reported as not found.
	if code, _ := forJob(t, "22.0"); code == http.StatusNotFound || code == http.StatusOK {
		t.Errorf("22.0: status %d; want the schedd's failure, not a mirror-only answer", code)
	}
}
