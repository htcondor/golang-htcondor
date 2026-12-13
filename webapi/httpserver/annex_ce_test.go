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
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

const ceTestIssuer = "https://ap.example.org"

// testCEs are three HTCondor-CEs: one for the physics group, one for
// everyone, and one with no groups.
func testCEs(t *testing.T) []annex.CE {
	t.Helper()
	var out []annex.CE
	for _, c := range []annex.CEConfig{
		{Name: "osg", Label: "OSG CE", Collector: "ce.example.org", Groups: []string{"physics"}},
		{Name: "open", Collector: "open-ce.example.org:9620", Audience: "https://open-ce.example.org", Groups: []string{"*"}},
		{Name: "closed", Collector: "closed-ce.example.org"},
	} {
		ce, err := annex.NewCE(c)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ce)
	}
	return out
}

// withCEs turns on the identity provider, with an https issuer, and
// configures testCEs.
func withCEs(t *testing.T, more func(*Config)) func(*Config) {
	t.Helper()
	ces := testCEs(t)
	return func(c *Config) {
		c.EnableIDP = true
		c.IDPIssuer = ceTestIssuer
		c.AnnexCEs = ces
		if more != nil {
			more(c)
		}
	}
}

func annexClusterIDsOf(list AnnexClusterList, kind string) []string {
	var out []string
	for _, c := range list.Clusters {
		if c.Kind == kind {
			out = append(out, c.ID)
		}
	}
	slices.Sort(out)
	return out
}

// Each CE is listed to its groups only: everyone's to everyone, the
// physics group's to its members, the one with no groups to nobody. A
// caller whose groups cannot be read sees only everyone's.
func TestAnnexCEsListedToTheirGroups(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, withCEs(t, nil))
	for _, c := range []struct {
		name string
		auth func(*http.Request)
		want []string
	}{
		{"physics", f.session(t, "alice", "users", "physics"), []string{"ce:open", "ce:osg"}},
		{"not physics", f.session(t, "bob", "users"), []string{"ce:open"}},
		{"groups unknown", f.bearer(t, "alice"), []string{"ce:open"}},
	} {
		status, raw := f.do(t, c.auth, http.MethodGet, annexClustersPath, nil)
		if status != http.StatusOK {
			t.Fatalf("%s: %d %s", c.name, status, raw)
		}
		list := decodeAs[AnnexClusterList](t, raw)
		if got := annexClusterIDsOf(list, annex.KindCE); !slices.Equal(got, c.want) {
			t.Errorf("%s: CEs %v, want %v", c.name, got, c.want)
		}
		for _, n := range list.Notes {
			if n.Code == AnnexNoteCENeedsIssuer {
				t.Errorf("%s: note %+v with an issuer", c.name, n)
			}
		}
	}

	status, raw := f.do(t, f.session(t, "alice", "physics"), http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, raw)
	}
	var osg *AnnexCluster
	list := decodeAs[AnnexClusterList](t, raw)
	for i := range list.Clusters {
		if list.Clusters[i].ID == "ce:osg" {
			osg = &list.Clusters[i]
		}
	}
	if osg == nil || osg.Title != "OSG CE" || !osg.Ready || osg.DefaultAnnexName != "osg-alice" ||
		osg.CE == nil || osg.CE.Schedd != "ce.example.org" || osg.CE.Collector != "ce.example.org:9619" ||
		len(osg.Queues) != 1 || osg.Queues[0].Name != annex.CEQueue || osg.DefaultQueue != annex.CEQueue ||
		osg.Agent != nil || osg.Tapis != nil {
		t.Errorf("the OSG CE: %+v", osg)
	}
}

// Without the identity provider, or with an issuer that is not https,
// no CE is offered, the listing says which setting to turn on, and a
// launch is refused naming it.
func TestAnnexCEsNeedAnHTTPSIssuer(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		mutate  func(*Config)
		setting string
	}{
		{"no identity provider", func(c *Config) { c.EnableIDP = false }, "HTTP_API_ENABLE_IDP"},
		{"http issuer", func(c *Config) { c.IDPIssuer = "http://ap.example.org" }, "HTTP_API_IDP_ISSUER"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newAnnexFixture(t, withCEs(t, c.mutate))
			alice := f.session(t, "alice", "physics")
			status, raw := f.do(t, alice, http.MethodGet, annexClustersPath, nil)
			list := decodeAs[AnnexClusterList](t, raw)
			if status != http.StatusOK || len(annexClusterIDsOf(list, annex.KindCE)) != 0 {
				t.Fatalf("%d %s", status, raw)
			}
			noted := false
			for _, n := range list.Notes {
				noted = noted || (n.Code == AnnexNoteCENeedsIssuer && strings.Contains(n.Text, c.setting))
			}
			if !noted {
				t.Errorf("no note naming %s: %+v", c.setting, list.Notes)
			}
			status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "ce:open"})
			if status != http.StatusNotFound || !strings.Contains(string(raw), c.setting) {
				t.Errorf("launch: %d %s; want 404 naming %s", status, raw, c.setting)
			}
			if n := len(f.schedd.SubmittedJobs()); n != 0 {
				t.Errorf("%d jobs submitted", n)
			}
			if status, _ := f.do(t, nil, http.MethodGet, ceDiscoveryPath, nil); status != http.StatusNotFound {
				t.Errorf("discovery answered %d with no issuer", status)
			}
		})
	}
	// A caller allowed no CE is not told about them at all.
	f := newAnnexFixture(t, withCEs(t, func(c *Config) {
		c.EnableIDP = false
		c.AnnexCEs = c.AnnexCEs[:1]
	}))
	_, raw := f.do(t, f.session(t, "bob", "users"), http.MethodGet, annexClustersPath, nil)
	for _, n := range decodeAs[AnnexClusterList](t, raw).Notes {
		if n.Code == AnnexNoteCENeedsIssuer {
			t.Errorf("bob, allowed no CE, is told %+v", n)
		}
	}
}

// fetchJSON GETs path from the test server.
func fetchJSON(t *testing.T, f *annexFixture, path string, v any) {
	t.Helper()
	status, raw := f.do(t, nil, http.MethodGet, path, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, status, raw)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}

// publishedKey finds the key a SciTokens library would for iss: its
// discovery document, then the JWKS it names, served by this server.
func publishedKey(t *testing.T, f *annexFixture, iss, kid string) *rsa.PublicKey {
	t.Helper()
	u, err := url.Parse(iss + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	fetchJSON(t, f, u.Path, &meta)
	if meta.Issuer != iss {
		t.Errorf("discovery issuer %q, token iss %q", meta.Issuer, iss)
	}
	ju, err := url.Parse(meta.JWKSURI)
	if err != nil || ju.Scheme != "https" || ju.Host != u.Host {
		t.Fatalf("jwks_uri %q", meta.JWKSURI)
	}
	var jwks struct {
		Keys []struct{ Kty, Kid, Alg, N, E string } `json:"keys"`
	}
	fetchJSON(t, f, ju.Path, &jwks)
	for _, k := range jwks.Keys {
		if k.Kid != kid {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || k.Kty != "RSA" || k.Alg != "RS256" {
			t.Fatalf("JWKS key %+v", k)
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	t.Fatalf("no key %q in the JWKS", kid)
	return nil
}

// A launch on a CE submits Condor-C glideins to the CE's schedd, each
// with its own SciToken for alice in its sandbox, which verifies against
// the key this server publishes for the token's issuer and carries the
// CE's audience and the compute scopes, for the glidein's hours and its
// queue allowance.
func TestAnnexLaunchOnACE(t *testing.T) { //nolint:gocyclo // one launch, every fact about it
	t.Parallel()
	f := newAnnexFixture(t, withCEs(t, nil))
	alice := f.session(t, "alice", "users", "physics")
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{
		Cluster: "ce:osg", Nodes: 2, Hours: 6, Cores: 4,
	})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	resp := decodeAs[AnnexLaunchResponse](t, raw)
	if len(resp.JobIDs) != 2 || resp.Cluster != "ce:osg" || resp.AnnexName != "osg-alice" || resp.Queue != annex.CEQueue ||
		resp.Cores != 4 || resp.TokenRenewed {
		t.Fatalf("response %+v", resp)
	}

	ads := submittedAds(t, f.schedd.SubmittedJobs())
	for _, id := range resp.JobIDs {
		ad := ads[id]
		if ad == nil {
			t.Fatalf("no submitted job %s", id)
		}
		for name, want := range map[string]string{
			"GridResource": "condor ce.example.org ce.example.org:9619", "SiteAnnexKind": "ce",
			"SiteAnnexCluster": "ce:osg", "TransferInput": "idtoken,ce.scitoken", "remote_TransferInput": "idtoken",
		} {
			if got := annexAdStr(ad, name); got != want {
				t.Errorf("%s %s = %q, want %q", id, name, got, want)
			}
		}
		for name, want := range map[string]int64{"xcount": 4, "maxMemory": 4 * annex.CEMemoryPerCoreMB, "maxWallTime": 360} {
			if got := annexAdNum(ad, name); got != want {
				t.Errorf("%s %s = %d, want %d", id, name, got, want)
			}
		}
		if e, ok := ad.Lookup("ScitokensFile"); !ok || !strings.Contains(e.String(), annex.CETokenFile) {
			t.Errorf("%s ScitokensFile = %v", id, e)
		}
	}

	spools := f.schedd.Spools()
	if len(spools) != 2 {
		t.Fatalf("%d spools, want one per glidein", len(spools))
	}
	jtis := map[string]bool{}
	for _, sp := range spools {
		files := map[string]int{}
		for i, n := range sp.Names {
			files[n] = i
		}
		if _, ok := files[annex.TokenFile]; !ok {
			t.Errorf("spool of %v has no IDTOKEN: %v", sp.IDs, sp.Names)
		}
		ci, ok := files[annex.CETokenFile]
		if !ok || sp.Modes[ci]&0o077 != 0 {
			t.Fatalf("spool of %v: no %s readable by its owner alone (%v %v)", sp.IDs, annex.CETokenFile, sp.Names, sp.Modes)
		}
		var kid string
		claims := jwt.MapClaims{}
		tok, err := jwt.ParseWithClaims(string(sp.Contents[ci]), claims, func(tok *jwt.Token) (any, error) {
			kid, _ = tok.Header["kid"].(string)
			iss, _ := tok.Claims.GetIssuer()
			return publishedKey(t, f, iss, kid), nil
		}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(ceTestIssuer+ceIssuerPath),
			jwt.WithAudience("ce.example.org:9619"), jwt.WithSubject("alice"), jwt.WithExpirationRequired(),
			jwt.WithIssuedAt())
		if err != nil || !tok.Valid {
			t.Fatalf("the CE token does not verify against the published key: %v", err)
		}
		if kid != idpKeyID {
			t.Errorf("kid %q", kid)
		}
		if claims["scope"] != "compute.create compute.read compute.modify compute.cancel" || claims["wlcg.ver"] != "1.0" {
			t.Errorf("scope %v, wlcg.ver %v", claims["scope"], claims["wlcg.ver"])
		}
		exp, _ := claims.GetExpirationTime()
		if want := time.Now().Add(6*time.Hour + annex.QueueWaitSeconds*time.Second); exp == nil ||
			exp.Before(want.Add(-time.Minute)) || exp.After(want.Add(time.Minute)) {
			t.Errorf("exp %v, want about %v", exp, want)
		}
		jti, _ := claims["jti"].(string)
		if jti == "" || len(jti) > 16 {
			t.Errorf("jti %q", jti)
		}
		jtis[jti] = true
	}
	if len(jtis) != 2 {
		t.Errorf("the glideins share a SciToken: %v", jtis)
	}

	// Listed under the CE's label.
	_, raw = f.do(t, alice, http.MethodGet, annexPath, nil)
	for _, g := range decodeAs[AnnexGlideinList](t, raw).Glideins {
		if g.Kind != annex.KindCE || g.Title != "OSG CE" || g.Message != "Submitting to OSG CE" {
			t.Errorf("glidein %+v", g)
		}
	}
}

// The CE token is not renewed, so a CE launch is held to the hours its
// token can cover with the queue allowance within
// HTTP_API_JOB_IDTOKEN_MAX_LIFETIME: 96 with the default seven days.
// Longer is refused naming the setting; the listing offers no more.
func TestAnnexCETokenCoversTheLaunch(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, withCEs(t, nil))
	alice := f.session(t, "alice", "users")
	_, raw := f.do(t, alice, http.MethodGet, annexClustersPath, nil)
	for _, c := range decodeAs[AnnexClusterList](t, raw).Clusters {
		if c.ID == "ce:open" && (len(c.Queues) != 1 || c.Queues[0].MaxHours != 96) {
			t.Errorf("ce:open queues %+v, want at most 96 hours", c.Queues)
		}
	}
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "ce:open", Hours: 97})
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME") ||
		!strings.Contains(string(raw), "at most 96 hours") {
		t.Errorf("97 hours: %d %s", status, raw)
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Fatalf("%d jobs submitted", n)
	}
	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "ce:open", Hours: 96})
	if status != http.StatusCreated {
		t.Fatalf("96 hours: %d %s", status, raw)
	}
	for _, sp := range f.schedd.Spools() {
		for i, n := range sp.Names {
			if n != annex.CETokenFile {
				continue
			}
			claims := jwt.MapClaims{}
			if _, _, err := jwt.NewParser().ParseUnverified(string(sp.Contents[i]), claims); err != nil {
				t.Fatal(err)
			}
			exp, _ := claims.GetExpirationTime()
			if want := time.Now().Add(96*time.Hour + annex.QueueWaitSeconds*time.Second); exp == nil ||
				exp.Before(want.Add(-time.Minute)) || exp.After(want.Add(time.Minute)) {
				t.Errorf("exp %v, want about %v", exp, want)
			}
			if claims["aud"] != "https://open-ce.example.org" {
				t.Errorf("aud %v, want the CE's configured audience", claims["aud"])
			}
		}
	}

	// A limit that covers the queue allowance and two hours: a launch
	// that names no hours gets two, as the queue's default.
	f = newAnnexFixture(t, withCEs(t, func(c *Config) {
		c.JobIDTokenMaxLifetime = annex.QueueWaitSeconds*time.Second + 2*time.Hour
	}))
	status, raw = f.do(t, f.session(t, "alice", "users"), http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "ce:open"})
	if status != http.StatusCreated || decodeAs[AnnexLaunchResponse](t, raw).Hours != 2 {
		t.Errorf("no hours, under a limit of three days and two hours: %d %s", status, raw)
	}

	// A limit that cannot cover the queue allowance and an hour offers
	// no CE, says why naming the setting, and refuses a launch naming it.
	f = newAnnexFixture(t, withCEs(t, func(c *Config) {
		c.JobIDTokenMaxLifetime = annex.QueueWaitSeconds*time.Second + 59*time.Minute
	}))
	alice = f.session(t, "alice", "users")
	status, raw = f.do(t, alice, http.MethodGet, annexClustersPath, nil)
	list := decodeAs[AnnexClusterList](t, raw)
	noted := false
	for _, n := range list.Notes {
		noted = noted || (n.Code == AnnexNoteCETokenLifetime && strings.Contains(n.Text, "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME"))
	}
	if status != http.StatusOK || len(annexClusterIDsOf(list, annex.KindCE)) != 0 || !noted {
		t.Errorf("listing under a short limit: %d %s", status, raw)
	}
	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "ce:open", Hours: 1})
	if status != http.StatusNotFound || !strings.Contains(string(raw), "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME") {
		t.Errorf("launch under a short limit: %d %s", status, raw)
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Errorf("%d jobs submitted", n)
	}
}

// What a CE cannot be asked for is refused before anything is
// submitted; so is a CE the caller is not allowed.
func TestAnnexCELaunchRefusals(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, withCEs(t, nil))
	alice := f.session(t, "alice", "users", "physics")
	for name, c := range map[string]struct {
		auth   func(*http.Request)
		req    AnnexLaunchRequest
		status int
		want   string
	}{
		"GPUs":          {alice, AnnexLaunchRequest{Cluster: "ce:osg", GPUs: 1}, http.StatusBadRequest, "a CE routes"},
		"allocation":    {alice, AnnexLaunchRequest{Cluster: "ce:osg", Project: "abc123"}, http.StatusBadRequest, "takes no allocation"},
		"until removed": {alice, AnnexLaunchRequest{Cluster: "ce:osg", Indefinite: true}, http.StatusBadRequest, "until removed"},
		"batch options": {alice, AnnexLaunchRequest{Cluster: "ce:osg", Customize: &annex.Customization{BatchArgs: "--qos=x"}},
			http.StatusBadRequest, "batch options"},
		"SciToken attribute": {alice, AnnexLaunchRequest{Cluster: "ce:osg",
			Customize: &annex.Customization{JobAttributes: map[string]string{"ScitokensFile": `"/tmp/x"`}}}, //nolint:gosec // G101: an attribute name
			http.StatusBadRequest, "ScitokensFile"},
		"not in its groups": {f.session(t, "bob", "users"), AnnexLaunchRequest{Cluster: "ce:osg"}, http.StatusNotFound, "no cluster"},
		"nobody's":          {alice, AnnexLaunchRequest{Cluster: "ce:closed"}, http.StatusNotFound, "no cluster"},
		"Tapis options":     {alice, AnnexLaunchRequest{Cluster: "ce:osg", Scratch: "/scratch/a"}, http.StatusBadRequest, "TACC"},
	} {
		status, raw := f.do(t, c.auth, http.MethodPost, annexPath, c.req)
		if status != c.status || !strings.Contains(string(raw), c.want) {
			t.Errorf("%s: %d %s; want %d with %q", name, status, raw, c.status, c.want)
		}
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Errorf("%d jobs submitted", n)
	}
}

// A CE's annexes are customized as other clusters' are, except for
// batch options, which a CE does not take; a launch uses what is saved,
// sending the execute-point configuration to the CE and the SciToken
// still not.
func TestAnnexCECustomization(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, withCEs(t, nil))
	alice := f.session(t, "alice", "users", "physics")
	status, raw := f.do(t, alice, http.MethodGet, customizePath("ce:osg", ""), nil)
	if got := decodeAs[AnnexCustomization](t, raw); status != http.StatusOK || got.Cluster != "ce:osg" || got.AnnexName != "osg-alice" {
		t.Fatalf("GET: %d %s", status, raw)
	}
	status, raw = f.do(t, alice, http.MethodPut, customizePath("ce:osg", ""), annex.Customization{BatchArgs: "--qos=high"})
	if e := decodeAs[annexFieldError](t, raw); status != http.StatusBadRequest || e.Field != annex.FieldBatchArgs {
		t.Errorf("batch options on a CE: %d %s", status, raw)
	}
	put := annex.Customization{JobAttributes: map[string]string{"ProjectName": `"PATh"`}, ExecuteConfig: "A = 1"}
	if status, raw := f.do(t, alice, http.MethodPut, customizePath("ce:osg", ""), put); status != http.StatusOK {
		t.Fatalf("PUT: %d %s", status, raw)
	}
	// Only a CE the caller is offered.
	if status, raw := f.do(t, f.session(t, "bob", "users"), http.MethodGet, customizePath("ce:osg", ""), nil); status != http.StatusNotFound {
		t.Errorf("bob's GET of the physics CE: %d %s", status, raw)
	}

	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "ce:osg"})
	if status != http.StatusCreated {
		t.Fatalf("launch: %d %s", status, raw)
	}
	for id, ad := range submittedAds(t, f.schedd.SubmittedJobs()) {
		if annexAdStr(ad, "ProjectName") != "PATh" || annexAdStr(ad, "remote_TransferInput") != "idtoken,"+annex.ConfigFile ||
			annexAdStr(ad, "TransferInput") != "idtoken,"+annex.ConfigFile+","+annex.CETokenFile {
			t.Errorf("%s: ProjectName %q remote_TransferInput %q TransferInput %q", id, annexAdStr(ad, "ProjectName"),
				annexAdStr(ad, "remote_TransferInput"), annexAdStr(ad, "TransferInput"))
		}
	}
	for _, sp := range f.schedd.Spools() {
		if !slices.Contains(sp.Names, annex.ConfigFile) || !slices.Contains(sp.Names, annex.CETokenFile) {
			t.Errorf("spool of %v: %v", sp.IDs, sp.Names)
		}
	}
}

// A glidein whose input files do not name the SciToken is refused it
// before anything is minted: the schedd would drop the file without a
// word, and the gridmanager would find no token.
func TestAnnexCETokenMustBeAnInputFile(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, withCEs(t, nil))
	sf, err := htcondor.ParseSubmitFile(strings.NewReader("universe = grid\ngrid_resource = condor ce.example.org ce.example.org:9619\n" +
		"executable = " + annex.ExecutableName + "\ntransfer_input_files = " + annex.TokenFile + "\nqueue\n"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := sf.Submit(7)
	if err != nil {
		t.Fatal(err)
	}
	minted := 0
	plan := &jobIDTokenPlan{Name: annex.TokenFile, Scopes: annex.TokenScopes, Lifetime: time.Hour, Subject: "alice@test.domain"}
	_, err = f.s.spoolGlidein(t.Context(), res.ProcAds[0], plan, "", func() (*ceToken, error) {
		minted++
		return nil, errors.New("not reached")
	})
	if err == nil || !strings.Contains(err.Error(), annex.CETokenFile) || minted != 0 {
		t.Errorf("spooling without %s in the input files: %v (minted %d)", annex.CETokenFile, err, minted)
	}
	if n := len(f.schedd.Spools()); n != 0 {
		t.Errorf("%d spools", n)
	}
}

// The CE token issuer's discovery document is served only where CE
// annexes can be launched: annexes on and a CE configured.
func TestAnnexCEDiscoveryOnlyWithCEs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		mutate func(*Config)
		status int
	}{
		{"CEs", nil, http.StatusOK},
		{"annexes off", func(c *Config) { c.Annex = false }, http.StatusNotFound},
		{"no CEs", func(c *Config) { c.AnnexCEs = nil }, http.StatusNotFound},
	} {
		f := newAnnexFixture(t, withCEs(t, c.mutate))
		if status, raw := f.do(t, nil, http.MethodGet, ceDiscoveryPath, nil); status != c.status {
			t.Errorf("%s: %d %s, want %d", c.name, status, raw, c.status)
		}
	}
}
