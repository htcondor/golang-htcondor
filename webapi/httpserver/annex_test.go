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
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

// annexCredd is memCredd for a server that submits: the credential
// check condor_submit makes finds nothing missing.
type annexCredd struct{ *memCredd }

func (annexCredd) CheckCreds(context.Context, []htcondor.CredRequest) (string, error) { return "", nil }

// annexFixture is a server with annexes on, its schedd and collector a
// fake schedd that queues what is submitted, alice's site-agent cluster
// anvil, and a Tapis connector (site:tacc) with an in-memory credd.
type annexFixture struct {
	s       *Server
	ts      *httptest.Server
	schedd  *fakeschedd.Schedd
	keyFile string
	credd   *memCredd
	tokens  *tapisTokens
}

const annexCollectorHost = "cm.example.org, ap.example.org:9618?sock=ap_collector"

func newAnnexFixture(t *testing.T, mutate func(*Config)) *annexFixture {
	t.Helper()
	keyFile := writeTestSigningKey(t)
	fs := fakeschedd.Start(t, keyFile, "test.domain")
	fs.QueueSubmissions(true)
	schedd := classad.New()
	schedd.InsertAttrString("Name", "ap.example.org")
	schedd.InsertAttrString("MyAddress", fs.Addr())
	schedd.InsertAttrString("CollectorHost", annexCollectorHost)
	other := classad.New()
	other.InsertAttrString("Name", "other.example.org")
	other.InsertAttrString("MyAddress", "<10.0.0.9:9618>")
	other.InsertAttrString("CollectorHost", "evil.example.org")
	fs.AddSchedds(other, schedd)

	cfg := newTestConfig(t)
	cfg.ScheddName = "ap.example.org"
	cfg.ScheddAddr = fs.Addr()
	cfg.Collector = htcondor.NewCollector(fs.Addr())
	cfg.SigningKeyPath = keyFile
	cfg.TrustDomain = "test.domain"
	cfg.UIDDomain = "test.domain"
	cfg.EnableMCP = true
	cfg.OAuth2Issuer = "http://localhost:8080"
	cfg.SessionTTL = time.Hour
	cfg.SiteAgent = SiteAgentConfig{Enabled: true, Groups: "*"}
	cfg.Annex = true
	cfg.JobIDTokenScopes = []string{"READ", "WRITE", "ADVERTISE_STARTD"}
	cfg.JobIDTokenGroups = "*"
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = s.oauth2Provider.Close() })
	s.setupRoutes()
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	// The TACC connector, against a fake Tapis token endpoint.
	credd := newMemCredd()
	s.setCredd(annexCredd{credd})
	s.creddAvailable.Store(true)
	tokens := &tapisTokens{refreshes: map[string]string{}, ttl: 4 * time.Hour}
	tapis := httptest.NewServer(tokens)
	t.Cleanup(tapis.Close)
	secret := filepath.Join(t.TempDir(), "tacc.secret")
	if err := os.WriteFile(secret, []byte("tapis-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	ccfg, err := config.NewFromReader(strings.NewReader(strings.Join([]string{
		"HTTP_API_CONNECTORS = site:tacc",
		"HTTP_API_CONNECTOR_SITE_TACC_KIND = oauth2",
		"HTTP_API_CONNECTOR_SITE_TACC_CLIENT_ID = ap-client",
		"HTTP_API_CONNECTOR_SITE_TACC_CLIENT_SECRET_FILE = " + secret,
		"HTTP_API_CONNECTOR_SITE_TACC_AUTHORIZATION_URL = " + tapis.URL + "/v3/oauth2/authorize",
		"HTTP_API_CONNECTOR_SITE_TACC_TOKEN_URL = " + tapis.URL + "/v3/oauth2/tokens",
		"HTTP_API_CONNECTOR_SITE_TACC_TOKEN_FORMAT = tapis",
		"HTTP_API_CONNECTOR_SITE_TACC_CREDD = true",
		"HTTP_API_CONNECTOR_SITE_TACC_GROUPS = users",
	}, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	s.SetConnectorConfig(ccfg)

	f := &annexFixture{s: s, ts: ts, schedd: fs, keyFile: keyFile, credd: credd, tokens: tokens}
	f.addAgentCluster(t, "alice", "anvil", "amd64", anvilProbe)
	return f
}

// anvilProbe is the agent's Slurm report: a shared partition of two
// node sizes, a 30-minute debug partition, a partition whose memory
// Slurm does not record, and a partition of CPU nodes and fewer, smaller
// nodes with four GPUs.
const anvilProbe = `{"present":true,"partitions":[
 {"name":"shared","default":true,"available":"up","time_limit":"2-00:00:00","nodes":100,
  "node_groups":[{"nodes":90,"cpus":128,"memory_mb":256000},{"nodes":10,"cpus":64,"memory_mb":192000}]},
 {"name":"debug","available":"up","time_limit":"00:30:00","nodes":2,"node_groups":[{"nodes":2,"cpus":128,"memory_mb":256000}]},
 {"name":"gh","available":"up","time_limit":"12:00:00","nodes":4,"memory_unrecorded":true,
  "node_groups":[{"nodes":4,"cpus":72,"memory_mb":1,"gres":"gpu:1"}]},
 {"name":"down","available":"down","time_limit":"12:00:00","nodes":4,"node_groups":[{"nodes":4,"cpus":8,"memory_mb":8000}]},
 {"name":"mixed","available":"up","time_limit":"1-00:00:00","nodes":24,
  "node_groups":[{"nodes":20,"cpus":128,"memory_mb":256000},{"nodes":4,"cpus":64,"memory_mb":512000,"gres":"gpu:a100:4(S:0-1),shard:16"}]}]}`

// addAgentCluster gives owner a site-agent cluster with a probe report.
func (f *annexFixture) addAgentCluster(t *testing.T, owner, name, arch, slurm string) {
	t.Helper()
	f.addAgentClusterProbes(t, owner, name, arch, slurm, nil)
}

// addAgentClusterProbes is addAgentCluster with more probe results.
func (f *annexFixture) addAgentClusterProbes(t *testing.T, owner, name, arch, slurm string, more map[string]siteagent.ProbeResult) {
	t.Helper()
	store := f.s.siteAgents()
	enroll, _ := json.Marshal(testReport("login1."+name+".example.edu", name))
	if _, err := store.bindGrant(t.Context(), owner, name, "grant-"+owner+"-"+name, string(enroll), time.Now()); err != nil {
		t.Fatal(err)
	}
	row, err := store.get(t.Context(), owner, name)
	if err != nil || row == nil {
		t.Fatalf("the cluster: %v %v", row, err)
	}
	report := siteagent.ProbeReport{
		GeneratedAt: time.Now(),
		Platform:    siteagent.Platform{Host: "login1", User: owner, OS: "linux", Arch: arch, BatchSystem: "slurm", AgentVersion: "1.0.0"},
		Probes: map[string]siteagent.ProbeResult{
			"batch.slurm":          {OK: true, Data: json.RawMessage(slurm)},
			"batch.slurm.accounts": {OK: true, Data: json.RawMessage(`{"present":true,"default_account":"abc123","accounts":["abc123","xyz789"]}`)},
		},
	}
	maps.Copy(report.Probes, more)
	raw, _ := json.Marshal(report)
	if err := store.saveProbe(t.Context(), row.ID, raw, "slurm", time.Now()); err != nil {
		t.Fatal(err)
	}
}

// bearer is an IDTOKEN for user that the schedd accepts.
func (f *annexFixture) bearer(t *testing.T, user string) func(*http.Request) {
	t.Helper()
	o := &twoOwnerFixture{s: f.s, schedd: f.schedd, keyFile: f.keyFile}
	return o.bearer(t, user)
}

// session is a browser session for user in groups.
func (f *annexFixture) session(t *testing.T, user string, groups ...string) func(*http.Request) {
	t.Helper()
	sid, _, err := f.s.sessionStore.Create(user, groups)
	if err != nil {
		t.Fatal(err)
	}
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	}
}

// grantTACC connects user's TACC account.
func (f *annexFixture) grantTACC(t *testing.T, user string) { //nolint:unparam // any user can be connected; the tests happen to use alice
	t.Helper()
	f.tokens.mu.Lock()
	f.tokens.refreshes["initial-"+user] = user
	f.tokens.mu.Unlock()
	if err := f.s.connectorStore().PutCredential(t.Context(), connectors.Credential{
		Subject: user, Connector: connectors.MustParse("site:tacc"), ProviderSubject: user,
	}, []byte("initial-"+user)); err != nil {
		t.Fatal(err)
	}
}

func (f *annexFixture) do(t *testing.T, auth func(*http.Request), method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, f.ts.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != nil {
		auth(req)
	}
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func decodeAs[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	return v
}

// submittedAds are the procs a submission committed, each with its
// cluster's attributes under its own, as the schedd would have them.
func submittedAds(t *testing.T, subs []fakeschedd.Submitted) map[string]*classad.ClassAd {
	t.Helper()
	cluster := map[int]map[string]string{}
	for _, s := range subs {
		if s.Proc == -1 {
			cluster[s.Cluster] = s.Attrs
		}
	}
	out := map[string]*classad.ClassAd{}
	for _, s := range subs {
		if s.Proc < 0 {
			continue
		}
		ad := classad.New()
		for _, attrs := range []map[string]string{cluster[s.Cluster], s.Attrs} {
			for k, v := range attrs {
				e, err := classad.ParseExprOld(v) // as the schedd reads SetAttribute
				if err != nil {
					t.Fatalf("%s = %s: %v", k, v, err)
				}
				ad.InsertExpr(k, e)
			}
		}
		out[fmt.Sprintf("%d.%d", s.Cluster, s.Proc)] = ad
	}
	return out
}

func annexAdStr(ad *classad.ClassAd, n string) string { v, _ := ad.EvaluateAttrString(n); return v }
func annexAdNum(ad *classad.ClassAd, n string) int64  { v, _ := ad.EvaluateAttrInt(n); return v }

// glideinArgs reads the glidein's arguments as option -> value.
func glideinArgs(t *testing.T, ad *classad.ClassAd) map[string]string {
	t.Helper()
	out := map[string]string{}
	words := strings.Fields(annexAdStr(ad, "Arguments"))
	for i := 0; i < len(words); i++ {
		if i+1 < len(words) && !strings.HasPrefix(words[i+1], "--") {
			out[words[i]] = strings.Trim(words[i+1], "'")
			i++
			continue
		}
		out[words[i]] = ""
	}
	return out
}

func TestAnnexOffAnswers503NamingTheSetting(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, func(c *Config) { c.Annex = false })
	for _, p := range []string{"/api/v1/annexes", "/api/v1/annexes/clusters", "/api/v1/annexes/test"} {
		status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodGet, p, nil)
		if status != http.StatusServiceUnavailable || !strings.Contains(string(raw), "HTTP_API_ANNEX") {
			t.Errorf("GET %s: %d %s", p, status, raw)
		}
	}
}

// The listing has alice's own cluster, from its probe, and TACC's,
// with her connection; bob sees TACC's and not alice's; a bearer
// caller is not offered TACC's, and is told why.
func TestAnnexClustersListsBothKinds(t *testing.T) { //nolint:gocyclo // one listing, every fact about it
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	if status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, "/api/v1/connect/site:tacc/credd", nil); status != http.StatusOK {
		t.Fatalf("storing the token: %d %s", status, raw)
	}
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	list := decodeAs[AnnexClusterList](t, raw)
	byID := map[string]AnnexCluster{}
	for _, c := range list.Clusters {
		byID[c.ID] = c
	}
	anvil, ok := byID["agent:anvil"]
	if !ok {
		t.Fatalf("no agent:anvil in %s", raw)
	}
	if anvil.Kind != "agent" || anvil.Arch != "X86_64" || !anvil.Ready || anvil.DefaultQueue != "shared" ||
		anvil.DefaultAccount != "abc123" || !slices.Equal(anvil.Accounts, []string{"abc123", "xyz789"}) ||
		anvil.DefaultAnnexName != "anvil-alice" || anvil.Agent == nil {
		t.Errorf("anvil: %+v", anvil)
	}
	queues := map[string]annex.Queue{}
	for _, q := range anvil.Queues {
		queues[q.Name] = q
	}
	if q := queues["shared"]; q.Cores != 128 || q.MaxCores != 128 || q.MemoryMB != 256000 || q.MaxHours != 48 ||
		q.MaxNodes != 32 || len(q.Nodes) != 2 {
		t.Errorf("shared: %+v", q)
	}
	if q := queues["gh"]; !q.MemoryUnrecorded || q.MemoryMB != 0 || q.MaxHours != 12 || q.MaxNodes != 4 ||
		q.GPUs != 1 || q.MaxGPUs != 1 || q.GPUType != "" || !strings.Contains(q.Label, ", 1 GPU each") {
		t.Errorf("gh: %+v", q)
	}
	// The typical node has no GPUs; the most any has is four.
	if q := queues["mixed"]; q.Cores != 128 || q.GPUs != 0 || q.MaxGPUs != 4 || q.GPUType != "a100" || q.WholeNode ||
		!strings.Contains(q.Label, ", up to 4 GPUs (a100)") || len(q.Nodes) != 2 || q.Nodes[1].GPUs != 4 || q.Nodes[1].GPUType != "a100" {
		t.Errorf("mixed: %+v", q)
	}
	if q := queues["shared"]; q.MaxGPUs != 0 || strings.Contains(q.Label, "GPU") {
		t.Errorf("shared has GPUs: %+v", q)
	}
	for _, name := range []string{"stampede3", "vista"} {
		c, ok := byID["tapis:"+name]
		if !ok || !c.Ready || c.Tapis == nil || !c.Tapis.Connected || c.Tapis.Connector != "site:tacc" ||
			c.Tapis.CreddService != "webapi-site-tacc" || c.Tapis.TokenStored == nil || !*c.Tapis.TokenStored ||
			c.Tapis.TokenExpiresAt == nil || c.DefaultAnnexName != name+"-alice" {
			t.Errorf("tapis:%s: %+v %+v", name, c, c.Tapis)
		}
	}
	if v := byID["tapis:vista"]; v.Arch != "aarch64" || v.DefaultQueue != "gh" || len(v.Queues) != 3 {
		t.Errorf("vista: %+v", v)
	}
	// TACC's GPU nodes come whole, with their GPUs.
	for _, c := range []struct {
		cluster, queue string
		gpus           int
		advertised     bool
	}{{"vista", "gh", 1, true}, {"vista", "gh-dev", 1, true}, {"vista", "gg", 0, true}, {"stampede3", "pvc", 4, false}, {"stampede3", "skx", 0, true}} {
		for _, q := range byID["tapis:"+c.cluster].Queues {
			if q.Name == c.queue && (q.GPUs != c.gpus || q.MaxGPUs != c.gpus || !q.WholeNode || q.GPUsNotAdvertised == c.advertised) {
				t.Errorf("%s %s: %+v", c.cluster, c.queue, q)
			}
		}
	}

	status, raw = f.do(t, f.session(t, "bob", "users"), http.MethodGet, annexClustersPath, nil)
	list = decodeAs[AnnexClusterList](t, raw)
	var ids []string
	for _, c := range list.Clusters {
		ids = append(ids, c.ID)
		if c.Tapis != nil && c.Tapis.Connected {
			t.Errorf("bob is connected: %+v", c.Tapis)
		}
		if c.Kind == "tapis" && (c.Ready || !strings.Contains(c.NotReady, "/api/v1/connect/site:tacc")) {
			t.Errorf("bob's %s: ready %v, %q", c.ID, c.Ready, c.NotReady)
		}
	}
	if status != http.StatusOK || !slices.Equal(ids, []string{"tapis:stampede3", "tapis:vista"}) {
		t.Errorf("bob: %d %v", status, ids)
	}

	// Outside the connector's groups, and over a bearer token: no TACC,
	// and a note saying why, by a code a program can act on.
	for name, tc := range map[string]struct {
		auth func(*http.Request)
		code string
	}{
		"other group": {f.session(t, "alice", "staff"), AnnexNoteNoTapisConnector},
		"bearer":      {f.bearer(t, "alice"), AnnexNoteTapisNeedsBrowser},
	} {
		status, raw = f.do(t, tc.auth, http.MethodGet, annexClustersPath, nil)
		list = decodeAs[AnnexClusterList](t, raw)
		if status != http.StatusOK || len(list.Clusters) != 1 || list.Clusters[0].ID != "agent:anvil" {
			t.Errorf("%s: %d %s", name, status, raw)
		}
		if len(list.Notes) != 1 || list.Notes[0].Code != tc.code || list.Notes[0].Text == "" {
			t.Errorf("%s: notes %+v, want one %s", name, list.Notes, tc.code)
		}
	}
}

// An agent glidein names this server as its SiteServer by
// HTTP_API_BASE_URL, normalized. Without it, the glidein names none,
// whatever Host or forwarded headers the request carries.
func TestAnnexGlideinNamesThisServer(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, base, want string
	}{
		{"base URL set", "HTTPS://AP.example.org:443/htc/", "https://ap.example.org/htc"},
		{"base URL unset", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newAnnexFixture(t, func(cfg *Config) { cfg.HTTPBaseURL = c.base })
			session := f.session(t, "alice", "users")
			auth := func(r *http.Request) {
				session(r)
				r.Header.Set("X-Forwarded-Host", "ap.example.edu, internal")
				r.Header.Set("X-Forwarded-Proto", "http")
			}
			status, raw := f.do(t, auth, http.MethodPost, annexPath, AnnexLaunchRequest{
				Cluster: "agent:anvil", Queue: "shared", Nodes: 1, Hours: 2, Cores: 64,
			})
			if status != http.StatusCreated {
				t.Fatalf("%d %s", status, raw)
			}
			resp := decodeAs[AnnexLaunchResponse](t, raw)
			ads := submittedAds(t, f.schedd.SubmittedJobs())
			if len(resp.JobIDs) != 1 || ads[resp.JobIDs[0]] == nil {
				t.Fatalf("jobs %v, submitted %v", resp.JobIDs, ads)
			}
			_, has := ads[resp.JobIDs[0]].Lookup("remote_SiteServer")
			if got := annexAdStr(ads[resp.JobIDs[0]], "remote_SiteServer"); got != c.want || has != (c.want != "") {
				t.Fatalf("remote_SiteServer = %q (present %v), want %q", got, has, c.want)
			}
		})
	}
}

// A launch on alice's own cluster is one grid job per node, submitted
// as alice: batch site on anvil, its partition, account and walltime,
// the cores and memory of the smaller node that has 64 cores, the marker, and the glidein's
// arguments; each gets the glidein script and its own IDTOKEN for
// alice, spooled as alice.
func TestAnnexLaunchOnAnAgentCluster(t *testing.T) { //nolint:gocyclo // one launch, every fact about it
	t.Parallel()
	f := newAnnexFixture(t, nil)
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath, AnnexLaunchRequest{
		Cluster: "agent:anvil", Queue: "shared", Nodes: 2, Hours: 6, IdleMinutes: 15, Project: "xyz789", Cores: 64,
		TarballURL: "https://example.org/condor.tar.gz",
	})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	resp := decodeAs[AnnexLaunchResponse](t, raw)
	if len(resp.JobIDs) != 2 || resp.AnnexName != "anvil-alice" || resp.Cluster != "agent:anvil" ||
		!slices.Equal(resp.TokenScopes, annex.TokenScopes) {
		t.Fatalf("response %+v", resp)
	}
	if want := time.Now().Add(6*time.Hour + 3*24*time.Hour); resp.TokenExpiresAt.Before(want.Add(-time.Minute)) ||
		resp.TokenExpiresAt.After(want.Add(time.Minute)) {
		t.Errorf("token expires %v, want about %v", resp.TokenExpiresAt, want)
	}

	subs := f.schedd.SubmittedJobs()
	for _, s := range subs {
		if s.User != "alice@test.domain" {
			t.Errorf("job %d.%d submitted as %q, not alice", s.Cluster, s.Proc, s.User)
		}
	}
	ads := submittedAds(t, subs)
	for _, id := range resp.JobIDs {
		ad := ads[id]
		if ad == nil {
			t.Fatalf("no submitted job %s in %v", id, ads)
		}
		for name, want := range map[string]string{
			"GridResource": "batch site", "remote_SiteCluster": "anvil", "BatchQueue": "shared",
			"BatchProject": "xyz789", "SiteAnnexName": "anvil-alice", "SiteAnnexCluster": "agent:anvil",
			"SiteAnnexKind": "agent", "TransferInput": "idtoken",
		} {
			if got := annexAdStr(ad, name); got != want {
				t.Errorf("%s %s = %q, want %q", id, name, got, want)
			}
		}
		for name, want := range map[string]int64{
			"BatchRuntime": 6 * 3600, "remote_RequestCpus": 64, "remote_RequestMemory": 192000,
		} {
			if got := annexAdNum(ad, name); got != want {
				t.Errorf("%s %s = %d, want %d", id, name, got, want)
			}
		}
		if b, _ := ad.EvaluateAttrBool("SiteAnnex"); !b {
			t.Errorf("%s has no SiteAnnex marker", id)
		}
		args := glideinArgs(t, ad)
		for opt, want := range map[string]string{
			"--schedd": "ap.example.org", "--pool": "ap.example.org:9618?sock=ap_collector",
			"--ccb": "ap.example.org:9618?sock=ap_collector", "--owner": "alice", "--token": "idtoken",
			"--annex-name": "anvil-alice", "--idle": "900", "--lifetime": "21600", "--cpus": "64",
			"--memory": "172800", "--tarball-url": "https://example.org/condor.tar.gz",
		} {
			if got, ok := args[opt]; !ok || got != want {
				t.Errorf("%s glidein %s = %q, want %q", id, opt, got, want)
			}
		}
		// Each node's slots name their own glidein job.
		req := annexAdStr(ad, annex.MarkerRequestID)
		var proc int64
		_, _ = fmt.Sscanf(id, "%d.%d", new(int64), &proc)
		if !strings.HasPrefix(req, "annex-") || args["--request-id"] != annex.NodeRequestID(req, proc) {
			t.Errorf("%s: --request-id %q, %s %q", id, args["--request-id"], annex.MarkerRequestID, req)
		}
	}

	spools := f.schedd.Spools()
	if len(spools) != 2 {
		t.Fatalf("%d spools, want one per glidein: %+v", len(spools), spools)
	}
	jtis := map[string]bool{}
	for _, sp := range spools {
		if sp.User != "alice@test.domain" || len(sp.IDs) != 1 || !slices.Contains(resp.JobIDs, sp.IDs[0]) {
			t.Errorf("spool by %q of %v", sp.User, sp.IDs)
		}
		files := map[string]int{}
		for i, n := range sp.Names {
			files[n] = i
		}
		gi, ok := files["glidein.sh"]
		if !ok || !bytes.Equal(sp.Contents[gi], annex.Glidein) || sp.Modes[gi]&0o100 == 0 {
			t.Errorf("spool of %v: the glidein is missing, altered or not executable (%v)", sp.IDs, sp.Names)
		}
		ti, ok := files["idtoken"]
		if !ok || sp.Modes[ti]&0o077 != 0 {
			t.Fatalf("spool of %v: no idtoken readable by its owner alone (%v %v)", sp.IDs, sp.Names, sp.Modes)
		}
		verified, err := security.VerifyIDToken(string(sp.Contents[ti]), &security.SecurityConfig{TokenPoolSigningKeyFile: f.keyFile})
		if err != nil {
			t.Fatalf("the glidein's token does not verify with the pool key: %v", err)
		}
		claims := verified.Raw
		if verified.Subject != "alice@test.domain" || verified.Issuer != "test.domain" {
			t.Errorf("token subject %q issuer %q", verified.Subject, verified.Issuer)
		}
		for _, level := range annex.TokenScopes {
			if !strings.Contains(verified.Scope, "condor:/"+level) {
				t.Errorf("token scope %q lacks %s", verified.Scope, level)
			}
		}
		jti, _ := claims["jti"].(string)
		jtis[jti] = true
	}
	if len(jtis) != 2 {
		t.Errorf("the glideins share a token: %v", jtis)
	}

	// They are hers, listed with their state.
	status, raw = f.do(t, f.session(t, "alice", "users"), http.MethodGet, annexPath, nil)
	list := decodeAs[AnnexGlideinList](t, raw)
	if status != http.StatusOK || len(list.Glideins) != 2 {
		t.Fatalf("listing: %d %s", status, raw)
	}
	for _, g := range list.Glideins {
		if g.Kind != "agent" || g.Cluster != "agent:anvil" || g.Message != "Submitting to anvil" || g.Launcher != "server" {
			t.Errorf("glidein %+v", g)
		}
	}
}

// A launch on TACC stores alice's Tapis token in the credd as alice
// first, then submits batch tapis glideins with the site app's Tapis
// attributes.
func TestAnnexLaunchOnTACC(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "tapis:stampede3"})
	if status != http.StatusConflict || !strings.Contains(string(raw), "/api/v1/connect/site:tacc") {
		t.Fatalf("not connected: %d %s", status, raw)
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Fatalf("%d jobs submitted without a TACC connection", n)
	}

	f.grantTACC(t, "alice")
	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "stampede3", Queue: "skx-dev", Hours: 2})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	resp := decodeAs[AnnexLaunchResponse](t, raw)
	if f.credd.puts != 1 {
		t.Errorf("the credd got %d stores, want 1", f.credd.puts)
	}
	stored := false
	for k := range f.credd.creds {
		stored = stored || k == "alice@test.domain/"+taccService
	}
	if !stored {
		t.Errorf("no token stored for alice: %v", f.credd.creds)
	}
	ad := submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	for name, want := range map[string]string{ //nolint:gosec // G101: names of attributes, not credentials
		"GridResource": "batch tapis", "BatchQueue": "skx-dev", "remote_TapisBaseUrl": "https://tacc.tapis.io",
		"remote_TapisCreddService": "webapi-site-tacc", "remote_TapisSetupFrom": "stampede3-tapis",
		"SiteAnnexKind": "tapis", "SiteAnnexCluster": "tapis:stampede3", "SiteAnnexName": "stampede3-alice",
	} {
		if got := annexAdStr(ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if annexAdNum(ad, "remote_RequestCpus") != 48 || annexAdNum(ad, "remote_RequestMemory") != 1 || annexAdNum(ad, "BatchRuntime") != 7200 {
		t.Errorf("cpus %d memory %d runtime %d", annexAdNum(ad, "remote_RequestCpus"), annexAdNum(ad, "remote_RequestMemory"),
			annexAdNum(ad, "BatchRuntime"))
	}
	if _, ok := ad.Lookup("remote_SiteCluster"); ok {
		t.Error("a TACC glidein names a site cluster")
	}
	if args := glideinArgs(t, ad); args["--pool"] != "ap.example.org:9618?sock=ap_collector" {
		t.Errorf("args %v", args)
	}

	// A bearer caller is not given TACC: the token goes on only for a
	// browser session.
	status, raw = f.do(t, f.bearer(t, "alice"), http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "tapis:stampede3"})
	if status != http.StatusNotFound || !strings.Contains(string(raw), "browser session") {
		t.Errorf("bearer: %d %s", status, raw)
	}
}

// A launch that asks for GPUs on alice's own cluster asks Slurm for
// them beside the cores and memory of a node that has them, and tells
// the glidein to offer them; on TACC the node's GPUs come with it.
func TestAnnexLaunchWithGPUs(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "mixed", GPUs: 2})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	resp := decodeAs[AnnexLaunchResponse](t, raw)
	// The typical node of mixed has no GPUs: the cores are those of a
	// GPU node, and its memory.
	if resp.GPUs != 2 || resp.Cores != 64 {
		t.Errorf("response %+v", resp)
	}
	ad := submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	for name, want := range map[string]int64{"remote_RequestGPUs": 2, "remote_RequestCpus": 64, "remote_RequestMemory": 512000} {
		if got := annexAdNum(ad, name); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if args := glideinArgs(t, ad); args["--gpus"] != "2" || args["--cpus"] != "64" {
		t.Errorf("glidein args %v", args)
	}

	// No GPUs asked for: none asked of Slurm, and the glidein offers none.
	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "gh"})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	resp = decodeAs[AnnexLaunchResponse](t, raw)
	ad = submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	if _, ok := ad.Lookup("remote_RequestGPUs"); ok || resp.GPUs != 0 {
		t.Errorf("GPUs without asking: %d", annexAdNum(ad, "remote_RequestGPUs"))
	}
	if args := glideinArgs(t, ad); args["--gpus"] != "0" {
		t.Errorf("glidein args %v", args)
	}

	// Vista's gh node comes with its GPU, asked for or not.
	f.grantTACC(t, "alice")
	for _, gpus := range []int{0, 1} {
		status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "tapis:vista", Queue: "gh", GPUs: gpus})
		if status != http.StatusCreated {
			t.Fatalf("gpus %d: %d %s", gpus, status, raw)
		}
		resp = decodeAs[AnnexLaunchResponse](t, raw)
		ad = submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
		if _, ok := ad.Lookup("remote_RequestGPUs"); ok || resp.GPUs != 1 {
			t.Errorf("gpus %d: TACC launch asks for GPUs (%d) or reports %d", gpus, annexAdNum(ad, "remote_RequestGPUs"), resp.GPUs)
		}
		if _, ok := glideinArgs(t, ad)["--gpus"]; ok {
			t.Errorf("gpus %d: a TACC glidein has --gpus", gpus)
		}
	}
}

// When HTTP_API_JOB_IDTOKEN_* forbid the glidein's token, the launch is
// refused naming the setting, and nothing is submitted.
func TestAnnexLaunchRefusedByTheIDTokenPolicy(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		mutate  func(*Config)
		status  int
		setting string
	}{
		{"no scopes", func(c *Config) { c.JobIDTokenScopes = nil }, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_SCOPES"},
		{"no ADVERTISE_STARTD", func(c *Config) { c.JobIDTokenScopes = []string{"READ", "WRITE"} }, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_SCOPES"},
		{"no groups", func(c *Config) { c.JobIDTokenGroups = "" }, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_GROUPS"},
		{"not in the groups", func(c *Config) { c.JobIDTokenGroups = "annex-users" }, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_GROUPS"},
		{"short lifetime", func(c *Config) { c.JobIDTokenMaxLifetime = 2 * time.Hour }, http.StatusBadRequest, "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newAnnexFixture(t, c.mutate)
			status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath,
				AnnexLaunchRequest{Cluster: "agent:anvil", Hours: 4})
			if status != c.status || !strings.Contains(string(raw), c.setting) {
				t.Errorf("%d %s; want %d naming %s", status, raw, c.status, c.setting)
			}
			if n := len(f.schedd.SubmittedJobs()); n != 0 {
				t.Errorf("%d jobs submitted", n)
			}
		})
	}
	// A lifetime that covers the hours but not the queue wait is used
	// as it is.
	f := newAnnexFixture(t, func(c *Config) { c.JobIDTokenMaxLifetime = 6 * time.Hour })
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath,
		AnnexLaunchRequest{Cluster: "agent:anvil", Hours: 4})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	if exp := decodeAs[AnnexLaunchResponse](t, raw).TokenExpiresAt; exp.After(time.Now().Add(6*time.Hour + time.Minute)) {
		t.Errorf("token expires %v, past the 6h limit", exp)
	}
}

// Launches outside the cluster's limits are refused before anything is
// submitted.
func TestAnnexLaunchValidatesAgainstTheClustersLimits(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	for name, c := range map[string]struct {
		req  AnnexLaunchRequest
		want string
	}{
		"too many nodes":          {AnnexLaunchRequest{Cluster: "agent:anvil", Nodes: 33}, "from 1 to 32"},
		"too many gh nodes":       {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "gh", Nodes: 5}, "from 1 to 4"},
		"too long":                {AnnexLaunchRequest{Cluster: "agent:anvil", Hours: 49}, "from 1 to 48"},
		"short partition":         {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "debug"}, "less than an hour"},
		"partition down":          {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "down"}, "not up"},
		"no such queue":           {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "nosuch"}, "no queue"},
		"not an account":          {AnnexLaunchRequest{Cluster: "agent:anvil", Project: "other"}, "lists no allocation"},
		"too many cores":          {AnnexLaunchRequest{Cluster: "agent:anvil", Cores: 129}, "from 1 to 128"},
		"idle too long":           {AnnexLaunchRequest{Cluster: "agent:anvil", IdleMinutes: 1441}, "Idle minutes"},
		"bad annex name":          {AnnexLaunchRequest{Cluster: "agent:anvil", AnnexName: "a b"}, "annex name"},
		"bad tarball":             {AnnexLaunchRequest{Cluster: "agent:anvil", TarballURL: "file:///x"}, "tarball"},
		"bad project":             {AnnexLaunchRequest{Cluster: "tapis:vista", Project: "x;y"}, "allocation"},
		"skx-dev nodes":           {AnnexLaunchRequest{Cluster: "tapis:stampede3", Queue: "skx-dev", Nodes: 4}, "from 1 to 3"},
		"skx-dev hours":           {AnnexLaunchRequest{Cluster: "tapis:stampede3", Queue: "skx-dev", Hours: 3}, "from 1 to 2"},
		"tapis cores":             {AnnexLaunchRequest{Cluster: "tapis:vista", Queue: "gh-dev", Cores: 17}, "from 1 to 16"},
		"too many gpus":           {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "mixed", GPUs: 5}, "from 0 to 4"},
		"negative gpus":           {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "mixed", GPUs: -1}, "from 0 to 4"},
		"gpus on a cpu partition": {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "shared", GPUs: 1}, "have no GPUs"},
		"cores and gpus no node":  {AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "mixed", Cores: 128, GPUs: 1}, "No node of partition mixed"},
		"more gpus than gh has":   {AnnexLaunchRequest{Cluster: "tapis:vista", Queue: "gh", GPUs: 2}, "comes with 1 GPU,"},
		"gpus on tapis skx":       {AnnexLaunchRequest{Cluster: "tapis:stampede3", Queue: "skx", GPUs: 1}, "have no GPUs"},
		"no such cluster":         {AnnexLaunchRequest{Cluster: "agent:frontera"}, "no cluster"},
		"no cluster named at all": {AnnexLaunchRequest{}, "Name the cluster"},
	} {
		status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath, c.req)
		if status < 400 || status >= 500 || !strings.Contains(string(raw), c.want) {
			t.Errorf("%s: %d %s; want a refusal saying %q", name, status, raw, c.want)
		}
	}
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath,
		map[string]any{"cluster": "agent:anvil", "frobnicate": true})
	if status != http.StatusBadRequest {
		t.Errorf("unknown field: %d %s", status, raw)
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 || f.credd.puts != 0 {
		t.Errorf("%d jobs submitted, %d tokens stored, by refused launches", n, f.credd.puts)
	}
	// A session's POST must be JSON, and from this site.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, f.ts.URL+annexPath, strings.NewReader(`{"cluster":"agent:anvil"}`))
	req.Header.Set("Content-Type", "text/plain")
	f.session(t, "alice", "users")(req)
	if resp, err := f.ts.Client().Do(req); err != nil || resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("a form post: %v %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}
}

// One user's annexes are invisible and untouchable to another.
func TestAnnexIsolationBetweenUsers(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil"})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	job := decodeAs[AnnexLaunchResponse](t, raw).JobIDs[0]
	bob := f.bearer(t, "bob")

	if status, raw := f.do(t, bob, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil"}); status != http.StatusNotFound {
		t.Errorf("bob launching on alice's cluster: %d %s", status, raw)
	}
	status, raw = f.do(t, bob, http.MethodGet, annexPath, nil)
	if list := decodeAs[AnnexGlideinList](t, raw); status != http.StatusOK || len(list.Glideins) != 0 {
		t.Errorf("bob's list: %d %s", status, raw)
	}
	if status, raw := f.do(t, bob, http.MethodDelete, annexPath+"/"+job, nil); status != http.StatusNotFound {
		t.Errorf("bob removing alice's glidein: %d %s", status, raw)
	}
	if acted := f.schedd.ActedOn(); len(acted) != 0 {
		t.Errorf("the schedd acted on %v for bob", acted)
	}
	_, constraint := f.schedd.JobQueries()
	if !strings.Contains(constraint, `"bob"`) {
		t.Errorf("bob's last query was not confined to him: %s", constraint)
	}

	// Alice can remove it; a job that is not a glidein she cannot.
	f.schedd.AddJobs(fakeschedd.JobAd(5, 0, "alice", 1))
	if status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodDelete, annexPath+"/5.0", nil); status != http.StatusNotFound {
		t.Errorf("removing a plain job: %d %s", status, raw)
	}
	if status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodDelete, annexPath+"/"+job, nil); status != http.StatusNoContent {
		t.Errorf("alice removing her glidein: %d %s", status, raw)
	}
	if acted := f.schedd.ActedOn(); !slices.Equal(acted, []string{job}) {
		t.Errorf("the schedd acted on %v, want %s", acted, job)
	}
}

// The list says where each glidein is, the error a failed one wrote,
// and includes the site app's glideins.
func TestAnnexListStatusAndErrors(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath,
		AnnexLaunchRequest{Cluster: "agent:anvil", Nodes: 3})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	ids := decodeAs[AnnexLaunchResponse](t, raw).JobIDs
	var cluster int
	_, _ = fmt.Sscanf(ids[0], "%d.", &cluster)
	set := func(proc int, name, value string) {
		if err := f.schedd.SetJobAttr(cluster, proc, name, value); err != nil {
			t.Fatal(err)
		}
	}
	set(0, "GridJobId", `"batch site x site/anvil/k"`)
	set(1, "JobStatus", "4")
	set(1, "ExitCode", "1")
	stderr := "2026-12-03T00:00:00Z n1 downloading x\n2026-12-03T00:00:01Z n1 ERROR: could not download https://example.org/c.tgz\n"
	f.schedd.AddSandbox(cluster, 1, fakeschedd.SandboxFile{Name: "glidein.err", Size: int64(len(stderr)),
		Open: func() io.ReadCloser { return io.NopCloser(strings.NewReader(stderr)) }})
	set(2, "JobStatus", "5")
	set(2, "HoldReason", `"Cluster \"anvil\" refused the job: bad account"`)
	set(2, "HoldReasonCode", "0")
	old := fakeschedd.JobAd(7, 0, "alice", 2)
	old.InsertAttrBool("TapisAnnex", true)
	old.InsertAttrString("TapisAnnexName", "tacc-alice")
	f.schedd.AddJobs(old)

	status, raw = f.do(t, f.session(t, "alice", "users"), http.MethodGet, annexPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	got := map[string]AnnexGlidein{}
	for _, g := range decodeAs[AnnexGlideinList](t, raw).Glideins {
		got[g.JobID] = g
	}
	for id, want := range map[string]string{
		ids[0]: "In anvil’s queue",
		ids[1]: "Glidein failed (exit 1): could not download https://example.org/c.tgz",
		ids[2]: `Stopped: Cluster "anvil" refused the job: bad account`,
		"7.0":  "Running on Stampede3",
	} {
		if got[id].Message != want {
			t.Errorf("%s: %q, want %q", id, got[id].Message, want)
		}
	}
	if g := got["7.0"]; g.Launcher != "site-app" || g.Cluster != "tapis:stampede3" || g.AnnexName != "tacc-alice" {
		t.Errorf("the site app's glidein: %+v", g)
	}
	if g := got[ids[1]]; g.Error != "could not download https://example.org/c.tgz" {
		t.Errorf("error %q", g.Error)
	}
}

// An agent cluster's Arch is its compute nodes', not its login node's:
// each queue's own, and the cluster's when every partition agrees.
func TestAnnexClusterArchIsTheComputeNodes(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	archs := func(text string) map[string]siteagent.ProbeResult {
		return map[string]siteagent.ProbeResult{"batch.slurm.arch": {OK: true, Data: json.RawMessage(text)}}
	}
	// An x86 login node over Arm compute nodes.
	f.addAgentClusterProbes(t, "alice", "armonly", "amd64", anvilProbe, archs(`{"present":true,"partitions":[
		{"name":"shared","archs":["aarch64"]},{"name":"debug","archs":["aarch64"]},
		{"name":"gh","archs":["aarch64"]},{"name":"down","archs":[]}]}`))
	// Both kinds, and a partition of both.
	f.addAgentClusterProbes(t, "alice", "mixed", "amd64", anvilProbe, archs(`{"present":true,"partitions":[
		{"name":"shared","archs":["x86_64"]},{"name":"debug","archs":["aarch64","x86_64"]},
		{"name":"gh","archs":["aarch64"]}]}`))

	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	byID := map[string]AnnexCluster{}
	for _, c := range decodeAs[AnnexClusterList](t, raw).Clusters {
		byID[c.ID] = c
	}
	queueArch := func(c AnnexCluster) map[string]string {
		out := map[string]string{}
		for _, q := range c.Queues {
			out[q.Name] = q.Arch
		}
		return out
	}
	if c := byID["agent:anvil"]; c.Arch != "X86_64" {
		t.Errorf("anvil, with no arch probe, keeps its login node's: %q", c.Arch)
	}
	if c := byID["agent:armonly"]; c.Arch != "aarch64" || queueArch(c)["shared"] != "aarch64" || queueArch(c)["down"] != "" {
		t.Errorf("armonly: %q, queues %v", c.Arch, queueArch(c))
	}
	c := byID["agent:mixed"]
	if q := queueArch(c); c.Arch != "" || q["shared"] != "X86_64" || q["gh"] != "aarch64" || q["debug"] != "" {
		t.Errorf("mixed: %q, queues %v", c.Arch, q)
	}
}

// A running glidein says whether its node joined, found by the request
// id its slots carry in the collector it reports to -- the access
// point's annex collector, not the pool's; others say nothing.
func TestAnnexListSaysWhichNodesJoined(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	annexColl := fakeschedd.Start(t, f.keyFile, "test.domain")
	var asked atomic.Value
	f.s.annexCollector = func(pool string) *htcondor.Collector {
		asked.Store(pool)
		return htcondor.NewCollector(annexColl.Addr())
	}
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Nodes: 3})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	ids := decodeAs[AnnexLaunchResponse](t, raw).JobIDs
	req := annexAdStr(submittedAds(t, f.schedd.SubmittedJobs())[ids[0]], annex.MarkerRequestID)
	var cluster int
	_, _ = fmt.Sscanf(ids[0], "%d.", &cluster)
	for _, proc := range []int{0, 1} {
		if err := f.schedd.SetJobAttr(cluster, proc, "JobStatus", "2"); err != nil {
			t.Fatal(err)
		}
	}
	slot := func(text string) *classad.ClassAd {
		ad, err := classad.Parse("[" + text + "]")
		if err != nil {
			t.Fatal(err)
		}
		return ad
	}
	// Proc 1's node, in the pool's collector only: not where it reports.
	f.schedd.AddStartds(
		slot(`IsAnnex = true; Machine = "a346.anvil"; hpc_annex_request_id = "` + annex.NodeRequestID(req, 1) + `"`))
	annexColl.AddStartds(
		// Proc 0's node: its partitionable slot and a dynamic one.
		slot(`IsAnnex = true; Machine = "a345.anvil"; Name = "slot1@a345.anvil"; hpc_annex_request_id = "`+annex.NodeRequestID(req, 0)+`"`),
		slot(`IsAnnex = true; Machine = "a345.anvil"; Name = "slot1_1@a345.anvil"; hpc_annex_request_id = "`+annex.NodeRequestID(req, 0)+`"`),
		// Proc 2's id, but proc 2 is not running; and another launch.
		slot(`IsAnnex = true; Machine = "a400.anvil"; hpc_annex_request_id = "`+annex.NodeRequestID(req, 2)+`"`),
		slot(`IsAnnex = true; Machine = "b1.anvil"; hpc_annex_request_id = "annex-other.1"`),
	)

	status, raw = f.do(t, alice, http.MethodGet, annexPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	got := map[string]AnnexGlidein{}
	for _, g := range decodeAs[AnnexGlideinList](t, raw).Glideins {
		got[g.JobID] = g
	}
	if g := got[ids[0]]; g.Joined == nil || !*g.Joined || g.Machine != "a345.anvil" {
		t.Errorf("proc 0: joined %v on %q, want in the pool on a345.anvil", g.Joined, g.Machine)
	}
	if g := got[ids[1]]; g.Joined == nil || *g.Joined || g.Machine != "" {
		t.Errorf("proc 1: joined %v on %q, want not yet", g.Joined, g.Machine)
	}
	if g := got[ids[2]]; g.Joined != nil || g.Machine != "" {
		t.Errorf("proc 2 is idle: joined %v on %q, want nothing said", g.Joined, g.Machine)
	}
	if pool, _ := asked.Load().(string); pool != "ap.example.org:9618?sock=ap_collector" {
		t.Errorf("asked collector %q, want the schedd's annex collector", pool)
	}
}

// The test job runs only on the caller's annex on the cluster's Arch;
// a second request follows the first; its output comes back.
func TestAnnexTestJob(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.addAgentCluster(t, "alice", "grace", "arm64", anvilProbe)
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexTestPath, AnnexTestRequest{Cluster: "agent:grace"})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	tj := decodeAs[AnnexTestJob](t, raw)
	if tj.AnnexName != "grace-alice" || tj.Cluster != "agent:grace" {
		t.Errorf("test job %+v", tj)
	}
	ad := submittedAds(t, f.schedd.SubmittedJobs())[tj.JobID]
	slots := map[string]*classad.ClassAd{}
	for name, text := range map[string]string{
		"arm annex": `AnnexName = "grace-alice"; Arch = "aarch64"`,
		"x86 annex": `AnnexName = "grace-alice"; Arch = "X86_64"`,
		"bob's":     `AnnexName = "grace-bob"; Arch = "aarch64"`,
		"pool":      `Arch = "aarch64"`,
	} {
		s, err := classad.Parse(`[OpSys = "LINUX"; Memory = 4000; Disk = 1000000; HasFileTransfer = true;
			CondorVersion = "$CondorVersion: 25.15.0 2026-11-01 $"; ` + text + "]")
		if err != nil {
			t.Fatal(err)
		}
		slots[name] = s
	}
	var matched []string
	for name, s := range slots {
		if v := classad.NewMatchClassAd(ad, s).EvaluateAttrLeft("Requirements"); v.IsBool() {
			if b, _ := v.BoolValue(); b {
				matched = append(matched, name)
			}
		}
	}
	if !slices.Equal(matched, []string{"arm annex"}) {
		req, _ := ad.Lookup("Requirements")
		t.Errorf("the test job matches %v (Requirements %v)", matched, req)
	}
	spools := f.schedd.Spools()
	if len(spools) != 1 || len(spools[0].Names) != 1 || spools[0].Names[0] != annex.TestExecutableName ||
		string(spools[0].Contents[0]) != annex.TestScript || spools[0].User != "alice@test.domain" {
		t.Errorf("spools %+v", spools)
	}

	status, raw = f.do(t, alice, http.MethodPost, annexTestPath, AnnexTestRequest{Cluster: "agent:grace"})
	if again := decodeAs[AnnexTestJob](t, raw); status != http.StatusOK || !again.Existing || again.JobID != tj.JobID {
		t.Errorf("a second test: %d %s", status, raw)
	}

	var cluster, proc int
	_, _ = fmt.Sscanf(tj.JobID, "%d.%d", &cluster, &proc)
	_ = f.schedd.SetJobAttr(cluster, proc, "JobStatus", "4")
	out := "Ran on node1 (aarch64) as alice.\n"
	f.schedd.AddSandbox(cluster, proc, fakeschedd.SandboxFile{Name: annex.TestOutputFile, Size: int64(len(out)),
		Open: func() io.ReadCloser { return io.NopCloser(strings.NewReader(out)) }})
	status, raw = f.do(t, alice, http.MethodGet, annexTestPath, nil)
	if done := decodeAs[AnnexTestJob](t, raw); status != http.StatusOK || !done.Done || done.Output != strings.TrimSpace(out) {
		t.Errorf("the finished test: %d %s", status, raw)
	}
	if status, raw := f.do(t, f.bearer(t, "bob"), http.MethodGet, annexTestPath, nil); status != http.StatusNotFound {
		t.Errorf("bob sees a test job: %d %s", status, raw)
	}
}

// A launch repeated with the same Idempotency-Key makes one annex.
func TestAnnexLaunchIdempotencyKey(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	launch := func() (int, []byte) {
		return f.do(t, func(r *http.Request) {
			f.session(t, "alice", "users")(r)
			r.Header.Set(IdempotencyKeyHeader, "launch-1")
		}, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Nodes: 2})
	}
	if status, raw := launch(); status != http.StatusCreated {
		t.Fatalf("first: %d %s", status, raw)
	}
	status, raw := launch()
	if status != http.StatusConflict || !strings.Contains(string(raw), "launch-1") {
		t.Errorf("second: %d %s", status, raw)
	}
	clusters := map[int]bool{}
	for _, s := range f.schedd.SubmittedJobs() {
		clusters[s.Cluster] = true
	}
	if len(clusters) != 1 || len(f.schedd.Spools()) != 2 {
		t.Errorf("%d clusters and %d spools, want one launch", len(clusters), len(f.schedd.Spools()))
	}
}

// An account of another domain named like a local user shares that user's
// Owner; it is refused rather than shown alice's clusters or glideins.
func TestAnnexRefusesAccountsOfAnotherDomain(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	sid := placementdSession(t, f.s, "alice@remote.example")
	placed := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, annexClustersPath, nil},
		{http.MethodGet, annexPath, nil},
		{http.MethodPost, annexPath + "/test", map[string]any{"cluster": "agent:anvil"}},
	} {
		status, raw := f.do(t, placed, c.method, c.path, c.body)
		if status != http.StatusForbidden || !strings.Contains(string(raw), "not in this access point's domain (test.domain)") {
			t.Errorf("%s %s as alice@remote.example: %d %s", c.method, c.path, status, raw)
		}
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Errorf("%d jobs submitted for alice@remote.example", n)
	}
}

// An account of this domain that a directory has also assigned keeps its
// clusters and annexes: from a browser, and from the access point with
// its own token, whichever identity signed in. Launching is the job
// IDTOKEN settings' to allow.
func TestAnnexForAnAssignedAccountOfThisDomain(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	const account = "alice@test.domain"
	sid := placementdSession(t, f.s, account)
	if err := f.s.recordPlacementSubject(t.Context(), f.s.sessionStore.Get(sid)); err != nil {
		t.Fatal(err)
	}
	if !f.s.isPlacementAccount(t.Context(), account) {
		t.Fatal("the account is not recorded as assigned")
	}
	mapped := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	}
	local := f.session(t, "alice", "users")
	for name, auth := range map[string]func(*http.Request){
		"a local session": local, "a mapped session": mapped, "a token": f.bearer(t, "alice"),
	} {
		for _, path := range []string{annexPath, siteagent.PathClusters, siteagent.PathClusters + "/anvil"} {
			if status, raw := f.do(t, auth, http.MethodGet, path, nil); status != http.StatusOK {
				t.Errorf("%s: GET %s: %d %s", name, path, status, raw)
			}
		}
	}

	launch := AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "shared", Hours: 2}
	for name, auth := range map[string]func(*http.Request){"a local session": local, "a mapped session": mapped} {
		if status, raw := f.do(t, auth, http.MethodPost, annexPath, launch); status/100 != 2 {
			t.Errorf("a launch from %s: %d %s", name, status, raw)
		}
	}
	f.s.jobIDTokenGroups = []string{"annex-users"}
	for name, auth := range map[string]func(*http.Request){"a local session": local, "a mapped session": mapped} {
		status, raw := f.do(t, auth, http.MethodPost, annexPath, launch)
		if status != http.StatusForbidden || !strings.Contains(string(raw), "HTTP_API_JOB_IDTOKEN_GROUPS") {
			t.Errorf("a launch from %s outside the groups: %d %s", name, status, raw)
		}
	}
}

// A browser session's launch and removal must come from this site: the
// cookie would ride along on another site's request.
func TestAnnexSessionWritesMustBeSameOrigin(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	elsewhere := func(r *http.Request) {
		alice(r)
		r.Header.Set("Origin", "https://elsewhere.example")
	}
	if status, raw := f.do(t, elsewhere, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil"}); status != http.StatusForbidden {
		t.Errorf("a launch from another site: %d %s", status, raw)
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Fatalf("%d jobs submitted by a request from another site", n)
	}
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil"})
	if status != http.StatusCreated {
		t.Fatalf("launch: %d %s", status, raw)
	}
	job := decodeAs[AnnexLaunchResponse](t, raw).JobIDs[0]
	if status, raw := f.do(t, elsewhere, http.MethodDelete, annexPath+"/"+job, nil); status != http.StatusForbidden {
		t.Errorf("a removal from another site: %d %s", status, raw)
	}
	if status, raw := f.do(t, alice, http.MethodDelete, annexPath+"/"+job, nil); status != http.StatusNoContent {
		t.Errorf("alice's own removal: %d %s", status, raw)
	}
}

// No queue offers more hours than the job IDTOKEN lifetime limit can
// cover, so a launch the listing allows is not then refused for its token.
func TestAnnexHoursCappedByTheTokenLifetime(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, func(c *Config) { c.JobIDTokenMaxLifetime = 25 * time.Hour })
	status, raw := f.do(t, f.session(t, "alice", "users"), http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	list := decodeAs[AnnexClusterList](t, raw)
	if list.Limits.MaxHours != 24 {
		t.Errorf("limits.max_hours %d, want 24", list.Limits.MaxHours)
	}
	for _, c := range list.Clusters {
		for _, q := range c.Queues {
			want := min(q.MaxHours, 24)
			if q.Name == "shared" {
				want = 24 // 48 on the cluster
			}
			if q.MaxHours != want {
				t.Errorf("%s %s: max_hours %d, want %d", c.ID, q.Name, q.MaxHours, want)
			}
		}
	}
	alice := f.session(t, "alice", "users")
	if status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "shared", Hours: 24}); status != http.StatusCreated {
		t.Errorf("24 hours: %d %s", status, raw)
	}
	if status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Queue: "shared", Hours: 25}); status != http.StatusBadRequest || !strings.Contains(string(raw), "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME") {
		t.Errorf("25 hours: %d %s", status, raw)
	}
}
