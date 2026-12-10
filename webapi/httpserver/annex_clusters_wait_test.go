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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

// newAnnexWaitFixture is a site-agent server with annexes on.
func newAnnexWaitFixture(t *testing.T, lease time.Duration) *siteAgentFixture {
	t.Helper()
	return newSiteAgentFixtureWith(t, func(c *SiteAgentConfig) {
		if lease > 0 {
			c.Lease = lease
		}
	}, func(c *Config) { c.Annex = true }, nil)
}

// enrollCluster enrolls an agent as user's cluster, without opening its
// session, and returns its access token.
func (f *siteAgentFixture) enrollCluster(t *testing.T, user, cluster, host string) string {
	t.Helper()
	deviceCode, userCode := f.startEnrollment(t, testReport(host, cluster))
	status, body := f.asUser(t, user, http.MethodPost, siteagent.PathEnrollments+"/"+userCode,
		siteagent.EnrollmentDecision{Action: "approve", Cluster: cluster})
	if status != http.StatusOK {
		t.Fatalf("approve: %d %s", status, body)
	}
	status, tok := f.token(t, deviceCode)
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, tok)
	}
	return tok["access_token"].(string)
}

// annexListing is one answer of the cluster list, and how long it took.
type annexListing struct {
	status int
	list   AnnexClusterList
	raw    string
	took   time.Duration
}

// aliceClusters asks for alice's cluster list with query, on ctx.
func (f *siteAgentFixture) aliceClusters(ctx context.Context, t *testing.T, query url.Values) annexListing {
	t.Helper()
	sid, _, err := f.server.sessionStore.Create("alice", []string{"users"})
	if err != nil {
		t.Errorf("session: %v", err)
		return annexListing{}
	}
	u := f.ts.URL + annexClustersPath
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	start := time.Now()
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		return annexListing{status: -1, raw: err.Error(), took: time.Since(start)}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	out := annexListing{status: resp.StatusCode, raw: string(raw), took: time.Since(start)}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out.list); err != nil {
			t.Errorf("decoding %s: %v", raw, err)
		}
	}
	return out
}

// aliceNow is alice's list at once, which must succeed and carry a
// version.
func (f *siteAgentFixture) aliceNow(t *testing.T) AnnexClusterList {
	t.Helper()
	got := f.aliceClusters(t.Context(), t, nil)
	if got.status != http.StatusOK || got.list.Version == "" {
		t.Fatalf("listing: %d %s", got.status, got.raw)
	}
	return got.list
}

// aliceWaits starts a long-poll for alice's list past after, and returns
// its answer's channel once the request waits.
func (f *siteAgentFixture) aliceWaits(ctx context.Context, t *testing.T, after string, wait time.Duration) <-chan annexListing {
	t.Helper()
	before := f.server.annexWake.waiting("alice")
	done := make(chan annexListing, 1)
	go func() {
		done <- f.aliceClusters(ctx, t, url.Values{"wait": {wait.String()}, "after": {after}})
	}()
	waitUntil(t, "the request to wait", func() bool { return f.server.annexWake.waiting("alice") > before })
	return done
}

// answerOf is a long-poll's answer. The bound only keeps a broken wake
// from hanging the test; each test's wait is longer.
func answerOf(t *testing.T, ch <-chan annexListing) annexListing {
	t.Helper()
	const within = 20 * time.Second
	select {
	case got := <-ch:
		return got
	case <-time.After(within):
		t.Fatalf("no answer within %s", within)
	}
	return annexListing{}
}

func clusterNamed(l AnnexClusterList, name string) *AnnexCluster {
	for i := range l.Clusters {
		if l.Clusters[i].Name == name {
			return &l.Clusters[i]
		}
	}
	return nil
}

// The list without a wait is answered at once, as it always was, now
// with its version, which is the same for the same list.
func TestAnnexClustersNoWaitIsUnchanged(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	first := f.aliceNow(t)
	if c := clusterNamed(first, "anvil"); c == nil || c.Ready {
		t.Fatalf("anvil, not yet probed: %+v", first)
	}
	if again := f.aliceNow(t); again.Version != first.Version {
		t.Errorf("the same list has two versions: %s, %s", first.Version, again.Version)
	}
	// after alone does not wait.
	got := f.aliceClusters(t.Context(), t, url.Values{"after": {first.Version}})
	if got.status != http.StatusOK || got.list.Version != first.Version {
		t.Errorf("after without wait: %d %s", got.status, got.raw)
	}
	// Nor does a wait with no after: the caller has no version yet.
	got = f.aliceClusters(t.Context(), t, url.Values{"wait": {"30s"}})
	if got.status != http.StatusOK || got.took > 10*time.Second {
		t.Errorf("wait without after: %d in %s", got.status, got.took)
	}
	if w := f.server.annexWake.waiting("alice"); w != 0 {
		t.Errorf("%d requests still wait", w)
	}
	for _, bad := range []string{"soon", "1x"} {
		if got := f.aliceClusters(t.Context(), t, url.Values{"wait": {bad}, "after": {first.Version}}); got.status != http.StatusBadRequest {
			t.Errorf("wait=%s: %d %s", bad, got.status, got.raw)
		}
	}
}

// A version other than the current one is answered at once, with the
// list as it is.
func TestAnnexClustersStaleVersionAnsweredAtOnce(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	access := f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	before := f.aliceNow(t)
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.example.edu")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	for _, after := range []string{before.Version, "not-a-version"} {
		got := f.aliceClusters(t.Context(), t, url.Values{"wait": {"60s"}, "after": {after}})
		if got.status != http.StatusOK || got.list.Version == before.Version || got.took > 10*time.Second {
			t.Errorf("after=%s: %d in %s: %s", after, got.status, got.took, got.raw)
		}
		if c := clusterNamed(got.list, "anvil"); c == nil || c.Agent == nil || !c.Agent.Online {
			t.Errorf("after=%s: anvil %+v", after, c)
		}
	}
}

// A wait with nothing new ends at its time with the same list and
// version.
func TestAnnexClustersWaitTimesOutUnchanged(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	v := f.aliceNow(t)
	got := f.aliceClusters(t.Context(), t, url.Values{"wait": {"1s"}, "after": {v.Version}})
	if got.status != http.StatusOK || got.list.Version != v.Version {
		t.Fatalf("timed out: %d %s", got.status, got.raw)
	}
	if got.took < 900*time.Millisecond {
		t.Errorf("answered after %s, before the wait ran out", got.took)
	}
	if w := f.server.annexWake.waiting("alice"); w != 0 {
		t.Errorf("%d requests still wait", w)
	}
}

// An agent opening its session wakes its owner's page, which sees it
// online.
func TestAnnexClustersWakeOnSessionOpen(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	access := f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	v := f.aliceNow(t)
	done := f.aliceWaits(t.Context(), t, v.Version, 60*time.Second)
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.example.edu")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	got := answerOf(t, done)
	if got.status != http.StatusOK || got.list.Version == v.Version {
		t.Fatalf("woken: %d %s", got.status, got.raw)
	}
	if c := clusterNamed(got.list, "anvil"); c == nil || c.Agent == nil || !c.Agent.Online {
		t.Errorf("anvil once its agent signed in: %+v", c)
	}
	// A renewal of the same session wakes no one.
	ch, stop := f.server.annexWake.wait("alice")
	defer stop()
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.example.edu")); status != http.StatusOK {
		t.Fatalf("renewal: %d %s", status, body)
	}
	select {
	case <-ch:
		t.Error("a renewal woke the page")
	default:
	}
}

// An agent's lease running out ends the wait, though no request
// carries the change.
func TestAnnexClustersWakeOnSessionLost(t *testing.T) {
	f := newAnnexWaitFixture(t, 2*time.Second)
	access := f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.example.edu")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	v := f.aliceNow(t)
	if c := clusterNamed(v, "anvil"); c == nil || c.Agent == nil || !c.Agent.Online {
		t.Fatalf("anvil with its agent: %+v", c)
	}
	got := f.aliceClusters(t.Context(), t, url.Values{"wait": {"60s"}, "after": {v.Version}})
	if got.status != http.StatusOK || got.list.Version == v.Version || got.took > 20*time.Second {
		t.Fatalf("once the lease ran out: %d in %s: %s", got.status, got.took, got.raw)
	}
	if c := clusterNamed(got.list, "anvil"); c == nil || c.Agent == nil || c.Agent.Online {
		t.Errorf("anvil once its agent's lease ran out: %+v", c)
	}
}

// A probe report wakes its owner's page, which sees the partitions.
func TestAnnexClustersWakeOnProbeReport(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	access := f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.example.edu")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	v := f.aliceNow(t)
	done := f.aliceWaits(t.Context(), t, v.Version, 60*time.Second)
	report := siteagent.ProbeReport{
		GeneratedAt: time.Now(),
		Platform:    testReport("login03.anvil.example.edu", "").Platform,
		Probes:      map[string]siteagent.ProbeResult{"batch.slurm": {OK: true, Data: json.RawMessage(anvilProbe)}},
	}
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentProbe, report); status != http.StatusNoContent {
		t.Fatalf("probe: %d %s", status, body)
	}
	got := answerOf(t, done)
	if c := clusterNamed(got.list, "anvil"); got.status != http.StatusOK || c == nil || !c.Ready || len(c.Queues) == 0 {
		t.Errorf("anvil once probed: %d %s", got.status, got.raw)
	}
}

// Removing a cluster wakes its owner's page.
func TestAnnexClustersWakeOnRemove(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	v := f.aliceNow(t)
	done := f.aliceWaits(t.Context(), t, v.Version, 60*time.Second)
	if status, body := f.asUser(t, "alice", http.MethodDelete, siteagent.PathClusters+"/anvil", nil); status != http.StatusNoContent {
		t.Fatalf("remove: %d %s", status, body)
	}
	if got := answerOf(t, done); got.status != http.StatusOK || clusterNamed(got.list, "anvil") != nil {
		t.Errorf("once removed: %d %s", got.status, got.raw)
	}
}

// One user's agent signing in wakes no other user's page, and changes
// nothing on it.
func TestAnnexClustersOtherUsersChangeDoesNotWake(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	bobAgent := f.enrollCluster(t, "bob", "bigred", "login1.bigred.example.edu")
	v := f.aliceNow(t)

	aliceWoken, stopAlice := f.server.annexWake.wait("alice")
	defer stopAlice()
	bobWoken, stopBob := f.server.annexWake.wait("bob")
	defer stopBob()
	done := f.aliceWaits(t.Context(), t, v.Version, 2*time.Second)
	if status, body := f.asAgent(t, bobAgent, http.MethodPost, siteagent.PathAgentSession, session(sessionB, "login1.bigred.example.edu")); status != http.StatusOK {
		t.Fatalf("bob's session: %d %s", status, body)
	}
	// The wake is sent before the agent is answered.
	select {
	case <-bobWoken:
	default:
		t.Error("bob's agent did not wake bob's page")
	}
	select {
	case <-aliceWoken:
		t.Error("bob's agent woke alice's page")
	default:
	}
	if got := answerOf(t, done); got.status != http.StatusOK || got.list.Version != v.Version {
		t.Errorf("alice's wait: %d %s", got.status, got.raw)
	}
}

// A caller hanging up ends its wait: nothing is left waiting, and its
// stream slot is given back.
func TestAnnexClustersCancelReleasesTheWaiter(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	v := f.aliceNow(t)
	streams := func() int {
		l := f.server.streamLimits()
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.perUser["alice"]
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := f.aliceWaits(ctx, t, v.Version, 60*time.Second)
	waitUntil(t, "the wait to hold a stream", func() bool { return streams() == 1 })
	cancel()
	if got := answerOf(t, done); got.status != -1 {
		t.Errorf("a cancelled request was answered: %d %s", got.status, got.raw)
	}
	waitUntil(t, "the waiter to be released", func() bool {
		return f.server.annexWake.waiting("alice") == 0 && streams() == 0
	})
}

// A page's wait is one of its user's streams, apart from the agent's
// claims: a user at the stream cap is refused another, and a waiting
// page does not keep the agent from claiming.
func TestAnnexClustersWaitIsAStream(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	access := f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	if status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentSession, session(sessionA, "login03.anvil.example.edu")); status != http.StatusOK {
		t.Fatalf("session: %d %s", status, body)
	}
	f.server.streamLimiterOnce.Do(func() {})
	f.server.streamLimiterVal = newStreamLimiter(1, 10)
	v := f.aliceNow(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := f.aliceWaits(ctx, t, v.Version, 60*time.Second)
	waitUntil(t, "the wait to hold a stream", func() bool {
		l := f.server.streamLimits()
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.perUser["alice"] == 1
	})
	if got := f.aliceClusters(t.Context(), t, url.Values{"wait": {"60s"}, "after": {v.Version}}); got.status != http.StatusTooManyRequests {
		t.Errorf("a second wait over the cap: %d %s", got.status, got.raw)
	}
	for range 2 {
		status, body := f.asAgent(t, access, http.MethodPost, siteagent.PathAgentClaim,
			siteagent.ClaimRequest{SessionID: sessionA, Kinds: []string{siteagent.TaskProbe}, Max: 1})
		if status != http.StatusOK {
			t.Errorf("the agent's claim while the page waits: %d %s", status, body)
		}
	}
	cancel()
	<-done
}

// Shutdown ends a wait at once, with the list it has.
func TestAnnexClustersWaitEndsOnShutdown(t *testing.T) {
	f := newAnnexWaitFixture(t, 0)
	f.enrollCluster(t, "alice", "anvil", "login03.anvil.example.edu")
	ctx, stop := context.WithCancel(t.Context())
	f.server.ctx, f.server.cancelFunc = ctx, stop
	v := f.aliceNow(t)
	done := f.aliceWaits(t.Context(), t, v.Version, 60*time.Second)
	stop()
	got := answerOf(t, done)
	if got.status != http.StatusOK || got.list.Version != v.Version || got.took > 20*time.Second {
		t.Errorf("at shutdown: %d in %s: %s", got.status, got.took, got.raw)
	}
}

// A TACC account lookup whose output has been read wakes the page,
// though nothing else would until the recheck.
func TestAnnexClustersWakeOnAccountLookup(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.s.annexRecheck = time.Hour
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	l := f.submitLookup(t, alice, "tapis:stampede3")
	f.setJob(t, l.JobID, map[string]string{"JobStatus": "4", "CompletionDate": "1790000000"})
	release := make(chan struct{})
	var cluster, proc int
	_, _ = fmt.Sscanf(l.JobID, "%d.%d", &cluster, &proc)
	f.schedd.AddSandbox(cluster, proc, fakeschedd.SandboxFile{Name: annex.AccountOutputFile, Size: int64(len(taccinfoOutput)),
		Open: func() io.ReadCloser { return &blockedReader{release, strings.NewReader(taccinfoOutput)} }})
	f.s.annexAccounts.mu.Lock()
	f.s.annexAccounts.budget = time.Millisecond
	f.s.annexAccounts.mu.Unlock()

	status, raw := f.do(t, alice, http.MethodGet, annexClustersPath, nil)
	v := decodeAs[AnnexClusterList](t, raw)
	if c := clusterNamed(v, "stampede3"); status != http.StatusOK || c == nil || c.Tapis.AccountLookup == nil || !c.Tapis.AccountLookup.Pending {
		t.Fatalf("while its output is read: %d %s", status, raw)
	}
	before := f.s.annexWake.waiting("alice")
	done := make(chan annexListing, 1)
	go func() {
		status, raw := f.do(t, alice, http.MethodGet, annexClustersPath+"?wait=60s&after="+v.Version, nil)
		var l AnnexClusterList
		_ = json.Unmarshal(raw, &l)
		done <- annexListing{status: status, list: l, raw: string(raw)}
	}()
	waitUntil(t, "the request to wait", func() bool { return f.s.annexWake.waiting("alice") > before })
	close(release)
	got := answerOf(t, done)
	c := clusterNamed(got.list, "stampede3")
	if got.status != http.StatusOK || c == nil || len(c.Allocations) != 2 || c.Tapis.Scratch == "" {
		t.Errorf("once read: %d %s", got.status, got.raw)
	}
}

// Submitting a lookup wakes the page, which shows it running.
func TestAnnexClustersWakeOnLookupSubmitted(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.s.annexRecheck = time.Hour
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("listing: %d %s", status, raw)
	}
	v := decodeAs[AnnexClusterList](t, raw)
	poll := func(after string) <-chan annexListing {
		done := make(chan annexListing, 1)
		go func() {
			status, raw := f.do(t, alice, http.MethodGet, annexClustersPath+"?wait=60s&after="+after, nil)
			var l AnnexClusterList
			_ = json.Unmarshal(raw, &l)
			done <- annexListing{status: status, list: l, raw: string(raw)}
		}()
		return done
	}
	lookupOf := func(l annexListing) *AnnexAccountLookup {
		if c := clusterNamed(l.list, "stampede3"); c != nil && c.Tapis != nil {
			return c.Tapis.AccountLookup
		}
		return nil
	}
	before := f.s.annexWake.waiting("alice")
	done := poll(v.Version)
	waitUntil(t, "the request to wait", func() bool { return f.s.annexWake.waiting("alice") > before })
	f.submitLookup(t, alice, "tapis:stampede3")
	// The submission changes the list twice: it stores a fresh TACC token,
	// then queues the job. A request that reads the list between the two is
	// answered with the token and no lookup; the page asks again past that
	// version, and is answered once the job is queued.
	got := answerOf(t, done)
	for i := 0; i < 2 && got.status == http.StatusOK && lookupOf(got) == nil; i++ {
		got = answerOf(t, poll(got.list.Version))
	}
	if l := lookupOf(got); got.status != http.StatusOK || l == nil || !l.Running {
		t.Errorf("once submitted: %d %s", got.status, got.raw)
	}
}
