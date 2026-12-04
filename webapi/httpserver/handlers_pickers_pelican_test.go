package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// A public chooser: listed without a connector, and listing through
// this server.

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
	}}
	var self string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/.well-known/pelican-configuration":
			_, _ = fmt.Fprintf(w, `{"director_endpoint": %q}`, self)
		case strings.HasPrefix(r.URL.Path, "/origin/"):
			tf.requests.Add(1)
			objectPath := strings.TrimPrefix(r.URL.Path, "/origin")
			if tf.origin != nil {
				tf.origin(w, objectPath)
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

// newPublicPickerFixture configures one public chooser, "osdf", rooted
// at /pub/data in the test federation, beside the usual Drive connector.
func newPublicPickerFixture(t *testing.T, extra ...string) (*connectFixture, *testFederation) {
	t.Helper()
	f := newConnectFixtureOpts(t, "smith_lab", false)
	tf, lister := newTestFederation(t)
	f.h.pelicanLister = lister

	lines := append([]string{
		"HTTP_API_CONNECTORS = builtin:gdrive",
		"HTTP_API_CONNECTOR_BUILTIN_GDRIVE_GROUPS = smith_lab",
		"HTTP_API_PICKERS = osdf",
		"HTTP_API_PICKER_OSDF_PROVIDER = pelican",
		"HTTP_API_PICKER_OSDF_FEDERATION = " + tf.host,
		"HTTP_API_PICKER_OSDF_ROOT = /pub/data",
	}, extra...)
	cfg, err := config.NewFromReader(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("parse the test configuration: %v", err)
	}
	f.h.SetConnectorConfig(cfg)

	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/pickers":
			f.h.handlePickers(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/v1/pickers/"):
			f.h.handlePickerItem(w, r)
		case strings.HasPrefix(r.URL.Path, "/picker/"):
			f.h.handlePickerScript(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	return f, tf
}

func decodePickers(t *testing.T, f *connectFixture, c *http.Client) []Picker {
	t.Helper()
	resp := f.get(t, c, "/api/v1/pickers", "application/json")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(t, resp))
	}
	var got []Picker
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// Listed for anybody signed in, connector or not: public data has no
// connector whose groups could gate it.
func TestAPublicChooserIsOfferedWithoutAConnector(t *testing.T) {
	f, tf := newPublicPickerFixture(t)
	c := f.login(t, "mallory", "other_lab")

	got := decodePickers(t, f, c)
	if len(got) != 1 {
		t.Fatalf("pickers = %+v, want the public chooser", got)
	}
	want := Picker{
		Name:            "osdf",
		Provider:        "pelican",
		List:            "/api/v1/pickers/osdf/list",
		Root:            "/pub/data",
		ReferencePrefix: "pelican://" + tf.host,
	}
	if got[0] != want {
		t.Errorf("picker = %+v, want %+v", got[0], want)
	}
}

func listOf(t *testing.T, f *connectFixture, c *http.Client, query string) (int, []pelican.Entry, string) {
	t.Helper()
	resp := f.get(t, c, "/api/v1/pickers/osdf/list"+query, "application/json")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, readBody(t, resp)
	}
	var entries []pelican.Entry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, entries, ""
}

func hrefs(entries []pelican.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Href)
	}
	return out
}

func TestAPublicChooserListsItsRootAndBelow(t *testing.T) {
	f, _ := newPublicPickerFixture(t)
	c := f.login(t, "alice")

	status, entries, body := listOf(t, f, c, "")
	if status != http.StatusOK {
		t.Fatalf("root: status %d: %s", status, body)
	}
	if got, want := strings.Join(hrefs(entries), " "), "/pub/data /pub/data/a.txt /pub/data/runs"; got != want {
		t.Errorf("root lists %q, want %q", got, want)
	}
	if !entries[2].IsCollection || entries[1].IsCollection || entries[1].ContentLength != 7 {
		t.Errorf("entries = %+v", entries)
	}

	status, entries, body = listOf(t, f, c, "?path=/pub/data/runs")
	if status != http.StatusOK {
		t.Fatalf("runs: status %d: %s", status, body)
	}
	if got, want := strings.Join(hrefs(entries), " "), "/pub/data/runs /pub/data/runs/1.out"; got != want {
		t.Errorf("runs lists %q, want %q", got, want)
	}
}

// The chooser browses its root and nothing else, so the endpoint is not
// a way to list the rest of the federation through this server.
func TestAPublicChooserStaysUnderItsRoot(t *testing.T) {
	f, tf := newPublicPickerFixture(t)
	c := f.login(t, "alice")

	for _, p := range []string{"/pub", "/", "/pub/database", "/pub/data/../secret", "/pub/data/", "/pub//data", "pub/data", "/pub/data/a\x01b"} {
		status, _, _ := listOf(t, f, c, "?path="+url.QueryEscape(p))
		if status != http.StatusBadRequest {
			t.Errorf("path %q: status %d, want 400", p, status)
		}
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times for paths that were refused", n)
	}
}

func TestAPublicListingsFailuresAreReported(t *testing.T) {
	cases := []struct {
		name   string
		origin int
		want   int
		says   string
	}{
		{"protected", http.StatusForbidden, http.StatusForbidden, "is not public"},
		{"missing", http.StatusNotFound, http.StatusNotFound, "does not exist"},
		{"broken origin", http.StatusInternalServerError, http.StatusBadGateway, "could not list /pub/data"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, tf := newPublicPickerFixture(t)
			tf.origin = func(w http.ResponseWriter, _ string) { w.WriteHeader(tc.origin) }
			c := f.login(t, "alice")

			status, _, body := listOf(t, f, c, "")
			if status != tc.want || !strings.Contains(body, tc.says) {
				t.Errorf("status %d body %q, want %d mentioning %q", status, body, tc.want, tc.says)
			}
		})
	}
}

func TestAPublicListingNeedsASession(t *testing.T) {
	f, tf := newPublicPickerFixture(t)
	resp := f.get(t, anonymous(), "/api/v1/pickers/osdf/list", "application/json")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", resp.StatusCode)
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times for an anonymous caller", n)
	}
}

func TestOnlyAPublicChooserLists(t *testing.T) {
	f, tf := newPublicPickerFixture(t,
		"HTTP_API_PICKERS = osdf, drive",
		"HTTP_API_PICKER_DRIVE_PROVIDER = gdrive",
		"HTTP_API_PICKER_DRIVE_CONNECTOR = builtin:gdrive",
		"HTTP_API_PICKER_DRIVE_API_KEY = k",
	)
	c := f.login(t, "alice", "smith_lab")

	for _, p := range []string{"/api/v1/pickers/drive/list", "/api/v1/pickers/nobody/list", "/api/v1/pickers/osdf", "/api/v1/pickers/osdf/other"} {
		resp := f.get(t, c, p, "application/json")
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+"/api/v1/pickers/osdf/list", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", resp.StatusCode)
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times", n)
	}
}

// A public chooser missing its root is neither offered nor listable.
func TestAMisconfiguredPublicChooserIsNotOffered(t *testing.T) {
	f, _ := newPublicPickerFixture(t, "HTTP_API_PICKER_OSDF_ROOT = ")
	c := f.login(t, "alice")

	if got := decodePickers(t, f, c); len(got) != 0 {
		t.Errorf("pickers = %+v, want none", got)
	}
	if status, _, _ := listOf(t, f, c, "?path=/pub/data"); status != http.StatusNotFound {
		t.Errorf("list: status %d, want 404", status)
	}
}

// The page never talks to the federation, so a public chooser widens
// nothing in the page's policy, and there is no adapter to load.
func TestAPublicChooserNeedsNothingInThePolicyAndShipsNoAdapter(t *testing.T) {
	f, _ := newPublicPickerFixture(t)
	o := f.h.pickerOrigins()
	if len(o.Script)+len(o.Frame)+len(o.Connect)+len(o.Img) != 0 {
		t.Errorf("origins = %+v, want none", o)
	}

	resp := f.get(t, f.login(t, "alice"), "/picker/pelican.js", "")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/picker/pelican.js: status %d, want 404", resp.StatusCode)
	}
}
