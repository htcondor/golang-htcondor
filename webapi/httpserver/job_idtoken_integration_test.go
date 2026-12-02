//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// An IDTOKEN minted into a job's sandbox, against a real schedd: the
// file reaches the job, and the schedd authenticates the token as the
// user it was minted for.
func TestRESTJobInputIDToken(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (forks a real HTCondor)")
	}
	if _, err := exec.LookPath("condor_master"); err != nil {
		t.Skip("condor_master not in PATH")
	}
	harness := htcondor.SetupCondorHarness(t)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons failed to start: %v", err)
	}
	collector := htcondor.NewCollector(harness.GetCollectorAddr())
	loc, err := collector.LocateDaemon(context.Background(), "Schedd", "")
	if err != nil {
		t.Fatalf("locating the schedd: %v", err)
	}
	schedd := htcondor.NewSchedd(loc.Name, loc.Address)

	server, err := NewServer(Config{
		ListenAddr:               "127.0.0.1:0",
		ScheddName:               loc.Name,
		ScheddAddr:               loc.Address,
		UserHeader:               "X-Test-User",
		UserHeaderTrustAnyUnsafe: true, // single-host test, no proxy in front
		SigningKeyPath:           harness.GetSigningKeyPath(),
		TrustDomain:              harness.GetTrustDomain(),
		UIDDomain:                harness.GetTrustDomain(),
		SpoolBufferDir:           t.TempDir(),
		OAuth2DBPath:             filepath.Join(harness.GetSpoolDir(), "oauth2.db"),
		JobIDTokenScopes:         []string{"READ", "ADVERTISE_STARTD"},
		JobIDTokenGroups:         "*",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go func() { _ = server.Start() }()
	time.Sleep(500 * time.Millisecond)
	base := "http://" + server.GetAddr()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// The job succeeds only if the token arrived, non-empty.
	cluster, _, err := schedd.SubmitRemote(ctx, `
universe = vanilla
executable = pilot.sh
transfer_executable = true
transfer_input_files = idtoken
request_memory = 64
queue
`)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	waitHeld(t, ctx, schedd, cluster, 1)

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField(jobIDTokenField,
		`{"name": "idtoken", "scopes": ["READ", "ADVERTISE_STARTD"], "lifetime": 3600}`); err != nil {
		t.Fatal(err)
	}
	fw, err := w.CreateFormFile("executable", "pilot.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("#!/bin/sh\ntest -s idtoken\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/jobs/%d.0/input/multipart", base, cluster), &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	user := currentUser(t)
	req.Header.Set("X-Test-User", user)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload returned %d: %s", resp.StatusCode, raw)
	}
	var got struct {
		IDToken struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		} `json:"htcondor_idtoken"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("response: %v: %s", err, raw)
	}
	if got.IDToken.Name != "idtoken" || strings.Join(got.IDToken.Scopes, ",") != "READ,ADVERTISE_STARTD" {
		t.Errorf("response describes %+v", got.IDToken)
	}

	waitNoneHeld(t, ctx, schedd, cluster)
	waitAnySucceeded(t, ctx, schedd, cluster)

	// The spooled copy is the one the pilot would present.
	token := findSpooledFile(t, harness.GetSpoolDir(), cluster, "idtoken")
	if strings.Contains(string(raw), token) {
		t.Fatal("the response carries the token")
	}
	secConfig, err := htcondor.NewClientSecurityConfig(ctx, token, "", 0, "CLIENT", nil)
	if err != nil {
		t.Fatal(err)
	}
	secConfig.SecurityTag = "job-idtoken-test"
	ping, err := schedd.Ping(htcondor.WithSecurityConfig(ctx, secConfig))
	if err != nil {
		t.Fatalf("the schedd refused the minted token: %v", err)
	}
	if !strings.Contains(strings.ToUpper(ping.AuthMethod), "TOKEN") {
		t.Errorf("authenticated by %s, not the token", ping.AuthMethod)
	}
	if want := user + "@" + harness.GetTrustDomain(); ping.User != want {
		t.Errorf("the schedd sees %q, want %q", ping.User, want)
	}
}

// findSpooledFile reads name out of cluster's proc 0 spool directory.
func findSpooledFile(t *testing.T, spoolDir string, cluster int, name string) string {
	t.Helper()
	marker := fmt.Sprintf("cluster%d.proc0.", cluster)
	var found string
	_ = filepath.WalkDir(spoolDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != name || !strings.Contains(path, marker) {
			return nil //nolint:nilerr // a directory we cannot read is not the one we want
		}
		found = path
		return filepath.SkipAll
	})
	if found == "" {
		t.Fatalf("no %s in the spool of cluster %d under %s", name, cluster, spoolDir)
	}
	b, err := os.ReadFile(found) //nolint:gosec // path found under the test harness's spool
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}
