package pelican

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/internal/publicdial"
)

// listing is shaped like an XRootD origin's answer, prefixes and all:
// the properties are in the DAV: namespace under lp1, a collection's
// iscollection can repeat, and the collection itself comes first. The
// last two entries are outside the collection, which no origin should
// answer and a listing must not pass on, and so are the ".." and the
// twice-encoded one.
const listing = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:ns1="http://apache.org/dav/props/" xmlns:ns0="DAV:">
<D:response xmlns:lp1="DAV:" xmlns:lp2="http://apache.org/dav/props/">
<D:href>/pub/data/</D:href>
<D:propstat><D:prop>
<lp1:getcontentlength>4096</lp1:getcontentlength>
<lp1:getlastmodified>Fri, 29 May 2026 21:46:25 GMT</lp1:getlastmodified>
<lp1:resourcetype><D:collection/></lp1:resourcetype>
<lp1:iscollection>1</lp1:iscollection>
<lp1:executable>T</lp1:executable>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>/pub/data/hello%20world.txt</D:href>
<D:propstat><D:prop>
<lp1:getcontentlength>76</lp1:getcontentlength>
<lp1:getlastmodified>Wed, 20 May 2026 17:48:34 GMT</lp1:getlastmodified>
<lp1:resourcetype/>
<lp1:iscollection>0</lp1:iscollection>
<lp1:executable>F</lp1:executable>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>https://origin.example.org:8443/pub/data/runs</D:href>
<D:propstat><D:prop>
<lp1:getcontentlength>1</lp1:getcontentlength>
<lp1:getlastmodified>Tue, 30 Jan 2024 16:25:31 GMT</lp1:getlastmodified>
<lp1:resourcetype><D:collection/></lp1:resourcetype>
<lp1:iscollection>1</lp1:iscollection>
<lp1:iscollection>1</lp1:iscollection>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>/pub/data/../../etc</D:href>
<D:propstat><D:prop><lp1:getcontentlength>1</lp1:getcontentlength></D:prop>
<D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>/pub/data/%252e%252e</D:href>
<D:propstat><D:prop><lp1:getcontentlength>1</lp1:getcontentlength></D:prop>
<D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>/pub/data/partial.bin</D:href>
<D:propstat><D:prop><lp1:getcontentlength>9</lp1:getcontentlength></D:prop>
<D:status>HTTP/1.1 200 OK</D:status></D:propstat>
<D:propstat><D:prop><lp1:getcontentlength>999</lp1:getcontentlength><lp1:iscollection>1</lp1:iscollection></D:prop>
<D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>/pub/database</D:href>
<D:propstat><D:prop><lp1:getcontentlength>5</lp1:getcontentlength></D:prop>
<D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
<D:response xmlns:lp1="DAV:">
<D:href>/elsewhere/x</D:href>
<D:propstat><D:prop><lp1:getcontentlength>5</lp1:getcontentlength></D:prop>
<D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
</D:multistatus>`

// federation is a discovery host, a director and an origin, all TLS.
type federation struct {
	host      string // the discovery host, as a federation is configured
	originURL string
	lister    *Lister
	discovery atomic.Int32
	// Set before a test's List call to change how each piece answers.
	director func(w http.ResponseWriter, r *http.Request)
	origin   func(w http.ResponseWriter, r *http.Request)
	seen     []*http.Request
}

func newFederation(t *testing.T) *federation {
	t.Helper()
	f := &federation{}
	originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen = append(f.seen, r)
		f.origin(w, r)
	}))
	t.Cleanup(originSrv.Close)
	f.originURL = originSrv.URL

	var directorURL string
	directorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/pelican-configuration" {
			f.discovery.Add(1)
			_, _ = fmt.Fprintf(w, `{"director_endpoint": %q, "jwks_uri": "unused"}`, directorURL)
			return
		}
		f.seen = append(f.seen, r)
		f.director(w, r)
	}))
	t.Cleanup(directorSrv.Close)
	directorURL = directorSrv.URL

	f.director = func(w http.ResponseWriter, r *http.Request) {
		redirect(w, originSrv.URL+r.URL.EscapedPath())
	}
	f.origin = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(listing))
	}

	u, err := url.Parse(directorSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.host = u.Host
	// Both servers share httptest's certificate, so one client trusts both.
	f.lister = NewWithClient(directorSrv.Client())
	return f
}

func TestListsAPublicCollection(t *testing.T) {
	f := newFederation(t)
	got, err := f.lister.List(t.Context(), f.host, "/pub/data")
	if err != nil {
		t.Fatal(err)
	}

	// The collection itself is not an entry of its own listing; a
	// collection's size is not its size; a date the origin does not
	// give is the zero time.
	want := []Entry{
		{Name: "hello world.txt", Path: "/pub/data/hello world.txt", Size: 76,
			Modified: time.Date(2026, 5, 20, 17, 48, 34, 0, time.UTC)},
		{Name: "runs", Path: "/pub/data/runs", Collection: true,
			Modified: time.Date(2024, 1, 30, 16, 25, 31, 0, time.UTC)},
		{Name: "partial.bin", Path: "/pub/data/partial.bin", Size: 9},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	if len(f.seen) != 2 {
		t.Fatalf("requests = %d, want the director then the origin", len(f.seen))
	}
	for _, r := range f.seen {
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "1" {
			t.Errorf("%s %s Depth=%q, want PROPFIND Depth 1", r.Method, r.URL, r.Header.Get("Depth"))
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("%s carried an Authorization header", r.URL)
		}
		if r.URL.Path != "/pub/data" {
			t.Errorf("asked for %s, want /pub/data", r.URL.Path)
		}
	}
}

func TestURLNamesTheObjectInItsFederation(t *testing.T) {
	for _, tc := range []struct{ fed, p, want string }{
		{"osg-htc.org", "/ospool/uc-shared/public/a.csv", "pelican://osg-htc.org/ospool/uc-shared/public/a.csv"},
		{"fed.example:8443", "/a b/c", "pelican://fed.example:8443/a%20b/c"},
	} {
		if got := URL(tc.fed, tc.p); got != tc.want {
			t.Errorf("URL(%q, %q) = %q, want %q", tc.fed, tc.p, got, tc.want)
		}
	}
}

func TestAPathIsEscapedOnTheWay(t *testing.T) {
	f := newFederation(t)
	if _, err := f.lister.List(t.Context(), f.host, "/pub/a b#c"); err != nil {
		t.Fatal(err)
	}
	if got := f.seen[0].URL.EscapedPath(); got != "/pub/a%20b%23c" {
		t.Errorf("director saw %q", got)
	}
	if got := f.seen[1].URL.Path; got != "/pub/a b#c" {
		t.Errorf("origin saw %q", got)
	}
}

func TestErrorsAreClassified(t *testing.T) {
	cases := []struct {
		name     string
		director int
		origin   int
		want     error
	}{
		{"unknown namespace", http.StatusNotFound, 0, ErrNotFound},
		{"missing collection", 0, http.StatusNotFound, ErrNotFound},
		{"protected origin", 0, http.StatusForbidden, ErrNotPublic},
		{"origin wants a token", 0, http.StatusUnauthorized, ErrNotPublic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFederation(t)
			if tc.director != 0 {
				f.director = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.director) }
			}
			if tc.origin != 0 {
				f.origin = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.origin) }
			}
			_, err := f.lister.List(t.Context(), f.host, "/pub/data")
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A token goes to the origin and to nothing else: the director only
// says where the collection is, and has no business seeing the
// caller's credential.
func TestATokenGoesOnlyToTheOrigin(t *testing.T) {
	f := newFederation(t)
	var originAuth []string
	f.origin = func(w http.ResponseWriter, r *http.Request) {
		originAuth = append(originAuth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(listing))
	}
	entries, err := f.lister.ListWithToken(t.Context(), f.host, "/pub/data", "tok123")
	if err != nil || len(entries) == 0 {
		t.Fatalf("ListWithToken: %v, %d entries", err, len(entries))
	}
	if len(originAuth) != 1 || originAuth[0] != "Bearer tok123" {
		t.Errorf("the origin saw Authorization %q", originAuth)
	}
	// seen is the director's request, then the origin's.
	if len(f.seen) != 2 {
		t.Fatalf("%d requests, want the director's and the origin's", len(f.seen))
	}
	if got := f.seen[0].Header.Get("Authorization"); got != "" {
		t.Errorf("the director saw Authorization %q", got)
	}
}

// With a token, a refusal is the token's scope, not the collection
// being private.
func TestARefusedTokenIsDenied(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusUnauthorized} {
		f := newFederation(t)
		f.origin = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
		_, err := f.lister.ListWithToken(t.Context(), f.host, "/pub/data", "tok123")
		if !errors.Is(err, ErrDenied) {
			t.Errorf("origin %d: err = %v, want ErrDenied", status, err)
		}
	}
}

func TestOtherFailuresAreErrors(t *testing.T) {
	cases := []struct {
		name     string
		director func(w http.ResponseWriter, r *http.Request)
		origin   func(w http.ResponseWriter, r *http.Request)
		want     string
	}{
		{
			name: "director answers without redirecting",
			director: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write([]byte(listing))
			},
			want: "director answered 207",
		},
		{
			name: "director redirects to plain http",
			director: func(w http.ResponseWriter, r *http.Request) {
				redirect(w, "http://origin.example.org"+r.URL.EscapedPath())
			},
			want: "not an https URL",
		},
		{
			name: "origin fails",
			origin: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
			},
			want: "answered 502",
		},
		{
			name: "origin sends something other than XML",
			origin: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write([]byte("<html><body>maintenance"))
			},
			want: "not a WebDAV multistatus",
		},
		{
			name: "origin sends too much",
			origin: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write([]byte(strings.Repeat(" ", maxListing+1)))
			},
			want: "larger than",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFederation(t)
			if tc.director != nil {
				f.director = tc.director
			}
			if tc.origin != nil {
				f.origin = tc.origin
			}
			_, err := f.lister.List(t.Context(), f.host, "/pub/data")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.want)
			}
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotPublic) {
				t.Errorf("err = %v was classified as not found or not public", err)
			}
		})
	}
}

func TestAnUncleanPathIsNotSent(t *testing.T) {
	f := newFederation(t)
	for _, p := range []string{"/pub/%2e%2e", "/pub/../etc", "pub", "/pub/..;x"} {
		if _, err := f.lister.List(t.Context(), f.host, p); !errors.Is(err, ErrBadPath) {
			t.Errorf("List(%q) = %v, want ErrBadPath", p, err)
		}
	}
	if len(f.seen) != 0 {
		t.Errorf("%d requests were sent", len(f.seen))
	}
}

func TestARedirectToAnotherObjectIsRefused(t *testing.T) {
	for name, location := range map[string]string{
		"a sibling":              "/pub/other",
		"a parent":               "/pub",
		"a dot-dot segment":      "/pub/data/../../etc",
		"an encoded dot-dot":     "/pub/data/%2e%2e/%2e%2e/etc",
		"a double-encoded one":   "/pub/data/%252e%252e",
		"a name ending the same": "/pub/xdata",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFederation(t)
			f.director = func(w http.ResponseWriter, _ *http.Request) {
				redirect(w, f.originURL+location)
			}
			_, err := f.lister.List(t.Context(), f.host, "/pub/data")
			if err == nil || !strings.Contains(err.Error(), "names another object") {
				t.Errorf("err = %v, want a refusal naming another object", err)
			}
			if len(f.seen) != 1 {
				t.Errorf("%d requests were sent; the origin should not be asked", len(f.seen))
			}
		})
	}
}

func TestARedirectMayAddAPrefix(t *testing.T) {
	f := newFederation(t)
	f.director = func(w http.ResponseWriter, r *http.Request) {
		redirect(w, f.originURL+"/export"+r.URL.EscapedPath()+"/")
	}
	if _, err := f.lister.List(t.Context(), f.host, "/pub/data"); err != nil {
		t.Fatal(err)
	}
	if got := f.seen[1].URL.Path; got != "/export/pub/data/" {
		t.Errorf("origin saw %q", got)
	}
}

func TestTheDirectorIsRememberedForAWhile(t *testing.T) {
	f := newFederation(t)
	now := time.Now()
	f.lister.now = func() time.Time { return now }

	for range 3 {
		if _, err := f.lister.List(t.Context(), f.host, "/pub/data"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.discovery.Load(); n != 1 {
		t.Errorf("discovery fetched %d times for three listings, want 1", n)
	}

	now = now.Add(directorTTL + time.Second)
	if _, err := f.lister.List(t.Context(), f.host, "/pub/data"); err != nil {
		t.Fatal(err)
	}
	if n := f.discovery.Load(); n != 2 {
		t.Errorf("discovery fetched %d times after the director expired, want 2", n)
	}
}

func TestADiscoveryDocumentNamingAnInsecureDirectorIsRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"director_endpoint": "http://director.example.org"}`))
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)

	_, err := NewWithClient(srv.Client()).List(t.Context(), u.Host, "/pub")
	if err == nil || !strings.Contains(err.Error(), "not an https URL") {
		t.Errorf("err = %v", err)
	}
}

func TestAFederationMustBeAHost(t *testing.T) {
	l := NewWithClient(&http.Client{Transport: refuseAll{t}})
	for _, bad := range []string{"", "https://osg-htc.org", "osg-htc.org/path", "osg htc.org", "osg-htc.org:", "user@osg-htc.org"} {
		if _, err := l.List(t.Context(), bad, "/pub"); err == nil {
			t.Errorf("federation %q was accepted", bad)
		}
	}
}

// The default Lister dials public addresses only, so a federation that
// resolves to this host is refused before a request is made.
func TestTheDefaultListerRefusesLoopback(t *testing.T) {
	f := newFederation(t)
	_, err := New(time.Second).List(t.Context(), f.host, "/pub/data")
	var blocked *publicdial.ErrBlocked
	if !errors.As(err, &blocked) {
		t.Errorf("err = %v, want the public-address guard to refuse it", err)
	}
	if n := f.discovery.Load(); n != 0 {
		t.Errorf("discovery was fetched %d times", n)
	}
}

func TestCleanPathAndWithin(t *testing.T) {
	for p, want := range map[string]bool{
		"/":            true,
		"/pub":         true,
		"/pub/a b.txt": true,
		"":             false,
		"pub":          false,
		"/pub/":        false,
		"/pub//a":      false,
		"/pub/./a":     false,
		"/pub/../a":    false,
		"/pub/a\nb":    false,
		"/pub/a\x7fb":  false,
		"/pub/a.b":     true,
		"/pub/...":     true,
		"/pub/a%b":     true,
		"/pub/100%":    true,
		"/pub/a;b":     true,
		"/pub/a\\b":    true,
		// Segments some server on the way could read as "." or "..".
		"/pub/%2e%2e":             false,
		"/pub/%2E%2e/a":           false,
		"/pub/.%2e":               false,
		"/pub/%2e":                false,
		"/pub/%252e%252e":         false,
		"/pub/%25252e%25252e":     false,
		"/pub/a%2f..%2fb":         false,
		"/pub/a%5c..":             false,
		"/pub/a\\..":              false,
		"/pub/..\\a":              false,
		"/pub/..;x":               false,
		"/pub/%2e%2e;x":           false,
		"/pub/\uff0e\uff0e":       false,
		"/pub/\u2024\u2024":       false,
		"/pub/%c0%ae%c0%ae":       false,
		"/pub/%00":                false,
		"/pub/a%0ab":              false,
		"/pub/%25%32%65%25%32%65": false,
	} {
		if got := CleanPath(p); got != want {
			t.Errorf("CleanPath(%q) = %v, want %v", p, got, want)
		}
	}
	for _, tc := range []struct {
		root, p string
		want    bool
	}{
		{"/pub", "/pub", true},
		{"/pub", "/pub/a", true},
		{"/pub", "/public", false},
		{"/pub", "/", false},
		{"/", "/anything", true},
		{"/pub", "/pub/%2e%2e", false},
		{"/pub", "/pub/../etc", false},
		{"/pub/%2e%2e", "/pub/%2e%2e/a", false},
	} {
		if got := Within(tc.root, tc.p); got != tc.want {
			t.Errorf("Within(%q, %q) = %v, want %v", tc.root, tc.p, got, tc.want)
		}
	}
}

type refuseAll struct{ t *testing.T }

func (r refuseAll) RoundTrip(req *http.Request) (*http.Response, error) {
	r.t.Errorf("unexpected request to %s", req.URL)
	return nil, errors.New("refused")
}

// redirect answers as a director does, with a 307 to location.
func redirect(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusTemporaryRedirect)
}
