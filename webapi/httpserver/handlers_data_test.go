package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// The data API, through the real routes: authentication, the scope gate,
// and the handlers, with a federation served from loopback.

// testFederation is a discovery host, director and origin in one TLS
// server. The director redirects every PROPFIND back to the same server
// under /origin.
type testFederation struct {
	host     string
	requests atomic.Int32
	// origin answers a PROPFIND for a path; nil answers with listings.
	origin func(w http.ResponseWriter, objectPath string)
	// listings by object path, as an origin would return them.
	listings map[string]string
	// objects by object path: what a GET reads, and a PROPFIND with
	// Depth: 0 describes.
	objects map[string]string
	// client trusts the federation's certificate, which its token
	// endpoint shares.
	client *http.Client
	// tokenRequests counts refreshes at /token, which answers with
	// accessToken; the origin lists /pub/private only with it.
	tokenRequests atomic.Int32
	accessToken   string
	// token answers /token in place of the default when set.
	token func(w http.ResponseWriter, r *http.Request)
	// originAuth is the Authorization the origin last saw.
	originAuth atomic.Value
}

func newTestFederation(t *testing.T) (*testFederation, *pelican.Lister) {
	t.Helper()
	tf := &testFederation{listings: map[string]string{
		"/pub/data": multistatusOf(
			[2]string{"/pub/data/", "collection"},
			[2]string{"/pub/data/a.txt", ""},
			[2]string{"/pub/data/runs", "collection"},
		),
		"/pub/data/runs": multistatusOf(
			[2]string{"/pub/data/runs/", "collection"},
			[2]string{"/pub/data/runs/1.out", ""},
		),
		"/pub/home/alice": multistatusOf(
			[2]string{"/pub/home/alice/", "collection"},
			[2]string{"/pub/home/alice/mine.csv", ""},
		),
		"/pub/private/alice": multistatusOf(
			[2]string{"/pub/private/alice/", "collection"},
			[2]string{"/pub/private/alice/secret.csv", ""},
		),
	}, objects: map[string]string{
		"/pub/data/a.txt":               "alpha\n",
		"/pub/data/runs/1.out":          "one\n",
		"/pub/private/alice/secret.csv": "x,y\n",
	}, accessToken: "tok-alice"}
	var self string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/.well-known/pelican-configuration":
			_, _ = fmt.Fprintf(w, `{"director_endpoint": %q}`, self)
		case r.URL.Path == "/token":
			tf.tokenRequests.Add(1)
			if tf.token != nil {
				tf.token(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token": %q, "token_type": "bearer", "expires_in": 600}`, tf.accessToken)
		case strings.HasPrefix(r.URL.Path, "/origin/"):
			tf.requests.Add(1)
			objectPath := strings.TrimPrefix(r.URL.Path, "/origin")
			tf.originAuth.Store(r.Header.Get("Authorization"))
			if strings.HasPrefix(objectPath, "/pub/private") && r.Header.Get("Authorization") != "Bearer "+tf.accessToken {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if tf.origin != nil {
				tf.origin(w, objectPath)
				return
			}
			if content, ok := tf.objects[objectPath]; ok {
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(content))
					return
				}
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write([]byte(objectStatOf(objectPath, len(content))))
				return
			}
			if r.Method == http.MethodGet && tf.listings[objectPath] != "" {
				// An origin answers a read of a collection with a page.
				_, _ = w.Write([]byte("<html>a collection</html>"))
				return
			}
			body, ok := tf.listings[objectPath]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(body))
		default:
			tf.requests.Add(1)
			w.Header().Set("Location", self+"/origin"+r.URL.EscapedPath())
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(srv.Close)
	self = srv.URL
	u, _ := url.Parse(srv.URL)
	tf.host = u.Host
	tf.client = srv.Client()
	return tf, pelican.NewWithClient(srv.Client())
}

func multistatusOf(entries ...[2]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
	for _, e := range entries {
		rt := "<D:resourcetype/>"
		if e[1] == "collection" {
			rt = "<D:resourcetype><D:collection/></D:resourcetype>"
		}
		fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop>`+
			`<D:getcontentlength>7</D:getcontentlength>%s</D:prop>`+
			`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, e[0], rt)
	}
	b.WriteString(`</D:multistatus>`)
	return b.String()
}

func objectStatOf(objectPath string, size int) string {
	return fmt.Sprintf(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`+
		`<D:response><D:href>%s</D:href><D:propstat><D:prop>`+
		`<D:getcontentlength>%d</D:getcontentlength>`+
		`<D:getlastmodified>Wed, 20 May 2026 17:48:34 GMT</D:getlastmodified><D:resourcetype/></D:prop>`+
		`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, objectPath, size)
}

// newDataServer is a server with three data sources over the test
// federation -- osdf at /pub/data, home at /pub/home/{user}, and broken,
// which has no federation -- authenticating callers by X-Test-User.
func newDataServer(t *testing.T) (*Server, *testFederation) {
	t.Helper()
	return newDataServerWith(t, nil)
}

// newDataServerWith is newDataServer with more configuration, given the
// test federation's host.
func newDataServerWith(t *testing.T, extra func(host string) []string) (*Server, *testFederation) {
	t.Helper()
	server, err := NewServer(Config{
		Logger:                   testLogger(t),
		ScheddName:               "test-schedd",
		ScheddAddr:               "127.0.0.1:0",
		UserHeader:               "X-Test-User",
		UserHeaderTrustAnyUnsafe: true,
		SigningKeyPath:           writeTestSigningKey(t),
		// identifiedBearer's tokens are issued by test.domain.
		TrustDomain:  "test.domain",
		UIDDomain:    "test.domain",
		Collector:    htcondor.NewCollector("127.0.0.1:0"),
		OAuth2DBPath: t.TempDir() + "/sessions.db",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	tf, lister := newTestFederation(t)
	server.data.Lister = lister

	lines := []string{
		"HTTP_API_DATA_SOURCES = osdf, home, broken",
		"HTTP_API_DATA_SOURCE_OSDF_FEDERATION = " + tf.host,
		"HTTP_API_DATA_SOURCE_OSDF_ROOT = /pub/data",
		"HTTP_API_DATA_SOURCE_HOME_FEDERATION = " + tf.host,
		"HTTP_API_DATA_SOURCE_HOME_ROOT = /pub/home/{user}",
		"HTTP_API_DATA_SOURCE_BROKEN_ROOT = /pub/data",
	}
	if extra != nil {
		lines = append(lines, extra(tf.host)...)
	}
	cfg, err := config.NewFromReader(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("parse the test configuration: %v", err)
	}
	server.SetConnectorConfig(cfg)
	server.setupRoutes()
	return server, tf
}

// serveData sends one request as user (by header, or anonymously when
// user is empty) and returns the status and body.
func serveData(t *testing.T, server *Server, method, target, user string, header ...string) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	req.Header.Set("Accept", "application/json")
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func decodeListing(t *testing.T, body string) dataapi.Listing {
	t.Helper()
	var got dataapi.Listing
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return got
}

func TestTheDataSourcesAreTheUsableOnes(t *testing.T) {
	server, _ := newDataServer(t)
	status, body := serveData(t, server, http.MethodGet, "/api/v1/data", "alice")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	var got []dataapi.Source
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	host := server.connectorConfig.DataSources()[1].Federation
	want := []dataapi.Source{
		{Name: "home", Federation: host, Root: "/pub/home/alice", List: "/api/v1/data/home/list"},
		{Name: "osdf", Federation: host, Root: "/pub/data", List: "/api/v1/data/osdf/list"},
	}
	if len(got) != len(want) {
		t.Fatalf("sources = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("source %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestAListingNamesEachObjectWithItsURL(t *testing.T) {
	server, tf := newDataServer(t)

	status, body := serveData(t, server, http.MethodGet, "/api/v1/data/osdf/list", "alice")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	got := decodeListing(t, body)
	if got.Source != "osdf" || got.Path != "/pub/data" || len(got.Entries) != 2 {
		t.Fatalf("listing = %+v", got)
	}
	a, runs := got.Entries[0], got.Entries[1]
	if a.Name != "a.txt" || a.Path != "/pub/data/a.txt" || a.Collection || a.Size != 7 ||
		a.URL != "pelican://"+tf.host+"/pub/data/a.txt" {
		t.Errorf("a.txt = %+v", a)
	}
	if runs.Name != "runs" || !runs.Collection || runs.Size != 0 {
		t.Errorf("runs = %+v", runs)
	}

	status, body = serveData(t, server, http.MethodGet, "/api/v1/data/osdf/list?path=/pub/data/runs", "alice")
	if status != http.StatusOK {
		t.Fatalf("runs: status %d: %s", status, body)
	}
	if got := decodeListing(t, body); got.Path != "/pub/data/runs" || len(got.Entries) != 1 ||
		got.Entries[0].Path != "/pub/data/runs/1.out" {
		t.Errorf("runs listing = %+v", got)
	}
}

// The JSON field names are the API; a rename breaks every caller.
func TestAListingsFieldNames(t *testing.T) {
	server, _ := newDataServer(t)
	_, body := serveData(t, server, http.MethodGet, "/api/v1/data/osdf/list", "alice")
	var raw struct {
		Source  string                       `json:"source"`
		Path    string                       `json:"path"`
		Entries []map[string]json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal([]byte(body), &raw); err != nil || len(raw.Entries) == 0 {
		t.Fatalf("decode %q: %v", body, err)
	}
	for _, field := range []string{"name", "path", "url", "collection", "size"} {
		if _, ok := raw.Entries[0][field]; !ok {
			t.Errorf("an entry has no %q: %s", field, body)
		}
	}
}

// A bearer works as well as a browser does. The bearer's subject is qualified; the per-user
// root is filled with the bare name.
func TestABearerListsItsOwnArea(t *testing.T) {
	server, _ := newDataServer(t)
	status, body := serveData(t, server, http.MethodGet, "/api/v1/data/home/list", "",
		"Authorization", "Bearer "+identifiedBearer(t, server.Handler))
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	if got := decodeListing(t, body); got.Path != "/pub/home/alice" || len(got.Entries) != 1 ||
		got.Entries[0].Name != "mine.csv" {
		t.Errorf("listing = %+v", got)
	}
}

// What a caller pastes -- an entry's url, a path relative to the root, a
// directory with its trailing slash -- names the same collection as its
// path.
func TestAListingAcceptsTheFormsACallerPastes(t *testing.T) {
	server, tf := newDataServer(t)
	for _, p := range []string{
		"/pub/data/runs",
		"/pub/data/runs/",
		"runs",
		"runs/",
		"pelican://" + tf.host + "/pub/data/runs",
		"PELICAN://" + strings.ToUpper(tf.host) + "/pub/data/runs",
	} {
		status, body := serveData(t, server, http.MethodGet,
			"/api/v1/data/osdf/list?path="+url.QueryEscape(p), "alice")
		if status != http.StatusOK {
			t.Errorf("%q: status %d: %s", p, status, body)
			continue
		}
		if got := decodeListing(t, body); got.Path != "/pub/data/runs" || len(got.Entries) != 1 {
			t.Errorf("%q: listing = %+v", p, got)
		}
	}
}

// A listing stays under the caller's root, so the endpoint is not a way
// to browse the rest of the federation -- or another user's area.
func TestAListingStaysUnderTheCallersRoot(t *testing.T) {
	server, tf := newDataServer(t)
	for _, tc := range []struct{ source, path string }{
		{"osdf", "/pub"}, {"osdf", "/"}, {"osdf", "/pub/database"}, {"osdf", "/pub/data/../secret"},
		{"osdf", "/pub//data"}, {"osdf", "/pub/data/a\x01b"}, {"osdf", "../secret"},
		{"home", "/pub/home/bob"}, {"home", "/pub/home"}, {"home", "/pub/home/alice2"},
		// URLs: another federation, a scheme that names none, the OSDF's
		// own schemes for a source that is not the OSDF, above the root.
		{"osdf", "pelican://elsewhere.example/pub/data"},
		{"osdf", "https://" + tf.host + "/pub/data"},
		{"osdf", "osdf:///pub/data"},
		{"osdf", "pelican://" + tf.host + "/pub"},
		{"osdf", "pelican://" + tf.host + "/pub/data?recursive=true"},
		// Dot segments a server on the way could still decode.
		{"osdf", "/pub/data/%2e%2e/secret"},
		{"osdf", "/pub/data/%252e%252e/secret"},
		{"osdf", "%2e%2e/secret"},
		{"osdf", "/pub/data/..;x/secret"},
		{"osdf", `/pub/data/..\secret`},
		{"osdf", "/pub/data/%00"},
		{"osdf", "pelican://" + tf.host + "/pub/data/%2e%2e/secret"},
		{"osdf", "pelican://" + tf.host + "/pub/data/%252e%252e/secret"},
		{"home", "/pub/home/alice/%2e%2e/bob"},
	} {
		status, body := serveData(t, server, http.MethodGet,
			"/api/v1/data/"+tc.source+"/list?path="+url.QueryEscape(tc.path), "alice")
		if status != http.StatusBadRequest {
			t.Errorf("%s %q: status %d (%s), want 400", tc.source, tc.path, status, body)
		}
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times for paths that were refused", n)
	}
}

func TestAListingsFailuresAreReported(t *testing.T) {
	for _, tc := range []struct {
		name         string
		origin, want int
		says         string
	}{
		{"protected", http.StatusForbidden, http.StatusForbidden, "is not public"},
		{"missing", http.StatusNotFound, http.StatusNotFound, "does not exist"},
		{"broken origin", http.StatusInternalServerError, http.StatusBadGateway, "could not list /pub/data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, tf := newDataServer(t)
			tf.origin = func(w http.ResponseWriter, _ string) { w.WriteHeader(tc.origin) }
			status, body := serveData(t, server, http.MethodGet, "/api/v1/data/osdf/list", "alice")
			if status != tc.want || !strings.Contains(body, tc.says) {
				t.Errorf("status %d body %q, want %d mentioning %q", status, body, tc.want, tc.says)
			}
		})
	}
}

func TestTheDataAPINeedsACaller(t *testing.T) {
	server, tf := newDataServer(t)
	for _, target := range []string{"/api/v1/data", "/api/v1/data/osdf/list"} {
		if status, _ := serveData(t, server, http.MethodGet, target, ""); status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", target, status)
		}
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times for an anonymous caller", n)
	}
}

func TestOnlyAUsableSourceLists(t *testing.T) {
	server, tf := newDataServer(t)
	for _, target := range []string{
		"/api/v1/data/broken/list", "/api/v1/data/nobody/list", "/api/v1/data/osdf", "/api/v1/data/osdf/other", "/api/v1/data/",
	} {
		if status, body := serveData(t, server, http.MethodGet, target, "alice"); status != http.StatusNotFound {
			t.Errorf("%s: status %d (%s), want 404", target, status, body)
		}
	}
	for _, target := range []string{"/api/v1/data", "/api/v1/data/osdf/list"} {
		if status, _ := serveData(t, server, http.MethodPost, target, "alice"); status != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d, want 405", target, status)
		}
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times", n)
	}
}

// A placementd account outside UID_DOMAIN shares its Owner with a local
// user of the same name, so it gets no per-user root -- but a fixed one
// is anybody's.
func TestAForeignPlacementAccountHasNoPerUserRoot(t *testing.T) {
	data := (&Handler{uidDomain: "test.htcondor.org"}).newDataService()
	home := connectors.DataSource{Name: "home", Federation: "osg-htc.org", Root: "/pub/home/{user}"}
	fixed := connectors.DataSource{Name: "osdf", Federation: "osg-htc.org", Root: "/pub/data"}
	scoped := ownerscope.WithUserScope(context.Background())

	if root, err := data.Root(scoped, "alice@elsewhere.edu", home); err == nil {
		t.Errorf("a foreign account got the per-user root %q", root)
	}
	if root, err := data.Root(scoped, "alice@test.htcondor.org", home); err != nil || root != "/pub/home/alice" {
		t.Errorf("a placement account in UID_DOMAIN: %q, %v", root, err)
	}
	if root, err := data.Root(scoped, "alice@elsewhere.edu", fixed); err != nil || root != "/pub/data" {
		t.Errorf("a fixed root: %q, %v", root, err)
	}
	if root, err := data.Root(context.Background(), "alice@elsewhere.edu", home); err != nil || root != "/pub/home/alice" {
		t.Errorf("an ordinary caller: %q, %v", root, err)
	}
}
