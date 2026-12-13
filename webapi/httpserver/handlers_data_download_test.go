package httpserver

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Downloading through the data API: one object, or a collection as a zip
// or a tar.gz.

func serveDownload(t *testing.T, server *Server, target, user string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

func TestAnObjectDownloadsAsAnAttachment(t *testing.T) {
	server, _ := newDataServer(t)
	rec := serveDownload(t, server, "/api/v1/data/osdf/object?path=/pub/data/a.txt", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if rec.Body.String() != "alpha\n" {
		t.Errorf("body %q", rec.Body)
	}
	h := rec.Header()
	for header, want := range map[string]string{
		"Content-Type":           "application/octet-stream",
		"Content-Disposition":    `attachment; filename=a.txt`,
		"X-Content-Type-Options": "nosniff",
		"Content-Length":         "6",
		"Cache-Control":          "no-store",
	} {
		if got := h.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("Content-Security-Policy = %q, want a sandbox", csp)
	}
	if h.Get("Last-Modified") == "" {
		t.Error("no Last-Modified")
	}
}

// A name that is not plain ASCII still comes out as the object's name,
// and cannot add a header.
func TestAnObjectsNameIsEncodedInTheDisposition(t *testing.T) {
	server, tf := newDataServer(t)
	tf.objects["/pub/data/résumé \"1\".txt"] = "r"
	tf.listings["/pub/data"] = multistatusOf([2]string{"/pub/data/", "collection"})
	rec := serveDownload(t, server, "/api/v1/data/osdf/object?path=/pub/data/r%C3%A9sum%C3%A9%20%221%22.txt", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got := rec.Header().Get("Content-Disposition")
	if got != `attachment; filename*=utf-8''r%C3%A9sum%C3%A9%20%221%22.txt` {
		t.Errorf("Content-Disposition = %q", got)
	}
}

func TestAnObjectDownloadIsRefusedWhereAListingWouldBe(t *testing.T) {
	server, _ := newDataServer(t)
	for _, tc := range []struct {
		name, target, user string
		status             int
		mentions           string
	}{
		{"anonymous", "/api/v1/data/osdf/object?path=/pub/data/a.txt", "", http.StatusUnauthorized, ""},
		{"outside the root", "/api/v1/data/osdf/object?path=/pub/home/alice/mine.csv", "alice", http.StatusBadRequest, "under /pub/data"},
		{"a dot segment", "/api/v1/data/osdf/object?path=/pub/data/runs/../a.txt", "alice", http.StatusBadRequest, "under /pub/data"},
		{"another user's area", "/api/v1/data/home/object?path=/pub/home/bob/x", "alice", http.StatusBadRequest, "under /pub/home/alice"},
		{"a collection", "/api/v1/data/osdf/object?path=/pub/data/runs", "alice", http.StatusBadRequest, "is a collection"},
		{"missing", "/api/v1/data/osdf/object?path=/pub/data/gone.txt", "alice", http.StatusNotFound, "does not exist"},
		{"no such source", "/api/v1/data/nope/object?path=/x", "alice", http.StatusNotFound, ""},
		{"another verb", "/api/v1/data/osdf/delete?path=/pub/data/a.txt", "alice", http.StatusNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveDownload(t, server, tc.target, tc.user)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.mentions) {
				t.Errorf("status %d body %q, want %d mentioning %q", rec.Code, rec.Body, tc.status, tc.mentions)
			}
			if rec.Code != http.StatusOK && strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") {
				t.Error("a refusal was sent as a download")
			}
		})
	}
}

func TestAPrivateObjectIsReadWithTheCallersToken(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	target := "/api/v1/data/private/object?path=/pub/private/alice/secret.csv"

	rec := serveDownload(t, server, target, "alice")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("not connected: status %d, want 403", rec.Code)
	}

	grantOSPool(t, server, "alice@test.domain")
	rec = serveDownload(t, server, target, "alice")
	if rec.Code != http.StatusOK || rec.Body.String() != "x,y\n" {
		t.Fatalf("status %d body %q", rec.Code, rec.Body)
	}
	if got := originAuth(tf); got != "Bearer "+tf.accessToken {
		t.Errorf("the origin saw Authorization %q", got)
	}
}

func readZip(t *testing.T, body []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

func TestACollectionDownloadsAsAZipOfEverythingUnderIt(t *testing.T) {
	server, _ := newDataServer(t)
	rec := serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=data.zip" {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Errorf("Content-Type = %q", got)
	}
	files := readZip(t, rec.Body.Bytes())
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "data/a.txt,data/runs/1.out" {
		t.Fatalf("zip holds %v", names)
	}
	if files["data/a.txt"] != "alpha\n" || files["data/runs/1.out"] != "one\n" {
		t.Errorf("zip contents %q", files)
	}
}

// A collection that cannot be walked is refused with a status, before
// anything is sent.
func TestAnArchiveOfWhatIsNotThereIsRefusedFirst(t *testing.T) {
	server, _ := newDataServer(t)
	rec := serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data/gone", "alice")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "does not exist") {
		t.Errorf("status %d body %q", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Type") == "application/zip" {
		t.Error("a refusal was sent as a zip")
	}
}

// An object that fails part way through an archive ends the connection,
// so the download is seen to fail rather than saved short.
func TestAnArchiveThatFailsPartWayIsCutOff(t *testing.T) {
	server, tf := newDataServer(t)
	delete(tf.objects, "/pub/data/runs/1.out")
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/data/osdf/archive?path=/pub/data", nil)
	req.Header.Set("X-Test-User", "alice")
	// What was written may not have left the server's buffer, so the
	// cut can come before the response does.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("status %d, and the archive read as whole", resp.StatusCode)
	}
}

// readTarGz is a tar.gz's entries, a directory's name ending in "/" and
// holding "", in order.
func readTarGz(t *testing.T, body []byte) ([]string, map[string]string) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("not gzipped: %v", err)
	}
	tr := tar.NewReader(gz)
	var names []string
	contents := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("not a whole tar: %v", err)
		}
		b, _ := io.ReadAll(tr)
		names = append(names, hdr.Name)
		contents[hdr.Name] = string(b)
		if (hdr.Typeflag == tar.TypeDir) != strings.HasSuffix(hdr.Name, "/") {
			t.Errorf("%s has type %c", hdr.Name, hdr.Typeflag)
		}
	}
	return names, contents
}

func TestACollectionDownloadsAsATarGzOfEverythingUnderIt(t *testing.T) {
	server, _ := newDataServer(t)
	rec := serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data&format=tar.gz", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=data.tar.gz" {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/gzip" {
		t.Errorf("Content-Type = %q", got)
	}
	names, contents := readTarGz(t, rec.Body.Bytes())
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	// The listing gives every size as 7; what was read is what counts.
	if strings.Join(sorted, ",") != "data/,data/a.txt,data/runs/,data/runs/1.out" {
		t.Fatalf("tar holds %v", names)
	}
	if contents["data/a.txt"] != "alpha\n" || contents["data/runs/1.out"] != "one\n" {
		t.Errorf("tar contents %q", contents)
	}
	if names[0] != "data/" || slices.Index(names, "data/runs/") > slices.Index(names, "data/runs/1.out") {
		t.Errorf("a collection comes after what it holds: %v", names)
	}
}

func TestAnArchiveFormatIsZipOrTarGz(t *testing.T) {
	server, _ := newDataServer(t)
	rec := serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data&format=rar", "alice")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "zip or tar.gz") {
		t.Errorf("status %d body %q", rec.Code, rec.Body)
	}
}

func TestATarGzOfWhatIsNotThereIsRefusedFirst(t *testing.T) {
	server, _ := newDataServer(t)
	rec := serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data/gone&format=tar.gz", "alice")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "does not exist") {
		t.Errorf("status %d body %q", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Type") == "application/gzip" {
		t.Error("a refusal was sent as a tar.gz")
	}
}

// A zip is bounded, since all of it is found before it is sent; a
// tar.gz, listed as it goes, is not.
func TestOnlyAZipIsBoundedByWhatIsUnderIt(t *testing.T) {
	server, tf := newDataServer(t)
	const n = 501 // maxArchiveCollections + 1
	entries := [][2]string{{"/pub/data/wide/", "collection"}}
	for i := range n {
		dir := fmt.Sprintf("/pub/data/wide/d%03d", i)
		entries = append(entries, [2]string{dir + "/", "collection"})
		tf.listings[dir] = multistatusOf([2]string{dir + "/", "collection"})
	}
	tf.listings["/pub/data/wide"] = multistatusOf(entries...)

	rec := serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data/wide", "alice")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "tar.gz") {
		t.Errorf("zip: status %d body %q", rec.Code, rec.Body)
	}
	rec = serveDownload(t, server, "/api/v1/data/osdf/archive?path=/pub/data/wide&format=tar.gz", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("tar.gz: status %d: %s", rec.Code, rec.Body)
	}
	if names, _ := readTarGz(t, rec.Body.Bytes()); len(names) != n+1 {
		t.Errorf("tar holds %d entries, not %d", len(names), n+1)
	}
}

func TestATarGzThatFailsPartWayIsCutOff(t *testing.T) {
	server, tf := newDataServer(t)
	delete(tf.objects, "/pub/data/runs/1.out")
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/data/osdf/archive?path=/pub/data&format=tar.gz", nil)
	req.Header.Set("X-Test-User", "alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("status %d, and the archive read as whole", resp.StatusCode)
	}
}
