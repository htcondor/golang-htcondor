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
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
)

// noCommands is a login node with no batch system: every command is
// missing, so the probes report the host alone.
type noCommands struct{}

func (noCommands) LookPath(name string) (string, error) { return "", errors.New(name + ": not found") }
func (noCommands) Run(context.Context, string, ...string) ([]byte, []byte, error) {
	return nil, nil, errors.New("no commands")
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The real agent against the real server: it enrolls, its user approves
// it through the API, it holds the cluster and answers the probe its
// user asks for.
func TestSiteAgentRealAgent(t *testing.T) {
	f := newSiteAgentFixture(t, func(c *SiteAgentConfig) { c.ClaimWait = time.Second })
	f.server.oauth2Provider.UpdateIssuer(f.ts.URL)

	server, err := agent.NormalizeServer(f.ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	var logs, out lockedBuffer
	cfg := agent.Config{
		Server:     server,
		Store:      &agent.CredStore{Path: filepath.Join(t.TempDir(), "credentials.json")},
		HTTPClient: f.ts.Client(),
		Prober: &agent.Prober{
			Runner:    noCommands{},
			LookupEnv: func(string) (string, bool) { return "", false },
			ReadFile:  func(string) ([]byte, error) { return nil, os.ErrNotExist },
			Hostname:  func() (string, error) { return "login03.anvil.rcac.purdue.edu", nil },
			UserName:  func() string { return "x-alice" },
			Version:   "1.0.0",
		},
		StateDir: t.TempDir(),
		Logger:   slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Out:      &out,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	// The person: wait for the agent's code, read what it reports, and
	// approve it.
	approved := make(chan error, 1)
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
				approved <- err
				return
			}
			status, body := f.asUser(t, "alice", http.MethodGet, siteagent.PathEnrollments+"/"+code, nil)
			if status != http.StatusOK || !bytes.Contains(body, []byte(`"host":"login03.anvil.rcac.purdue.edu"`)) ||
				!bytes.Contains(body, []byte(`"suggested_cluster":"anvil"`)) {
				approved <- errors.New("the enrollment read as: " + string(body))
				return
			}
			status, body = f.asUser(t, "alice", http.MethodPost, siteagent.PathEnrollments+"/"+code,
				siteagent.EnrollmentDecision{Action: "approve"})
			if status != http.StatusOK {
				approved <- errors.New("approve: " + string(body))
				return
			}
			approved <- nil
			return
		}
	}()

	res, err := agent.Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("enroll: %v\nlog:\n%s", err, logs.String())
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	if res.Cluster != "anvil" || res.Owner != "alice" {
		t.Fatalf("enrolled as %+v", res)
	}

	runDone := make(chan error, 1)
	runCtx, stopRun := context.WithCancel(ctx)
	go func() { runDone <- agent.Run(runCtx, cfg, res.SessionID) }()

	// The enrollment's probe report reached the server.
	c, err := f.server.siteAgents().get(ctx, "alice", "anvil")
	if err != nil || c == nil || c.ProbeReport == "" || c.AgentHost != "login03.anvil.rcac.purdue.edu" {
		t.Fatalf("cluster after enrollment: %+v %v", c, err)
	}

	// A probe the user asks for is claimed and answered.
	if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathClusters+"/anvil/probe", struct{}{}); status != http.StatusAccepted {
		t.Fatalf("queue probe: %d %s", status, body)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var state string
		_ = f.server.db.QueryRowContext(ctx,
			`SELECT state FROM site_agent_tasks WHERE cluster_id = ? ORDER BY created_at DESC LIMIT 1`, c.ID).Scan(&state)
		if state == siteTaskDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the probe task is %q after 30s\nlog:\n%s", state, logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	stopRun()
	select {
	case err := <-runDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop")
	}
	if bytes.Contains([]byte(logs.String()), []byte("eyJ")) {
		t.Fatal("the agent logged something token-shaped")
	}
}

// An agent authenticates with its own token, never through
// createAuthenticatedContext, and was counted as nobody. It acts for
// the owner of the cluster it serves.
func TestASiteAgentRequestIsCountedUnderItsOwner(t *testing.T) {
	f := newSiteAgentFixtureWith(t, nil, func(c *Config) { c.RESTStatsEnabled = true }, httptest.NewUnstartedServer(nil))
	t.Cleanup(f.server.StopUsageStats)
	f.enrollAs(t, "alice", "c1", "usage-count-session")

	snap := f.server.restStats.Snapshot()
	want := "POST " + siteagent.PathAgentSession
	for k := range snap {
		if k.Name != want {
			continue
		}
		if ownerFromActor(k.User) != "alice" {
			t.Errorf("user = %q, want alice's identity", k.User)
		}
		if k.Client != restClientOAuthPrefix+siteagent.ClientID {
			t.Errorf("client = %q, want %q", k.Client, restClientOAuthPrefix+siteagent.ClientID)
		}
		return
	}
	t.Fatalf("no %q series; store holds %+v", want, snap)
}
