package pelican

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const fileStat = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
<D:response xmlns:lp1="DAV:">
<D:href>/pub/data/out.txt</D:href>
<D:propstat><D:prop>
<lp1:getcontentlength>5</lp1:getcontentlength>
<lp1:getlastmodified>Wed, 20 May 2026 17:48:34 GMT</lp1:getlastmodified>
<lp1:resourcetype/>
<lp1:iscollection>0</lp1:iscollection>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
</D:response>
</D:multistatus>`

func TestStatDescribesOneObject(t *testing.T) {
	f := newFederation(t)
	var depth, auth string
	f.origin = func(w http.ResponseWriter, r *http.Request) {
		depth, auth = r.Header.Get("Depth"), r.Header.Get("Authorization")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(fileStat))
	}
	e, err := f.lister.StatWithToken(t.Context(), f.host, "/pub/data/out.txt", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if e.Path != "/pub/data/out.txt" || e.Collection || e.Size != 5 || e.Modified.IsZero() {
		t.Errorf("entry = %+v", e)
	}
	if depth != "0" || auth != "Bearer tok" {
		t.Errorf("the origin saw Depth %q, Authorization %q", depth, auth)
	}
}

func TestStatOfAnotherObjectIsAnError(t *testing.T) {
	f := newFederation(t)
	f.origin = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(fileStat))
	}
	if _, err := f.lister.StatWithToken(t.Context(), f.host, "/pub/data/other.txt", ""); err == nil {
		t.Error("a description of another object was taken for this one")
	}
}

func TestOpenReadsTheObjectWithTheToken(t *testing.T) {
	f := newFederation(t)
	var method, auth string
	f.origin = func(w http.ResponseWriter, r *http.Request) {
		method, auth = r.Method, r.Header.Get("Authorization")
		_, _ = w.Write([]byte("hello"))
	}
	obj, err := f.lister.OpenWithToken(t.Context(), f.host, "/pub/data/out.txt", "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = obj.Body.Close() }()
	body, _ := io.ReadAll(obj.Body)
	if string(body) != "hello" || obj.Size != 5 {
		t.Errorf("read %q, size %d", body, obj.Size)
	}
	if method != http.MethodGet || auth != "Bearer tok" {
		t.Errorf("the origin saw %s with Authorization %q", method, auth)
	}
	if got := f.seen[0].Header.Get("Authorization"); got != "" {
		t.Errorf("the director saw Authorization %q", got)
	}
}

func TestOpenFollowsARedirectOnTheOriginsOwnHost(t *testing.T) {
	f := newFederation(t)
	var auths []string
	f.origin = func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Method == http.MethodGet && r.URL.Path == "/pub/data/out.txt" {
			redirect(w, f.originURL+"/data-server/pub/data/out.txt")
			return
		}
		_, _ = w.Write([]byte("hello"))
	}
	obj, err := f.lister.OpenWithToken(t.Context(), f.host, "/pub/data/out.txt", "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = obj.Body.Close() }()
	body, _ := io.ReadAll(obj.Body)
	if string(body) != "hello" {
		t.Errorf("read %q", body)
	}
	if len(auths) != 2 || auths[1] != "Bearer tok" {
		t.Errorf("the origin saw Authorization %q", auths)
	}
}

func TestOpenRefusesARedirectToAnotherHost(t *testing.T) {
	f := newFederation(t)
	f.origin = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			redirect(w, "https://elsewhere.example.org/pub/data/out.txt")
			return
		}
		_, _ = w.Write([]byte("hello"))
	}
	_, err := f.lister.OpenWithToken(t.Context(), f.host, "/pub/data/out.txt", "tok")
	if err == nil || !strings.Contains(err.Error(), "another host") {
		t.Errorf("err = %v, want a refused redirect", err)
	}
}

func TestOpenClassifiesRefusals(t *testing.T) {
	for _, tc := range []struct {
		status int
		token  string
		want   error
	}{
		{http.StatusNotFound, "tok", ErrNotFound},
		{http.StatusForbidden, "tok", ErrDenied},
		{http.StatusUnauthorized, "", ErrNotPublic},
	} {
		f := newFederation(t)
		f.origin = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }
		_, err := f.lister.OpenWithToken(t.Context(), f.host, "/pub/data/out.txt", tc.token)
		if !errors.Is(err, tc.want) {
			t.Errorf("origin %d: err = %v, want %v", tc.status, err, tc.want)
		}
	}
}

func TestOpenSendsNoUncleanPath(t *testing.T) {
	f := newFederation(t)
	if _, err := f.lister.OpenWithToken(t.Context(), f.host, "/pub/data/../x", ""); !errors.Is(err, ErrBadPath) {
		t.Errorf("err = %v, want ErrBadPath", err)
	}
	if _, err := f.lister.StatWithToken(t.Context(), f.host, "/pub/%2e%2e/x", ""); !errors.Is(err, ErrBadPath) {
		t.Errorf("err = %v, want ErrBadPath", err)
	}
	if len(f.seen) != 0 {
		t.Errorf("%d requests sent", len(f.seen))
	}
}
