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
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// credentialJob is a job asking for a credential over its idtoken input.
func credentialJob(levels ...string) siteagent.JobDescription {
	d := simpleJob([]byte("echo hi\n"))
	tok := []byte("first.token.here\n")
	d.Inputs = append(d.Inputs, siteagent.InputFile{Name: "idtoken", Size: int64(len(tok)), SHA256: sha(tok), Mode: 0o600})
	d.Credential = &siteagent.CredentialRequest{Name: "idtoken", Levels: levels}
	return d
}

// credentialFixture mints job IDTOKENs with scopes, for groups.
func credentialFixture(t *testing.T, groups string, scopes ...string) *siteAgentFixture {
	t.Helper()
	return newSiteAgentFixtureWith(t, nil, func(c *Config) {
		c.JobIDTokenScopes = scopes
		c.JobIDTokenGroups = groups
	}, nil)
}

// exchange asks for generation gen of job key's credential, as the
// agent does, with extra form values over the usual ones.
func (a *manualAgent) exchange(t *testing.T, key string, gen int, extra url.Values) (int, map[string]any) {
	t.Helper()
	v := url.Values{
		"grant_type":         {siteagent.GrantTypeTokenExchange},
		"client_id":          {siteagent.ClientID},
		"subject_token":      {siteagent.CredentialSubject(key, gen)},
		"subject_token_type": {siteagent.SiteJobTokenType},
		"actor_token":        {a.access},
		"actor_token_type":   {siteagent.TokenTypeAccessToken},
		"session_id":         {a.session},
	}
	for k, vs := range extra {
		v[k] = vs
	}
	return a.f.form(t, "/oauth2/token", v)
}

// errText is an error answer's text: an OAuth error's description, or
// the server's message.
func answerText(body map[string]any) string {
	if s, ok := body["error_description"].(string); ok {
		return s
	}
	s, _ := body["message"].(string)
	return s
}

func exchangedClaims(t *testing.T, token any) jwt.MapClaims {
	t.Helper()
	s, _ := token.(string)
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(s, claims); err != nil {
		t.Fatalf("token %q: %v", s, err)
	}
	return claims
}

// queuedCredentialJob is alice's job-key-001 on anvil, asking for a
// credential with levels, created and its submit claimed.
func queuedCredentialJob(t *testing.T, f *siteAgentFixture, levels ...string) *manualAgent {
	t.Helper()
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	if status, body := f.asUser(t, "alice", http.MethodPut, siteagent.JobPath("anvil", "job-key-001"), credentialJob(levels...)); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "not queued or running") {
		t.Fatalf("before the submit is claimed: %d %v", status, body)
	}
	a.claimOne(t, siteagent.TaskJobSubmit)
	return a
}

// A job granted a credential gets one by token exchange while it is
// submitted, queued or running: an IDTOKEN for its owner with the
// levels granted, never a refresh token, a few at a time.
func TestSiteJobCredentialExchanged(t *testing.T) {
	f := credentialFixture(t, "*", "READ", "WRITE", "ADVERTISE_STARTD")
	a := queuedCredentialJob(t, f, "READ", "ADVERTISE_STARTD")

	status, body := a.exchange(t, "job-key-001", 1, nil)
	if status != http.StatusOK {
		t.Fatalf("exchange: %d %v", status, body)
	}
	if body["issued_token_type"] != siteagent.TokenTypeJWT || body["token_type"] != "N_A" ||
		body["scope"] != "condor:/READ condor:/ADVERTISE_STARTD" || body["refresh_token"] != nil {
		t.Errorf("response %v", body)
	}
	if in, _ := body["expires_in"].(float64); time.Duration(in)*time.Second < siteJobCredentialLifetime-time.Minute ||
		time.Duration(in)*time.Second > siteJobCredentialLifetime {
		t.Errorf("expires_in %v", body["expires_in"])
	}
	claims := exchangedClaims(t, body["access_token"])
	if claims["sub"] != "alice@d" || claims["scope"] != "condor:/READ condor:/ADVERTISE_STARTD" {
		t.Errorf("claims %v", claims)
	}
	// The agent's view names the file, so a restarted agent keeps it.
	if status, raw := f.asAgent(t, a.access, http.MethodGet, siteagent.PathAgentJobs, nil); status != http.StatusOK ||
		!strings.Contains(string(raw), `"credential":"idtoken"`) {
		t.Errorf("agent jobs: %d %s", status, raw)
	}

	// Narrowed on request; never widened.
	if status, body := a.exchange(t, "job-key-001", 1, url.Values{"scope": {"condor:/READ"}}); status != http.StatusOK ||
		exchangedClaims(t, body["access_token"])["scope"] != "condor:/READ" {
		t.Errorf("narrowed: %d %v", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, url.Values{"scope": {"condor:/WRITE"}}); status != http.StatusBadRequest ||
		body["error"] != "invalid_scope" {
		t.Errorf("widened: %d %v", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusOK {
		t.Errorf("third: %d %v", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusTooManyRequests {
		t.Errorf("past the burst: %d %v", status, body)
	}
}

// What a token is refused for: anything but the current generation of a
// job granted one on the actor's own cluster, by the agent holding the
// lease, with its own token.
func TestSiteJobCredentialRefusals(t *testing.T) {
	f := credentialFixture(t, "*", "READ", "ADVERTISE_STARTD")
	a := queuedCredentialJob(t, f, "READ", "ADVERTISE_STARTD")
	plain := simpleJob([]byte("echo plain\n"))
	if status, body := f.asUser(t, "alice", http.MethodPut, siteagent.JobPath("anvil", "job-key-002"), plain); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	bob := f.enrollAs(t, "bob", "frontera", sessionB)
	for _, c := range []struct {
		name   string
		agent  *manualAgent
		key    string
		gen    int
		extra  url.Values
		status int
		want   string
	}{
		{"another generation", a, "job-key-001", 2, nil, http.StatusBadRequest, "not the job's current one"},
		{"no such job", a, "job-key-999", 1, nil, http.StatusBadRequest, "no such job"},
		{"no credential granted", a, "job-key-002", 1, nil, http.StatusBadRequest, "granted no credential"},
		{"another owner's agent", bob, "job-key-001", 1, nil, http.StatusBadRequest, "no such job"},
		{"not a subject", a, "job-key-001", 1, url.Values{"subject_token": {"job-key-001"}}, http.StatusBadRequest, "<job key>.<generation>"},
		{"another client", a, "job-key-001", 1, url.Values{"client_id": {"someone-else"}}, http.StatusUnauthorized, "site agent's client"},
		{"no actor", a, "job-key-001", 1, url.Values{"actor_token": {""}}, http.StatusBadRequest, "actor_token"},
		{"a bad actor", a, "job-key-001", 1, url.Values{"actor_token": {"not-a-token"}}, http.StatusUnauthorized, "not valid"},
		{"another token type", a, "job-key-001", 1, url.Values{"requested_token_type": {siteagent.TokenTypeAccessToken}},
			http.StatusBadRequest, "JWT"},
		{"no lease", a, "job-key-001", 1, url.Values{"session_id": {"another-session"}}, http.StatusConflict, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, body := c.agent.exchange(t, c.key, c.gen, c.extra)
			if status != c.status || !strings.Contains(answerText(body), c.want) {
				t.Errorf("%d %v, want %d %q", status, body, c.status, c.want)
			}
		})
	}
}

// A grant lapses while the GAHP has not asked after the job for
// siteJobGAHPLease, and holds again once it asks; it ends with the job.
func TestSiteJobCredentialFollowsTheGAHP(t *testing.T) {
	f := credentialFixture(t, "*", "READ", "ADVERTISE_STARTD")
	a := queuedCredentialJob(t, f, "READ", "ADVERTISE_STARTD")
	old := dbTime(time.Now().Add(-siteJobGAHPLease - time.Minute))
	if _, err := f.server.db.ExecContext(t.Context(), `UPDATE site_jobs SET gahp_seen_at = ?, created_at = ?`, old, old); err != nil {
		t.Fatal(err)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "has not asked after this job") {
		t.Fatalf("lapsed: %d %v", status, body)
	}
	// Reading the job, as a page or a script does, is not the GAHP
	// asking.
	if status, body := f.asUser(t, "alice", http.MethodGet, siteagent.JobPath("anvil", "job-key-001"), nil); status != http.StatusOK {
		t.Fatalf("get: %d %s", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest {
		t.Fatalf("after a read: %d %v", status, body)
	}
	// The GAHP's bulk status query is how it asks.
	if status, body := f.asUser(t, "alice", http.MethodPost, siteagent.PathClusterJobsStatus,
		siteagent.JobsStatusRequest{IDs: []string{siteagent.JobID("anvil", "job-key-001")}}); status != http.StatusOK {
		t.Fatalf("status: %d %s", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusOK {
		t.Fatalf("after the GAHP asked: %d %v", status, body)
	}
	if status, body := f.asUser(t, "alice", http.MethodDelete, siteagent.JobPath("anvil", "job-key-001"), nil); status >= 300 {
		t.Fatalf("cancel: %d %s", status, body)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "not queued or running") {
		t.Errorf("after the cancel: %d %v", status, body)
	}
}

// The operator's settings now bound a grant made earlier: levels no
// longer granted are dropped, and with none left, or the feature off,
// nothing is issued.
func TestSiteJobCredentialFollowsTheSettings(t *testing.T) {
	f := credentialFixture(t, "*", "READ", "ADVERTISE_STARTD")
	a := queuedCredentialJob(t, f, "READ", "ADVERTISE_STARTD")
	f.server.jobIDTokenScopes = []string{"READ"}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusOK ||
		exchangedClaims(t, body["access_token"])["scope"] != "condor:/READ" {
		t.Errorf("narrowed: %d %v", status, body)
	}
	f.server.jobIDTokenScopes = []string{"WRITE"}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "no longer grants") {
		t.Errorf("none left: %d %v", status, body)
	}
	f.server.jobIDTokenScopes = nil
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "no longer mints") {
		t.Errorf("off: %d %v", status, body)
	}
}

// A job whose credential cannot be granted is not created.
func TestSiteJobCredentialRefusedAtCreation(t *testing.T) {
	for _, c := range []struct {
		name, groups string
		scopes       []string
		levels       []string
		condor       bool
		status       int
		want         string
	}{
		{"a level not granted", "*", []string{"READ"}, []string{"READ", "ADVERTISE_STARTD"}, false, http.StatusForbidden,
			"ADVERTISE_STARTD is not one this access point grants"},
		{"the feature off", "*", nil, []string{"READ"}, false, http.StatusForbidden, "disabled"},
		{"outside the groups", "admins", []string{"READ"}, []string{"READ"}, false, http.StatusForbidden, "not available to you"},
		{"an HTCondor pool", "*", []string{"READ"}, []string{"READ"}, true, http.StatusBadRequest, "HTCondor pool"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := credentialFixture(t, c.groups, c.scopes...)
			f.enrollAs(t, "alice", "anvil", sessionA)
			if c.condor {
				if _, err := f.server.db.ExecContext(t.Context(), `UPDATE site_clusters SET batch_system = 'htcondor'`); err != nil {
					t.Fatal(err)
				}
			}
			path := siteagent.JobPath("anvil", "job-key-001")
			status, body := f.asUser(t, "alice", http.MethodPut, path, credentialJob(c.levels...))
			if status != c.status || !strings.Contains(string(body), "The job's credential is refused") ||
				!strings.Contains(string(body), c.want) {
				t.Errorf("create: %d %s, want %d %q", status, body, c.status, c.want)
			}
			if status, _ := f.asUser(t, "alice", http.MethodGet, path, nil); status != http.StatusNotFound {
				t.Errorf("the job was created: %d", status)
			}
		})
	}
}

// The owner's groups are read again at each exchange where this
// machine can read them: an owner who has left them gets no more.
func TestSiteJobCredentialFollowsTheGroups(t *testing.T) {
	f := credentialFixture(t, "users", "READ")
	groups := &fakeGroups{groups: map[string][]string{"alice": {"users"}}}
	f.server.localIdentity = &localIdentity{groups: groups}
	a := queuedCredentialJob(t, f, "READ")
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusOK {
		t.Fatalf("a member: %d %v", status, body)
	}
	groups.groups["alice"] = []string{"other"}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "no longer among") {
		t.Errorf("after leaving: %d %v", status, body)
	}
}

// An optional credential that is refused leaves the job without one:
// it is created, its agent is not told of a credential, and none is
// issued. Asked again, the job is the one created.
func TestSiteJobOptionalCredentialRefused(t *testing.T) {
	f := credentialFixture(t, "*", "READ")
	a := f.enrollAs(t, "alice", "anvil", sessionA)
	desc := credentialJob("READ", "ADVERTISE_STARTD")
	desc.Credential.Optional = true
	path := siteagent.JobPath("anvil", "job-key-001")
	if status, body := f.asUser(t, "alice", http.MethodPut, path, desc); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	if status, body := f.asUser(t, "alice", http.MethodPut, path, desc); status != http.StatusOK {
		t.Fatalf("asked again: %d %s", status, body)
	}
	task := a.claimOne(t, siteagent.TaskJobSubmit)
	var p siteagent.JobSubmitTask
	if err := json.Unmarshal(task.Payload, &p); err != nil || p.Description.Credential != nil {
		t.Errorf("the agent's submit: %+v %v", p.Description.Credential, err)
	}
	if status, raw := f.asAgent(t, a.access, http.MethodGet, siteagent.PathAgentJobs, nil); status != http.StatusOK ||
		strings.Contains(string(raw), `"credential"`) {
		t.Errorf("agent jobs: %d %s", status, raw)
	}
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "granted no credential") {
		t.Errorf("exchange: %d %v", status, body)
	}
}

// A job asked for again, its first answer lost, is not decided again:
// a setting changed since does not turn the GAHP away from it.
func TestSiteJobCredentialAskedAgain(t *testing.T) {
	f := credentialFixture(t, "*", "READ")
	f.enrollAs(t, "alice", "anvil", sessionA)
	path := siteagent.JobPath("anvil", "job-key-001")
	if status, body := f.asUser(t, "alice", http.MethodPut, path, credentialJob("READ")); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	f.server.jobIDTokenScopes = nil
	if status, body := f.asUser(t, "alice", http.MethodPut, path, credentialJob("READ")); status != http.StatusOK {
		t.Errorf("asked again: %d %s", status, body)
	}
}

// A job found when its credential was to be decided, and gone by the
// time it is created, is not created without that decision: the GAHP
// is asked to try again.
func TestSiteJobGoneWhileCreatedAgain(t *testing.T) {
	f := credentialFixture(t, "*", "READ")
	f.enrollAs(t, "alice", "anvil", sessionA)
	store := f.server.siteAgents()
	c, err := store.get(t.Context(), "alice", "anvil")
	if err != nil || c == nil {
		t.Fatalf("cluster: %v %v", c, err)
	}
	desc := credentialJob("READ")
	_, _, err = store.createJob(t.Context(), c, "job-key-001", &siteJobCreate{desc: &desc, existing: true}, 10, 10, time.Now())
	if !errors.Is(err, errSiteJobGone) {
		t.Errorf("existing, gone: %v", err)
	}
	_, _, err = store.createJob(t.Context(), c, "job-key-001", &siteJobCreate{desc: &desc}, 10, 10, time.Now())
	if err == nil || errors.Is(err, errSiteJobGone) {
		t.Errorf("neither granted nor optional: %v", err)
	}
	if j, _ := store.clusterJob(t.Context(), c.ID, "job-key-001"); j != nil {
		t.Errorf("created: %+v", j)
	}
}

// A job credential's tokens carry the project it was granted with, for as
// long as the records let its subject carry it, and end with the
// subject's provisional access.
func TestSiteJobCredentialFollowsTheAccount(t *testing.T) {
	f := credentialFixture(t, "*", "READ")
	a := queuedCredentialJob(t, f, "READ")
	s := f.server
	if _, err := s.db.ExecContext(t.Context(), `UPDATE site_job_credentials SET project = 'lab'`); err != nil {
		t.Fatal(err)
	}
	const alice = "alice@d"
	recs := newRecordsFake()
	recs.add(t, `[User = "alice@d"]`)
	recs.add(t, `[Name = "lab"; _htc_Members = {"alice@d"}; _htc_MembersVersion = 1]`)
	s.placementOnboard.records = recs
	s.accountDirectory = AccountDirectoryRecords
	s.access.enabled = true
	s.access.provisionalGroup = DefaultProvisionalGroup
	s.access.defaultDuration = DefaultProvisionalDuration
	s.access.maxDuration = DefaultProvisionalMaxDuration
	clock := &accessClock{now: time.Now()}
	s.access.now = clock.Now
	if _, err := s.grantAccess(t.Context(), accessActor{Role: "admin"}, DefaultProvisionalGroup, alice, clock.now.Add(time.Hour), ""); err != nil {
		t.Fatal(err)
	}

	status, body := a.exchange(t, "job-key-001", 1, nil)
	if status != http.StatusOK || exchangedClaims(t, body["access_token"])["project"] != "lab" {
		t.Fatalf("a member: %d %v", status, body)
	}
	if in, _ := body["expires_in"].(float64); in <= 0 || in > time.Hour.Seconds() {
		t.Errorf("expires_in %v, want within the hour of access left", body["expires_in"])
	}
	recs.set("lab", "Enabled", "0")
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "project lab is disabled") {
		t.Errorf("a disabled project: %d %v", status, body)
	}
	recs.set("lab", "Enabled", "1")
	clock.advance(2 * time.Hour)
	if status, body := a.exchange(t, "job-key-001", 1, nil); status != http.StatusBadRequest ||
		!strings.Contains(answerText(body), "access of the job's owner has ended") {
		t.Errorf("after access ended: %d %v", status, body)
	}
}
