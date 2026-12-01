package httpserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// newPprofTestServer is a Server with just enough in it to start and
// stop a profiler.
func newPprofTestServer(t *testing.T) *Server {
	t.Helper()
	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	srv := &Server{logger: logger}
	t.Cleanup(srv.StopPprof)
	return srv
}

// startPprofForTest starts the profiler on a free loopback port and
// returns the Server and its base URL.
func startPprofForTest(t *testing.T) (*Server, string) {
	t.Helper()
	srv := newPprofTestServer(t)
	if err := srv.StartPprof("127.0.0.1:0"); err != nil {
		t.Fatalf("StartPprof: %v", err)
	}
	return srv, "http://" + pprofAddr(t, srv)
}

// pprofAddr is the address the profiler actually bound.
func pprofAddr(t *testing.T, s *Server) string {
	t.Helper()
	s.pprofMu.Lock()
	defer s.pprofMu.Unlock()
	if s.pprofListener == nil {
		t.Fatal("no pprof listener is running")
	}
	return s.pprofListener.Addr().String()
}

// pprofRunning reports whether a profiler is up.
func pprofRunning(s *Server) bool {
	s.pprofMu.Lock()
	defer s.pprofMu.Unlock()
	return s.pprofServer != nil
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

// assertRefused fails unless addr has stopped answering.
func assertRefused(t *testing.T, addr, msg string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	//nolint:noctx // test-local loopback URL
	resp, err := client.Get("http://" + addr + "/debug/pprof/heap?debug=1")
	if err == nil {
		_ = resp.Body.Close()
		t.Errorf("%s (status %d)", msg, resp.StatusCode)
	}
}

// The endpoints the profiling documentation tells an operator to curl
// have to be the endpoints this listener serves. Each name below is one
// a reader is told to type.
func TestPprofListenerServesTheDocumentedProfiles(t *testing.T) {
	_, base := startPprofForTest(t)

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
// protobuf the Go tool wants.
func TestPprofDebugOneIsReadableText(t *testing.T) {
	_, base := startPprofForTest(t)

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

// Without debug=1 the body is the gzipped protobuf `go tool pprof`
// reads -- the file an operator is told to send to a developer. The
// magic bytes are the cheapest check that a saved file is that, and not
// an error page saved under a .pb.gz name.
func TestPprofDefaultIsGzippedProtobuf(t *testing.T) {
	_, base := startPprofForTest(t)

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
	_, base := startPprofForTest(t)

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
	_, base := startPprofForTest(t)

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
	srv, _ := startPprofForTest(t)

	srv.pprofMu.Lock()
	defer srv.pprofMu.Unlock()
	if got := srv.pprofServer.WriteTimeout; got != 0 {
		t.Errorf("WriteTimeout is %v; a CPU profile longer than that comes back truncated", got)
	}
	if srv.pprofServer.ReadHeaderTimeout == 0 {
		t.Error("ReadHeaderTimeout is unset; a stalled client would hold a connection open indefinitely")
	}
}

// The profile a reader is told to take with ?seconds= has to still be
// arriving after the main server's write timeout would have cut it off.
// A short CPU profile stands in for a 30-second one: the point is that
// the response is produced over time and is not truncated.
func TestPprofCPUProfileOutlastsAShortDeadline(t *testing.T) {
	_, base := startPprofForTest(t)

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

// A reconfigure turns the profiler on, moves it, and turns it off, on a
// daemon that keeps running throughout. This is the sequence the
// documentation describes, and the reason the setting is dynamic.
func TestPprofStartsMovesAndStopsOnReconfigure(t *testing.T) {
	srv := newPprofTestServer(t)

	srv.SetPprofListenAddr("127.0.0.1:0")
	first := pprofAddr(t, srv)
	if status, _ := getPprof(t, "http://"+first+"/debug/pprof/heap?debug=1"); status != http.StatusOK {
		t.Fatalf("after enabling, /debug/pprof/heap = %d, want 200", status)
	}

	// Moved to a different port: the old one must stop answering, or an
	// operator who narrowed the exposure has not actually narrowed it.
	srv.SetPprofListenAddr("127.0.0.1:0")
	second := pprofAddr(t, srv)
	if second == first {
		t.Fatal("the profiler was rebound to the same port; this test proves nothing")
	}
	if status, _ := getPprof(t, "http://"+second+"/debug/pprof/heap?debug=1"); status != http.StatusOK {
		t.Errorf("after moving, the new address = %d, want 200", status)
	}
	assertRefused(t, first, "the old address still answers after the profiler moved")

	// An empty address turns it off.
	srv.SetPprofListenAddr("")
	assertRefused(t, second, "the profiler still answers after being turned off")
	if pprofRunning(srv) {
		t.Error("an empty address left a profiler running")
	}
}

// Whitespace is what a config file picks up around an "=", and a line
// with nothing after it means off rather than an address of " ".
func TestPprofBlankAddressIsOff(t *testing.T) {
	srv := newPprofTestServer(t)

	if err := srv.StartPprof("   "); err != nil {
		t.Fatalf("StartPprof on a blank address: %v", err)
	}
	if pprofRunning(srv) {
		t.Error("a blank address started a profiler")
	}
}

// An address that cannot be bound leaves the profiler off and returns
// the failure, which is what lets startup refuse and a reconfigure log.
func TestStartPprofReportsABadAddress(t *testing.T) {
	srv := newPprofTestServer(t)

	if err := srv.StartPprof("this is not an address"); err == nil {
		t.Fatal("StartPprof accepted a malformed address")
	}
	if pprofRunning(srv) {
		t.Error("a failed bind left a profiler running")
	}
}

// A reconfigure to a port that cannot be bound leaves no profiler
// running, and the old address stops answering. The operator finds out
// from the log; what must not happen is the daemon dying over it.
func TestAFailedReconfigureLeavesNoProfilerRunning(t *testing.T) {
	srv := newPprofTestServer(t)
	srv.SetPprofListenAddr("127.0.0.1:0")
	addr := pprofAddr(t, srv)

	// Hold a port so the rebind onto it cannot succeed.
	blocker, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = blocker.Close() }()

	srv.SetPprofListenAddr(blocker.Addr().String())

	assertRefused(t, addr, "the old address still answers after a failed rebind")
	if pprofRunning(srv) {
		t.Error("a failed rebind left a profiler running")
	}
}

// Stopping is safe when nothing is running, which is the usual case:
// Shutdown calls it on every daemon and almost none have a profiler.
func TestStopPprofIsSafeWhenNothingIsRunning(t *testing.T) {
	srv := newPprofTestServer(t)
	srv.StopPprof()
	srv.StopPprof()
}

// The warning exists for a profiler anyone can reach, so what counts as
// loopback has to match htcondordb's capi/pprof.go rule: a host that
// does not parse as an IP is not loopback, because "probably fine" is
// not the answer this question wants.
func TestIsLoopbackAddr(t *testing.T) {
	cases := []struct {
		addr string
		want bool
		why  string
	}{
		{"127.0.0.1:6060", true, "the address the documentation tells operators to use"},
		{"[::1]:6060", true, "IPv6 loopback"},
		{":6060", false, "every interface, which is the spelling reached for by habit"},
		{"0.0.0.0:6060", false, "every interface, spelled out"},
		{"192.0.2.10:6060", false, "a routable address"},
		{"localhost:6060", false, "a name, not an IP: resolution is not this function's job"},
		{"6060", false, "no host and port at all"},
		{"", false, "nothing configured"},
	}
	for _, c := range cases {
		if got := isLoopbackAddr(c.addr); got != c.want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v -- %s", c.addr, got, c.want, c.why)
		}
	}
}

// ...and the address it is asked about is the bound one, so an operator
// who wrote "localhost:6060" is not warned about a profiler that is in
// fact on loopback.
func TestLoopbackIsJudgedOnTheBoundAddress(t *testing.T) {
	srv := newPprofTestServer(t)
	if err := srv.StartPprof("localhost:0"); err != nil {
		t.Fatalf("StartPprof: %v", err)
	}
	if bound := pprofAddr(t, srv); !isLoopbackAddr(bound) {
		t.Errorf("%q bound from \"localhost:0\" is not reported as loopback", bound)
	}

	//nolint:gosec // G102: binding every interface is exactly the case under test
	wildcard, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = wildcard.Close() }()
	if bound := wildcard.Addr().String(); isLoopbackAddr(bound) {
		t.Errorf("%q bound from \":0\" is reported as loopback", bound)
	}
}
