// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
)

// siteAgentMainEnv makes the test binary run as the site agent
// (TestMain), for the install script to install and run.
const siteAgentMainEnv = "SITEAGENT_TEST_MAIN"

// approveNextEnrollment approves, as alice, the next agent enrollment
// f sees, naming the cluster.
func approveNextEnrollment(ctx context.Context, t *testing.T, f *siteAgentFixture, cluster string) <-chan error {
	done := make(chan error, 1)
	go func() {
		db := f.server.oauth2Provider.GetStorage().GetDB()
		for ctx.Err() == nil {
			var code string
			err := db.QueryRowContext(ctx,
				`SELECT user_code FROM oauth2_device_codes WHERE client_id = ? AND status = 'pending'`,
				siteagent.ClientID).Scan(&code)
			if errors.Is(err, sql.ErrNoRows) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if err != nil {
				done <- err
				return
			}
			status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+code,
				siteagent.EnrollmentDecision{Action: "approve", Cluster: cluster})
			if status != http.StatusOK {
				done <- errors.New("approve: " + string(body))
				return
			}
			done <- nil
			return
		}
		done <- ctx.Err()
	}()
	return done
}

// A second access point's install script, run on a login node where the
// agent already serves the first: the agent installed runs enroll, which
// leaves the running agent running and hands it the new server. This
// test is the running agent: it holds the pid file and serves in
// process, from the files the script's agent writes.
func TestSiteAgentInstallScriptAddsServer(t *testing.T) { //nolint:gocyclo // one story, step by step
	if runtime.GOOS == "windows" {
		t.Skip("the background agent needs a Unix system")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, tool := range []string{"curl", "awk", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	builds := t.TempDir()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	wrapper := "#!/bin/sh\n" + siteAgentMainEnv + "=1 exec '" + strings.ReplaceAll(self, "'", `'\''`) + "' site-agent \"$@\"\n"
	//nolint:gosec // G306: the build has to be executable
	if err := os.WriteFile(filepath.Join(builds, "htcondor-site-agent-"+platform), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	first := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.ClaimWait = time.Second })
	first.server.oauth2Provider.UpdateIssuer(first.ts.URL)
	second := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.Dir = builds; c.ClaimWait = time.Second })
	second.server.oauth2Provider.UpdateIssuer(second.ts.URL)

	// The user's home directory, as the agents on the login node see it.
	home := t.TempDir()
	stateDir := filepath.Join(home, ".local", "state", "htcondor-site-agent")
	var logs lockedBuffer
	cfg := agent.Config{
		Store: &agent.CredStore{Path: filepath.Join(home, ".config", "htcondor-site-agent", "credentials.json")},
		Prober: &agent.Prober{
			Runner:    noCommands{},
			LookupEnv: func(string) (string, bool) { return "", false },
			ReadFile:  func(string) ([]byte, error) { return nil, os.ErrNotExist },
			Hostname:  func() (string, error) { return "login03.anvil.rcac.purdue.edu", nil },
			UserName:  func() string { return "x-alice" },
			Version:   "1.0.0",
		},
		StateDir: stateDir,
		JobsDir:  filepath.Join(home, "jobs"),
		CacheDir: filepath.Join(home, "cache"),
		Logger:   slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	// The agent enrolled with the first server, running.
	firstURL, _ := agent.NormalizeServer(first.ts.URL)
	enrollCfg := cfg
	enrollCfg.Server = firstURL
	approved := approveNextEnrollment(ctx, t, first, "anvil")
	res, err := agent.Enroll(ctx, enrollCfg)
	if err != nil {
		t.Fatalf("enroll with the first server: %v\nlog:\n%s", err, logs.String())
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	d := &agent.Daemon{Dir: stateDir, Exe: self}
	lock, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	serveCtx, stopServe := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() {
		served <- agent.Serve(serveCtx, cfg, agent.ServeOptions{Sessions: map[string]string{firstURL: res.SessionID}})
	}()
	defer func() {
		stopServe()
		select {
		case <-served:
		case <-time.After(30 * time.Second):
			t.Error("the agent did not stop")
		}
	}()
	session := func(f *siteAgentFixture) string {
		c, err := f.server.siteAgents().get(ctx, "alice", "anvil")
		if err != nil || c == nil || !c.online(time.Now()) {
			return ""
		}
		return c.SessionID
	}
	deadline := time.Now().Add(30 * time.Second)
	for session(first) != res.SessionID {
		if time.Now().After(deadline) {
			t.Fatalf("the running agent did not continue its session\nlog:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The second server's install line.
	status, script := second.asUser(t, "alice", http.MethodGet, siteagent.PathInstallScript, nil)
	if status != http.StatusOK {
		t.Fatalf("install script: %d %s", status, script)
	}
	approved = approveNextEnrollment(ctx, t, second, "anvil")
	cmd := exec.CommandContext(ctx, sh) //nolint:gosec // G204: the system's sh, found on PATH
	cmd.Stdin = bytes.NewReader(script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install: %v\n%s\nlog:\n%s", err, out, logs.String())
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	secondURL, _ := agent.NormalizeServer(second.ts.URL)
	for _, want := range []string{
		"installed " + filepath.Join(home, ".local", "bin", "htcondor-site-agent"),
		"The agent running on this host (pid " + strconv.Itoa(os.Getpid()) + ") serves it too.",
		`It serves cluster "anvil" for alice at ` + secondURL,
	} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("the install said, lacking %q:\n%s\nlog:\n%s", want, out, logs.String())
		}
	}
	select {
	case err := <-served:
		t.Fatalf("the running agent stopped: %v", err)
	default:
	}
	if pid, ok := d.Running(); !ok || pid != os.Getpid() {
		t.Fatalf("the agent running is pid %d (%v), not this one", pid, ok)
	}
	if got := session(first); got != res.SessionID {
		t.Fatalf("the first server's session went from %q to %q", res.SessionID, got)
	}
	if session(second) == "" {
		t.Fatal("the second server's cluster has no session")
	}
}
