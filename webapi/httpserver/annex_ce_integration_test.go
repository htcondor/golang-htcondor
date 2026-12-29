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

//go:build integration && unix

package httpserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

// writeTestTLS writes a CA and a localhost certificate it signed, for
// the schedd's SSL, which SCITOKENS authentication runs over.
func writeTestTLS(t *testing.T, dir string) (caFile, certFile, keyFile string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "annex-ce test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost", host}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, typ string, der []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return write("ca.pem", "CERTIFICATE", caDER), write("host.pem", "CERTIFICATE", leafDER), write("host.key", "PRIVATE KEY", keyDER)
}

// cacheIssuerKeys puts jwks in the SciTokens key cache under cacheHome
// (SEC_SCITOKENS_CACHE) for issuer, as the library would after fetching
// them: the daemons verify tokens without fetching this server's
// discovery document over https.
func cacheIssuerKeys(t *testing.T, cacheHome, issuer string, jwks []byte) {
	t.Helper()
	dir := filepath.Join(cacheHome, "scitokens")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "scitokens_cpp.sqllite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS keycache (issuer text UNIQUE PRIMARY KEY NOT NULL, keys text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour).Unix()
	value := fmt.Sprintf(`{"jwks":%s,"expires":%d,"next_update":%d}`, strings.TrimSpace(string(jwks)), later, later)
	if _, err := db.ExecContext(t.Context(), `INSERT OR REPLACE INTO keycache (issuer, keys) VALUES (?, ?)`, issuer, value); err != nil {
		t.Fatal(err)
	}
}

// POST /api/v1/annexes on an HTCondor-CE, end to end: the server submits
// the glidein as a Condor-C job with its SciToken spooled beside it, and
// the real gridmanager's C-GAHP, allowed no authentication method but
// SCITOKENS, submits it to the "CE" -- here the same schedd, which trusts
// this server's issuer through its SCITOKENS mapfile. The job the CE
// accepted carries the token's issuer, subject and scopes.
func TestAnnexOnACEUnderTheGridmanager(t *testing.T) { //nolint:gocyclo // one story, step by step
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	for _, tool := range []string{"condor_master", "condor_gridmanager", "condor_c-gahp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found in PATH", tool)
		}
	}
	owner := localOwner(t)
	dir := t.TempDir()
	caFile, certFile, keyFile := writeTestTLS(t, dir)
	cacheHome := filepath.Join(dir, "scitokens-cache")
	const issuerBase = "https://ap.annex-ce.test"
	issuer := issuerBase + ceIssuerPath
	const audience = "annex-ce-test"
	mapfile := filepath.Join(dir, "mapfile")
	pattern := strings.ReplaceAll(regexp.QuoteMeta(issuer+","+owner), "/", `\/`)
	if err := os.WriteFile(mapfile, []byte(fmt.Sprintf("SCITOKENS /^%s$/ %s@%s\n", pattern, owner, htcondor.HarnessTrustDomain)), 0o600); err != nil {
		t.Fatal(err)
	}

	h := htcondor.SetupCondorHarnessWithConfig(t, fmt.Sprintf(`
DAEMON_LIST = MASTER, COLLECTOR, SCHEDD
SEC_DEFAULT_AUTHENTICATION_METHODS = FS, PASSWORD, IDTOKENS, SCITOKENS, CLAIMTOBE
C_GAHP.SEC_CLIENT_AUTHENTICATION_METHODS = SCITOKENS
C_GAHP_WORKER_THREAD.SEC_CLIENT_AUTHENTICATION_METHODS = SCITOKENS
AUTH_SSL_SERVER_CERTFILE = %s
AUTH_SSL_SERVER_KEYFILE = %s
AUTH_SSL_CLIENT_CAFILE = %s
SSL_SKIP_HOST_CHECK = true
SCITOKENS_SERVER_AUDIENCE = %s
SEC_SCITOKENS_CACHE = %s
CERTIFICATE_MAPFILE = %s
CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS = True
GRIDMANAGER_JOB_PROBE_INTERVAL = 1
GRIDMANAGER_JOB_PROBE_RATE = 100
GRIDMANAGER_RESOURCE_PROBE_INTERVAL = 5
C_GAHP_CONTACT_SCHEDD_DELAY = 1
GRIDMANAGER_DEBUG = D_FULLDEBUG
C_GAHP_LOG = $(LOG)/CGAHPLog
C_GAHP_WORKER_THREAD_LOG = $(LOG)/CGAHPWorkerLog
C_GAHP_DEBUG = D_FULLDEBUG D_SECURITY
C_GAHP_WORKER_THREAD_DEBUG = D_FULLDEBUG D_SECURITY
COLLECTOR_DEBUG = D_SECURITY
`, certFile, keyFile, caFile, audience, cacheHome, mapfile))
	if err := h.WaitForSchedd(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	pool, err := h.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	resolve, _, err := htcondor.LocalDaemonAddress(pool, "SCHEDD")
	if err != nil {
		t.Fatal(err)
	}
	scheddAddr, err := resolve()
	if err != nil {
		t.Fatal(err)
	}
	// The "CE" is this schedd, by the Name it advertises, found through
	// its collector by host:port.
	located, err := htcondor.NewCollector(h.GetCollectorAddr()).LocateDaemon(t.Context(), "Schedd", "")
	if err != nil {
		t.Fatal(err)
	}
	collector, _, _ := strings.Cut(strings.Trim(h.GetCollectorAddr(), "<>"), "?")
	ce, err := annex.NewCE(annex.CEConfig{Name: "testce", Label: "Test CE", Collector: collector,
		Schedd: located.Name, Audience: audience, Groups: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			logs := globLogs(h.GetLogDir(), "Gridmanager*")
			logs = append(logs, globLogs(h.GetLogDir(), "CGAHP*")...)
			logs = append(logs, filepath.Join(h.GetLogDir(), "CollectorLog"), filepath.Join(h.GetLogDir(), "ScheddLog"))
			for _, p := range logs {
				data, _ := os.ReadFile(p) //nolint:gosec // the test's own logs
				if len(data) > 30000 {
					data = data[len(data)-30000:]
				}
				t.Logf("==== %s ====\n%s", filepath.Base(p), data)
			}
		}
	})

	f := newSiteAgentFixtureWith(t, nil, func(c *Config) {
		c.ScheddName = h.GetScheddName()
		c.ScheddAddr = scheddAddr
		c.Collector = htcondor.NewCollector(h.GetCollectorAddr())
		c.SigningKeyPath = h.GetSigningKeyPath()
		c.TrustDomain = h.GetTrustDomain()
		c.UIDDomain = h.GetTrustDomain()
		c.Annex = true
		c.JobIDTokenScopes = []string{"READ", "WRITE", "ADVERTISE_STARTD"}
		c.JobIDTokenGroups = "*"
		c.EnableIDP = true
		c.IDPIssuer = issuerBase
		c.AnnexCEs = []annex.CE{ce}
	}, nil)

	// The key the daemons verify with is the one this server publishes.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+idpJWKSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	jwks, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("JWKS: %d %s", resp.StatusCode, jwks)
	}
	cacheIssuerKeys(t, cacheHome, issuer, jwks)

	status, raw := f.asUser(t, owner, http.MethodPost, annexPath, AnnexLaunchRequest{
		Cluster: "ce:testce", Nodes: 2, Hours: 1, IdleMinutes: 5, TarballURL: testnet.HangUpURL(t) + "/condor.tar.gz",
	})
	if status != http.StatusCreated {
		t.Fatalf("launch: %d %s", status, raw)
	}
	var launched AnnexLaunchResponse
	if err := json.Unmarshal(raw, &launched); err != nil || len(launched.JobIDs) != 2 {
		t.Fatalf("launch: %s %v", raw, err)
	}

	// The CE accepts both glideins: the gridmanager records their job
	// ids there, and the list says they are in the CE's queue.
	for deadline := time.Now().Add(time.Minute); ; {
		status, raw = f.asUser(t, owner, http.MethodGet, annexPath, nil)
		var list AnnexGlideinList
		_ = json.Unmarshal(raw, &list)
		queued, held := 0, false
		for _, g := range list.Glideins {
			if g.Message == "In Test CE’s queue" {
				queued++
			}
			held = held || (g.JobStatus == 5 && g.Message != "Uploading the glidein")
		}
		if queued == 2 {
			break
		}
		if held || time.Now().After(deadline) {
			t.Fatalf("the glideins did not both reach the CE: %d %s", status, raw)
		}
		time.Sleep(time.Second)
	}

	// Each glidein's ScitokensFile is the SciToken in its own spool
	// directory; jti tells the tokens apart.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	schedd := htcondor.NewSchedd(h.GetScheddName(), scheddAddr)
	local, _, err := schedd.QueryWithOptions(ctx, annex.MarkerKind+` == "ce" && JobUniverse == 9`, &htcondor.QueryOptions{
		Projection: []string{"ClusterId", "ProcId", "Iwd", "ScitokensFile", "GlobalJobId"}, Limit: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(local) != 2 {
		t.Fatalf("%d CE glidein jobs in the queue, want 2", len(local))
	}
	jtiOf := map[string]string{}
	for _, ad := range local {
		iwd, _ := ad.EvaluateAttrString("Iwd")
		file, _ := ad.EvaluateAttrString("ScitokensFile")
		global, _ := ad.EvaluateAttrString("GlobalJobId")
		if iwd == "" || file != filepath.Join(iwd, annex.CETokenFile) {
			t.Errorf("job %s: ScitokensFile %q, Iwd %q", global, file, iwd)
			continue
		}
		data, err := os.ReadFile(file) //nolint:gosec // the job's own spool
		if err != nil {
			t.Fatalf("job %s's SciToken: %v", global, err)
		}
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(strings.TrimSpace(string(data)), claims); err != nil {
			t.Fatalf("job %s's SciToken does not parse: %v", global, err)
		}
		jti, _ := claims["jti"].(string)
		jtiOf[global] = jti
	}
	distinct := map[string]bool{}
	for _, jti := range jtiOf {
		distinct[jti] = true
	}
	if len(jtiOf) != 2 || len(distinct) != 2 {
		t.Fatalf("the glideins' tokens: %d jobs, %d distinct jtis; want 2 and 2", len(jtiOf), len(distinct))
	}

	// The jobs the CE has came in over SCITOKENS, each with its own
	// glidein's token, and carry neither the token nor its path.
	ads, _, err := schedd.QueryWithOptions(ctx, "AuthTokenIssuer == "+classadString(issuer), &htcondor.QueryOptions{
		Projection: []string{"ClusterId", "ProcId", "AuthTokenIssuer", "AuthTokenSubject", "AuthTokenScopes", "AuthTokenId",
			"SubmitterGlobalJobId", "TransferInput", "ScitokensFile", "xcount", "maxWallTime"},
		Limit: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ads) != 2 {
		t.Fatalf("%d jobs submitted with this server's SciToken, want the two glideins'", len(ads))
	}
	for _, ad := range ads {
		str := func(n string) string { v, _ := ad.EvaluateAttrString(n); return v }
		num := func(n string) int64 { v, _ := ad.EvaluateAttrInt(n); return v }
		from := str("SubmitterGlobalJobId")
		if want, ok := jtiOf[from]; !ok || want == "" || str("AuthTokenId") != want {
			t.Errorf("the CE's job from %q came with token id %q; that glidein's token has %q", from, str("AuthTokenId"), want)
		}
		if str("AuthTokenSubject") != owner || !strings.Contains(str("AuthTokenScopes"), "compute.create") {
			t.Errorf("the CE's job from %q came with token subject %q scopes %q", from, str("AuthTokenSubject"), str("AuthTokenScopes"))
		}
		if strings.Contains(str("TransferInput"), annex.CETokenFile) {
			t.Errorf("the CE was sent the SciToken: TransferInput %q", str("TransferInput"))
		}
		if _, ok := ad.Lookup("ScitokensFile"); ok && str("ScitokensFile") != "" {
			t.Errorf("the CE was given a token path: %q", str("ScitokensFile"))
		}
		if num("xcount") != 1 || num("maxWallTime") != 60 {
			t.Errorf("the CE was asked for xcount %d, maxWallTime %d", num("xcount"), num("maxWallTime"))
		}
	}

	for _, job := range launched.JobIDs {
		if status, raw := f.asUser(t, owner, http.MethodDelete, annexPath+"/"+job, nil); status != http.StatusNoContent {
			t.Fatalf("remove %s: %d %s", job, status, raw)
		}
	}
}
