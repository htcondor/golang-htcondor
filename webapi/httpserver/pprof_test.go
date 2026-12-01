package httpserver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// servePprofForTest starts the profiling listener on a loopback port and
// returns the Server and its base URL. The server is shut down when the
// test ends.
func servePprofForTest(t *testing.T) (*Server, string) {
	t.Helper()

	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	srv := &Server{logger: logger}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.ServePprofListener(ln) }()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if srv.pprofServer != nil {
			_ = srv.pprofServer.Shutdown(ctx)
		}
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("ServePprofListener: %v", err)
		}
	})

	// Wait for the goroutine to install pprofServer before any test
	// reads it. Serve() is already accepting by then -- the listener is
	// bound above -- so this is only about the field.
	for i := 0; i < 100 && srv.pprofServer == nil; i++ {
		time.Sleep(time.Millisecond)
	}
	if srv.pprofServer == nil {
		t.Fatal("ServePprofListener did not install pprofServer")
	}
	return srv, "http://" + ln.Addr().String()
}

func getPprof(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec,noctx // test-local loopback URL
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s: %v", url, err)
	}
	return resp.StatusCode, body
}

// The endpoints the profiling documentation tells an operator to curl
// have to be the endpoints this listener serves. Each name below is one
// a reader is told to type.
func TestPprofListenerServesTheDocumentedProfiles(t *testing.T) {
	_, base := servePprofForTest(t)

	for _, name := range []string{"heap", "allocs", "goroutine", "threadcreate", "block", "mutex"} {
		status, body := getPprof(t, base+"/debug/pprof/"+name+"?debug=1")
		if status != http.StatusOK {
			t.Errorf("/debug/pprof/%s: status %d, want 200", name, status)
			continue
		}
		if len(body) == 0 {
			t.Errorf("/debug/pprof/%s: empty body", name)
		}
	}
}

// debug=1 is the whole reason this is usable without Go installed: it
// returns the profile as text a person can read, rather than the binary
// protobuf the Go tool wants. A reader told to run `curl ... ?debug=1`
// and read the answer has to actually get text back.
func TestPprofDebugOneIsReadableText(t *testing.T) {
	_, base := servePprofForTest(t)

	status, body := getPprof(t, base+"/debug/pprof/heap?debug=1")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	text := string(body)
	if !strings.HasPrefix(text, "heap profile:") {
		t.Errorf("heap?debug=1 does not start with the text header; got %.80q", text)
	}
	// The runtime's own MemStats block is appended to the text form,
	// and is what the documentation points at for "how much memory is
	// this daemon using".
	for _, want := range []string{"# HeapAlloc = ", "# Sys = ", "# NumGC = "} {
		if !strings.Contains(text, want) {
			t.Errorf("heap?debug=1 is missing %q", want)
		}
	}
}

// Without debug=1 the body is the gzipped protobuf that `go tool pprof`
// reads -- the file an operator is told to send to a developer. The
// magic bytes are the cheapest check that a saved file is that, and not
// an error page saved under a .pb.gz name.
func TestPprofDefaultIsGzippedProtobuf(t *testing.T) {
	_, base := servePprofForTest(t)

	status, body := getPprof(t, base+"/debug/pprof/heap")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	if len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		t.Errorf("heap profile does not start with the gzip magic 1f 8b; got % x", body[:min(8, len(body))])
	}
}

// The index is what an operator lands on, and the documentation says it
// lists what is available.
func TestPprofIndexListsProfiles(t *testing.T) {
	_, base := servePprofForTest(t)

	status, body := getPprof(t, base+"/debug/pprof/")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	for _, want := range []string{"heap", "goroutine", "allocs", "profile"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("the pprof index does not mention %q", want)
		}
	}
}

// Nothing but pprof is served here. The listener is unauthenticated, so
// an API route reachable on it would be an authentication bypass rather
// than a convenience.
func TestPprofListenerServesNothingElse(t *testing.T) {
	_, base := servePprofForTest(t)

	for _, path := range []string{"/", "/api/v1/jobs", "/metrics", "/healthz", "/debug"} {
		status, _ := getPprof(t, base+path)
		if status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 -- only pprof belongs on this listener", path, status)
		}
	}
}

// A CPU profile holds its response open for the whole sampling window.
// A write timeout would cut it off and return a truncated file, which
// pprof reports as a corrupt gzip stream rather than as a timeout --
// a failure that looks like a bug in the daemon being profiled.
func TestPprofServerHasNoWriteTimeout(t *testing.T) {
	srv, _ := servePprofForTest(t)

	if got := srv.pprofServer.WriteTimeout; got != 0 {
		t.Errorf("WriteTimeout is %v; a CPU profile longer than that comes back truncated", got)
	}
	if srv.pprofServer.ReadHeaderTimeout == 0 {
		t.Error("ReadHeaderTimeout is unset; an idle connection would hold a slot indefinitely")
	}
}

// The profile a reader is told to take with ?seconds= has to still be
// arriving after the main server's write timeout would have cut it off.
// A short CPU profile stands in for a 30-second one: the point is that
// the response is produced over time and is not truncated.
func TestPprofCPUProfileOutlastsAShortDeadline(t *testing.T) {
	_, base := servePprofForTest(t)

	start := time.Now()
	status, body := getPprof(t, base+"/debug/pprof/profile?seconds=2")
	elapsed := time.Since(start)

	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	if elapsed < 2*time.Second {
		t.Errorf("the profile returned after %v, so it did not sample for the 2s asked for", elapsed)
	}
	if len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		t.Errorf("the CPU profile is not a gzip stream; got % x", body[:min(8, len(body))])
	}
}

// A non-loopback bind is allowed but is the case the warning exists for;
// a loopback one must not warn. Both answers come from the bound
// listener, because that is the only thing that knows what the
// configured string resolved to.
func TestListenerIsLoopback(t *testing.T) {
	loopback, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = loopback.Close() }()
	if !listenerIsLoopback(loopback) {
		t.Error("127.0.0.1 is not reported as loopback")
	}

	// ":0" binds every interface, which is the spelling an operator
	// reaches for by habit and the one that must warn.
	//nolint:gosec // G102: binding every interface is exactly the case under test
	wildcard, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = wildcard.Close() }()
	if listenerIsLoopback(wildcard) {
		t.Error(`":0" binds every interface but is reported as loopback`)
	}
}
