package httpserver

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// Redeeming a create_data_download_url token: GET /api/v1/share/data.

// dataShareToken signs a data token for alice naming source and path.
func dataShareToken(t *testing.T, server *Server, source, objectPath, format string) string {
	t.Helper()
	tok, err := server.shareSigner.Sign(shareurl.Payload{
		Owner: "alice@test.domain", Exp: time.Now().Add(10 * time.Minute).Unix(),
		Kind: shareurl.KindData, Source: source, Path: objectPath, Archive: format,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestADataShareURLDownloadsAnObject(t *testing.T) {
	server, _ := newDataServer(t)
	tok := dataShareToken(t, server, "osdf", "/pub/data/a.txt", "")
	// No user: the token is the only authorization.
	rec := serveDownload(t, server, "/api/v1/share/data?t="+tok, "")
	if rec.Code != http.StatusOK || rec.Body.String() != "alpha\n" {
		t.Fatalf("status %d body %q", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=a.txt" {
		t.Errorf("Content-Disposition = %q", got)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("Content-Security-Policy = %q, want a sandbox", csp)
	}
}

func TestADataShareURLDownloadsATarGz(t *testing.T) {
	server, _ := newDataServer(t)
	tok := dataShareToken(t, server, "osdf", "/pub/data", "tar.gz")
	rec := serveDownload(t, server, "/api/v1/share/data?t="+tok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/gzip" {
		t.Errorf("Content-Type = %q", got)
	}
	names, contents := readTarGz(t, rec.Body.Bytes())
	sort.Strings(names)
	if strings.Join(names, ",") != "data/,data/a.txt,data/runs/,data/runs/1.out" {
		t.Fatalf("tar holds %v", names)
	}
	if contents["data/a.txt"] != "alpha\n" || contents["data/runs/1.out"] != "one\n" {
		t.Errorf("tar contents %q", contents)
	}
}

// The token fixes what is downloaded; the rest of the query is not read.
func TestADataShareURLsQueryChangesNothing(t *testing.T) {
	server, _ := newDataServer(t)
	tok := dataShareToken(t, server, "osdf", "/pub/data/a.txt", "")
	rec := serveDownload(t, server,
		"/api/v1/share/data?t="+tok+"&source=home&path=/pub/home/alice/mine.csv&format=zip", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "alpha\n" {
		t.Fatalf("status %d body %q, want the token's object", rec.Code, rec.Body)
	}
}

// A token that does not verify as a data token is refused alike, and a
// data token is refused by the other share routes.
func TestADataShareURLIsRefusedUnlessItIsOne(t *testing.T) {
	server, _ := newDataServer(t)
	good := dataShareToken(t, server, "osdf", "/pub/data/a.txt", "")
	sign := func(p shareurl.Payload) string {
		tok, err := server.shareSigner.Sign(p)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	exp := time.Now().Add(time.Hour).Unix()
	for name, tok := range map[string]string{
		"expired": sign(shareurl.Payload{Owner: "alice@test.domain", Exp: time.Now().Add(-time.Second).Unix(),
			Kind: shareurl.KindData, Source: "osdf", Path: "/pub/data/a.txt"}),
		"an output token": sign(shareurl.Payload{Owner: "alice", Exp: exp, Cluster: 1,
			Authz: []string{"READ", "WRITE"}}),
		"a watch token": sign(shareurl.Payload{Owner: "alice", Exp: exp, Kind: shareurl.KindWatch, Watch: "w1"}),
		"tampered":      "x" + good[1:],
		"none":          "",
	} {
		t.Run(name, func(t *testing.T) {
			rec := serveDownload(t, server, "/api/v1/share/data?t="+tok, "")
			want := http.StatusUnauthorized
			if tok == "" {
				want = http.StatusBadRequest
			}
			if rec.Code != want {
				t.Errorf("status %d body %q, want %d", rec.Code, rec.Body, want)
			}
		})
	}

	rec := serveDownload(t, server, "/api/v1/share/output?t="+good, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("share/output with a data token: status %d", rec.Code)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/share/input?t="+good, strings.NewReader(""))
	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("share/input with a data token: status %d", rr.Code)
	}

	req, _ = http.NewRequestWithContext(t.Context(), http.MethodHead, "/api/v1/share/data?t="+good, nil)
	rr = httptest.NewRecorder()
	server.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("HEAD: status %d", rr.Code)
	}
}

// The token's path goes through the same checks as an authenticated
// download, against the owner's root as it is now: a validly signed path
// outside it, or one with dot segments, is refused, not read.
func TestADataShareURLsPathIsCheckedAtRedeem(t *testing.T) {
	server, tf := newDataServer(t)
	for name, c := range map[string]struct{ source, path string }{
		"outside the root":        {"osdf", "/pub/home/alice/mine.csv"},
		"a dot segment":           {"osdf", "/pub/data/runs/../a.txt"},
		"an encoded dot segment":  {"osdf", "/pub/data/runs/%2e%2e/a.txt"},
		"another user's area":     {"home", "/pub/home/bob/x"},
		"a source not configured": {"nope", "/pub/data/a.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			before := tf.requests.Load()
			rec := serveDownload(t, server, "/api/v1/share/data?t="+dataShareToken(t, server, c.source, c.path, ""), "")
			if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
				t.Errorf("status %d body %q", rec.Code, rec.Body)
			}
			if tf.requests.Load() != before {
				t.Error("the federation was asked")
			}
		})
	}
}

// The owner's grant is the one held when the URL is used.
func TestADataShareURLReadsWithTheOwnersCurrentGrant(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	target := "/api/v1/share/data?t=" + dataShareToken(t, server, "private", "/pub/private/alice/secret.csv", "")

	rec := serveDownload(t, server, target, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "connect") {
		t.Fatalf("no grant: status %d body %q, want 403 saying where to connect", rec.Code, rec.Body)
	}
	grantOSPool(t, server, "alice@test.domain")
	rec = serveDownload(t, server, target, "")
	if rec.Code != http.StatusOK || rec.Body.String() != "x,y\n" {
		t.Fatalf("granted: status %d body %q", rec.Code, rec.Body)
	}
	if got := originAuth(tf); got != "Bearer "+tf.accessToken {
		t.Errorf("the origin saw Authorization %q", got)
	}
}
